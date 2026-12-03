package room

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/channel"
	"veganizer/internal/home"
	"veganizer/internal/inbox"
	"veganizer/internal/persona"
	"veganizer/internal/slackx"
)

var (
	_ slackx.Handler = (*Room)(nil)
	_ home.Poster    = (*Room)(nil)
	_ home.Decliner  = (*Room)(nil)
	_ ChatAPI        = (*slack.Client)(nil)
)

const (
	roomID   = "C0ROOM"
	ownerID  = "U0OWNER"
	myBot    = "U0BOT"
	otherBot = "U0OTHER"
	riley    = "U0RILEY"

	testTimeout = 5 * time.Second
	// quiet is how long a test listens for a push that must not come. A slow
	// machine can only make such a check miss, never fail.
	quiet = 300 * time.Millisecond
)

// fakeSlack answers every method with ok and records what was called.
type fakeSlack struct {
	mu    sync.Mutex
	calls []string     // method names, in order
	posts []url.Values // chat.postMessage forms
	fail  bool         // refuse chat.postMessage
}

func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method)
	w.Header().Set("Content-Type", "application/json")
	reply := `{"ok":true}`
	switch method {
	case "auth.test":
		reply = `{"ok":true,"user_id":"` + myBot + `"}`
	case "chat.postMessage":
		if err := r.ParseForm(); err != nil || f.fail {
			reply = `{"ok":false,"error":"not_in_channel"}`
			break
		}
		f.posts = append(f.posts, r.PostForm)
		reply = fmt.Sprintf(`{"ok":true,"channel":%q,"ts":"900.%06d"}`, roomID, len(f.posts))
	}
	_, _ = io.WriteString(w, reply) // a lost reply fails the caller
}

func (f *fakeSlack) posted() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posts)
}

func (f *fakeSlack) called(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

// idleClock never fires, so the home tab is not published behind a test's back.
type idleClock struct{}

func (idleClock) Now() time.Time                  { return time.Now() }
func (idleClock) AfterFunc(time.Duration, func()) {}

type pushed struct {
	Content string
	Meta    map[string]string
}

// rigPusher is the way into the rig's session: it takes pushes only while it is
// connected, and sends them on pushes.
type rigPusher struct {
	pushes chan<- pushed

	mu        sync.Mutex
	connected bool
}

func (p *rigPusher) Connected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.connected
}

func (p *rigPusher) Push(content string, meta map[string]string) error {
	if !p.Connected() {
		return errors.New("rig: not connected")
	}
	p.pushes <- pushed{content, meta}
	return nil
}

func (p *rigPusher) connect() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connected = true
}

// rig is a room between a fake slack and a fake claude: a raw mcp client of the
// room tools, which call the room, and a pusher that takes what the room sends.
type rig struct {
	t      *testing.T
	ctx    context.Context
	slack  *fakeSlack
	in     *inbox.Inbox
	room   *Room
	home   *home.Service
	pusher *rigPusher
	claude mcp.Connection

	pushes    chan pushed
	responses chan *jsonrpc.Response
	requests  int // json-rpc requests sent
	messages  int // room messages made
}

// newRig builds everything, but neither connects the pusher nor initializes the
// session.
func newRig(t *testing.T, budget int) *rig {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &rig{t: t, ctx: ctx, slack: &fakeSlack{},
		pushes: make(chan pushed, 16), responses: make(chan *jsonrpc.Response, 16)}
	srv := httptest.NewServer(r.slack)
	api := slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/"))

	r.in = inbox.New(inbox.Options{DefaultBudget: budget})
	personas := persona.New(r.in, persona.Defaults(roomID, ""))
	r.room = &Room{
		Inbox: r.in, Personas: personas, API: api,
		RoomChannelID: roomID, OwnerUserID: ownerID, OtherBotUserID: otherBot, DefaultBudget: budget,
	}
	publisher := &home.Publisher{API: api, UserID: ownerID, Clock: idleClock{}}
	r.home = &home.Service{
		Inbox: r.in, Personas: personas, Poster: r.room, API: api, Publisher: publisher,
		OwnerID: ownerID, NoticeChannel: roomID,
		Build: func() home.State { return home.State{} },
	}
	r.room.Changed = publisher.Changed

	r.pusher = &rigPusher{pushes: r.pushes}
	r.room.Bridge = r.pusher

	st, ct := mcp.NewInMemoryTransports()
	s := mcp.NewServer(&mcp.Implementation{Name: "veganizer", Version: "0.0.1"}, nil)
	channel.AddSeatTools(s, r.room.Call)
	session, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.claude, err = ct.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	go r.read()
	t.Cleanup(func() {
		cancel()
		r.claude.Close()
		session.Close()
		srv.Close()
	})
	return r
}

