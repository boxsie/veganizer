package app

import (
	"bytes"
	"cmp"
	"encoding/json"
	"html"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"veganizer/internal/onboard"
	slackapp "veganizer/slack"
)

// Every token a test pastes holds "secret", which the seat never answers or logs.
const (
	testBot = "xoxb-test-bot-secret"
	testApp = "xapp-test-app-secret"

	maskedBot = "xoxb-••••••••ret"
	maskedApp = "xapp-••••••••ret"
)

// slackUsers is the workspace users.list answers.
const slackUsers = `[
	{"id":"U0OWNER","name":"ada","real_name":"Ada Park","profile":{"display_name":"ada"}},
	{"id":"U0MATE","name":"bode","real_name":"Ben Ode","profile":{"display_name":"benny"}},
	{"id":"U0GONE","name":"gone","real_name":"Old Hand","deleted":true},
	{"id":"UBOT","name":"seatbot","real_name":"Seat Bot","is_bot":true},
	{"id":"UOTHERBOT","name":"otherbot","real_name":"Other Seat","is_bot":true},
	{"id":"UAWAYBOT","name":"awaybot","real_name":"Away Bot","is_bot":true},
	{"id":"USLACKBOT","name":"slackbot","real_name":"Slackbot"}
]`

var (
	roomChannel   = map[string]any{"id": "C0ROOM", "name": "room", "is_private": true}
	reviewChannel = map[string]any{"id": "C0PR", "name": "reviews"}
)

// fakeSlack answers the web api methods setup calls, and those that name a user
// or a channel.
type fakeSlack struct {
	url string

	mu       sync.Mutex
	refuse   map[string]string         // method to the error it answers
	channels []map[string]any          // what users.conversations and conversations.info answer
	users    map[string]map[string]any // what users.info answers, by id
	calls    []string
	asked    []string // the channels conversations.members was asked about
}

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()
	f := &fakeSlack{
		refuse: map[string]string{}, channels: []map[string]any{roomChannel, reviewChannel},
		users: map[string]map[string]any{},
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/"
	return f
}

