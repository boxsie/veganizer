package onboard

import (
	"cmp"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/slack-go/slack"
)

const (
	testBot = "xoxb-test-bot-secret"
	testApp = "xapp-test-app-secret"
)

// fakeSlack answers the web api methods a check calls.
type fakeSlack struct {
	refuse map[string]string // method to the error it answers; set before the first call

	mu    sync.Mutex
	calls []string
}

func newFakeSlack(t *testing.T, refuse map[string]string) (*fakeSlack, Slack) {
	t.Helper()
	f := &fakeSlack{refuse: refuse}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, Slack{APIURL: srv.URL + "/"}
}

func (f *fakeSlack) serve(w http.ResponseWriter, r *http.Request) {
	method := strings.TrimPrefix(r.URL.Path, "/")
	f.mu.Lock()
	f.calls = append(f.calls, method)
	f.mu.Unlock()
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

func (f *fakeSlack) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func TestCheck(t *testing.T) {
	const (
		unknown = "slack doesn't know this token: copy it again"
		generic = "slack refused it: copy it again, or make a new one"
	)
	good := Result{OK: true, Bot: "seatbot", Workspace: "Acme Ltd", BotID: "B0BOT",
		AppID: "A0APP", AppName: "veganizer-ada"}
	for _, tc := range []struct {
		name, kind, token string
		refuse            map[string]string
		want              Result
		calls             []string
	}{
		{name: "good bot token", kind: Bot, token: testBot, want: good,
			calls: []string{"auth.test", "bots.info"}},
		{name: "good app token", kind: App, token: testApp, want: Result{OK: true},
			calls: []string{"apps.connections.open"}},
		{name: "bots.info refused", kind: Bot, token: testBot,
			refuse: map[string]string{"bots.info": "missing_scope"},
			want:   Result{OK: true, Bot: "seatbot", Workspace: "Acme Ltd", BotID: "B0BOT"},
			calls:  []string{"auth.test", "bots.info"}},
		{name: "app token for the bot's", kind: Bot, token: testApp,
			want: Result{Fix: "that's the app token, this box wants xoxb-"}},
		{name: "bot token for the app's", kind: App, token: testBot,
			want: Result{Fix: "that's the bot token, this box wants xapp-"}},
		{name: "no bot token", kind: Bot, token: "hello-secret",
			want: Result{Fix: "a bot token starts xoxb-: copy the bot user oauth token under install app"}},
		{name: "no app token", kind: App, token: "",
			want: Result{Fix: "an app token starts xapp-: copy the one under app-level tokens"}},
		{name: "bot invalid_auth", kind: Bot, token: "xoxb-other-secret", want: Result{Fix: unknown},
			calls: []string{"auth.test"}},
		{name: "app invalid_auth", kind: App, token: "xapp-other-secret", want: Result{Fix: unknown},
			calls: []string{"apps.connections.open"}},
		{name: "bot not_allowed_token_type", kind: Bot, token: testBot,
			refuse: map[string]string{"auth.test": "not_allowed_token_type"},
			want: Result{Fix: "slack won't take this kind of token in this box: " +
				"copy the bot user oauth token under install app"},
			calls: []string{"auth.test"}},
		{name: "app not_allowed_token_type", kind: App, token: testApp,
			refuse: map[string]string{"apps.connections.open": "not_allowed_token_type"},
			want: Result{Fix: "slack won't take this kind of token in this box: " +
				"copy the one under basic information, app-level tokens"},
			calls: []string{"apps.connections.open"}},
		{name: "app missing_scope", kind: App, token: testApp,
			refuse: map[string]string{"apps.connections.open": "missing_scope"},
			want: Result{Fix: "slack refused it: the scope is missing. " +
				"generate a new one and tick connections:write before you press generate."},
			calls: []string{"apps.connections.open"}},
		{name: "another error", kind: Bot, token: testBot,
			refuse: map[string]string{"auth.test": "some_new_code"}, want: Result{Fix: generic},
			calls: []string{"auth.test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := newFakeSlack(t, tc.refuse)
			if got := s.Check(t.Context(), tc.kind, tc.token); got != tc.want {
				t.Errorf("Check = %+v, want %+v", got, tc.want)
			}
			if got := f.called(); !slices.Equal(got, tc.calls) {
				t.Errorf("called %v, want %v", got, tc.calls)
			}
		})
	}
}

func TestCheckWithoutSlack(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	s := Slack{APIURL: gone.URL + "/"}
	const want = "couldn't reach slack: check this laptop is online, then paste it again"
	for kind, token := range map[string]string{Bot: testBot, App: testApp} {
		if got := s.Check(t.Context(), kind, token); got != (Result{Fix: want}) {
			t.Errorf("%s: Check = %+v", kind, got)
		}
	}
}

func TestMask(t *testing.T) {
	for token, want := range map[string]string{
		testBot:            "xoxb-••••••••ret",
		testApp:            "xapp-••••••••ret",
		"xoxb-123456":      "xoxb-••••••••456",
		"xoxb-12345":       "xoxb-••••••••",
		"xapp-":            "xapp-••••••••",
		"":                 "",
		"abc":              "••••••••",
		"abcdef":           "••••••••def",
		"hunter2-password": "••••••••ord",
		"xoxb-abcdé€":      "xoxb-••••••••dé€",
	} {
		if got := Mask(token); got != want {
			t.Errorf("Mask(%q) = %q, want %q", token, got, want)
		}
	}
}

func TestFixIsPlainWords(t *testing.T) {
	codes := []string{
		"invalid_auth", "not_authed", "token_revoked", "account_inactive", "not_allowed_token_type",
		"missing_scope", "ratelimited", "internal_error", "some_new_code",
	}
	network := &url.Error{Op: "Post", URL: "https://slack.com/api/auth.test",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect_refused")}}
	for _, kind := range []string{Bot, App} {
		errs := map[string]error{
			"wrong box":    prefixError{other: true},
			"wrong prefix": prefixError{},
			"dial":         network,
			"status":       slack.StatusCodeError{Code: 503, Status: "503 Service Unavailable"},
		}
		for _, code := range codes {
			errs[code] = slack.SlackErrorResponse{Err: code}
		}
		for name, err := range errs {
			// as Check hands them over: wrapped
			fix := Fix(kind, errors.Join(errors.New("refused"), err))
			if fix == "" || strings.Contains(fix, "_") || strings.Contains(fix, err.Error()) {
				t.Errorf("%s, %s: fix = %q", kind, name, fix)
			}
		}
		if got := Fix(kind, network); !strings.HasPrefix(got, "couldn't reach slack") {
			t.Errorf("%s: network fix = %q", kind, got)
		}
		for _, code := range codes[:4] {
			if got := Fix(kind, errs[code]); got != "slack doesn't know this token: copy it again" {
				t.Errorf("%s, %s: fix = %q", kind, code, got)
			}
		}
	}
}