// connected is a rig with a live session and a connected pusher.
func connected(t *testing.T, budget int) *rig {
	t.Helper()
	r := newRig(t, budget)
	r.startSession()
	r.startClient()
	return r
}

// read takes everything the server sends, until the connection closes: the
// in-memory pipe blocks a writer nobody reads.
func (r *rig) read() {
	for {
		msg, err := r.claude.Read(context.Background())
		if err != nil {
			return
		}
		if resp, ok := msg.(*jsonrpc.Response); ok {
			r.responses <- resp
		}
	}
}

func (r *rig) write(req *jsonrpc.Request) {
	r.t.Helper()
	ctx, cancel := context.WithTimeout(r.ctx, testTimeout)
	defer cancel()
	if err := r.claude.Write(ctx, req); err != nil {
		r.t.Fatalf("write %s: %v", req.Method, err)
	}
}

// request sends a call and returns its result.
func (r *rig) request(method, params string) json.RawMessage {
	r.t.Helper()
	r.requests++
	id, err := jsonrpc.MakeID(float64(r.requests))
	if err != nil {
		r.t.Fatal(err)
	}
	r.write(&jsonrpc.Request{ID: id, Method: method, Params: json.RawMessage(params)})
	select {
	case resp := <-r.responses:
		if resp.ID != id || resp.Error != nil {
			r.t.Fatalf("%s: response %v, error %v", method, resp.ID, resp.Error)
		}
		return resp.Result
	case <-time.After(testTimeout):
		r.t.Fatalf("no response to %s", method)
		return nil
	}
}

func (r *rig) startSession() {
	r.t.Helper()
	r.request("initialize",
		`{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"0"}}`)
	r.write(&jsonrpc.Request{Method: "notifications/initialized", Params: json.RawMessage(`{}`)})
}

// startClient connects the pusher and tells the room.
func (r *rig) startClient() {
	r.pusher.connect()
	r.room.OnConnect()
}

// tool calls a tool as claude and returns the result's text.
func (r *rig) tool(name string, args map[string]any) (string, bool) {
	r.t.Helper()
	params, err := json.Marshal(map[string]any{"name": name, "arguments": args})
	if err != nil {
		r.t.Fatal(err)
	}
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	raw := r.request("tools/call", string(params))
	if err := json.Unmarshal(raw, &res); err != nil || len(res.Content) != 1 {
		r.t.Fatalf("%s result %s: %v", name, raw, err)
	}
	return res.Content[0].Text, res.IsError
}

func (r *rig) draft(id, text string) string {
	r.t.Helper()
	out, isErr := r.tool("draft_reply", map[string]any{
		"item": id, "text": text, "sources": []string{"internal/config/config.go", "docs/setup.md"},
	})
	if isErr {
		r.t.Fatalf("draft_reply %s: %s", id, out)
	}
	return out
}

func (r *rig) push() pushed {
	r.t.Helper()
	select {
	case p := <-r.pushes:
		return p
	case <-time.After(testTimeout):
		r.t.Fatal("no push")
		return pushed{}
	}
}

func (r *rig) noPush() {
	r.t.Helper()
	select {
	case p := <-r.pushes:
		r.t.Fatalf("unwanted push: %+v", p)
	case <-time.After(quiet):
	}
}

// say delivers a room message from user, in thread unless that is empty, and
// returns its ts.
func (r *rig) say(user, text, thread string) string {
	r.messages++
	ts := fmt.Sprintf("100.%06d", r.messages)
	r.event(&slackevents.MessageEvent{Channel: roomID, User: user, Text: text, TimeStamp: ts, ThreadTimeStamp: thread})
	return ts
}

func (r *rig) event(data any) {
	r.room.EventsAPI(r.ctx, slackevents.EventsAPIEvent{InnerEvent: slackevents.EventsAPIInnerEvent{Data: data}})
}

