package seatmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testTimeout = 10 * time.Second

// fakeClock is time that moves only when a test says so.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Duration
	timers []fakeTimer
	armed  chan time.Duration // says each timer as it is made
}

type fakeTimer struct {
	at time.Duration
	c  chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{armed: make(chan time.Duration, 100)}
}

func (f *fakeClock) after(d time.Duration) <-chan time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := make(chan time.Time, 1)
	f.timers = append(f.timers, fakeTimer{at: f.now + d, c: c})
	f.armed <- d
	return c
}

// advance moves the clock on by d and fires the timers that are due.
func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now += d
	var left []fakeTimer
	for _, timer := range f.timers {
		if timer.at > f.now {
			left = append(left, timer)
			continue
		}
		timer.c <- time.Time{}
	}
	f.timers = left
}

// take returns the next value from c, or fails the test.
func take[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(testTimeout):
		t.Fatalf("no %s", what)
		panic("unreachable")
	}
}

// headers adds its headers to every request.
type headers map[string]string

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for name, value := range h {
		r.Header.Set(name, value)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// seatIn is a seat whose live claude is always in dir.
func seatIn(dir string) func() string { return func() string { return dir } }

// bearer is the header of a caller who is identity: the test's bearers say who
// holds them.
func bearer(identity string) headers { return headers{"Authorization": "Bearer " + identity} }

// connect serves p over http and returns a client that calls it as identity.
func connect(t *testing.T, p *Permission, identity string, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	return connectWith(t, p, bearer(identity), opts)
}

// connectWith is connect for a client that sends the headers h, its bearer among
// them.
func connectWith(t *testing.T, p *Permission, h headers, opts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	itself := func(bearer string) string { return bearer }
	srv := httptest.NewServer(Identified(Handler(NewServer(nil, p)), itself))
	t.Cleanup(srv.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, opts)
	cs, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   srv.URL,
		HTTPClient: &http.Client{Transport: h},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

type called struct {
	text string
	err  error
}

// start calls the permission tool and sends the reply's text when it comes. A
// non-empty token asks for progress.
func start(t *testing.T, cs *mcp.ClientSession, args, token string) <-chan called {
	t.Helper()
	params := &mcp.CallToolParams{Name: "permission", Arguments: json.RawMessage(args)}
	if token != "" {
		params.Meta = mcp.Meta{"progressToken": token}
	}
	// the test's context ends before its cleanups, which frees a call left held
	ctx := t.Context()
	done := make(chan called, 1)
	go func() {
		res, err := cs.CallTool(ctx, params)
		if err != nil {
			done <- called{err: err}
			return
		}
		if res.IsError || len(res.Content) != 1 {
			data, err := json.Marshal(res)
			done <- called{text: "not one good content: " + string(data), err: err}
			return
		}
		text, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			done <- called{text: "not a text content"}
			return
		}
		done <- called{text: text.Text}
	}()
	return done
}

func wantReply(t *testing.T, done <-chan called, want string) {
	t.Helper()
	got := take(t, done, "reply")
	if got.err != nil || got.text != want {
		t.Errorf("reply = %q (%v), want %q", got.text, got.err, want)
	}
}

func askArgs(tool, input string) string {
	return `{"tool_name":"` + tool + `","input":` + input + `,"tool_use_id":"toolu_1"}`
}

func TestAnswers(t *testing.T) {
	p := NewPermission()
	p.Folder = seatIn("/work/a")
	p.Attach()
	cs := connect(t, p, "user-1", nil)
	const input = `{"command":"go test ./x","description":"run the tests","timeout":600000}`
	for _, tc := range []struct {
		name, args, asked, want string
		answer                  Answer
	}{
		{
			name:   "allow",
			args:   askArgs("Bash", input),
			asked:  input,
			answer: Answer{Allow: true},
			want:   `{"behavior":"allow","updatedInput":` + input + `}`,
		},
		{
			name:   "null input",
			args:   askArgs("Bash", "null"),
			asked:  `{}`,
			answer: Answer{Allow: true},
			want:   `{"behavior":"allow","updatedInput":{}}`,
		},
		{
			name:   "no input",
			args:   `{"tool_name":"Bash","tool_use_id":"toolu_1"}`,
			asked:  `{}`,
			answer: Answer{Allow: true},
			want:   `{"behavior":"allow","updatedInput":{}}`,
		},
		{
			name:   "deny",
			args:   askArgs("Bash", input),
			asked:  input,
			answer: Answer{Message: "morgan said no in the seat"},
			want:   `{"behavior":"deny","message":"morgan said no in the seat"}`,
		},
		{
			name:  "deny without a reason",
			args:  askArgs("Bash", input),
			asked: input,
			want:  `{"behavior":"deny","message":"` + denyByDefault + `"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := start(t, cs, tc.args, "")
			ask := take(t, p.Asks, "ask")
			if ask.ID == "" || ask.Tool != "Bash" || ask.Folder != "/work/a" || string(ask.Input) != tc.asked {
				t.Errorf("ask = %q %q %q %s", ask.ID, ask.Tool, ask.Folder, ask.Input)
			}
			ask.Reply(tc.answer)
			ask.Reply(Answer{Allow: !tc.answer.Allow}) // too late: dropped, and no block
			wantReply(t, done, tc.want)
		})
	}
}

func TestAllowKeepsInput(t *testing.T) {
	const input = `{"command":"a <b> && c"}`
	text, ok := allow(json.RawMessage(input)).Content[0].(*mcp.TextContent)
	if want := `{"behavior":"allow","updatedInput":` + input + `}`; !ok || text.Text != want {
		t.Errorf("allow = %+v, want %q", text, want)
	}
}

func TestUnreadable(t *testing.T) {
	p := NewPermission()
	p.Asks = make(chan Ask, 1)
	p.Attach()
	cs := connect(t, p, "user-1", nil)
	for _, args := range []string{
		askArgs("Read", `["a"]`),
		askArgs("Read", `"a"`),
		`{"input":{}}`,
		`{"tool_name":7}`,
	} {
		wantReply(t, start(t, cs, args, ""), `{"behavior":"deny","message":"`+denyUnread+`"}`)
	}
	if len(p.Asks) != 0 {
		t.Error("an unreadable request was asked")
	}
}

func TestTimeout(t *testing.T) {
	clock := newFakeClock()
	p := NewPermission()
	p.after = clock.after
	p.Attach()
	cs := connect(t, p, "user-1", nil)
	done := start(t, cs, askArgs("Edit", `{}`), "")
	take(t, p.Asks, "ask")
	take(t, clock.armed, "timeout timer")
	take(t, clock.armed, "ping timer")

	clock.advance(29*time.Minute - time.Second)
	take(t, clock.armed, "next ping timer") // it is still waiting
	select {
	case got := <-done:
		t.Fatalf("answered %q (%v) before 29 minutes", got.text, got.err)
	default:
	}
	clock.advance(time.Second)
	wantReply(t, done, `{"behavior":"deny","message":"nobody answered in time"}`)
}

func TestUnreadAskTimesOut(t *testing.T) {
	clock := newFakeClock()
	p := NewPermission()
	p.after = clock.after
	p.Attach() // a reader that never gets round to it
	cs := connect(t, p, "user-1", nil)
	done := start(t, cs, askArgs("Edit", `{}`), "")
	take(t, clock.armed, "timeout timer")
	take(t, clock.armed, "ping timer")
	clock.advance(29 * time.Minute)
	wantReply(t, done, `{"behavior":"deny","message":"nobody answered in time"}`)
}

func TestBusyReaderGetsTheAsk(t *testing.T) {
	clock := newFakeClock()
	p := NewPermission()
	p.after = clock.after
	p.Attach()
	cs := connect(t, p, "user-1", nil)
	done := start(t, cs, askArgs("Edit", `{}`), "")
	take(t, clock.armed, "timeout timer")
	take(t, clock.armed, "ping timer")
	clock.advance(20 * time.Second)
	take(t, clock.armed, "next ping timer") // not reading yet, and still waiting
	take(t, p.Asks, "ask").Reply(Answer{Allow: true})
	wantReply(t, done, `{"behavior":"allow","updatedInput":{}}`)
}

func TestNoReader(t *testing.T) {
	const want = `{"behavior":"deny","message":"the app isn't showing asks yet"}`
	clock := newFakeClock() // never advanced
	p := NewPermission()
	p.Asks = make(chan Ask, 10) // anything asked stays here to be counted
	p.after = clock.after
	cs := connect(t, p, "user-1", nil)
	wantReply(t, start(t, cs, askArgs("Edit", `{}`), "token-1"), want)

	// a reader that has left counts for nothing
	detach := p.Attach()
	detach()
	wantReply(t, start(t, cs, askArgs("Edit", `{}`), ""), want)
	if len(p.Asks) != 0 || len(clock.armed) != 0 {
		t.Errorf("with no reader: %d asks sent, %d timers made", len(p.Asks), len(clock.armed))
	}

	// detaching twice takes away only the one reader
	first := p.Attach()
	second := p.Attach()
	first()
	first()
	done := start(t, cs, askArgs("Edit", `{}`), "")
	take(t, p.Asks, "ask").Reply(Answer{Allow: true})
	wantReply(t, done, `{"behavior":"allow","updatedInput":{}}`)
	second()
	wantReply(t, start(t, cs, askArgs("Edit", `{}`), ""), want)
}

func TestRefusedArgsAreAsked(t *testing.T) {
	p := NewPermission()
	p.Rules.Add("/work/a", "Bash(git diff:*)")
	p.Rules.Add("/work/a", "Bash(git diff --output=x)")
	p.Folder = seatIn("/work/a")
	p.Attach()
	cs := connect(t, p, "user-1", nil)
	for _, command := range []string{
		"git diff --output=x",
		"git diff --output x",
		"git log --output=x",
		"git diff --ext-diff",
	} {
		input := `{"command":"` + command + `"}`
		done := start(t, cs, askArgs("Bash", input), "")
		ask := take(t, p.Asks, "ask for "+command)
		if string(ask.Input) != input {
			t.Errorf("asked about %s, want %s", ask.Input, input)
		}
		ask.Reply(Answer{Allow: true})
		wantReply(t, done, `{"behavior":"allow","updatedInput":`+input+`}`)
	}
}

func TestPings(t *testing.T) {
	clock := newFakeClock()
	p := NewPermission()
	p.after = clock.after
	p.Attach()
	progress := make(chan mcp.ProgressNotificationParams, 10)
	cs := connect(t, p, "user-1", &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			progress <- *req.Params
		},
	})
	done := start(t, cs, askArgs("Edit", `{}`), "token-1")
	ask := take(t, p.Asks, "ask")
	if d := take(t, clock.armed, "timeout timer"); d != 29*time.Minute {
		t.Errorf("the timeout is %v", d)
	}
	for i := 1; i <= 3; i++ {
		if d := take(t, clock.armed, "ping timer"); d != 20*time.Second {
			t.Errorf("a ping after %v", d)
		}
		clock.advance(20 * time.Second)
		got := take(t, progress, "progress notification")
		if got.ProgressToken != "token-1" || got.Progress != float64(i) {
			t.Errorf("ping %d = token %v, progress %v", i, got.ProgressToken, got.Progress)
		}
	}
	ask.Reply(Answer{Allow: true})
	wantReply(t, done, `{"behavior":"allow","updatedInput":{}}`)
}

func TestMatchedIsNotAsked(t *testing.T) {
	p := NewPermission()
	p.Asks = make(chan Ask, 10) // anything asked stays here to be counted
	p.Rules.Add("/work/a", "Bash(go test:*)")
	p.Folder = seatIn("/work/a")
	p.Attach()
	cs := connect(t, p, "user-1", nil)
	for _, args := range []string{
		askArgs("Read", `{"file_path":"a.go"}`),
		askArgs("Bash", `{"command":"git status"}`),
		askArgs("Bash", `{"command":"go test ./x"}`),
	} {
		var sent struct {
			Input json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal([]byte(args), &sent); err != nil {
			t.Fatal(err)
		}
		wantReply(t, start(t, cs, args, ""), `{"behavior":"allow","updatedInput":`+string(sent.Input)+`}`)
	}
	if len(p.Asks) != 0 {
		t.Errorf("%d matched asks reached the ask channel", len(p.Asks))
	}
}

func TestRoomSession(t *testing.T) {
	p := NewPermission()
	p.Asks = make(chan Ask, 10)
	for _, rule := range []string{"Edit", "Write", "Bash(make)", "mcp__other__tool"} {
		p.Rules.Add("/work/a", rule)
	}
	var folder atomic.Value
	folder.Store("/work/a")
	p.Folder = func() string { dir, _ := folder.Load().(string); return dir }
	p.Attach()
	room := connect(t, p, IdentityRoom, nil)
	user := connect(t, p, IdentityUser, nil)
	for _, tc := range []struct{ tool, input string }{
		{"Edit", `{"file_path":"a.go"}`},
		{"Write", `{"file_path":"a.go"}`},
		{"Bash", `{"command":"make"}`},
		{"mcp__other__tool", `{}`},
		{"Read", `{"file_path":"a.go"}`}, // a default rule doesn't help it either
	} {
		args := askArgs(tc.tool, tc.input)
		wantReply(t, start(t, room, args, ""), `{"behavior":"deny","message":"`+denyRoom+`"}`)
		wantReply(t, start(t, user, args, ""), `{"behavior":"allow","updatedInput":`+tc.input+`}`)
	}
	if len(p.Asks) != 0 {
		t.Errorf("%d asks reached the ask channel", len(p.Asks))
	}

	// where the rules don't allow it, the user's session is asked about
	folder.Store("/work/b")
	done := start(t, user, askArgs("Edit", `{}`), "")
	take(t, p.Asks, "ask").Reply(Answer{Allow: true})
	wantReply(t, done, `{"behavior":"allow","updatedInput":{}}`)
}

// The folder is the seat's: its rules go with it when it moves, an ask keeps the
// one it was asked in, and no header names another.
func TestFolderIsTheSeats(t *testing.T) {
	const input = `{"command":"go test ./x"}`
	const allowed = `{"behavior":"allow","updatedInput":` + input + `}`
	var folder atomic.Value
	folder.Store("/work/a")
	p := NewPermission()
	p.Folder = func() string { dir, _ := folder.Load().(string); return dir }
	p.Rules.Add("/work/a", "Bash(go test:*)")
	p.Attach()
	h := bearer(IdentityUser)
	h["X-Veganizer-Folder"] = "/work/a"
	cs := connectWith(t, p, h, nil)
	wantReply(t, start(t, cs, askArgs("Bash", input), ""), allowed)

	// asked in a, and still open after the switch
	edit := start(t, cs, askArgs("Edit", `{}`), "")
	openInA := take(t, p.Asks, "ask in a")
	folder.Store("/work/b")

	// a's rule allows nothing in b, whatever the header says
	done := start(t, cs, askArgs("Bash", input), "")
	inB := take(t, p.Asks, "ask in b")
	if openInA.Folder != "/work/a" || inB.Folder != "/work/b" {
		t.Errorf("folders = %q and %q, want /work/a and /work/b", openInA.Folder, inB.Folder)
	}
	inB.Reply(Answer{Allow: true})
	wantReply(t, done, allowed)
	openInA.Reply(Answer{Allow: true})
	wantReply(t, edit, `{"behavior":"allow","updatedInput":{}}`)
}

// A seat that names no folder has the default rules only, whatever a header says.
func TestNoFolder(t *testing.T) {
	p := NewPermission()
	p.Rules.Add("/work/a", "Edit")
	p.Attach()
	h := bearer(IdentityUser)
	h["X-Veganizer-Folder"] = "/work/a"
	cs := connectWith(t, p, h, nil)
	done := start(t, cs, askArgs("Edit", `{}`), "")
	ask := take(t, p.Asks, "ask")
	if ask.Folder != "" {
		t.Errorf("folder = %q, want none", ask.Folder)
	}
	ask.Reply(Answer{Allow: true})
	wantReply(t, done, `{"behavior":"allow","updatedInput":{}}`)
}

func TestNoRoom(t *testing.T) {
	cs := connect(t, nil, "user-1", nil)
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "inbox"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("content = %v", res.Content)
	}
	text, ok := res.Content[0].(*mcp.TextContent)
	if !ok || !res.IsError || text.Text != "the room isn't connected" {
		t.Errorf("inbox with no room: error %v, %+v", res.IsError, text)
	}
}
