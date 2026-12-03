package app

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"veganizer/internal/machine"
	"veganizer/internal/seatmcp"
)

// answer makes a request that has to be answered 200, decodes the answer into v,
// unless v is nil, and returns it. No answer may show a token.
func (c *chatSeat) answer(t *testing.T, method, path, body string, v any) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, c.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	got, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("%s %s %s: %d %s", method, path, body, res.StatusCode, got)
	}
	if strings.Contains(string(got), "secret") {
		t.Errorf("%s %s shows a token:\n%s", method, path, got)
	}
	if v != nil {
		if err := json.Unmarshal(got, v); err != nil {
			t.Fatal(err)
		}
	}
	return string(got)
}

// settings is GET /api/settings.
func (c *chatSeat) settings(t *testing.T) settingsView {
	t.Helper()
	var v settingsView
	c.answer(t, http.MethodGet, "/api/settings", "", &v)
	return v
}

// jsonBody is v as a request's body.
func jsonBody(t *testing.T, v any) string {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// seatKeys is what the seat.json at path holds.
func seatKeys(t *testing.T, path string) map[string]string {
	t.Helper()
	var keys map[string]string
	if err := json.Unmarshal([]byte(readText(t, path)), &keys); err != nil {
		t.Fatal(err)
	}
	return keys
}

func TestSettingsReadsLive(t *testing.T) {
	side := newFakeSide()
	room := t.TempDir()
	web := newFakeSlack(t)
	web.knows("U0OWNER", "Morgan Example")
	c := chatSeatEdited(t, loggedInClaude, "", side.run, func(o *Options) {
		o.SlackAPI = web.url
		for key, value := range map[string]string{
			"bot_token": testBot, "app_token": testApp, "room_dir": room,
			"review_channel_id": "C0PR", "other_bot_user_id": "U0THEIRS",
		} {
			setSeat(t, o.ConfigPath, key, value)
		}
	}, "Bash(go test:*)")
	sink := side.started(t)
	c.claudeIs(t, "ready")
	sink.SlackState(SlackState{Connected: true, Bot: "veganizer-morgan", Room: "our-claudes"})
	sink.Offer(Teammate{State: TeammateAdded, User: "U0THEIRS", Name: "veganizer-riley"})
	c.machine.setGh(machine.GhStatus{Found: true, LoggedIn: true})

	claudeAsked, ghAsked := c.machine.times(), c.machine.ghTimes()
	want := settingsView{
		Config:     c.config,
		BotToken:   maskedBot,
		AppToken:   maskedApp,
		Owner:      "U0OWNER",
		Room:       "C0ROOM",
		Review:     "C0PR",
		Other:      "U0THEIRS",
		Project:    c.project,
		RoomDir:    room,
		OwnerName:  "Morgan Example",
		ReviewName: "#reviews",
		SlackBot:   "veganizer-morgan",
		SlackRoom:  "our-claudes",
		Teammate:   Teammate{State: TeammateAdded, User: "U0THEIRS", Name: "veganizer-riley"},
		Recent:     []string{c.project},
		Claude:     loggedInClaude,
		Gh:         machine.GhStatus{Found: true, LoggedIn: true},
		Rules:      map[string][]string{c.project: {"Bash(go test:*)"}},
		Fixed:      seatmcp.DefaultRules,
	}
	if got := c.settings(t); !reflect.DeepEqual(got, want) {
		t.Errorf("settings = %+v\nwant %+v", got, want)
	}
	lookups := func() [2]int { return [2]int{web.times("users.info"), web.times("conversations.info")} }
	if got := lookups(); got != [2]int{1, 1} {
		t.Errorf("the first look made %v users.info and conversations.info calls, want one of each", got)
	}

	// the next one asks claude and gh again, and reads seat.json again
	c.machine.set(machine.ClaudeStatus{Installed: true, Version: "2.2.0"})
	c.machine.setGh(machine.GhStatus{Found: true})
	setSeat(t, c.config, "review_channel_id", "")
	want.Claude = machine.ClaudeStatus{Installed: true, Version: "2.2.0"}
	want.Gh = machine.GhStatus{Found: true}
	want.Review, want.ReviewName = "", ""
	if got := c.settings(t); !reflect.DeepEqual(got, want) {
		t.Errorf("then settings = %+v\nwant %+v", got, want)
	}
	if claude, gh := c.machine.times()-claudeAsked, c.machine.ghTimes()-ghAsked; claude != 2 || gh != 2 {
		t.Errorf("two looks asked claude %d times and gh %d, want 2 and 2", claude, gh)
	}
	// and slack not again, for the owner or for a channel it has named
	setSeat(t, c.config, "review_channel_id", "C0PR")
	want.Review, want.ReviewName = "C0PR", "#reviews"
	if got := c.settings(t); !reflect.DeepEqual(got, want) {
		t.Errorf("with reviews back: settings = %+v\nwant %+v", got, want)
	}
	if got := lookups(); got != [2]int{1, 1} {
		t.Errorf("three looks made %v users.info and conversations.info calls, want one of each", got)
	}
	if strings.Contains(c.logged.String(), "secret") {
		t.Errorf("a token is in the log:\n%s", c.logged.String())
	}
}

// "check again" asks both again and leaves the live claude as it is.
func TestSettingsCheckLeavesClaudeRunning(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record")
	t.Setenv("VGZ_FAKE_RECORD", record)
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	c.runsIn(t, c.project)

	claudeAsked, ghAsked := c.machine.times(), c.machine.ghTimes()
	c.machine.setGh(machine.GhStatus{Found: true, LoggedIn: true})
	var v settingsView
	c.answer(t, http.MethodPost, "/api/settings/check", `{}`, &v)
	if v.Claude != loggedInClaude || v.Gh != (machine.GhStatus{Found: true, LoggedIn: true}) {
		t.Errorf("check answered claude %+v and gh %+v", v.Claude, v.Gh)
	}
	if claude, gh := c.machine.times()-claudeAsked, c.machine.ghTimes()-ghAsked; claude != 1 || gh != 1 {
		t.Errorf("check asked claude %d times and gh %d, want once each", claude, gh)
	}
	c.runsIn(t, c.project)
	var starts, ends int
	for _, line := range strings.Split(readText(t, record), "\n") {
		if strings.HasPrefix(line, "start ") {
			starts++
		}
		if strings.HasPrefix(line, "end ") {
			ends++
		}
	}
	if starts != 1 || ends != 0 {
		t.Errorf("claude was started %d times and ended %d, want once and never", starts, ends)
	}
}

// A driver keeps what its probe found, a claude too old among it: "check again"
// replaces it.
func TestSettingsCheckReplacesTheDriver(t *testing.T) {
	state := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &server{machine: &chatMachine{status: loggedInClaude}, feed: newFeed()}
	c, err := newChat(t.Context(), s, chatHost{}, seatmcp.NewPermission(), state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.close)
	s.chat = c
	srv := serve(t, s)

	c.op.Lock()
	before := c.driver
	c.op.Unlock()
	res, body := send(t, srv, http.MethodPost, "/api/settings/check", withCookie(testKey), withBody(`{}`))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("check: %d %s", res.StatusCode, body)
	}
	c.op.Lock()
	defer c.op.Unlock()
	if c.driver == before {
		t.Error("check kept the driver, and what it had found")
	}
}