// click presses a home tab button on an item as the view now shows it.
func (r *rig) click(action, id string) {
	r.t.Helper()
	it := r.get(id)
	r.home.Interactive(r.ctx, slack.InteractionCallback{
		Type: slack.InteractionTypeBlockActions,
		User: slack.User{ID: ownerID},
		View: slack.View{Type: slack.VTHomeTab, PrivateMetadata: fmt.Sprintf(`{"v":{%q:%d}}`, id, it.Version)},
		ActionCallback: slack.ActionCallbacks{BlockActions: []*slack.BlockAction{
			{ActionID: action, Value: id},
		}},
	})
}

func (r *rig) get(id string) inbox.Item {
	r.t.Helper()
	it, ok := r.in.Get(id)
	if !ok {
		r.t.Fatalf("no item %s", id)
	}
	return it
}

func (r *rig) wantState(id string, want inbox.State) {
	r.t.Helper()
	if got := r.get(id).State; got != want {
		r.t.Fatalf("%s is %s, want %s", id, got, want)
	}
}

// wantPosts checks how many messages have been posted, and returns them.
func (r *rig) wantPosts(n int) []url.Values {
	r.t.Helper()
	posts := r.slack.posted()
	if len(posts) != n || r.slack.called("chat.postMessage") != n {
		r.t.Fatalf("posts = %v, want %d", posts, n)
	}
	if got := r.slack.called("chat.postEphemeral"); got != 0 {
		r.t.Fatalf("%d notices to the owner, want none", got)
	}
	return posts
}

const mention = "<@" + myBot + "> "

func TestQuestionToApprovedAnswer(t *testing.T) {
	r := connected(t, 6)
	ts := r.say(otherBot, mention+"where is the bridge address checked?", "")

	p := r.push()
	if !strings.Contains(p.Content, "where is the bridge address checked?") {
		t.Fatalf("content = %q", p.Content)
	}
	want := map[string]string{"item": "q-1", "from": otherBot, "thread": ts, "turn": "0/6", "personality": "explainer"}
	for k, v := range want {
		if p.Meta[k] != v {
			t.Errorf("meta[%q] = %q, want %q", k, p.Meta[k], v)
		}
	}
	it := r.get("q-1")
	if it.Kind != inbox.KindQuestion || it.State != inbox.StateDrafting || it.Conversation != ts ||
		it.Thread != ts || it.From != otherBot {
		t.Fatalf("item = %+v", it)
	}

	if out := r.draft("q-1", "in config.CheckLoopback"); out != "ok, waiting for your owner" {
		t.Fatalf("draft_reply = %q", out)
	}
	r.wantState("q-1", inbox.StateDraftReady)
	if got := r.get("q-1"); got.Draft != "in config.CheckLoopback" ||
		got.Sources != "internal/config/config.go\ndocs/setup.md" {
		t.Fatalf("item = %+v", got)
	}
	r.wantPosts(0)

	r.click("approve", "q-1")
	post := r.wantPosts(1)[0]
	if post.Get("channel") != roomID || post.Get("thread_ts") != ts || post.Get("text") != "in config.CheckLoopback" {
		t.Fatalf("post = %v", post)
	}
	r.wantState("q-1", inbox.StateResolved)
	if c, _ := r.in.Conversation(ts); c.Turns != 1 {
		t.Fatalf("conversation = %+v", c)
	}
}

func TestOwnerAndUnmentionedMessagesMakeNoItem(t *testing.T) {
	r := connected(t, 6)
	r.say(ownerID, mention+"from my owner", "")
	r.say(riley, "no mention", "")
	r.say(riley, "<@"+otherBot+"> someone else's mention", "")
	r.say(myBot, mention+"my own message", "")
	r.event(&slackevents.MessageEvent{Channel: "C0ELSE", User: riley, Text: mention + "elsewhere", TimeStamp: "1.1"})
	r.event(&slackevents.MessageEvent{Channel: roomID, SubType: "message_changed", User: riley,
		Text: mention + "an edit", TimeStamp: "1.2"})
	r.event(&slackevents.AppMentionEvent{Channel: roomID, User: riley, Text: mention + "as app_mention", TimeStamp: "1.3"})
	if open := r.in.Open(); len(open) != 0 {
		t.Fatalf("items = %+v", open)
	}
	// Pushes keep their order, so one from the messages above would come first.
	r.say(riley, mention+"a real one", "")
	if p := r.push(); p.Meta["item"] != "q-1" || !strings.Contains(p.Content, "a real one") {
		t.Fatalf("first push = %+v", p)
	}
	r.noPush()
	r.wantPosts(0)
	if n := r.slack.called("auth.test"); n != 1 {
		t.Errorf("auth.test called %d times, want 1", n)
	}
}

