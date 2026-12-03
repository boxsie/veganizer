package app

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"

	"veganizer/internal/config"
	"veganizer/internal/machine"
	"veganizer/internal/onboard"
)

// fakeMachine is a computer with the claude, the gh and the folder picker a test
// says.
type fakeMachine struct {
	claude machine.ClaudeStatus // the zero value is no claude at all
	gh     machine.GhStatus     // the zero value is no gh at all
	chosen string               // what the picker answers; empty is a cancel
	err    error                // why the picker didn't work
}

func (m *fakeMachine) ClaudeStatus(context.Context) machine.ClaudeStatus { return m.claude }

func (m *fakeMachine) GhStatus(context.Context) machine.GhStatus { return m.gh }

func (m *fakeMachine) PickFolder(context.Context) (string, error) { return m.chosen, m.err }

// pickSeat is a seat for the third and fourth steps: both tokens pasted, a
// machine with no claude, two folders, and a seat.json of its own that isn't
// there yet.
func pickSeat(t *testing.T) (*setupSeat, *fakeMachine) {
	t.Helper()
	// config.Load reads the real environment
	t.Setenv("VEGANIZER_BOT_TOKEN", "")
	t.Setenv("VEGANIZER_APP_TOKEN", "")
	seat := newSetupSeat(t)
	m := &fakeMachine{}
	serving, stop := context.WithCancel(context.Background())
	seat.s.machine, seat.s.serving = m, serving
	seat.s.folders = func() []string { return []string{"/code/web", "/code/api"} }
	seat.s.configPath = filepath.Join(t.TempDir(), "veganizer", "seat.json")
	t.Cleanup(func() {
		stop()
		seat.s.endWatches()
	})
	seat.paste(t, "bot", testBot)
	seat.paste(t, "app", testApp)
	return seat, m
}

// ok makes a request that has to be answered 200 and decodes the answer into v.
func (seat *setupSeat) ok(t *testing.T, method, path, body string, v any) {
	t.Helper()
	status, got := seat.send(t, method, path, body)
	if status != http.StatusOK {
		t.Fatalf("%s %s: %d %s", method, path, status, got)
	}
	if err := json.Unmarshal([]byte(got), v); err != nil {
		t.Fatal(err)
	}
}

func (seat *setupSeat) lists(t *testing.T) listsView {
	t.Helper()
	var v listsView
	seat.ok(t, http.MethodGet, "/api/setup/lists", "", &v)
	return v
}

func (seat *setupSeat) pick(t *testing.T, body string) setupView {
	t.Helper()
	var v setupView
	seat.ok(t, http.MethodPost, "/api/setup/pick", body, &v)
	return v
}

// refused makes a request that has to be answered with status and a fix, which
// it returns.
func (seat *setupSeat) refused(t *testing.T, method, path, body string, status int) string {
	t.Helper()
	got, text := seat.send(t, method, path, body)
	var answer outcome
	if err := json.Unmarshal([]byte(text), &answer); err != nil {
		t.Fatal(err)
	}
	if got != status || answer.OK || answer.Fix == "" {
		t.Errorf("%s %s %s: %d %s, want %d and a fix", method, path, body, got, text, status)
	}
	return answer.Fix
}