func (f *fakeSlack) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	method := strings.TrimPrefix(r.URL.Path, "/")
	f.calls = append(f.calls, method)
	token := cmp.Or(r.FormValue("token"), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	want := testBot
	if method == "apps.connections.open" {
		want = testApp
	}

	reply := map[string]any{"ok": true}
	switch {
	case f.refuse[method] != "":
		reply = map[string]any{"ok": false, "error": f.refuse[method]}
	case token != want:
		reply = map[string]any{"ok": false, "error": "invalid_auth"}
	case method == "auth.test":
		reply["user"], reply["team"], reply["bot_id"] = "seatbot", "Acme Ltd", "B0BOT"
		reply["user_id"] = "UBOT"
	case method == "users.list":
		reply["members"] = json.RawMessage(slackUsers)
	case method == "users.info":
		if user, ok := f.users[r.FormValue("user")]; ok {
			reply["user"] = user
		} else {
			reply = map[string]any{"ok": false, "error": "user_not_found"}
		}
	case method == "conversations.info":
		at := slices.IndexFunc(f.channels, func(c map[string]any) bool { return c["id"] == r.FormValue("channel") })
		if at >= 0 {
			reply["channel"] = f.channels[at]
		} else {
			reply = map[string]any{"ok": false, "error": "channel_not_found"}
		}
	case method == "users.conversations":
		reply["channels"] = f.channels
	case method == "conversations.members":
		f.asked = append(f.asked, r.FormValue("channel"))
		reply["members"] = []string{"U0OWNER", "UBOT", "UOTHERBOT"}
	case method == "bots.info" && r.FormValue("bot") == "B0BOT":
		reply["bot"] = map[string]string{"id": "B0BOT", "name": "veganizer-ada", "app_id": "A0APP"}
	case method == "apps.connections.open":
		reply["url"] = "wss://x"
	default:
		reply = map[string]any{"ok": false, "error": "unknown_method"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reply)
}

// set makes method answer the error code, or work again if code is empty.
func (f *fakeSlack) set(method, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse[method] = code
}

// join puts the bot in channels, and only those.
func (f *fakeSlack) join(channels ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channels = channels
}

// knows has users.info answer for id, with realName as its real name.
func (f *fakeSlack) knows(id, realName string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[id] = map[string]any{"id": id, "name": strings.ToLower(id), "real_name": realName}
}

// times is how often method was called.
func (f *fakeSlack) times(method string) int {
	n := 0
	for _, called := range f.called() {
		if called == method {
			n++
		}
	}
	return n
}

// membersAsked is the channels whose members were asked for, in order.
func (f *fakeSlack) membersAsked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

func (f *fakeSlack) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// lockedBuffer is a log the server writes while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// setupSeat is a handler that asks a fake slack. At the end of the test it fails
// if any body it answered, or its log, shows a token.
type setupSeat struct {
	s      *server // for what a test sets before its first request
	srv    *httptest.Server
	port   int
	slack  *fakeSlack
	log    lockedBuffer
	bodies []string
}

func newSetupSeat(t *testing.T) *setupSeat {
	t.Helper()
	seat := &setupSeat{slack: newFakeSlack(t)}
	s := &server{slackAPI: seat.slack.url, log: log.New(&seat.log, "", 0)}
	seat.s, seat.srv = s, serve(t, s)
	seat.port = s.port
	t.Cleanup(func() {
		for _, text := range append(seat.bodies, seat.log.String()) {
			if strings.Contains(text, "secret") {
				t.Errorf("a token shows:\n%s", text)
			}
		}
	})
	return seat
}

func withBody(body string) func(*http.Request) {
	return func(r *http.Request) {
		r.Body = io.NopCloser(strings.NewReader(body))
		r.ContentLength = int64(len(body))
	}
}

// send makes one request with the cookie and keeps the body of the answer.
func (seat *setupSeat) send(t *testing.T, method, path, body string) (int, string) {
	t.Helper()
	res, got := send(t, seat.srv, method, path, withCookie(testKey), withBody(body))
	seat.bodies = append(seat.bodies, got)
	return res.StatusCode, got
}

// paste posts a token and returns the answer, which has the five agreed keys.
func (seat *setupSeat) paste(t *testing.T, kind, token string) tokenAnswer {
	t.Helper()
	body, err := json.Marshal(map[string]string{"kind": kind, "token": token})
	if err != nil {
		t.Fatal(err)
	}
	status, got := seat.send(t, http.MethodPost, "/api/setup/token", string(body))
	if status != http.StatusOK {
		t.Fatalf("POST /api/setup/token: %d %s", status, got)
	}
	var keys map[string]any
	if err := json.Unmarshal([]byte(got), &keys); err != nil {
		t.Fatal(err)
	}
	if names, want := slices.Sorted(maps.Keys(keys)), []string{"app_id", "bot", "fix", "ok", "workspace"}; !slices.Equal(names, want) {
		t.Errorf("keys = %v, want %v", names, want)
	}
	var answer tokenAnswer
	if err := json.Unmarshal([]byte(got), &answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

// state is /api/setup, as a GET answers it or after posting body.
func (seat *setupSeat) state(t *testing.T, body ...string) setupView {
	t.Helper()
	method := http.MethodGet
	if len(body) > 0 {
		method = http.MethodPost
	}
	status, got := seat.send(t, method, "/api/setup", strings.Join(body, ""))
	if status != http.StatusOK {
		t.Fatalf("%s /api/setup: %d %s", method, status, got)
	}
	var v setupView
	if err := json.Unmarshal([]byte(got), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSetupToken(t *testing.T) {
	works := tokenAnswer{OK: true, Bot: "seatbot", Workspace: "Acme Ltd", AppID: "A0APP"}
	for _, tc := range []struct {
		name, kind, token string
		refuse            string // the error slack answers
		gone              bool   // slack can't be reached
		want              tokenAnswer
		fix               string // how the fix starts
		silent            bool   // refused without asking slack
	}{
		{name: "good bot", kind: "bot", token: testBot, want: works},
		{name: "good bot with space around it", kind: "bot", token: " " + testBot + "\n", want: works},
		// the bot token isn't in yet, so there is no bot to name
		{name: "good app", kind: "app", token: testApp, want: tokenAnswer{OK: true}},
		{name: "wrong prefix bot", kind: "bot", token: testApp, silent: true,
			fix: "that's the app token, this box wants xoxb-"},
		{name: "wrong prefix app", kind: "app", token: testBot, silent: true,
			fix: "that's the bot token, this box wants xapp-"},
		{name: "no token at all", kind: "bot", token: "my-secret", silent: true, fix: "a bot token starts xoxb-"},
		{name: "invalid_auth bot", kind: "bot", token: testBot, refuse: "invalid_auth",
			fix: "slack doesn't know this token"},
		{name: "invalid_auth app", kind: "app", token: testApp, refuse: "invalid_auth",
			fix: "slack doesn't know this token"},
		{name: "not_allowed_token_type bot", kind: "bot", token: testBot, refuse: "not_allowed_token_type",
			fix: "slack won't take this kind of token"},
		{name: "not_allowed_token_type app", kind: "app", token: testApp, refuse: "not_allowed_token_type",
			fix: "slack won't take this kind of token"},
		{name: "network bot", kind: "bot", token: testBot, gone: true, fix: "couldn't reach slack"},
		{name: "network app", kind: "app", token: testApp, gone: true, fix: "couldn't reach slack"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seat := newSetupSeat(t)
			if tc.refuse != "" {
				seat.slack.set("auth.test", tc.refuse)
				seat.slack.set("apps.connections.open", tc.refuse)
			}
			if tc.gone {
				gone := httptest.NewServer(http.NotFoundHandler())
				gone.Close()
				s := &server{slackAPI: gone.URL + "/", log: log.New(&seat.log, "", 0)}
				seat.srv = serve(t, s)
			}
			got := seat.paste(t, tc.kind, tc.token)
			fix := got.Fix
			got.Fix = ""
			if got != tc.want {
				t.Errorf("answer = %+v, want %+v", got, tc.want)
			}
			verdict := "works"
			if tc.want.OK {
				if fix != "" {
					t.Errorf("fix = %q for a token that works", fix)
				}
			} else {
				verdict = "refused"
				if fix == "" || !strings.HasPrefix(fix, tc.fix) {
					t.Errorf("fix = %q, want it to start %q", fix, tc.fix)
				}
				// plain words: no code, whichever it was
				if strings.Contains(fix, "_") || tc.refuse != "" && strings.Contains(fix, tc.refuse) {
					t.Errorf("fix = %q shows slack's code", fix)
				}
			}
			if tc.silent && len(seat.slack.called()) != 0 {
				t.Errorf("asked slack: %v", seat.slack.called())
			}
			masked := onboard.Mask(strings.TrimSpace(tc.token))
			want := "setup: " + tc.kind + " token " + masked + ": " + verdict + "\n"
			if got := seat.log.String(); got != want {
				t.Errorf("log = %q, want %q", got, want)
			}
			v := seat.state(t)
			held, okay := v.Bot.Token, v.Bot.OK
			if tc.kind == "app" {
				held, okay = v.App.Token, v.App.OK
			}
			if v.Step != 2 || held != masked || okay != tc.want.OK {
				t.Errorf("state = %+v", v)
			}
		})
	}
}

// The app box's answer names the bot once the bot token works, whether or not the
// app token does.
func TestSetupAppAnswerNamesTheBot(t *testing.T) {
	seat := newSetupSeat(t)
	seat.paste(t, "bot", testBot)
	want := tokenAnswer{OK: true, Bot: "seatbot", Workspace: "Acme Ltd", AppID: "A0APP"}
	if got := seat.paste(t, "app", testApp); got != want {
		t.Errorf("answer = %+v, want %+v", got, want)
	}
	seat.slack.set("apps.connections.open", "missing_scope")
	got := seat.paste(t, "app", testApp)
	if got.OK || got.Bot != "seatbot" || got.AppID != "A0APP" || !strings.Contains(got.Fix, "connections:write") ||
		strings.Contains(got.Fix, "_") {
		t.Errorf("answer = %+v", got)
	}
}

func TestSetupKeepsProgress(t *testing.T) {
	seat := newSetupSeat(t)
	fresh := setupView{Step: 1, ManifestURL: slackapp.NewAppURL(slackapp.Manifest)}
	if got := seat.state(t); got != fresh {
		t.Errorf("at first: %+v", got)
	}

	named := seat.state(t, `{"first_name":"Ada"}`)
	if named.Step != 1 || named.FirstName != "Ada" || named.Name != "veganizer-ada" || named.Count != 13 ||
		named.ManifestURL != slackapp.NewAppURL(slackapp.Rename(slackapp.Manifest, "veganizer-ada")) {
		t.Errorf("named: %+v", named)
	}
	if got := seat.state(t, `{"step":2}`); got.Step != 2 || got.Name != "veganizer-ada" {
		t.Errorf("step 2: %+v", got)
	}
	seat.paste(t, "bot", testBot)
	seat.paste(t, "app", testApp)
	seat.state(t, `{"step":3}`)

	want := setupView{
		Step:        3,
		FirstName:   "Ada",
		Name:        "veganizer-ada",
		Count:       13,
		ManifestURL: named.ManifestURL,
		Bot:         botView{OK: true, Token: maskedBot, Bot: "seatbot", Workspace: "Acme Ltd"},
		App:         appView{OK: true, Token: maskedApp},
		AppID:       "A0APP",
		AppName:     "veganizer-ada",
		AppURL:      "https://api.slack.com/apps/A0APP/general",
	}
	// a reload asks for the page and then the state, as often as it likes
	for range 2 {
		if status, doc := seat.send(t, http.MethodGet, "/", ""); status != http.StatusOK {
			t.Fatalf("GET /: %d %s", status, doc)
		}
		if got := seat.state(t); got != want {
			t.Errorf("state = %+v, want %+v", got, want)
		}
	}

	if got := seat.state(t, `{"first_name":""}`); got.Name != "" || got.Count != 0 || got.ManifestURL != fresh.ManifestURL {
		t.Errorf("with the name cleared: %+v", got)
	}
}

func TestSetupSteps(t *testing.T) {
	seat := newSetupSeat(t)
	for _, body := range []string{`{"step":3}`, `{"step":4}`, `{"step":0}`, `{}`} {
		if got := seat.state(t, body); got.Step != 1 {
			t.Errorf("%s: step %d, want 1", body, got.Step)
		}
	}
	seat.paste(t, "bot", testBot)
	if got := seat.state(t, `{"step":3}`); got.Step != 2 {
		t.Errorf("with one token: step %d, want 2", got.Step)
	}
	seat.paste(t, "app", testApp)
	if got := seat.state(t); got.Step != 2 {
		t.Errorf("both tokens, not asked on: step %d, want 2", got.Step)
	}
	if got := seat.state(t, `{"step":3}`); got.Step != 3 {
		t.Errorf("with both tokens: step %d, want 3", got.Step)
	}
	if got := seat.state(t, `{"step":1}`); got.Step != 1 || !got.Bot.OK || !got.App.OK {
		t.Errorf("back to 1: %+v", got)
	}
	seat.state(t, `{"step":3}`)

	// a token that stops passing takes the third step and the app's link with it
	seat.slack.set("auth.test", "token_revoked")
	seat.paste(t, "bot", testBot)
	if got := seat.state(t); got.Step != 2 || got.Bot.OK || got.AppID != "" || got.AppURL != "" {
		t.Errorf("after a refusal: %+v", got)
	}
}

func TestSetupWithoutBotsInfo(t *testing.T) {
	seat := newSetupSeat(t)
	seat.slack.set("bots.info", "missing_scope")
	want := tokenAnswer{OK: true, Bot: "seatbot", Workspace: "Acme Ltd"}
	if got := seat.paste(t, "bot", testBot); got != want {
		t.Errorf("answer = %+v, want %+v", got, want)
	}
	if got := seat.state(t); !got.Bot.OK || got.AppID != "" || got.AppName != "" || got.AppURL != "" {
		t.Errorf("state = %+v", got)
	}
	if !slices.Contains(seat.slack.called(), "bots.info") {
		t.Errorf("called %v, not bots.info", seat.slack.called())
	}
}

func TestSetupFirstNameIsCapped(t *testing.T) {
	seat := newSetupSeat(t)
	got := seat.state(t, `{"first_name":"`+strings.Repeat("é", 50)+`"}`)
	if got.FirstName != strings.Repeat("é", 40) || got.Count != 35 || got.Name != "veganizer-"+strings.Repeat("e", 25) {
		t.Errorf("state = %+v", got)
	}
}

// A check that ends after a later one of the same box began changes nothing.
func TestSetupDropsALateCheck(t *testing.T) {
	var st setupState
	first, second := st.begin("bot"), st.begin("bot")
	st.keep("bot", second, "xoxb-second-two", onboard.Result{OK: true, Bot: "two"})
	st.keep("bot", first, "xoxb-first-one", onboard.Result{Fix: "no"})
	if got := st.view().Bot; !got.OK || got.Bot != "two" || got.Token != "xoxb-••••••••two" {
		t.Errorf("held %+v", got)
	}
}

func TestSetupBadRequests(t *testing.T) {
	seat := newSetupSeat(t)
	for path, bodies := range map[string][]string{
		"/api/setup":        {"", "secret", `{"step":"2"}`, `{"first_name":"` + strings.Repeat("a", 5000) + `"}`},
		"/api/setup/pick":   {"", "secret", `{"owner":1}`},
		"/api/setup/folder": {"", `{}`, `{"dir":"/not/listed"}`, `{"dir":"/x","choose":true}`},
		"/api/setup/token": {
			"", testBot, `{"kind":"bot"`, `{"token":"` + testBot + `"}`,
			`{"kind":"user","token":"` + testBot + `"}`,
			`{"kind":"bot","token":"xoxb-` + strings.Repeat("secret", 1000) + `"}`,
		},
	} {
		for _, body := range bodies {
			status, got := seat.send(t, http.MethodPost, path, body)
			var answer tokenAnswer
			if err := json.Unmarshal([]byte(got), &answer); err != nil {
				t.Fatalf("%s %.40q: %v in %s", path, body, err, got)
			}
			if status != http.StatusBadRequest || answer.OK || answer.Fix == "" || strings.Contains(answer.Fix, "_") {
				t.Errorf("%s %.40q: %d %s", path, body, status, got)
			}
		}
	}
	if got := seat.state(t); got.Step != 1 || got.FirstName != "" || got.Bot.Token != "" {
		t.Errorf("state = %+v", got)
	}
	if calls := seat.slack.called(); len(calls) != 0 {
		t.Errorf("asked slack: %v", calls)
	}
}

func TestSetupRefusesStrangers(t *testing.T) {
	seat := newSetupSeat(t)
	here := "http://127.0.0.1:" + strconv.Itoa(seat.port)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/setup", ""},
		{http.MethodPost, "/api/setup", `{"first_name":"Eve","step":2}`},
		{http.MethodPost, "/api/setup/token", `{"kind":"bot","token":"` + testBot + `"}`},
		{http.MethodGet, "/api/setup/lists", ""},
		{http.MethodPost, "/api/setup/pick", `{"owner":"U0EVE"}`},
		{http.MethodGet, "/api/setup/project", ""},
		{http.MethodPost, "/api/setup/folder", `{"choose":true}`},
		{http.MethodPost, "/api/setup/save", `{}`},
	} {
		for _, edit := range [][]func(*http.Request){
			{withOrigin(here)},
			{withCookie("nope"), withOrigin(here)},
		} {
			res, _ := send(t, seat.srv, tc.method, tc.path, append(edit, withBody(tc.body))...)
			if res.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s without the cookie: %d, want 403", tc.method, tc.path, res.StatusCode)
			}
		}
		if tc.method != http.MethodPost {
			continue
		}
		res, _ := send(t, seat.srv, tc.method, tc.path,
			withCookie(testKey), withOrigin("http://evil.example"), withBody(tc.body))
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s from elsewhere: %d, want 403", tc.path, res.StatusCode)
		}
	}
	if got := seat.state(t); got.Step != 1 || got.FirstName != "" || got.Bot.Token != "" {
		t.Errorf("state = %+v", got)
	}
	if calls := seat.slack.called(); len(calls) != 0 {
		t.Errorf("asked slack: %v", calls)
	}
	// the page's own origin gets through
	res, body := send(t, seat.srv, http.MethodPost, "/api/setup",
		withCookie(testKey), withOrigin(here), withBody(`{"step":2}`))
	if res.StatusCode != http.StatusOK {
		t.Errorf("POST from here: %d %s", res.StatusCode, body)
	}
}

// Step 1's link before anything is typed is the one the shared func makes.
func TestSetupPageLink(t *testing.T) {
	seat := newSetupSeat(t)
	_, doc := seat.send(t, http.MethodGet, "/", "")
	m := regexp.MustCompile(`id="make-app"[^>]* href="([^"]*)"`).FindStringSubmatch(doc)
	if m == nil {
		t.Fatalf("no link:\n%s", doc)
	}
	if got, want := html.UnescapeString(m[1]), slackapp.NewAppURL(slackapp.Manifest); got != want {
		t.Errorf("link = %q, want %q", got, want)
	}
}

// A running seat taken through all four steps, short of the save, writes
// nothing: app.json and claude's mcp.json and brief.md, from its start, stay the
// only files and stay as they were.
func TestSetupWritesNothing(t *testing.T) {
	home := t.TempDir()
	// where os.UserConfigDir looks, on each system
	for _, env := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
		t.Setenv(env, filepath.Join(home, env))
	}
	state := filepath.Join(home, "state")
	slack := newFakeSlack(t)
	var logged lockedBuffer
	opened, stop := seatUp(t, Options{
		StateDir: state, SlackAPI: slack.url, Log: log.New(&logged, "", 0),
		ConfigPath: filepath.Join(home, "veganizer", "seat.json"), // where a save would show
		Machine:    &fakeMachine{chosen: filepath.Join(home, "chosen")},
		Folders:    func() []string { return []string{filepath.Join(home, "found")} },
	})

	// files is every file under home, with what is in it
	files := func() map[string]string {
		t.Helper()
		found := map[string]string{}
		err := filepath.WalkDir(home, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			found[path] = string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	// all are written before the browser opens, so before setup hears anything
	started := files()
	want := []string{
		filepath.Join(state, "app.json"),
		filepath.Join(state, "claude", "brief.md"),
		filepath.Join(state, "claude", "mcp.json"),
	}
	if got := slices.Sorted(maps.Keys(started)); !slices.Equal(got, want) {
		t.Errorf("files at the start = %q, want %q", got, want)
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	var bodies []string
	read := func(res *http.Response, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", res.Request.URL.Path, res.StatusCode, body)
		}
		bodies = append(bodies, string(body))
		return string(body)
	}
	read(client.Get(opened)) // takes the cookie
	base, _, _ := strings.Cut(opened, "/?")
	post := func(path, body string) string {
		t.Helper()
		return read(client.Post(base+path, "application/json", strings.NewReader(body)))
	}
	post("/api/setup", `{"first_name":"Ada","step":2}`)
	post("/api/setup/token", `{"kind":"bot","token":"`+testBot+`"}`)
	post("/api/setup/token", `{"kind":"app","token":"`+testApp+`"}`)
	post("/api/setup", `{"step":3}`)
	read(client.Get(base + "/api/setup/lists"))
	post("/api/setup/pick", `{"owner":"U0OWNER","room":"C0ROOM","review":"C0PR","other":"UOTHERBOT"}`)
	post("/api/setup", `{"step":4}`)
	read(client.Get(base + "/api/setup/project"))
	found, err := json.Marshal(map[string]string{"dir": filepath.Join(home, "found")})
	if err != nil {
		t.Fatal(err)
	}
	post("/api/setup/folder", string(found))
	post("/api/setup/folder", `{"choose":true}`)
	var v setupView
	if err := json.Unmarshal([]byte(read(client.Get(base+"/api/setup"))), &v); err != nil {
		t.Fatal(err)
	}
	want4 := picks{Owner: "U0OWNER", Room: "C0ROOM", Review: "C0PR", Other: "UOTHERBOT",
		Folder: filepath.Join(home, "chosen")}
	if v.Step != 4 || !v.Bot.OK || !v.App.OK || v.Picks != want4 {
		t.Fatalf("state = %+v", v)
	}

	if got := files(); !maps.Equal(got, started) {
		t.Errorf("setup left files %q, want %q as they were", slices.Sorted(maps.Keys(got)), want)
	}

	stop()
	for _, line := range []string{
		"setup: bot token " + maskedBot + ": works",
		"setup: app token " + maskedApp + ": works",
	} {
		if !strings.Contains(logged.String(), line) {
			t.Errorf("the log lacks %q:\n%s", line, logged.String())
		}
	}
	for _, text := range append(bodies, logged.String()) {
		if strings.Contains(text, "secret") {
			t.Errorf("a token shows:\n%s", text)
		}
	}
}
