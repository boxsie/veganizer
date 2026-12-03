package seatmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Who a bearer stands for; see Identified.
const (
	IdentityUser = "user" // the claude of the owner's chat
	IdentityRoom = "room" // the claude that answers the room, which is denied everything
)

// Identified serves h with who is asking taken from the request's bearer, and
// from nothing else the caller sends: identityOf names its holder, and a bearer
// with no name is turned away. Every request reaches h's tools with that name as
// its TokenInfo's UserID, and a session opened under one name is refused under
// another.
func Identified(h http.Handler, identityOf func(bearer string) string) http.Handler {
	verify := func(_ context.Context, bearer string, _ *http.Request) (*auth.TokenInfo, error) {
		identity := identityOf(bearer)
		if identity == "" {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: identity}, nil
	}
	// the seat's bearers last as long as the seat: none carries an expiry
	return auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(h)
}

const (
	// askTimeout is how long an ask waits for an answer. It is a minute short of
	// the 30 the seat gives claude's tool calls (MCP_TOOL_TIMEOUT), so claude
	// hears the no instead of giving up first.
	askTimeout = 29 * time.Minute

	// pingEvery is how often a waiting call reports progress, so that an idle
	// http stream isn't dropped.
	pingEvery = 20 * time.Second
)

// what claude is told when the answer is no
const (
	denyByDefault = "your owner said no in the seat. don't try another way round."
	denyRoom      = "the room session is never allowed this. don't try another way round."
	denyTimeout   = "nobody answered in time"
	denyCancelled = "the request was cancelled"
	denyUnread    = "the seat couldn't read this permission request"
	denyNoReader  = "the app isn't showing asks yet"
)

// Ask is a tool use waiting for the owner's answer.
type Ask struct {
	ID     string
	Tool   string
	Input  json.RawMessage // an object, as claude sent it
	Folder string          // the project folder it was asked in, whatever the seat does since

	reply chan Answer // buffered, so answering never blocks
}

// Reply answers the ask. Only the first answer counts, and one that comes after
// the call has ended is dropped.
func (a Ask) Reply(answer Answer) {
	select {
	case a.reply <- answer:
	default:
	}
}

// Answer is the owner's answer to an Ask.
type Answer struct {
	Allow   bool
	Message string // why not, for claude; empty gets a default
}

// Permission decides what the permission prompt tool answers. Set its fields
// before it serves.
type Permission struct {
	Rules *Rules // what is allowed without an ask; nil is the DefaultRules only

	// Asks is where the other asks go. Whoever reads it calls Attach first. An
	// attached reader's unanswered asks time out.
	Asks chan Ask

	// Folder names the project folder of the user claude that is live now, as the
	// seat holds it: the caller has no say in it. Empty, or a nil Folder, is no
	// folder, which has no saved rules. It is called for every ask.
	Folder func() string

	after   func(time.Duration) <-chan time.Time // nil is time.After
	ids     atomic.Uint64
	readers atomic.Int64 // how many are attached
}

// Attach registers a reader of Asks, until the returned detach is called. An ask
// that opens while no reader is attached is denied at once. Detaching doesn't
// end the asks already open.
func (p *Permission) Attach() (detach func()) {
	p.readers.Add(1)
	return sync.OnceFunc(func() { p.readers.Add(-1) })
}

// NewPermission returns a Permission with no saved rules.
func NewPermission() *Permission {
	return &Permission{Rules: NewRules(), Asks: make(chan Ask)}
}

// permissionSchema describes what claude sends. input is checked by the handler,
// not against this, because a null one has to get through.
const permissionSchema = `{
	"type": "object",
	"properties": {
		"tool_name": {"type": "string", "description": "the tool claude wants to use"},
		"input": {"type": "object", "description": "what it wants to call it with"},
		"tool_use_id": {"type": "string", "description": "the id of the tool use"}
	},
	"required": ["tool_name", "input", "tool_use_id"]
}`

func (p *Permission) addTool(s *mcp.Server) {
	s.AddTool(&mcp.Tool{
		Name:        "permission",
		Description: "Decides whether a tool use is allowed. It is the permission prompt tool: don't call it yourself.",
		InputSchema: json.RawMessage(permissionSchema),
	}, p.decide)
}

// decide answers one call of the permission tool. A call that needs the owner is
// held until the answer, or askTimeout, unless no reader is attached to ask.
func (p *Permission) decide(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	// before any rule: nothing a rule says widens the room
	if req.Extra != nil && req.Extra.TokenInfo != nil && req.Extra.TokenInfo.UserID == IdentityRoom {
		return deny(denyRoom)
	}

	var folder string
	var args struct {
		ToolName  string          `json:"tool_name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
	}
	if err := json.Unmarshal(req.Params.Arguments, &args); err != nil || args.ToolName == "" {
		return deny(denyUnread)
	}
	var input map[string]any
	if len(args.Input) > 0 {
		if err := json.Unmarshal(args.Input, &input); err != nil {
			return deny(denyUnread)
		}
	}
	raw := args.Input
	if input == nil { // missing or null
		raw = json.RawMessage(`{}`)
	}
	// read once: the rules and the ask are the same folder's
	if p.Folder != nil {
		folder = p.Folder()
	}
	if p.Rules.Match(folder, args.ToolName, input) {
		return allow(raw), nil
	}
	if p.readers.Load() == 0 {
		return deny(denyNoReader)
	}

	after := p.after
	if after == nil {
		after = time.After
	}
	reply := make(chan Answer, 1)
	ask := Ask{
		ID:     fmt.Sprintf("ask-%d", p.ids.Add(1)),
		Tool:   args.ToolName,
		Input:  raw,
		Folder: folder,
		reply:  reply,
	}
	token := req.Params.GetProgressToken()
	asks := p.Asks
	timeout, ping := after(askTimeout), after(pingEvery)
	for pings := 1; ; {
		select {
		case asks <- ask:
			asks = nil // sent once; a nil channel is never ready
		case answer := <-reply:
			if answer.Allow {
				return allow(raw), nil
			}
			if answer.Message == "" {
				answer.Message = denyByDefault
			}
			return deny(answer.Message)
		case <-ctx.Done():
			return deny(denyCancelled)
		case <-timeout:
			return deny(denyTimeout)
		case <-ping:
			if token != nil {
				// a lost ping changes nothing: the ask goes on waiting
				_ = req.Session.NotifyProgress(ctx, &mcp.ProgressNotificationParams{
					ProgressToken: token,
					Progress:      float64(pings),
					Message:       "waiting for an answer",
				})
			}
			pings++
			ping = after(pingEvery)
		}
	}
}

// allow is the yes claude expects. input goes back byte for byte, so it is not
// run through json.Marshal, which would rewrite <, > and &.
func allow(input json.RawMessage) *mcp.CallToolResult {
	return textResult(`{"behavior":"allow","updatedInput":` + string(input) + `}`)
}

// deny is the no claude expects.
func deny(message string) (*mcp.CallToolResult, error) {
	data, err := json.Marshal(struct {
		Behavior string `json:"behavior"`
		Message  string `json:"message"`
	}{"deny", message})
	if err != nil {
		return nil, err
	}
	return textResult(string(data)), nil
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}