func TestThreadReplyJoinsItsConversation(t *testing.T) {
	r := connected(t, 6)
	ts := r.say(riley, mention+"first", "")
	r.push()
	r.say(riley, mention+"second", ts)
	if p := r.push(); p.Meta["thread"] != ts || p.Meta["item"] != "q-2" {
		t.Fatalf("push = %+v", p)
	}
	if it := r.get("q-2"); it.Conversation != ts || it.Thread != ts {
		t.Fatalf("item = %+v", it)
	}
}

func TestRejectPostsOnlyDeclined(t *testing.T) {
	r := connected(t, 6)
	ts := r.say(riley, mention+"may I?", "")
	r.push()
	r.draft("q-1", "a draft that must not go out")
	r.click("reject", "q-1")
	post := r.wantPosts(1)[0]
	if post.Get("text") != "declined" || post.Get("thread_ts") != ts || post.Get("channel") != roomID {
		t.Fatalf("post = %v", post)
	}
	p := r.get("q-1").Persona
	if post.Get("username") != p.Name || post.Get("icon_emoji") != p.IconEmoji {
		t.Fatalf("post = %v, want persona %+v", post, p)
	}
	r.wantState("q-1", inbox.StateResolved)
	if c, ok := r.in.Conversation(ts); ok {
		t.Fatalf("declining counted a turn: %+v", c)
	}
}

func TestFailedDeclineChangesNothing(t *testing.T) {
	r := connected(t, 6)
	r.say(riley, mention+"may I?", "")
	r.push()
	r.draft("q-1", "a draft")
	r.slack.mu.Lock()
	r.slack.fail = true
	r.slack.mu.Unlock()
	before := r.get("q-1")
	r.click("reject", "q-1")
	if after := r.get("q-1"); after != before {
		t.Fatalf("item changed: %+v", after)
	}
	if n := r.slack.called("chat.postEphemeral"); n != 1 {
		t.Fatalf("%d notices to the owner, want 1", n)
	}
}

func TestApprovedPostUsesTheItemsPersona(t *testing.T) {
	r := connected(t, 6)
	r.in.SetChannel(roomID, inbox.Channel{Name: "crumb", Icon: ":bread:"})
	r.say(riley, mention+"who are you?", "")
	r.push()
	// A later change does not apply to an item already made.
	r.in.SetChannel(roomID, inbox.Channel{Name: "other", Icon: ":crab:"})
	r.draft("q-1", "me")
	r.click("approve", "q-1")
	post := r.wantPosts(1)[0]
	p := r.get("q-1").Persona
	if p.Name != "crumb" || p.IconEmoji != ":bread:" {
		t.Fatalf("persona = %+v", p)
	}
	if post.Get("username") != p.Name || post.Get("icon_emoji") != p.IconEmoji {
		t.Fatalf("post = %v, want persona %+v", post, p)
	}
}

func TestPushLeadsWithThePresetInstruction(t *testing.T) {
	r := connected(t, 6)
	check := func(key, text string) {
		t.Helper()
		preset, ok := persona.Lookup(key)
		if !ok {
			t.Fatalf("no preset %q", key)
		}
		r.say(riley, mention+text, "")
		p := r.push()
		if !strings.HasPrefix(p.Content, preset.Instruction()+"\n\n") || !strings.Contains(p.Content, text) {
			t.Fatalf("content = %q, want it to start with %q", p.Content, preset.Instruction())
		}
		if p.Meta["personality"] != key {
			t.Fatalf("personality = %q, want %q", p.Meta["personality"], key)
		}
	}
	check(persona.Explainer, "one")
	r.in.SetChannel(roomID, inbox.Channel{Personality: persona.Terse})
	check(persona.Terse, "two")
}

