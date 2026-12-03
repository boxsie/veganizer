package app

import (
	"encoding/json"
	"sync"
)

// The kinds of message the seat sends the page over /events. Each has one type
// below, and one handler under its name in web/index.html.
const (
	KindUserMsg     = "user_msg"
	KindClaudeDelta = "claude_delta"
	KindClaudeText  = "claude_text"
	KindToolStart   = "tool_start"
	KindToolEnd     = "tool_end"
	KindAsk         = "ask"
	KindAskDone     = "ask_done"
	KindRoomQ       = "room_q"
	KindDraft       = "draft"
	KindStatus      = "status"
	KindTrouble     = "trouble"
	KindTurnEnd     = "turn_end"
	KindHistory     = "history"
)

// kinds is every kind there is.
var kinds = []string{
	KindUserMsg, KindClaudeDelta, KindClaudeText, KindToolStart, KindToolEnd, KindAsk,
	KindAskDone, KindRoomQ, KindDraft, KindStatus, KindTrouble, KindTurnEnd, KindHistory,
}

// UserMsg is what the person said to claude.
type UserMsg struct {
	Text string `json:"text"`
}

// ClaudeDelta is the next piece of what claude is saying, to go after the pieces
// before it.
type ClaudeDelta struct {
	Text string `json:"text"`
}

// ClaudeText is the whole of what claude said: it replaces the pieces.
type ClaudeText struct {
	Text string `json:"text"`
}

// ToolStart is claude beginning to use a tool. Label says what it is doing, as
// in "read retry.go".
type ToolStart struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// ToolEnd is the end of the use that started under ID. Summary says what came of
// it, as in "212 lines"; Error that it failed or was cut short.
type ToolEnd struct {
	ID      string `json:"id"`
	Summary string `json:"summary"`
	Error   bool   `json:"error"`
}

// Ask is claude asking permission. What is the command or the thing it wants,
// Folder where it works, and Rule what "always allow" would allow.
type Ask struct {
	ID     string `json:"id"`
	Tool   string `json:"tool"`
	What   string `json:"what"`
	Folder string `json:"folder"`
	Rule   string `json:"rule"`
}

// AskDone is the answer the Ask under ID got. Answer is "allow", "always" or
// "deny".
type AskDone struct {
	ID     string `json:"id"`
	Answer string `json:"answer"`
}

// Turn is how far into its turn budget a conversation is: turn N of Of.
type Turn struct {
	N  int `json:"n"`
	Of int `json:"of"`
}

// RoomQ is a question from the room. Item names it, and a draft that answers it
// carries the same one. Channel is the channel's name without the #, and Time is
// as the page shows it.
type RoomQ struct {
	Item    string `json:"item"`
	Who     string `json:"who"`
	Channel string `json:"channel"`
	Time    string `json:"time"`
	Text    string `json:"text"`
	Turn    Turn   `json:"turn"`
}

// Draft is a reply waiting to be approved in slack, which is the only place it
// can be. Channel is the channel's name without the #, Persona who it posts as,
// ApproveURL the way to slack's home tab in slack's app and ApproveWeb the same
// in a browser. Both are empty while the way isn't known.
type Draft struct {
	Item       string `json:"item"`
	Channel    string `json:"channel"`
	Persona    string `json:"persona"`
	Text       string `json:"text"`
	Turn       Turn   `json:"turn"`
	ApproveURL string `json:"approve_url"`
	ApproveWeb string `json:"approve_web"`
}