func writeSeat(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func ids(choices []onboard.Choice) []string {
	var out []string
	for _, c := range choices {
		out = append(out, c.ID)
	}
	return out
}

func TestSetupLists(t *testing.T) {
	seat, _ := pickSeat(t)
	const saved = `{"owner_user_id":"U0MATE","room_channel_id":"C0PR","review_channel_id":"C0ROOM",
		"other_bot_user_id":"UOTHERBOT","first_name":"Zed"}`
	writeSeat(t, seat.s.configPath, saved)
	seat.state(t, `{"first_name":"Ada","step":3}`)

	var users []slack.User
	if err := json.Unmarshal([]byte(slackUsers), &users); err != nil {
		t.Fatal(err)
	}
	channels := []onboard.Choice{
		{ID: "C0ROOM", Label: "#room", Names: []string{"#room"}, Private: true},
		{ID: "C0PR", Label: "#reviews", Names: []string{"#reviews"}},
	}
	want := listsView{
		Me:      onboard.People(users),
		Rooms:   channels,
		Reviews: channels,
		Bots:    onboard.Bots(users, []string{"U0OWNER", "UBOT", "UOTHERBOT"}, "UBOT"),
		Bot:     "seatbot",
		Search:  "Ada",
	}
	if got := seat.lists(t); !reflect.DeepEqual(got, want) {
		t.Errorf("lists = %+v\nwant %+v", got, want)
	}
	if got, want := ids(want.Me), []string{"U0OWNER", "U0MATE"}; !slices.Equal(got, want) {
		t.Errorf("people = %v, want %v", got, want)
	}
	if got, want := ids(want.Bots), []string{"UOTHERBOT"}; !slices.Equal(got, want) {
		t.Errorf("bots = %v, want %v", got, want)
	}
	// the saved values are already picked, and the bots are the saved room's
	held := picks{Owner: "U0MATE", Room: "C0PR", Review: "C0ROOM", Other: "UOTHERBOT"}
	if got := seat.state(t); got.Picks != held || got.Waiting || got.Stale {
		t.Errorf("state = %+v, want the picks %+v", got, held)
	}
	if got, want := seat.slack.membersAsked(), []string{"C0PR"}; !slices.Equal(got, want) {
		t.Errorf("asked for the members of %v, want %v", got, want)
	}

	// "none" stays picked, and another room's bots are asked for
	seat.pick(t, `{"review":"","other":""}`)
	seat.pick(t, `{"room":"C0ROOM","owner":"U0OWNER"}`)
	seat.lists(t)
	held = picks{Owner: "U0OWNER", Room: "C0ROOM"}
	if got := seat.state(t); got.Picks != held {
		t.Errorf("picks = %+v, want %+v", got.Picks, held)
	}
	if got, want := seat.slack.membersAsked(), []string{"C0PR", "C0ROOM"}; !slices.Equal(got, want) {
		t.Errorf("asked for the members of %v, want %v", got, want)
	}
	if got := readText(t, seat.s.configPath); got != saved {
		t.Errorf("seat.json changed:\n%s", got)
	}

	seat.slack.set("users.list", "missing_scope")
	fix := seat.refused(t, http.MethodGet, "/api/setup/lists", "", http.StatusBadGateway)
	if !strings.Contains(fix, "users.list") {
		t.Errorf("fix = %q, want it to name users.list", fix)
	}
}

// What is saved but no longer on offer isn't picked.
func TestSetupListsDropWhatHasGone(t *testing.T) {
	seat, _ := pickSeat(t)
	writeSeat(t, seat.s.configPath, `{"owner_user_id":"U0GONE","room_channel_id":"C0OLD",
		"review_channel_id":"C0OLD","other_bot_user_id":"UAWAYBOT","first_name":"Zed"}`)
	seat.state(t, `{"step":3}`)
	got := seat.lists(t)
	if got.Search != "Zed" || got.Bots == nil || len(got.Bots) != 0 {
		t.Errorf("lists = %+v, want the saved first name and no bots", got)
	}
	if v := seat.state(t); v.Picks != (picks{}) {
		t.Errorf("picks = %+v, want none", v.Picks)
	}
	// the fourth step wants an owner and a room
	if v := seat.state(t, `{"step":4}`); v.Step != 3 {
		t.Errorf("with nothing picked: step %d, want 3", v.Step)
	}
	seat.pick(t, `{"owner":"U0OWNER","room":"C0ROOM"}`)
	if v := seat.state(t, `{"step":4}`); v.Step != 4 {
		t.Errorf("with both picked: step %d, want 4", v.Step)
	}
}

func TestSetupListsWantBothTokens(t *testing.T) {
	seat := newSetupSeat(t)
	seat.paste(t, "bot", testBot)
	seat.refused(t, http.MethodGet, "/api/setup/lists", "", http.StatusBadRequest)
	if calls := seat.slack.called(); slices.Contains(calls, "users.list") {
		t.Errorf("asked slack: %v", calls)
	}
}

// fakeSocket is slack as the invite watch meets it: the web api of a fakeSlack,
// with a socket mode address that answers.
type fakeSocket struct {
	url    string        // its web api
	opened atomic.Int32  // sockets connected
	frames chan string   // what to push down the socket
	acks   chan string   // the envelopes the seat has acknowledged
	up     chan struct{} // gets one for each socket that connects
	down   chan struct{} // and one for each that the seat closes
}

func newFakeSocket(t *testing.T, web *fakeSlack) *fakeSocket {
	t.Helper()
	f := &fakeSocket{
		frames: make(chan string, 8),
		acks:   make(chan string, 8),
		up:     make(chan struct{}, 8),
		down:   make(chan struct{}, 8),
	}
	var address string
	mux := http.NewServeMux()
	mux.HandleFunc("/", web.serve) // auth.test and the lists
	mux.HandleFunc("/apps.connections.open", func(w http.ResponseWriter, r *http.Request) {
		reply := map[string]any{"ok": true, "url": address}
		if r.Header.Get("Authorization") != "Bearer "+testApp {
			reply = map[string]any{"ok": false, "error": "invalid_auth"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		hello := `{"type":"hello","num_connections":1,"connection_info":{"app_id":"ASELF"}}`
		if c.WriteMessage(websocket.TextMessage, []byte(hello)) != nil {
			return
		}
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			for {
				_, msg, err := c.ReadMessage()
				if err != nil {
					return
				}
				var ack struct {
					EnvelopeID string `json:"envelope_id"`
				}
				if json.Unmarshal(msg, &ack) == nil && ack.EnvelopeID != "" {
					f.acks <- ack.EnvelopeID
				}
			}
		}()
		f.opened.Add(1)
		f.up <- struct{}{}
		for {
			select {
			case frame := <-f.frames:
				if c.WriteMessage(websocket.TextMessage, []byte(frame)) != nil {
					return
				}
			case <-gone:
				f.down <- struct{}{}
				return
			}
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/"
	address = "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	return f
}

// join pushes the event of user joining channel.
func (f *fakeSocket) join(t *testing.T, envelope, user, channel string) {
	t.Helper()
	frame, err := json.Marshal(map[string]any{
		"type":        "events_api",
		"envelope_id": envelope,
		"payload": map[string]any{
			"type":       "event_callback",
			"api_app_id": "ASELF",
			"event": map[string]any{
				"type": "member_joined_channel", "user": user, "channel": channel, "channel_type": "G",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.frames <- string(frame)
}

// await receives from c, or fails the test saying what didn't happen.
func await[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never happened", what)
		panic("unreachable")
	}
}

// waitingSeat is a seat on the third step, with its bot in no channel and the
// watch for an invite connected.
func waitingSeat(t *testing.T) (*setupSeat, *fakeSocket) {
	t.Helper()
	seat, _ := pickSeat(t)
	socket := newFakeSocket(t, seat.slack)
	seat.s.slackAPI = socket.url
	seat.slack.join()
	seat.state(t, `{"step":3}`)
	if got := seat.lists(t); got.Rooms == nil || len(got.Rooms) != 0 || got.Bot != "seatbot" {
		t.Fatalf("lists = %+v, want no rooms and the bot's name", got)
	}
	if v := seat.state(t); v.Step != 3 || !v.Waiting {
		t.Fatalf("state = %+v, want the third step waiting", v)
	}
	await(t, socket.up, "the watch's connection")
	return seat, socket
}

func TestSetupInvite(t *testing.T) {
	seat, socket := waitingSeat(t)
	// asking again starts no second watch
	seat.lists(t)

	// somebody else joining changes nothing
	socket.join(t, "env-other", "U0MATE", "C0ELSE")
	if got := await(t, socket.acks, "the first ack"); got != "env-other" {
		t.Fatalf("acked %q", got)
	}
	time.Sleep(200 * time.Millisecond) // the handler runs after the ack
	if v := seat.state(t); v.Step != 3 || !v.Waiting || v.Stale || v.Picks.Room != "" {
		t.Errorf("after another user joined: %+v", v)
	}
	if n := socket.opened.Load(); n != 1 {
		t.Errorf("%d sockets, want the one", n)
	}
	select {
	case <-socket.down:
		t.Fatal("another user joining ended the watch")
	default:
	}

	// our bot joining picks the channel; events come one at a time, so the other
	// one has been handled by now
	seat.slack.join(roomChannel)
	socket.join(t, "env-ours", "UBOT", "C0ROOM")
	await(t, socket.down, "the end of the watch")
	v := seat.state(t)
	if v.Step != 3 || v.Waiting || !v.Stale || v.Picks.Room != "C0ROOM" {
		t.Errorf("after our bot joined: %+v", v)
	}
	if got := ids(seat.lists(t).Rooms); !slices.Equal(got, []string{"C0ROOM"}) {
		t.Errorf("rooms = %v", got)
	}
	if v := seat.state(t); v.Waiting || v.Stale || v.Picks.Room != "C0ROOM" {
		t.Errorf("with the lists again: %+v", v)
	}
}

// Without the event, a channel that shows in the lists ends the wait too.
func TestSetupInviteSeenInTheLists(t *testing.T) {
	seat, socket := waitingSeat(t)
	seat.slack.join(roomChannel)
	seat.lists(t)
	await(t, socket.down, "the end of the watch")
	if v := seat.state(t); v.Step != 3 || v.Waiting {
		t.Errorf("state = %+v", v)
	}
}

func TestSetupWatchEnds(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, seat *setupSeat)
	}{
		{"on leaving the third step", func(t *testing.T, seat *setupSeat) {
			if v := seat.state(t, `{"step":2}`); v.Step != 2 || v.Waiting {
				t.Errorf("state = %+v", v)
			}
		}},
		{"on a pasted token", func(t *testing.T, seat *setupSeat) {
			seat.paste(t, "app", testApp)
		}},
		{"on the save", func(t *testing.T, seat *setupSeat) {
			var v projectView
			seat.ok(t, http.MethodGet, "/api/setup/project", "", &v)
			seat.pick(t, `{"owner":"U0OWNER","room":"C0ROOM"}`)
			var picked setupView
			seat.ok(t, http.MethodPost, "/api/setup/folder", `{"dir":"/code/web"}`, &picked)
			var saved outcome
			seat.ok(t, http.MethodPost, "/api/setup/save", `{}`, &saved)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seat, socket := waitingSeat(t)
			tc.end(t, seat)
			await(t, socket.down, "the end of the watch")
		})
	}
}

// A seat that stops takes its watch with it.
func TestSetupWatchEndsWithTheSeat(t *testing.T) {
	web := newFakeSlack(t)
	web.join()
	socket := newFakeSocket(t, web)
	opened, stop := seatUp(t, Options{StateDir: t.TempDir(), SlackAPI: socket.url})
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	done := func(res *http.Response, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", res.Request.URL.Path, res.StatusCode)
		}
	}
	done(client.Get(opened))
	base, _, _ := strings.Cut(opened, "/?")
	for _, body := range []string{
		`{"kind":"bot","token":"` + testBot + `"}`, `{"kind":"app","token":"` + testApp + `"}`,
	} {
		done(client.Post(base+"/api/setup/token", "application/json", strings.NewReader(body)))
	}
	done(client.Post(base+"/api/setup", "application/json", strings.NewReader(`{"step":3}`)))
	done(client.Get(base + "/api/setup/lists"))
	await(t, socket.up, "the watch's connection")
	stop()
	await(t, socket.down, "the end of the watch")
}

func TestSetupProject(t *testing.T) {
	seat, m := pickSeat(t)
	writeSeat(t, seat.s.configPath, `{"project_dir":"/code/api"}`)
	m.claude = machine.ClaudeStatus{Installed: true, Version: "2.0.0", Said: "not logged in"}
	var got projectView
	seat.ok(t, http.MethodGet, "/api/setup/project", "", &got)
	want := projectView{Folders: []string{"/code/web", "/code/api"}, Claude: m.claude}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("project = %+v, want %+v", got, want)
	}
	if v := seat.state(t); v.Picks.Folder != "/code/api" {
		t.Errorf("folder = %q, want the saved one", v.Picks.Folder)
	}

	folder := func(body string) string {
		t.Helper()
		var v setupView
		seat.ok(t, http.MethodPost, "/api/setup/folder", body, &v)
		return v.Picks.Folder
	}
	if got := folder(`{"dir":"/code/web"}`); got != "/code/web" {
		t.Errorf("folder = %q", got)
	}
	seat.refused(t, http.MethodPost, "/api/setup/folder", `{"dir":"/etc"}`, http.StatusBadRequest)
	// a cancel keeps the pick, and so does a picker that fails
	if got := folder(`{"choose":true}`); got != "/code/web" {
		t.Errorf("after a cancel: folder = %q", got)
	}
	m.err = errors.New("no folder picker")
	fix := seat.refused(t, http.MethodPost, "/api/setup/folder", `{"choose":true}`, http.StatusInternalServerError)
	if !strings.Contains(fix, "no folder picker") {
		t.Errorf("fix = %q", fix)
	}
	if v := seat.state(t); v.Picks.Folder != "/code/web" {
		t.Errorf("after a failure: folder = %q", v.Picks.Folder)
	}
	m.chosen, m.err = "/else/where/", nil
	if got, want := folder(`{"choose":true}`), filepath.Clean("/else/where"); got != want {
		t.Errorf("chosen: folder = %q, want %q", got, want)
	}

	// no folders is a list with nothing in it
	seat.s.folders = func() []string { return nil }
	if _, body := seat.send(t, http.MethodGet, "/api/setup/project", ""); !strings.Contains(body, `"folders":[]`) {
		t.Errorf("with no folders: %s", body)
	}
}

func TestSetupSave(t *testing.T) {
	seat, m := pickSeat(t)
	path := seat.s.configPath
	noFile := func() {
		t.Helper()
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("seat.json is there (%v)", err)
		}
	}
	save := func() {
		t.Helper()
		var got outcome
		seat.ok(t, http.MethodPost, "/api/setup/save", `{}`, &got)
		if got != (outcome{OK: true}) {
			t.Errorf("save = %+v", got)
		}
	}
	seat.refused(t, http.MethodPost, "/api/setup/save", `{}`, http.StatusBadRequest)
	seat.state(t, `{"first_name":"Ada","step":3}`)
	seat.lists(t)
	seat.pick(t, `{"owner":"U0OWNER","room":"C0ROOM","review":"C0PR","other":"UOTHERBOT"}`)
	seat.state(t, `{"step":4}`)
	var project projectView
	seat.ok(t, http.MethodGet, "/api/setup/project", "", &project)
	if project.Claude.Installed {
		t.Fatal("the fake machine has a claude")
	}
	// no folder yet
	seat.refused(t, http.MethodPost, "/api/setup/save", `{}`, http.StatusBadRequest)
	noFile()
	var picked setupView
	seat.ok(t, http.MethodPost, "/api/setup/folder", `{"dir":"/code/web"}`, &picked)
	noFile()
	if _, doc := seat.send(t, http.MethodGet, "/", ""); !strings.Contains(doc, "open the shop") {
		t.Errorf("before the save:\n%s", doc)
	}

	// claude isn't installed, and that is no reason not to save
	save()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// a windows host has no such mode bits
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := config.Config{
		OwnerUserID:     "U0OWNER",
		BotToken:        testBot,
		AppToken:        testApp,
		RoomChannelID:   "C0ROOM",
		ReviewChannelID: "C0PR",
		OtherBotUserID:  "UOTHERBOT",
		StateDir:        filepath.Join(filepath.Dir(path), "state"),
		FirstName:       "Ada",
		ProjectDir:      "/code/web",
		RoomDir:         "/code/web",
		// config.Load's defaults
		BridgeAddr:    "127.0.0.1:7390",
		DefaultBudget: 6,
		ReviewTimeout: "15m",
		BridgeToken:   cfg.BridgeToken, // random; checked below
	}
	if *cfg != want {
		t.Errorf("config = %+v, want %+v", *cfg, want)
	}
	if b, err := hex.DecodeString(cfg.BridgeToken); err != nil || len(b) != 32 {
		t.Errorf("bridge_token = %q (%v), want 32 bytes in hex", cfg.BridgeToken, err)
	}

	// the same seat now serves the strip
	_, doc := seat.send(t, http.MethodGet, "/", "")
	for _, want := range []string{`<div class="strip">`, `<small>Ada's seat</small>`} {
		if !strings.Contains(doc, want) {
			t.Errorf("after the save: no %q", want)
		}
	}
	for _, gone := range []string{"open the shop", `<header`, `<ol class="rail">`} {
		if strings.Contains(doc, gone) {
			t.Errorf("after the save the page still has %q", gone)
		}
	}

	// the room folder stays pinned when the project folder moves, and so does a
	// first name that isn't typed again
	m.chosen = "/code/other"
	seat.ok(t, http.MethodPost, "/api/setup/folder", `{"choose":true}`, &picked)
	seat.state(t, `{"first_name":""}`)
	save()
	again, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.ProjectDir != filepath.Clean("/code/other") || again.RoomDir != "/code/web" ||
		again.FirstName != "Ada" || again.BridgeToken != cfg.BridgeToken {
		t.Errorf("saved again: %+v", *again)
	}
}

// A file the seat couldn't load is never put in place, and one setup can't read
// is left alone. Either way the page stays on setup.
func TestSetupSaveFailureLeavesTheFile(t *testing.T) {
	for _, tc := range []struct{ existing, why string }{
		{`{"bridge_addr":"0.0.0.0:7390","unknown":1}`, "loopback"},
		{`not json`, "parse "},
	} {
		existing, why := tc.existing, tc.why
		seat, _ := pickSeat(t)
		path := seat.s.configPath
		writeSeat(t, path, existing)
		seat.pick(t, `{"owner":"U0OWNER","room":"C0ROOM"}`)
		var v projectView
		seat.ok(t, http.MethodGet, "/api/setup/project", "", &v)
		var picked setupView
		seat.ok(t, http.MethodPost, "/api/setup/folder", `{"dir":"/code/web"}`, &picked)
		fix := seat.refused(t, http.MethodPost, "/api/setup/save", `{}`, http.StatusInternalServerError)
		if !strings.Contains(fix, why) {
			t.Errorf("%q: fix = %q, want it to say %q", existing, fix, why)
		}
		if got := readText(t, path); got != existing {
			t.Errorf("%q: seat.json is now %q", existing, got)
		}
		if left, err := os.ReadDir(filepath.Dir(path)); err != nil || len(left) != 1 {
			t.Errorf("%q: left %v (%v), want seat.json only", existing, left, err)
		}
		if _, doc := seat.send(t, http.MethodGet, "/", ""); !strings.Contains(doc, "open the shop") {
			t.Errorf("%q: the page left setup", existing)
		}
	}
}

// A seat that starts set up has the saved first name on its strip.
func TestStripNameAtStart(t *testing.T) {
	t.Setenv("VEGANIZER_BOT_TOKEN", "")
	t.Setenv("VEGANIZER_APP_TOKEN", "")
	for name, want := range map[string]string{"Ada": "Ada's seat", "": "your seat"} {
		path := filepath.Join(t.TempDir(), "seat.json")
		writeSeat(t, path, `{"owner_user_id":"U0OWNER","bot_token":"xoxb-a","app_token":"xapp-a",`+
			`"room_channel_id":"C0ROOM","first_name":"`+name+`"}`)
		opened, stop := seatUp(t, Options{StateDir: t.TempDir(), SetUp: true, ConfigPath: path})
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
		res, err := client.Get(opened)
		if err != nil {
			t.Fatal(err)
		}
		var doc strings.Builder
		_, err = io.Copy(&doc, res.Body)
		_ = res.Body.Close()
		if err != nil || !strings.Contains(doc.String(), "<small>"+want+"</small>") {
			t.Errorf("%q: no %q on the strip (%v)", name, want, err)
		}
		stop()
	}
}