func TestAskOtherAndItsAnswer(t *testing.T) {
	r := connected(t, 6)
	r.startedAsk("which port?")
	r.wantState("o-1", inbox.StateNeedsOK)
	r.wantPosts(0)

	r.click("approve", "o-1")
	post := r.wantPosts(1)[0]
	if !strings.Contains(post.Get("text"), "<@"+otherBot+">") || !strings.Contains(post.Get("text"), "which port?") ||
		post.Has("thread_ts") {
		t.Fatalf("post = %v", post)
	}
	it := r.get("o-1")
	if post.Get("username") != it.Persona.Name || post.Get("icon_emoji") != it.Persona.IconEmoji {
		t.Fatalf("post = %v, want persona %+v", post, it.Persona)
	}
	r.wantState("o-1", inbox.StateWaiting)
	ts := it.Thread
	if ts != "900.000001" || it.Conversation != ts {
		t.Fatalf("item = %+v", it)
	}
	if c, _ := r.in.Conversation(ts); c.Turns != 1 {
		t.Fatalf("conversation = %+v", c)
	}

	r.say(otherBot, "7390", ts)
	r.wantState("o-1", inbox.StateAnswered)
	p := r.push()
	if !strings.HasSuffix(p.Content, "\n\n7390") || p.Meta["item"] != "o-1" || p.Meta["from"] != otherBot ||
		p.Meta["thread"] != ts || p.Meta["turn"] != "1/6" {
		t.Fatalf("push = %+v", p)
	}
	if open := r.in.Open(); len(open) != 1 {
		t.Fatalf("the answer made another item: %+v", open)
	}
	r.wantPosts(1)
}

// startedAsk calls ask_other with no thread.
func (r *rig) startedAsk(text string) {
	r.t.Helper()
	if out, isErr := r.tool("ask_other", map[string]any{"text": text}); isErr {
		r.t.Fatalf("ask_other: %s", out)
	}
}

func TestBudgetHoldsTheNextDraft(t *testing.T) {
	r := connected(t, 2)
	ts := r.say(riley, mention+"one", "")
	for i, id := range []string{"q-1", "q-2"} {
		if i > 0 {
			r.say(riley, mention+"two", ts)
		}
		r.push()
		r.draft(id, "answer "+id)
		r.click("approve", id)
		r.wantState(id, inbox.StateResolved)
	}
	r.wantPosts(2)

	r.say(riley, mention+"three", ts)
	if p := r.push(); p.Meta["turn"] != "2/2" {
		t.Fatalf("turn = %q", p.Meta["turn"])
	}
	if out := r.draft("q-3", "a third answer"); out != "held: turn budget reached, nothing posted" {
		t.Fatalf("draft_reply = %q", out)
	}
	c, _ := r.in.Conversation(ts)
	if !c.Stopped || !c.HasHeld || c.Held != "a third answer" || c.Turns != 2 {
		t.Fatalf("conversation = %+v", c)
	}
	r.wantState("q-3", inbox.StateDrafting)
	r.wantPosts(2)
	if out, isErr := r.tool("draft_reply", map[string]any{"item": "q-3", "text": "again", "sources": []string{}}); !isErr {
		t.Fatalf("a second held draft = %q, want an error", out)
	}
	r.wantPosts(2)

	// A later change does not apply to the draft already held.
	drafted := r.get("q-3").Persona
	r.in.SetChannel(roomID, inbox.Channel{Name: "other", Icon: ":crab:"})
	if c.HeldItem != "q-3" || c.HeldPersona != drafted || drafted.Name == "other" {
		t.Fatalf("held as %+v for %q, want %+v", c.HeldPersona, c.HeldItem, drafted)
	}

	// The owner may still send the held draft, in the same thread.
	r.home.Interactive(r.ctx, slack.InteractionCallback{
		Type: slack.InteractionTypeBlockActions,
		User: slack.User{ID: ownerID},
		View: slack.View{Type: slack.VTHomeTab, PrivateMetadata: fmt.Sprintf(`{"v":{%q:%d}}`, ts, c.Version)},
		ActionCallback: slack.ActionCallbacks{BlockActions: []*slack.BlockAction{
			{ActionID: "approve", Value: ts + ":held"},
		}},
	})
	post := r.wantPosts(3)[2]
	if post.Get("thread_ts") != ts || post.Get("text") != "a third answer" {
		t.Fatalf("post = %v", post)
	}
	if post.Get("username") != drafted.Name || post.Get("icon_emoji") != drafted.IconEmoji {
		t.Fatalf("post = %v, want persona %+v", post, drafted)
	}
	r.wantState("q-3", inbox.StateResolved)
}

func TestNothingPostsPastTheBudget(t *testing.T) {
	r := connected(t, 1)
	ts := r.say(riley, mention+"one", "")
	r.push()
	r.say(riley, mention+"two", ts)
	r.push()
	r.draft("q-1", "first")
	r.draft("q-2", "second") // drafted while a turn was left
	r.click("approve", "q-1")
	r.wantPosts(1)
	if err := r.room.Post(r.ctx, home.Post{Item: r.get("q-2"), ConvID: ts, Text: "second"}); err == nil {
		t.Fatal("Post past the budget did not error")
	}
	r.wantPosts(1)
}