// Status is everything the strip and the rail's room and teammate rows show, each
// time: an empty Folder shows no folder. Only an empty Version leaves what is
// there. Held is the room's messages that no claude has had yet, and InFlight the
// questions waiting on the other claude.
//
// Slack is the strip's word: "connected" is well, empty is unknown, and anything
// else is bad. Claude is too: "ready" and "working…" are well, empty is unknown,
// and any other word, such as "not installed", "not logged in" or "session
// ended", is bad. AnsweredToday is shown when it is more than zero. Recent is the
// folders the folder popover offers, newest first, and RoomFolder the one it marks
// as the room's. SlackBot and SlackRoom follow "connected" on the strip, without
// the @ and #.
type Status struct {
	Slack         string   `json:"slack"`
	Claude        string   `json:"claude"`
	Folder        string   `json:"folder"`
	RoomFolder    string   `json:"room_folder"`
	Version       string   `json:"version"`
	AnsweredToday int      `json:"answered_today"`
	Recent        []string `json:"recent"`
	SlackBot      string   `json:"slack_bot"`
	SlackRoom     string   `json:"slack_room"`
	Teammate      Teammate `json:"teammate"`

	Held     []RoomRow `json:"held"`
	InFlight []RoomRow `json:"in_flight"`
}

// Trouble is something wrong: Title says what happened, Line what to do, and
// Action names the one button that fixes it. The page knows the keys "no_claude",
// "not_logged_in" and "session_ended": under those the chat waits until a Status
// says claude is well again. Under "session_ended", Said is what "copy what claude
// said" copies, and Fresh that Action starts a fresh chat: there is no session to
// pick up.
//
// Slack's two leave the chat open, and go once a Status says slack is connected.
// Under "no_slack", Retry counts the failed attempts and Since is when the first
// was. Under "token_refused", Token is the one slack turned away, "bot", "app" or
// "both", and Link the app's page in slack, empty if the app isn't known.
type Trouble struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	Line   string `json:"line"`
	Action string `json:"action"`
	Said   string `json:"said"`
	Fresh  bool   `json:"fresh"`
	Retry  int    `json:"retry"`
	Since  string `json:"since"`
	Token  string `json:"token"`
	Link   string `json:"link"`
}

// TurnEnd is claude having finished.
type TurnEnd struct{}

// History is the chat of Folder so far. It takes the place of whatever chat the
// page shows.
type History struct {
	Folder string   `json:"folder"`
	Events []Logged `json:"events"`
}

// Logged is one event of a History: a kind, and that kind's type as it was sent.
type Logged struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
}

// Event is one message to the page: a kind, and that kind's type.
type Event struct {
	Kind string
	Data any
}

// blank is a new, empty value of kind's type, to decode into.
func blank(kind string) (any, bool) {
	switch kind {
	case KindUserMsg:
		return new(UserMsg), true
	case KindClaudeDelta:
		return new(ClaudeDelta), true
	case KindClaudeText:
		return new(ClaudeText), true
	case KindToolStart:
		return new(ToolStart), true
	case KindToolEnd:
		return new(ToolEnd), true
	case KindAsk:
		return new(Ask), true
	case KindAskDone:
		return new(AskDone), true
	case KindRoomQ:
		return new(RoomQ), true
	case KindDraft:
		return new(Draft), true
	case KindStatus:
		return new(Status), true
	case KindTrouble:
		return new(Trouble), true
	case KindTurnEnd:
		return new(TurnEnd), true
	case KindHistory:
		return new(History), true
	}
	return nil, false
}

// frame is e as a server-sent event.
func (e Event) frame() string {
	data, _ := json.Marshal(e.Data) // the kinds' types always marshal, onto one line
	return "event: " + e.Kind + "\ndata: " + string(data) + "\n\n"
}

// feedBuffer is how many events a stream can fall behind by. Provisional: the
// demo's longest script is well under it, and claude hasn't been timed.
const feedBuffer = 64

// feed hands every published event to every open event stream.
type feed struct {
	mu      sync.Mutex
	streams map[chan Event]bool
}

func newFeed() *feed { return &feed{streams: map[chan Event]bool{}} }

// subscribe returns a channel of what is published from now on.
func (f *feed) subscribe() chan Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := make(chan Event, feedBuffer)
	f.streams[c] = true
	return c
}

// unsubscribe stops sending to c.
func (f *feed) unsubscribe(c chan Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.streams, c)
}

// publish sends ev to every subscriber. One that is feedBuffer behind misses it
// rather than hold up the rest.
func (f *feed) publish(ev Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for c := range f.streams {
		select {
		case c <- ev:
		default:
		}
	}
}