func TestSettingsRemoveRule(t *testing.T) {
	permission := seatmcp.NewPermission()
	other := t.TempDir()
	const goTest = "Bash(go test:*)"
	c := chatSeatEdited(t, loggedInClaude, "", nil, func(o *Options) {
		o.Permission = permission
		store, err := loadChatStore(filepath.Join(o.StateDir, "claude", "chat.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.saveRule(other, goTest); err != nil {
			t.Fatal(err)
		}
	}, goTest, "Edit")
	c.claudeIs(t, "ready")
	run := map[string]any{"command": "go test ./x"}
	allows := func(folder string) bool { return permission.Rules.Match(folder, "Bash", run) }
	if !allows(c.project) || !allows(other) {
		t.Fatal("the saved rules don't match to begin with")
	}
	remove := func(folder, rule string) string {
		t.Helper()
		return jsonBody(t, map[string]string{"folder": folder, "rule": rule})
	}

	var v settingsView
	c.answer(t, http.MethodPost, "/api/settings/rule", remove(c.project, goTest), &v)
	want := map[string][]string{c.project: {"Edit"}, other: {goTest}}
	if !reflect.DeepEqual(v.Rules, want) {
		t.Errorf("rules = %v, want %v", v.Rules, want)
	}
	if allows(c.project) {
		t.Error("the removed rule still matches in its folder")
	}
	if !allows(other) {
		t.Error("the rule went from another folder too")
	}
	if got := c.kept(t).savedRules(); !reflect.DeepEqual(got, want) {
		t.Errorf("chat.json keeps %v, want %v", got, want)
	}

	// the defaults stay, and so does everything after a request that won't do
	for _, rule := range seatmcp.DefaultRules {
		c.post(t, "/api/settings/rule", remove(c.project, rule), http.StatusBadRequest)
	}
	c.post(t, "/api/settings/rule", remove("", "Edit"), http.StatusBadRequest)
	c.post(t, "/api/settings/rule", remove(c.project, ""), http.StatusBadRequest)
	if !permission.Rules.Match(c.project, "Read", nil) {
		t.Error("a default rule no longer matches")
	}
	if got := c.kept(t).savedRules(); !reflect.DeepEqual(got, want) {
		t.Errorf("chat.json then keeps %v, want %v", got, want)
	}

	// the last one takes its folder off the list
	var last settingsView // decoding into v's map would keep what it had
	c.answer(t, http.MethodPost, "/api/settings/rule", remove(other, goTest), &last)
	if want := map[string][]string{c.project: {"Edit"}}; !reflect.DeepEqual(last.Rules, want) {
		t.Errorf("rules = %v, want %v", last.Rules, want)
	}
}

func TestSettingsRoomFolder(t *testing.T) {
	next := t.TempDir()
	r := newRoomRig(t, loggedInClaude, func(_ string, o *Options) {
		store, err := loadChatStore(filepath.Join(o.StateDir, "claude", "chat.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.addRecent(next); err != nil {
			t.Fatal(err)
		}
	})
	r.ask(t, "one")
	r.await(t, "result q-1")
	before := seatKeys(t, r.config)

	// what isn't one of the recent folders, and what asks for both, change nothing
	r.post(t, "/api/settings/room", dirBody(t, t.TempDir()), http.StatusBadRequest)
	r.post(t, "/api/settings/room", `{}`, http.StatusBadRequest)
	r.post(t, "/api/settings/room", jsonBody(t, map[string]any{"dir": next, "choose": true}), http.StatusBadRequest)
	r.post(t, "/api/settings/room", `{"choose":true}`, http.StatusNoContent) // cancelled
	if got := seatKeys(t, r.config); !reflect.DeepEqual(got, before) {
		t.Errorf("seat.json = %v, want %v", got, before)
	}

	var v settingsView
	r.answer(t, http.MethodPost, "/api/settings/room", dirBody(t, next), &v)
	if v.RoomDir != next || v.Project != r.project {
		t.Errorf("the answer has room %q and project %q", v.RoomDir, v.Project)
	}
	r.statusWith(t, func(data map[string]any) bool {
		return data["room_folder"] == next && data["folder"] == r.project
	})
	before["room_dir"] = next
	if got := seatKeys(t, r.config); !reflect.DeepEqual(got, before) {
		t.Errorf("seat.json = %v, want %v", got, before)
	}

	r.ask(t, "two")
	r.await(t, "result q-2")
	if got := r.starts(t, next); len(got) != 1 {
		t.Errorf("the room's claude was started in the new folder %d times, want once: %q", len(got), got)
	}
	if got := r.starts(t, r.dir); len(got) != 1 {
		t.Errorf("the room's claude was started in the old folder %q, want once", got)
	}
	// the person's chat is where it was
	r.runsIn(t, r.project)
	if got := r.starts(t, r.project); len(got) != 1 {
		t.Errorf("the chat's claude was started %q, want once", got)
	}

	// the picker's choice need not be a recent one
	chosen := t.TempDir()
	r.machine.pick(chosen)
	r.answer(t, http.MethodPost, "/api/settings/room", `{"choose":true}`, &v)
	if got := seatKeys(t, r.config); v.RoomDir != chosen || got["room_dir"] != chosen || got["project_dir"] != r.project {
		t.Errorf("room %q, seat.json %v, want the room folder %s", v.RoomDir, got, chosen)
	}
}

func TestSettingsReopenSetup(t *testing.T) {
	slack := newFakeSlack(t)
	room := t.TempDir()
	c := chatSeatEdited(t, loggedInClaude, "", nil, func(o *Options) {
		o.SlackAPI = slack.url
		o.Folders = func() []string { return nil }
		for key, value := range map[string]string{
			"bot_token": testBot, "app_token": testApp, "room_dir": room, "review_channel_id": "C0PR",
		} {
			setSeat(t, o.ConfigPath, key, value)
		}
	})
	c.claudeIs(t, "ready")

	if doc := c.answer(t, http.MethodGet, "/setup?step=2", "", nil); !strings.Contains(doc, `<h2>two tokens</h2>`) ||
		strings.Contains(doc, `<div class="strip">`) {
		t.Errorf("/setup isn't the setup screens:\n%s", doc)
	}
	if doc := c.answer(t, http.MethodGet, "/", "", nil); !strings.Contains(doc, `<div class="strip">`) {
		t.Errorf("/ is no longer the chat:\n%s", doc)
	}
	for _, body := range []string{`{}`, `{"step":1}`, `{"step":5}`, `{"step":"3"}`} {
		c.post(t, "/api/setup/reopen", body, http.StatusBadRequest)
	}
	if calls := slack.called(); len(calls) != 0 {
		t.Errorf("asked slack: %v", calls)
	}
	reopen := func(step string) setupView {
		t.Helper()
		var v setupView
		c.answer(t, http.MethodPost, "/api/setup/reopen", `{"step":`+step+`}`, &v)
		return v
	}

	// a saved token that slack turns away says so on the tokens' step
	slack.set("auth.test", "token_revoked")
	v := reopen("3")
	if v.Step != 2 || v.Bot.OK || v.Bot.Fix == "" || v.Bot.Token != maskedBot || !v.App.OK {
		t.Errorf("with a revoked bot token: %+v", v)
	}
	slack.set("auth.test", "")
	c.answer(t, http.MethodPost, "/api/setup/token", `{"kind":"bot","token":"`+testBot+`"}`, nil)

	saved := picks{Owner: "U0OWNER", Room: "C0ROOM", Review: "C0PR", Folder: c.project}
	if v := reopen("3"); v.Step != 3 || !v.Bot.OK || !v.App.OK || v.Picks != saved {
		t.Errorf("reopened at 3: %+v, want the picks %+v", v, saved)
	}
	// seat.json may have moved on from what setup held
	c.answer(t, http.MethodPost, "/api/setup/pick", `{"review":"","other":""}`, nil)
	setSeat(t, c.config, "other_bot_user_id", "UOTHERBOT")
	saved.Other = "UOTHERBOT"
	if v := reopen("4"); v.Step != 4 || v.Picks != saved {
		t.Errorf("reopened at 4: %+v, want the picks %+v", v, saved)
	}

	// a save keeps the room folder, and the chat follows a folder picked anew
	next := t.TempDir()
	c.machine.pick(next)
	c.answer(t, http.MethodPost, "/api/setup/folder", `{"choose":true}`, nil)
	c.answer(t, http.MethodPost, "/api/setup/save", `{}`, nil)
	keys := seatKeys(t, c.config)
	for key, want := range map[string]string{
		"project_dir": next, "room_dir": room, "other_bot_user_id": "UOTHERBOT", "review_channel_id": "C0PR",
	} {
		if keys[key] != want {
			t.Errorf("seat.json has %s %q, want %q", key, keys[key], want)
		}
	}
	frames := c.until(t, KindHistory)
	if folder, _ := pastOf(t, frames[len(frames)-1:]); folder != next {
		t.Errorf("the chat's history is of %q, want %q", folder, next)
	}
	c.statusWhere(t, "claude", "ready")
	c.runsIn(t, next)
	if got := c.kept(t).recent(); !slices.Contains(got, next) {
		t.Errorf("recent = %q, want %s in it", got, next)
	}
}

// With no chat to act on, as in the demo, there are no settings to ask for.
func TestNoSettingsWithNoChat(t *testing.T) {
	for name, s := range map[string]*server{
		"demo":    {demo: true, feed: newFeed()},
		"no chat": {},
	} {
		srv := serve(t, setUpDone(s))
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/api/settings"},
			{http.MethodPost, "/api/settings/check"},
			{http.MethodPost, "/api/settings/rule"},
			{http.MethodPost, "/api/settings/room"},
			{http.MethodPost, "/api/quit"},
			{http.MethodGet, "/setup"},
			{http.MethodPost, "/api/setup/reopen"},
		} {
			res, _ := send(t, srv, tc.method, tc.path, withCookie(testKey), withBody(`{}`))
			if res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed {
				t.Errorf("%s: %s %s: %d, want 404 or 405", name, tc.method, tc.path, res.StatusCode)
			}
		}
	}
}