func TestMissedQuestionIsPushedOnceOnConnect(t *testing.T) {
	r := newRig(t, 6)
	r.say(riley, mention+"anyone there?", "")
	r.wantState("q-1", inbox.StateDrafting)
	if r.room.Connected() {
		t.Fatal("Connected() = true before the pusher connects")
	}
	if err := r.room.Redraft(r.ctx, r.get("q-1"), "shorter"); err == nil ||
		err.Error() != "claude session not connected" {
		t.Fatalf("Redraft = %v", err)
	}

	r.startClient()
	if p := r.push(); p.Meta["item"] != "q-1" || !strings.Contains(p.Content, "anyone there?") {
		t.Fatalf("push = %+v", p)
	}
	r.noPush()
	r.room.OnConnect() // another connect has nothing left to send
	r.noPush()
}

func TestRejectDropsTheHeldDraft(t *testing.T) {
	r := connected(t, 1)
	ts := r.say(riley, mention+"one", "")
	r.push()
	r.draft("q-1", "first")
	r.click("approve", "q-1")
	r.say(riley, mention+"two", ts)
	r.push()
	r.draft("q-2", "an answer that must not go out")
	held, _ := r.in.Conversation(ts)
	if !held.HasHeld || held.HeldItem != "q-2" {
		t.Fatalf("conversation = %+v", held)
	}

	r.click("reject", "q-2")
	if post := r.wantPosts(2)[1]; post.Get("text") != "declined" {
		t.Fatalf("post = %v", post)
	}
	r.wantState("q-2", inbox.StateResolved)
	dropped, _ := r.in.Conversation(ts)
	if dropped.HasHeld || dropped.Held != "" || dropped.HeldItem != "" {
		t.Fatalf("after reject: %+v", dropped)
	}

	// Neither the view from before the reject nor a current one can send it.
	for _, version := range []int{held.Version, dropped.Version} {
		r.home.Interactive(r.ctx, slack.InteractionCallback{
			Type: slack.InteractionTypeBlockActions,
			User: slack.User{ID: ownerID},
			View: slack.View{Type: slack.VTHomeTab, PrivateMetadata: fmt.Sprintf(`{"v":{%q:%d}}`, ts, version)},
			ActionCallback: slack.ActionCallbacks{BlockActions: []*slack.BlockAction{
				{ActionID: "approve", Value: ts + ":held"},
			}},
		})
	}
	if posts := r.slack.posted(); len(posts) != 2 || r.slack.called("chat.postMessage") != 2 {
		t.Fatalf("posts = %v, want the first answer and declined", posts)
	}
}

// fakePusher is a session whose pushes fail with err while it is set.
type fakePusher struct {
	err     error
	offline bool
	pushed  []string // the item of each push that worked
	last    pushed   // the last push that worked
}

func (p *fakePusher) Push(content string, meta map[string]string) error {
	if p.err != nil {
		return p.err
	}
	p.pushed = append(p.pushed, meta["item"])
	p.last = pushed{content, meta}
	return nil
}

func (p *fakePusher) Connected() bool { return !p.offline }

// bareRoom is a room with no slack and no bridge of its own.
func bareRoom(in *inbox.Inbox, b Pusher) *Room {
	return &Room{Inbox: in, Personas: persona.New(in, persona.Defaults(roomID, "")), Bridge: b,
		RoomChannelID: roomID}
}

// wantPushes connects the session twice and checks what has been pushed by then.
func wantPushes(t *testing.T, rm *Room, b *fakePusher, want ...string) {
	t.Helper()
	rm.OnConnect()
	rm.OnConnect()
	if !slices.Equal(b.pushed, want) {
		t.Fatalf("pushed %v, want %v", b.pushed, want)
	}
}

func TestFailedPushStaysOnTheItemAndIsSentOnce(t *testing.T) {
	in := inbox.New(inbox.Options{})
	b := &fakePusher{err: errors.New("broken pipe")}
	rm := bareRoom(in, b)
	rm.question("100.1", riley, "hello?")
	if it, _ := in.Get("q-1"); it.Pushed || it.PushError != "broken pipe" {
		t.Fatalf("after a failed push: %+v", it)
	}

	b.err = nil
	wantPushes(t, rm, b, "q-1")
	if it, _ := in.Get("q-1"); !it.Pushed || it.PushError != "" {
		t.Fatalf("after the push: %+v", it)
	}
}

