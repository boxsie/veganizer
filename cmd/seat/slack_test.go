package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/app"
	"veganizer/internal/config"
	"veganizer/internal/home"
	"veganizer/internal/inbox"
	"veganizer/internal/room"
	"veganizer/internal/slackx"
)

var (
	_ slackx.Handler = (*teammateWatch)(nil)
	_ room.Pusher    = notPlugged{}
	_ app.SlackSink  = logSink{}
)

// seatSlack is a fake slack for a seat's slack side: the web api and socket mode.
type seatSlack struct {
	url    string
	frames []string // what a socket sends once open

	// who is in the room, told in two pages; nil is a slack with no such method.
	// Set before the first request.
	members []string

	mu     sync.Mutex
	refuse map[string]string // method to the error it answers
	calls  []string          // each method asked, with the token's or the user's id
}

func newSeatSlack(t *testing.T) *seatSlack {
	t.Helper()
	f := &seatSlack{refuse: map[string]string{}}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/")
		if method == "ws" {
			c, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
			for _, frame := range f.frames {
				if c.WriteMessage(websocket.TextMessage, []byte(frame)) != nil {
					return
				}
			}
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					return
				}
			}
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token == "" {
			token = r.FormValue("token")
		}
		user := r.FormValue("user")
		what := method + " " + token
		if method == "users.info" {
			what = method + " " + user
		}
		f.mu.Lock()
		f.calls = append(f.calls, what)
		code := f.refuse[method]
		f.mu.Unlock()

		body := `{"ok":false,"error":"unknown_method"}`
		switch {
		case code != "":
			body = `{"ok":false,"error":"` + code + `"}`
		case method == "auth.test":
			body = `{"ok":true,"user":"veganizer-morgan","user_id":"U0BOT","bot_id":"B0BOT","team_id":"T0TEAM"}`
		case method == "apps.connections.open":
			body = `{"ok":true,"url":"ws://` + r.Host + `/ws"}`
		case method == "conversations.info":
			body = `{"ok":true,"channel":{"id":"C0ROOM","name":"our-claudes"}}`
		case method == "bots.info":
			body = `{"ok":true,"bot":{"id":"B0BOT","name":"veganizer-morgan","app_id":"A0APP"}}`
		case method == "users.info" && user == "U0THEIRS":
			body = `{"ok":true,"user":{"id":"U0THEIRS","name":"veganizerriley","is_bot":true,` +
				`"profile":{"display_name":"veganizer-riley"}}}`
		case method == "users.info" && user == "U0BOT":
			body = `{"ok":true,"user":{"id":"U0BOT","name":"veganizer-morgan","is_bot":true}}`
		case method == "users.info" && user == "U0THIRD":
			body = `{"ok":true,"user":{"id":"U0THIRD","name":"another","is_bot":true}}`
		case method == "users.info" && user == "U0GONE":
			body = `{"ok":false,"error":"user_not_found"}`
		case method == "conversations.members" && f.members != nil && r.FormValue("channel") == "C0ROOM":
			half := len(f.members) / 2
			page, next := f.members[:half], "next"
			if r.FormValue("cursor") == "next" {
				page, next = f.members[half:], ""
			}
			b, err := json.Marshal(map[string]any{"ok": true, "members": page,
				"response_metadata": map[string]string{"next_cursor": next}})
			if err != nil {
				t.Error(err)
			}
			body = string(b)
		case method == "users.info":
			body = `{"ok":true,"user":{"id":"` + user + `","name":"someone"}}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/"
	return f
}

func (f *seatSlack) set(method, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse[method] = code
}

func (f *seatSlack) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// recSink keeps what the slack side says.
type recSink struct {
	states chan app.SlackState
	offers chan app.Teammate
}

func newRecSink() recSink {
	return recSink{states: make(chan app.SlackState, 100), offers: make(chan app.Teammate, 100)}
}

func (s recSink) SlackState(st app.SlackState) {
	select {
	case s.states <- st:
	default:
	}
}

func (s recSink) Offer(t app.Teammate) {
	select {
	case s.offers <- t:
	default:
	}
}

func receive[T any](t *testing.T, from <-chan T) T {
	t.Helper()
	select {
	case v := <-from:
		return v
	case <-time.After(15 * time.Second):
		t.Fatal("the sink was told nothing")
		var none T
		return none
	}
}

// runSeat runs startSeat against f until the test ends, and checks that only the
// cancel ends it.
func runSeat(t *testing.T, f *seatSlack, otherBot string) recSink {
	t.Helper()
	sink := newRecSink()
	runSeatWith(t, f, otherBot, sink)
	return sink
}

// runSeatWith is runSeat telling sink.
func runSeatWith(t *testing.T, f *seatSlack, otherBot string, sink app.SlackSink) {
	t.Helper()
	was := slackAPI
	t.Cleanup(func() { slackAPI = was })
	slackAPI = f.url
	cfg := &config.Config{OwnerUserID: "U0OWNER", BotToken: "xoxb-test", AppToken: "xapp-test",
		RoomChannelID: "C0ROOM", OtherBotUserID: otherBot, StateDir: t.TempDir(), DefaultBudget: 6}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- startSeat(ctx, cfg, log.New(io.Discard, "", 0), sink) }()
	// ahead of slackAPI being put back
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("startSeat = %v, want the cancel", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("startSeat didn't return")
		}
	})
}

// pageSink is a sink with a claude for the room, as the app's is. It is its own
// pusher, always connected.
type pageSink struct {
	recSink
	links     chan app.RoomLink
	pushes    chan string   // the item of each push
	changed   chan struct{} // the rows were said to have changed
	unplugged chan struct{} // closed by the unplug
}

func newPageSink() pageSink {
	return pageSink{recSink: newRecSink(), links: make(chan app.RoomLink, 1), pushes: make(chan string, 100),
		changed: make(chan struct{}, 100), unplugged: make(chan struct{})}
}

func (s pageSink) PlugRoom(l app.RoomLink) (app.RoomPusher, func()) {
	s.links <- l
	return s, func() { close(s.unplugged) }
}

func (s pageSink) RoomChanged() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s pageSink) Push(_ string, meta map[string]string) error {
	s.pushes <- meta["item"]
	return nil
}

func (s pageSink) Connected() bool { return true }

// The app's seat gives the room the app's claude: questions are pushed to it, its
// tools and drafts are the room's, and the room is unplugged as the seat stops.
func TestStartSeatPlugsTheRoomIntoTheApp(t *testing.T) {
	f := newSeatSlack(t)
	f.frames = []string{
		`{"type":"hello","num_connections":1,"connection_info":{"app_id":"A0APP"}}`,
		`{"type":"events_api","envelope_id":"env-1","payload":{"type":"event_callback","api_app_id":"A0APP",` +
			`"event":{"type":"message","user":"U0RILEY","channel":"C0ROOM","ts":"1.000100","text":"<@U0BOT> why?"}}}`,
	}
	sink := newPageSink()
	// registered first, so run once the seat has returned
	t.Cleanup(func() {
		select {
		case <-sink.unplugged:
		default:
			t.Error("the room was never unplugged")
		}
	})
	runSeatWith(t, f, "", sink)

	link := receive(t, sink.links)
	if got := receive(t, sink.pushes); got != "q-1" {
		t.Fatalf("pushed %q, want q-1", got)
	}
	if got, ok := link.Draft("q-1"); ok {
		t.Errorf("a draft before there is one: %+v", got)
	}
	for len(sink.changed) > 0 {
		<-sink.changed
	}
	out, err := link.Call(t.Context(), "draft_reply",
		json.RawMessage(`{"item":"q-1","text":"because","sources":["a.go"]}`))
	if err != nil || out != "ok, waiting for your owner" {
		t.Fatalf("draft_reply = %q, %v", out, err)
	}
	receive(t, sink.changed)
	want := app.Draft{Item: "q-1", Persona: "biscuit", Text: "because", Turn: app.Turn{Of: 6}}
	if got, ok := link.Draft("q-1"); !ok || got != want {
		t.Errorf("draft = %+v (found %v), want %+v", got, ok, want)
	}

	// a click on the home tab tells the app too
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", DefaultBudget: 6}
	logger := log.New(io.Discard, "", 0)
	api := slack.New("xoxb-test", slack.OptionAPIURL(f.url))
	svc, reviews, err := newHome(cfg, api, logger)
	if err != nil {
		t.Fatal(err)
	}
	rm := newRoom(cfg, api, svc, reviews, logger)
	other := newPageSink()
	clicked, unplug := wireRoom(other, cfg, svc, rm)
	defer unplug()
	if _, ok := rm.Bridge.(pageSink); !ok {
		t.Errorf("the room pushes to %T, want the sink's pusher", rm.Bridge)
	}
	for len(other.changed) > 0 {
		<-other.changed
	}
	clicked.Interactive(t.Context(), slack.InteractionCallback{})
	receive(t, other.changed)
}

// `seat run` has no claude: its room keeps the stand-in, and holds its questions.
func TestWireRoomWithNoClaude(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", DefaultBudget: 6}
	logger := log.New(io.Discard, "", 0)
	api := slack.New("xoxb-test")
	svc, reviews, err := newHome(cfg, api, logger)
	if err != nil {
		t.Fatal(err)
	}
	rm := newRoom(cfg, api, svc, reviews, logger)
	clicked, unplug := wireRoom(logSink{logger}, cfg, svc, rm)
	clicked.Interactive(t.Context(), slack.InteractionCallback{})
	unplug()
	if _, ok := rm.Bridge.(notPlugged); !ok || rm.Connected() {
		t.Errorf("the room pushes to %T, want notPlugged", rm.Bridge)
	}
}

func TestRoomRows(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", OtherBotUserID: "U0THEIRS",
		DefaultBudget: 6}
	logger := log.New(io.Discard, "", 0)
	api := slack.New("xoxb-test")
	svc, reviews, err := newHome(cfg, api, logger)
	if err != nil {
		t.Fatal(err)
	}
	rm := newRoom(cfg, api, svc, reviews, logger)
	in := svc.Inbox
	for _, it := range []inbox.Item{
		{ID: "q-1", Kind: inbox.KindQuestion, From: "U0RILEY", Question: "why?"},
		{ID: "q-2", Kind: inbox.KindQuestion, From: "U0THEIRS", Question: "and?"},
		{ID: "o-3", Kind: inbox.KindOutgoing, Conversation: "1.0", Draft: "is it safe?"},
		{ID: "o-4", Kind: inbox.KindOutgoing, Draft: "not sent yet"},
	} {
		if err := in.Add(it); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := in.Post("1.0", "is it safe?"); err != nil {
		t.Fatal(err)
	}
	if err := in.Transition("o-3", inbox.StateWaiting); err != nil {
		t.Fatal(err)
	}

	view := roomView(cfg, rm)
	held := []app.RoomRow{
		{Item: "q-1", Who: "U0RILEY", Text: "why?", Turn: app.Turn{Of: 6}},
		{Item: "q-2", Who: "your teammate's claude", Text: "and?", Turn: app.Turn{Of: 6}},
	}
	flight := []app.RoomRow{
		{Item: "o-3", Who: "your teammate's claude", Text: "is it safe?", Turn: app.Turn{N: 1, Of: 6}},
	}
	if !slices.Equal(view.Held, held) || !slices.Equal(view.InFlight, flight) {
		t.Errorf("view = %+v, want held %+v and in flight %+v", view, held, flight)
	}
	if got, ok := roomDraft(cfg, in, "q-9"); ok {
		t.Errorf("a draft of no item: %+v", got)
	}
}

func TestStartSeatReportsAndOffers(t *testing.T) {
	f := newSeatSlack(t)
	f.frames = []string{
		`{"type":"hello","num_connections":1,"connection_info":{"app_id":"A0APP"}}`,
		`{"type":"events_api","envelope_id":"env-1","payload":{"type":"event_callback","api_app_id":"A0APP",` +
			`"event":{"type":"member_joined_channel","user":"U0THEIRS","channel":"C0ROOM"}}}`,
	}
	sink := runSeat(t, f, "")

	want := app.SlackState{Connected: true, Bot: "veganizer-morgan", Room: "our-claudes",
		TeamID: "T0TEAM", AppID: "A0APP"}
	if got := receive(t, sink.states); got != want {
		t.Errorf("state = %+v, want %+v", got, want)
	}
	offer := app.Teammate{State: app.TeammateOffer, User: "U0THEIRS", Name: "veganizer-riley"}
	if got := receive(t, sink.offers); got != offer {
		t.Errorf("offer = %+v, want %+v", got, offer)
	}
}

// With the app token refused no hello names the app: bots.info does. A teammate's
// bot that seat.json names is told of at the start.
func TestStartSeatWithTheAppTokenRefused(t *testing.T) {
	f := newSeatSlack(t)
	f.set("apps.connections.open", "invalid_auth")
	sink := runSeat(t, f, "U0THEIRS")

	added := app.Teammate{State: app.TeammateAdded, User: "U0THEIRS"}
	if got := receive(t, sink.offers); got != added {
		t.Errorf("offer = %+v, want %+v", got, added)
	}
	got := receive(t, sink.states)
	if got.Connected || got.Refused != "app" || got.Said != "invalid_auth" || got.Retries != 1 ||
		got.Since.IsZero() || got.AppID != "A0APP" || got.Room != "" {
		t.Errorf("state = %+v", got)
	}
}

func TestTeammateWatchOffersABotJoiningTheRoom(t *testing.T) {
	f := newSeatSlack(t)
	api := slack.New("xoxb-test", slack.OptionAPIURL(f.url))
	cfg := &config.Config{RoomChannelID: "C0ROOM"}
	sink := newRecSink()
	w := &teammateWatch{cfg: cfg, api: api, sink: sink, log: log.New(io.Discard, "", 0)}
	join := func(user, channel string) {
		w.EventsAPI(t.Context(), slackevents.EventsAPIEvent{InnerEvent: slackevents.EventsAPIInnerEvent{
			Data: &slackevents.MemberJoinedChannelEvent{User: user, Channel: channel},
		}})
	}
	none := func(why string) {
		t.Helper()
		select {
		case got := <-sink.offers:
			t.Errorf("%s: offered %+v", why, got)
		default:
		}
	}

	join("U0THEIRS", "C0OTHER")
	none("another channel")
	w.EventsAPI(t.Context(), slackevents.EventsAPIEvent{InnerEvent: slackevents.EventsAPIInnerEvent{
		Data: &slackevents.MessageEvent{User: "U0THEIRS", Channel: "C0ROOM"},
	}})
	none("a message")
	if calls := f.called(); len(calls) != 0 {
		t.Errorf("asked slack %q about what isn't a join of the room", calls)
	}
	join("U0PERSON", "C0ROOM")
	none("a person")
	join("U0BOT", "C0ROOM")
	none("our own bot")

	join("U0THEIRS", "C0ROOM")
	want := app.Teammate{State: app.TeammateOffer, User: "U0THEIRS", Name: "veganizer-riley"}
	select {
	case got := <-sink.offers:
		if got != want {
			t.Errorf("offer = %+v, want %+v", got, want)
		}
	default:
		t.Error("the teammate's bot wasn't offered")
	}
	auths := 0
	for _, call := range f.called() {
		if strings.HasPrefix(call, "auth.test ") {
			auths++
		}
	}
	if auths != 1 {
		t.Errorf("auth.test asked %d times, want once", auths)
	}

	cfg.OtherBotUserID = "U0SET"
	join("U0THEIRS", "C0ROOM")
	none("other_bot_user_id is set")
}

// membersAsked is how many pages of the room's members f was asked for.
func membersAsked(f *seatSlack) int {
	n := 0
	for _, call := range f.called() {
		if strings.HasPrefix(call, "conversations.members ") {
			n++
		}
	}
	return n
}

// A teammate's bot that joined before the seat started is offered as it starts.
func TestStartSeatOffersABotAlreadyInTheRoom(t *testing.T) {
	f := newSeatSlack(t)
	f.members = []string{"U0BOT", "U0THEIRS", "U0RILEY", "U0MORGAN"}
	sink := runSeat(t, f, "")

	want := app.Teammate{State: app.TeammateOffer, User: "U0THEIRS", Name: "veganizer-riley"}
	if got := receive(t, sink.offers); got != want {
		t.Errorf("offer = %+v, want %+v", got, want)
	}
	if got := membersAsked(f); got != 2 {
		t.Errorf("asked for %d pages of members, want 2: %q", got, f.called())
	}
}

// Only a room with exactly one other bot, for certain, has one to offer.
func TestOfferInRoomWithNoOneBot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		members []string
	}{
		{"no other bot", []string{"U0BOT", "U0RILEY", "U0MORGAN"}},
		// the second bot is on the second page
		{"two other bots", []string{"U0BOT", "U0THEIRS", "U0RILEY", "U0THIRD"}},
		{"a member slack won't tell of", []string{"U0BOT", "U0THEIRS", "U0RILEY", "U0GONE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSeatSlack(t)
			f.members = tc.members
			sink := newRecSink()
			cfg := &config.Config{RoomChannelID: "C0ROOM"}
			api := slack.New("xoxb-test", slack.OptionAPIURL(f.url))
			w := &teammateWatch{cfg: cfg, api: api, sink: sink, log: log.New(io.Discard, "", 0)}
			w.offerInRoom(t.Context())

			select {
			case got := <-sink.offers:
				t.Errorf("offered %+v", got)
			default:
			}
			if got := membersAsked(f); got != 2 {
				t.Errorf("asked for %d pages of members, want 2: %q", got, f.called())
			}
			// the room was looked through, to its last member
			last := "users.info " + tc.members[len(tc.members)-1]
			if !slices.Contains(f.called(), last) {
				t.Errorf("no %q in %q", last, f.called())
			}
			if slices.Contains(f.called(), "users.info U0BOT") {
				t.Errorf("asked about our own bot: %q", f.called())
			}
		})
	}
}

// With the teammate's bot in seat.json the room isn't looked through.
func TestStartSeatWithATeammateDoesNotListTheRoom(t *testing.T) {
	f := newSeatSlack(t)
	f.members = []string{"U0BOT", "U0THEIRS", "U0RILEY", "U0MORGAN"}
	f.frames = []string{`{"type":"hello","num_connections":1,"connection_info":{"app_id":"A0APP"}}`}
	// registered first, so run once the seat, and any lookup of its, has ended
	t.Cleanup(func() {
		if got := membersAsked(f); got != 0 {
			t.Errorf("asked for the room's members: %q", f.called())
		}
	})
	sink := runSeat(t, f, "U0THEIRS")

	added := app.Teammate{State: app.TeammateAdded, User: "U0THEIRS"}
	if got := receive(t, sink.offers); got != added {
		t.Errorf("offer = %+v, want %+v", got, added)
	}
	receive(t, sink.states)
	if got := membersAsked(f); got != 0 {
		t.Errorf("asked for the room's members: %q", f.called())
	}
}

// Until claude is plugged in the room holds its questions, and their rows say so.
func TestNotPluggedHoldsQuestions(t *testing.T) {
	cfg := &config.Config{OwnerUserID: "U0OWNER", RoomChannelID: "C0ROOM", DefaultBudget: 6}
	logger := log.New(io.Discard, "", 0)
	api := slack.New("xoxb-test")
	svc, reviews, err := newHome(cfg, api, logger)
	if err != nil {
		t.Fatal(err)
	}
	rm := newRoom(cfg, api, svc, reviews, logger)
	rm.Bridge = notPlugged{}
	rm.Changed = nil // no publishing
	rm.BotUserID = "U0BOT"

	rm.EventsAPI(t.Context(), slackevents.EventsAPIEvent{InnerEvent: slackevents.EventsAPIInnerEvent{
		Data: &slackevents.MessageEvent{User: "U0RILEY", Channel: "C0ROOM", TimeStamp: "1.0",
			Text: "<@U0BOT> why the loopback rule?"},
	}})
	if err := svc.Inbox.Add(inbox.Item{ID: "o-9", Kind: inbox.KindOutgoing, Draft: "an ask"}); err != nil {
		t.Fatal(err)
	}
	open := svc.Inbox.Open()
	if len(open) != 2 {
		t.Fatalf("open = %+v", open)
	}
	for _, it := range open {
		if it.Pushed || it.PushError != "" {
			t.Errorf("%s was pushed: %+v", it.ID, it)
		}
		row, ok := svc.State().Row(it.ID)
		if !ok || !slices.Contains(row.Detail, "claude not plugged in yet") ||
			slices.Contains(row.Detail, "claude session not connected") {
			t.Errorf("%s: row = %+v (found %v)", it.ID, row, ok)
		}
	}
	b, err := json.Marshal(home.Render(svc.State(), time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "claude not plugged in yet") {
		t.Errorf("view = %s", b)
	}
	if err := (notPlugged{}).Push("hi", nil); rm.Connected() || err == nil ||
		err.Error() != "claude not plugged in yet" {
		t.Errorf("connected = %v, push = %v", rm.Connected(), err)
	}
}