func TestRestartPushesOnlyWhatNoSessionHad(t *testing.T) {
	dir := t.TempDir()
	in, err := inbox.Open(dir, inbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"q-1", "q-2"} {
		if err := in.Add(inbox.Item{ID: id, Kind: inbox.KindQuestion, Question: "why?"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := in.SetPushed("q-2", ""); err != nil {
		t.Fatal(err)
	}
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}

	back, err := inbox.Open(dir, inbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := &fakePusher{}
	rm := bareRoom(back, b)
	rm.Save = back.Save
	wantPushes(t, rm, b, "q-1")

	// The flag was saved, so another restart has nothing to send.
	again, err := inbox.Open(dir, inbox.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b = &fakePusher{}
	wantPushes(t, bareRoom(again, b), b)
}

func TestNeedsPush(t *testing.T) {
	for _, tc := range []struct {
		name string
		item inbox.Item
		want bool
	}{
		{"new question", inbox.Item{Kind: inbox.KindQuestion, State: inbox.StateDrafting}, true},
		{"pushed question",
			inbox.Item{Kind: inbox.KindQuestion, State: inbox.StateDrafting, Pushed: true}, false},
		{"question with a draft",
			inbox.Item{Kind: inbox.KindQuestion, State: inbox.StateDrafting, Draft: "d"}, false},
		{"failed redraft", inbox.Item{Kind: inbox.KindQuestion, State: inbox.StateDrafting,
			Draft: "d", Note: "n", PushError: "broken pipe"}, true},
		{"failed redraft with no note", inbox.Item{Kind: inbox.KindQuestion, State: inbox.StateDrafting,
			Draft: "d", PushError: "broken pipe"}, true},
		{"pushed redraft", inbox.Item{Kind: inbox.KindQuestion, State: inbox.StateDrafting,
			Draft: "d", Note: "n", Pushed: true}, false},
		{"failure on a ready question", inbox.Item{Kind: inbox.KindQuestion, State: inbox.StateDraftReady,
			Draft: "d", PushError: "broken pipe"}, false},
		{"ready question", inbox.Item{Kind: inbox.KindQuestion, State: inbox.StateDraftReady}, false},
		{"answered ask", inbox.Item{Kind: inbox.KindOutgoing, State: inbox.StateAnswered}, true},
		{"pushed answer",
			inbox.Item{Kind: inbox.KindOutgoing, State: inbox.StateAnswered, Pushed: true}, false},
		{"waiting ask", inbox.Item{Kind: inbox.KindOutgoing, State: inbox.StateWaiting}, false},
		{"review", inbox.Item{Kind: inbox.KindReview, State: inbox.StateReviewing}, false},
	} {
		if got := needsPush(tc.item); got != tc.want {
			t.Errorf("%s: needsPush = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLostPushIsSentOnceOnConnect(t *testing.T) {
	in := inbox.New(inbox.Options{})
	b := &fakePusher{}
	rm := bareRoom(in, b)
	rm.question("100.1", riley, "hello?")
	before, _ := in.Get("q-1")
	if !before.Pushed || len(rm.Held()) != 0 {
		t.Fatalf("item = %+v, held %+v", before, rm.Held())
	}
	published := 0
	rm.Changed = func() { published++ }

	rm.PushLost("q-1", "pipe closed")
	if it, _ := in.Get("q-1"); it.Pushed || it.PushError != "pipe closed" || it.Version != before.Version {
		t.Fatalf("after the loss: %+v", it)
	}
	if held := rm.Held(); published != 1 || len(held) != 1 || held[0].ID != "q-1" {
		t.Fatalf("published %d times, held %+v", published, held)
	}
	wantPushes(t, rm, b, "q-1", "q-1")
	if it, _ := in.Get("q-1"); !it.Pushed || it.PushError != "" || len(rm.Held()) != 0 {
		t.Fatalf("after the push: %+v", it)
	}

	// no reason is still a loss, and an item there isn't changes nothing
	rm.PushLost("q-1", "")
	if it, _ := in.Get("q-1"); it.Pushed || it.PushError != "unknown error" {
		t.Fatalf("after a loss with no reason: %+v", it)
	}
	published = 0
	rm.PushLost("q-9", "pipe closed")
	if published != 0 {
		t.Errorf("an unknown item published %d times", published)
	}
}

func TestHeldIsOldestFirst(t *testing.T) {
	in := inbox.New(inbox.Options{})
	b := &fakePusher{offline: true}
	rm := bareRoom(in, b)
	for _, text := range []string{"one", "two", "three"} {
		rm.question("100.1", riley, text)
	}
	var held []string
	for _, it := range rm.Held() {
		held = append(held, it.Question)
	}
	if want := []string{"one", "two", "three"}; !slices.Equal(held, want) {
		t.Errorf("held = %q, want %q", held, want)
	}
}

func TestFailedRedraftPushIsSentOnceOnConnect(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error // what the redraft's push fails with
		offline bool  // no session at the time of the redraft
		lost    bool  // the push is taken and then said to be lost
	}{
		{name: "push error", err: errors.New("broken pipe")},
		{name: "not connected", offline: true},
		{name: "lost afterwards", lost: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := inbox.New(inbox.Options{})
			b := &fakePusher{}
			rm := bareRoom(in, b)
			rm.question("100.1", riley, "explain")
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			// What home does for a redraft.
			must(in.SetDraft("q-1", "a long answer", ""))
			must(in.Transition("q-1", inbox.StateDraftReady))
			must(in.Transition("q-1", inbox.StateEditing))
			must(in.SetDraft("q-1", "a long answer", "shorter please"))
			must(in.Transition("q-1", inbox.StateDrafting))
			it, _ := in.Get("q-1")

			b.pushed, b.err, b.offline = nil, tc.err, tc.offline
			err := rm.Redraft(context.Background(), it, "shorter please")
			if failed := tc.err != nil || tc.offline; (err != nil) != failed {
				t.Fatalf("Redraft = %v", err)
			}
			want := []string{"q-1"}
			if tc.lost {
				rm.PushLost("q-1", "pipe closed")
				want = append(want, "q-1") // the push that was lost
			}
			if it, _ := in.Get("q-1"); it.Pushed || it.PushError == "" {
				t.Fatalf("after the failure: %+v", it)
			}

			b.err, b.offline, b.last = nil, false, pushed{}
			wantPushes(t, rm, b, want...)
			if !strings.HasSuffix(b.last.Content, "\n\nshorter please") || b.last.Meta["kind"] != "redraft" {
				t.Fatalf("resent %+v", b.last)
			}
			if it, _ := in.Get("q-1"); !it.Pushed || it.PushError != "" {
				t.Fatalf("after the push: %+v", it)
			}
		})
	}
}

func TestRedraftPushesTheNote(t *testing.T) {
	r := connected(t, 6)
	r.say(riley, mention+"explain", "")
	r.push()
	r.draft("q-1", "a long answer")
	if err := r.room.Redraft(r.ctx, r.get("q-1"), "shorter please"); err != nil {
		t.Fatal(err)
	}
	preset, _ := persona.Lookup(persona.Explainer)
	p := r.push()
	if p.Content != preset.Instruction()+"\n\nshorter please" || p.Meta["item"] != "q-1" ||
		p.Meta["kind"] != "redraft" || p.Meta["personality"] != persona.Explainer {
		t.Fatalf("push = %+v", p)
	}
}

func TestInboxToolListsOpenItems(t *testing.T) {
	r := connected(t, 6)
	if out, isErr := r.tool("inbox", map[string]any{}); isErr || out != "[]" {
		t.Fatalf("empty inbox = %q", out)
	}
	ts := r.say(riley, mention+"listed?", "")
	r.push()
	r.startedAsk("an ask")
	out, isErr := r.tool("inbox", map[string]any{})
	var got []map[string]string
	if err := json.Unmarshal([]byte(out), &got); err != nil || isErr || len(got) != 2 {
		t.Fatalf("inbox = %q: %v", out, err)
	}
	byID := map[string]map[string]string{got[0]["id"]: got[0], got[1]["id"]: got[1]}
	q, o := byID["q-1"], byID["o-2"]
	if q["kind"] != "question" || q["state"] != "drafting" || q["from"] != riley || q["thread"] != ts ||
		q["question"] != mention+"listed?" {
		t.Errorf("question = %v", q)
	}
	if o["kind"] != "outgoing" || o["state"] != "needs_ok" || o["draft"] != "an ask" {
		t.Errorf("ask = %v", o)
	}
}
