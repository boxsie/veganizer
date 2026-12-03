package app

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"veganizer/internal/seatmcp"
)

const (
	testKey    = "0123456789abcdef"
	testBearer = "fedcba9876543210"
)

// serve starts s, filled in with the test key and the port it listens on.
func serve(t *testing.T, s *server) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	s.key, s.pid, s.port = testKey, 4242, srv.Listener.Addr().(*net.TCPAddr).Port
	srv.Config.Handler = s.handler()
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// setUpDone is s as a seat whose setup is saved.
func setUpDone(s *server) *server {
	s.setUp.Store(true)
	return s
}

// send makes one request, with the Host of the server's own address unless edit
// changes it, and follows no redirect.
func send(t *testing.T, srv *httptest.Server, method, path string, edit ...func(*http.Request)) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range edit {
		e(req)
	}
	client := &http.Client{
		Transport:     srv.Client().Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(body)
}

func withCookie(value string) func(*http.Request) {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: cookieName, Value: value}) }
}

func withHost(host string) func(*http.Request) {
	return func(r *http.Request) { r.Host = host }
}

func withOrigin(origin string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Origin", origin) }
}

func withAuthorization(value string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", value) }
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// mcpConnect connects a go-sdk client to the MCP endpoint at url, with auth as
// every request's Authorization; empty sends none. seen, if not nil, gets every
// response's status.
func mcpConnect(t *testing.T, url, auth string, seen func(status int)) (*mcp.ClientSession, error) {
	t.Helper()
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		res, err := http.DefaultTransport.RoundTrip(r)
		if err == nil && seen != nil {
			seen(res.StatusCode)
		}
		return res, err
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   url,
		HTTPClient: &http.Client{Transport: transport},
	}, nil)
	if err == nil {
		t.Cleanup(func() { _ = cs.Close() })
	}
	return cs, err
}

func TestMCPBearer(t *testing.T) {
	handler := seatmcp.Handler(seatmcp.NewServer(nil, nil))
	s := &server{bearer: testBearer, mcp: handler}
	srv := serve(t, s)

	for _, auth := range []string{
		"", "Bearer", "Bearer nope", "Bearer " + testBearer + "0", "Bearer " + testKey, testBearer,
	} {
		for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
			res, _ := send(t, srv, method, "/mcp", withAuthorization(auth))
			if res.StatusCode != http.StatusUnauthorized || res.Header.Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("%s /mcp with %q: %d, want 401", method, auth, res.StatusCode)
			}
		}
	}
	// the page's way in is none for /mcp
	res, _ := send(t, srv, http.MethodGet, "/mcp?k="+testKey, withCookie(testKey))
	if res.StatusCode != http.StatusUnauthorized || res.Header.Get("Set-Cookie") != "" {
		t.Errorf("GET /mcp with the key and the cookie: %d, want 401", res.StatusCode)
	}

	right := withAuthorization("Bearer " + testBearer)
	res, _ = send(t, srv, http.MethodPost, "/mcp", right, withHost("evil.example:"+strconv.Itoa(s.port)))
	if res.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("POST /mcp for a wrong host: %d, want 421", res.StatusCode)
	}
	res, _ = send(t, srv, http.MethodPost, "/mcp", right, withOrigin("http://evil.example"))
	if res.StatusCode != http.StatusForbidden {
		t.Errorf("POST /mcp from a foreign origin: %d, want 403", res.StatusCode)
	}

	statuses := make(chan int, 20) // more than a refused connect makes
	if _, err := mcpConnect(t, srv.URL+"/mcp", "", func(status int) { statuses <- status }); err == nil {
		t.Error("a client with no bearer connected")
	}
	if len(statuses) == 0 {
		t.Error("a client with no bearer got no answer")
	}
	for range len(statuses) {
		if status := <-statuses; status != http.StatusUnauthorized {
			t.Errorf("a client with no bearer got %d, want 401", status)
		}
	}

	// a server with no bearer lets nobody in, and one with no MCP has no /mcp
	open := serve(t, &server{mcp: handler})
	if res, _ := send(t, open, http.MethodPost, "/mcp", withAuthorization("Bearer ")); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("POST /mcp to a server with no bearer: %d, want 401", res.StatusCode)
	}
	none := serve(t, &server{bearer: testBearer})
	if res, _ := send(t, none, http.MethodPost, "/mcp", right); res.StatusCode != http.StatusNotFound {
		t.Errorf("POST /mcp with no MCP handler: %d, want 404", res.StatusCode)
	}
}

func TestMCPTools(t *testing.T) {
	type roomCall struct{ tool, args string }
	calls := make(chan roomCall, 1)
	call := func(_ context.Context, tool string, args json.RawMessage) (string, error) {
		calls <- roomCall{tool, string(args)}
		return "saved", nil
	}
	srv := serve(t, &server{bearer: testBearer, mcp: seatmcp.Handler(seatmcp.NewServer(call, nil))})
	cs, err := mcpConnect(t, srv.URL+"/mcp", "Bearer "+testBearer, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	if want := []string{"ask_other", "draft_reply", "inbox", "permission"}; !slices.Equal(names, want) {
		t.Errorf("tools = %q, want %q", names, want)
	}

	const args = `{"item":"q-1","text":"because","sources":["a.go","b.go"]}`
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "draft_reply", Arguments: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("draft_reply: error %v, content %v", res.IsError, res.Content)
	}
	if text, ok := res.Content[0].(*mcp.TextContent); !ok || text.Text != "saved" {
		t.Errorf("draft_reply = %+v, want the call's text", res.Content[0])
	}
	select {
	case got := <-calls:
		if got != (roomCall{"draft_reply", args}) {
			t.Errorf("the room got %s %s, want draft_reply %s", got.tool, got.args, args)
		}
	default:
		t.Error("the room was never called")
	}
}

func TestNoCookie(t *testing.T) {
	srv := serve(t, &server{})
	for _, path := range []string{"/", "/events", "/anything"} {
		if res, _ := send(t, srv, http.MethodGet, path); res.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s without the cookie: %d, want 403", path, res.StatusCode)
		}
		for _, wrong := range []string{"", "nope", testKey + "0"} {
			if res, _ := send(t, srv, http.MethodGet, path, withCookie(wrong)); res.StatusCode != http.StatusForbidden {
				t.Errorf("GET %s with the cookie %q: %d, want 403", path, wrong, res.StatusCode)
			}
		}
	}
	if res, _ := send(t, srv, http.MethodPost, "/api/health"); res.StatusCode != http.StatusForbidden {
		t.Errorf("POST /api/health without the cookie: %d, want 403", res.StatusCode)
	}
}

func TestKeyForCookie(t *testing.T) {
	srv := serve(t, &server{})
	res, _ := send(t, srv, http.MethodGet, "/?k="+testKey)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("status %d to %q, want 303 to /", res.StatusCode, res.Header.Get("Location"))
	}
	cookies := res.Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies = %v, want one", cookies)
	}
	c := cookies[0]
	if c.Name != "veganizer_seat" || c.Value != testKey || c.Path != "/" || !c.HttpOnly ||
		c.SameSite != http.SameSiteStrictMode {
		t.Errorf("cookie = %q", res.Header.Get("Set-Cookie"))
	}

	res, doc := send(t, srv, http.MethodGet, "/", withCookie(c.Value))
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / with the cookie: %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if !strings.Contains(doc, "veganizer") || strings.Contains(doc, testKey) {
		t.Errorf("page:\n%s", doc)
	}
	if res, _ := send(t, srv, http.MethodGet, "/anything", withCookie(testKey)); res.StatusCode != http.StatusNotFound {
		t.Errorf("GET /anything: %d, want 404", res.StatusCode)
	}
}

func TestWrongKey(t *testing.T) {
	srv := serve(t, &server{})
	for _, path := range []string{"/?k=bad", "/?k=", "/?k=" + testKey + "0"} {
		// the right cookie doesn't excuse a wrong key
		res, _ := send(t, srv, http.MethodGet, path, withCookie(testKey))
		if res.StatusCode != http.StatusForbidden || res.Header.Get("Set-Cookie") != "" {
			t.Errorf("GET %s: %d, cookie %q; want 403 and none", path, res.StatusCode, res.Header.Get("Set-Cookie"))
		}
	}
}

func TestHost(t *testing.T) {
	s := &server{}
	srv := serve(t, s)
	port := strconv.Itoa(s.port)
	for _, host := range []string{"evil.example:" + port, "evil.example", "127.0.0.1", "127.0.0.1:1", "localhost:1"} {
		for _, path := range []string{"/", "/?k=" + testKey, "/api/health", "/events"} {
			res, _ := send(t, srv, http.MethodGet, path, withHost(host), withCookie(testKey))
			if res.StatusCode != http.StatusMisdirectedRequest || res.Header.Get("Set-Cookie") != "" {
				t.Errorf("GET %s for %s: %d, want 421", path, host, res.StatusCode)
			}
		}
	}
	for _, host := range []string{"127.0.0.1:" + port, "localhost:" + port} {
		if res, _ := send(t, srv, http.MethodGet, "/", withHost(host), withCookie(testKey)); res.StatusCode != http.StatusOK {
			t.Errorf("GET / for %s: %d, want 200", host, res.StatusCode)
		}
	}
}

func TestOrigin(t *testing.T) {
	s := &server{}
	srv := serve(t, s)
	port := strconv.Itoa(s.port)
	for _, origin := range []string{
		"http://evil.example", "http://evil.example:" + port, "http://127.0.0.1:1",
		"https://127.0.0.1:" + port, "null",
	} {
		res, _ := send(t, srv, http.MethodPost, "/", withCookie(testKey), withOrigin(origin))
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("POST from %s: %d, want 403", origin, res.StatusCode)
		}
	}
	// the page takes no POST: past the checks it is refused for its method
	for _, edit := range []func(*http.Request){
		withOrigin("http://127.0.0.1:" + port),
		withOrigin("http://localhost:" + port),
		func(*http.Request) {}, // no Origin
	} {
		res, _ := send(t, srv, http.MethodPost, "/", withCookie(testKey), edit)
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST from here: %d, want 405", res.StatusCode)
		}
	}
}

func TestHealth(t *testing.T) {
	srv := serve(t, &server{})
	res, body := send(t, srv, http.MethodGet, "/api/health")
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, type %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["app"] != "veganizer" || got["pid"] != float64(4242) {
		t.Errorf("health = %s", body)
	}
}

func TestEvents(t *testing.T) {
	stop := make(chan struct{})
	srv := serve(t, &server{stop: stop, beat: 5 * time.Millisecond})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	withCookie(testKey)(req)
	// the timeout covers reading, so a stream that says nothing fails the test
	client := &http.Client{Transport: srv.Client().Transport, Timeout: 5 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" ||
		res.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("status %d, headers %v", res.StatusCode, res.Header)
	}
	r := bufio.NewReader(res.Body)
	for _, want := range []string{"event: hello\n", "data: {}\n", "\n", ": ping\n", "\n", ": ping\n", "\n"} {
		line, err := r.ReadString('\n')
		if err != nil || line != want {
			t.Fatalf("read %q (%v), want %q", line, err, want)
		}
	}
	close(stop)
	if _, err := io.Copy(io.Discard, r); err != nil {
		t.Errorf("the stream didn't end when the seat stopped: %v", err)
	}
}

// chatPaths are the demo's POSTs.
var chatPaths = []string{
	"/api/chat/send", "/api/chat/allow", "/api/chat/always", "/api/chat/deny", "/api/chat/stop",
}

// frame is one event read off a stream.
type frame struct {
	kind string
	data map[string]any
}

// demoSeat starts a demo server with its waits multiplied by scale, and opens its
// event stream. next reads the stream's next event; post makes one of the page's
// POSTs.
func demoSeat(t *testing.T, scale float64) (next func() frame, post func(path, body string)) {
	t.Helper()
	was := demoScale
	demoScale = scale
	t.Cleanup(func() { demoScale = was }) // runs last, once the server has closed
	stop := make(chan struct{})
	s := &server{demo: true, feed: newFeed(), stop: stop, version: "v-test"}
	srv := serve(t, s)
	t.Cleanup(func() { close(stop) }) // runs first: ends the stream and the scripts

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	withCookie(testKey)(req)
	// the timeout covers reading, so an event that never comes fails the test
	client := &http.Client{Transport: srv.Client().Transport, Timeout: 10 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	r := bufio.NewReader(res.Body)

	next = func() frame {
		t.Helper()
		var lines [3]string
		for i := range lines {
			line, err := r.ReadString('\n')
			if err != nil {
				t.Fatalf("reading the stream: %v", err)
			}
			lines[i] = strings.TrimSuffix(line, "\n")
		}
		kind, isEvent := strings.CutPrefix(lines[0], "event: ")
		data, isData := strings.CutPrefix(lines[1], "data: ")
		if !isEvent || !isData || lines[2] != "" {
			t.Fatalf("not an event: %q", lines)
		}
		f := frame{kind: kind}
		if err := json.Unmarshal([]byte(data), &f.data); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		return f
	}
	origin := withOrigin("http://127.0.0.1:" + strconv.Itoa(s.port))
	post = func(path, body string) {
		t.Helper()
		res, got := send(t, srv, http.MethodPost, path, withCookie(testKey), origin, withBody(body))
		if res.StatusCode != http.StatusNoContent {
			t.Fatalf("POST %s: %d %q, want 204", path, res.StatusCode, got)
		}
	}
	if hello := next(); hello.kind != "hello" {
		t.Fatalf("the stream opens with %q, want hello", hello.kind)
	}
	return next, post
}

// until reads events up to and including the first of kind.
func until(next func() frame, kind string) []frame {
	var frames []frame
	for {
		f := next() // fails the test if the stream gives out
		frames = append(frames, f)
		if f.kind == kind {
			return frames
		}
	}
}

func kindsOf(frames []frame) []string {
	var got []string
	for _, f := range frames {
		got = append(got, f.kind)
	}
	return got
}

func scriptKinds(steps []step) []string {
	var got []string
	for _, st := range steps {
		got = append(got, st.ev.Kind)
	}
	return got
}

func TestDemoFeed(t *testing.T) {
	next, post := demoSeat(t, 0)
	opening := next()
	if opening.kind != "status" || opening.data["slack"] != "connected" || opening.data["claude"] != "ready" ||
		opening.data["folder"] != "~/code/payments-api" || opening.data["version"] != "v-test" {
		t.Fatalf("after hello: %+v, want the opening status", opening)
	}
	if past := next(); past.kind != "history" {
		t.Fatalf("after the status: %+v, want the history", past)
	}

	post("/api/chat/send", `{"text":"why are refunds slow?"}`)
	chat := until(next, "draft") // its turn waits for an answer
	if got, want := kindsOf(chat), scriptKinds(demoChat("")); !slices.Equal(got, want) {
		t.Errorf("send played %q, want %q", got, want)
	}
	if chat[0].kind != "user_msg" || chat[0].data["text"] != "why are refunds slow?" {
		t.Errorf("send began with %+v, want what was typed", chat[0])
	}

	for _, answer := range []string{"allow", "always", "deny"} {
		post("/api/chat/"+answer, `{"id":"ask-1"}`)
		got := until(next, "turn_end")
		if got[0].kind != "ask_done" || got[0].data["id"] != "ask-1" || got[0].data["answer"] != answer {
			t.Errorf("%s began with %+v, want its ask_done", answer, got[0])
		}
		if ran := slices.Contains(kindsOf(got), "tool_start"); ran != (answer != "deny") {
			t.Errorf("%s ran the command: %v", answer, ran)
		}
	}

	post("/api/chat/stop", `{}`)
	stopped := until(next, "turn_end")
	if stopped[0].kind != "tool_end" || stopped[0].data["error"] != true {
		t.Errorf("stop began with %+v, want a failed tool_end", stopped[0])
	}

	for typed, key := range map[string]string{
		"e2": "no_claude", "e2b": "not_logged_in", "e2c": "session_ended",
	} {
		post("/api/chat/send", `{"text":"`+typed+`"}`)
		got := until(next, "room_q")
		if !slices.Equal(kindsOf(got), []string{"status", "trouble", "room_q"}) || got[1].data["key"] != key {
			t.Errorf("%s played %+v, want a status, the %s trouble and a question", typed, got, key)
		}
	}
}

// Stop ends the script that is playing: nothing more of it arrives.
func TestDemoStopCuts(t *testing.T) {
	// every wait is far longer than the test: only what has none is sent
	next, post := demoSeat(t, 1e6)
	next() // the opening status
	next() // and history
	post("/api/chat/send", `{"text":"hello"}`)
	for _, want := range []string{"user_msg", "status"} {
		if got := next(); got.kind != want {
			t.Fatalf("send played %q, want %q", got.kind, want)
		}
	}
	post("/api/chat/stop", `{}`)
	if got, want := kindsOf(until(next, "turn_end")), scriptKinds(demoStop); !slices.Equal(got, want) {
		t.Errorf("after stop: %q, want %q", got, want)
	}
	// the cut script is out of the way of the next one
	post("/api/chat/deny", `{"id":"ask-1"}`)
	if got := next(); got.kind != "ask_done" {
		t.Errorf("after stop, deny played %q, want ask_done", got.kind)
	}
}

// Either button of the ended session's card brings the demo's claude back.
func TestDemoRestarts(t *testing.T) {
	next, post := demoSeat(t, 0)
	next() // the opening status
	next() // and history
	post("/api/chat/send", `{"text":"e2c"}`)
	until(next, "room_q")
	for _, path := range []string{"/api/chat/resume", "/api/chat/fresh"} {
		post(path, `{}`)
		if got := next(); got.kind != "status" || got.data["claude"] != "ready" {
			t.Errorf("%s played %+v, want claude ready", path, got)
		}
	}
}

func TestChatOnlyInDemo(t *testing.T) {
	srv := serve(t, setUpDone(&server{feed: newFeed()}))
	for _, path := range chatPaths {
		res, _ := send(t, srv, http.MethodPost, path, withCookie(testKey), withBody(`{}`))
		if res.StatusCode != http.StatusNotFound && res.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s with no demo: %d, want 404 or 405", path, res.StatusCode)
		}
	}
}

func TestChatGates(t *testing.T) {
	s := &server{demo: true, feed: newFeed()}
	srv := serve(t, s)
	wrongHost := withHost("evil.example:" + strconv.Itoa(s.port))
	for _, path := range chatPaths {
		for _, tc := range []struct {
			name  string
			edits []func(*http.Request)
			want  int
		}{
			{"from a foreign origin", []func(*http.Request){withCookie(testKey), withOrigin("http://evil.example")}, http.StatusForbidden},
			{"without the cookie", nil, http.StatusForbidden},
			{"with a wrong cookie", []func(*http.Request){withCookie("nope")}, http.StatusForbidden},
			{"for a wrong host", []func(*http.Request){withCookie(testKey), wrongHost}, http.StatusMisdirectedRequest},
		} {
			res, _ := send(t, srv, http.MethodPost, path, append(tc.edits, withBody(`{}`))...)
			if res.StatusCode != tc.want {
				t.Errorf("POST %s %s: %d, want %d", path, tc.name, res.StatusCode, tc.want)
			}
		}
		for _, body := range []string{"", "not json", `{"text":"` + strings.Repeat("a", maxChatBody) + `"}`} {
			res, _ := send(t, srv, http.MethodPost, path, withCookie(testKey), withBody(body))
			if res.StatusCode != http.StatusBadRequest {
				t.Errorf("POST %s with %d bytes that won't do: %d, want 400", path, len(body), res.StatusCode)
			}
		}
	}
}

func TestPage(t *testing.T) {
	for _, tc := range []struct {
		name          string
		setUp         bool
		want, without []string
	}{
		{
			name: "before setup",
			want: []string{
				`<header class="bar"><h1>🌱 veganizer <small>open the shop</small></h1>`,
				`<span class="quiet mono">v-test</span>`,
				// the rail
				`<ol class="rail">`,
				`<b>1</b>make your slack app</li>`,
				`<b>2</b>two tokens</li>`,
				`<b>3</b>pick your room</li>`,
				`<b>4</b>your project</li>`,
				// step 1
				`<input class="t" id="first-name" type="text"`,
				`maxlength="40"`,
				`the app will be called <b class="mono" id="app-name">veganizer seat</b> <span id="app-count"></span>`,
				`<a class="btn" id="make-app" target="_blank" rel="noopener" href="https://api.slack.com/apps?new_app=1&amp;manifest_yaml=`,
				`>create my slack app ↗</a>`,
				`<li><b>install to workspace</b> → <b>allow</b></li>`,
				`<a href="#tokens" id="skip">skip to tokens</a>`,
				// step 2: card A, then card B
				`<section id="step-2" hidden>`,
				`A · bot token <span class="quiet mono">xoxb-…</span></h3>`,
				`<div class="hi">Install App</div>`,
				`<div class="tok ring">`,
				`<input class="t mono" id="bot-token" type="password"`,
				`B · app token <span class="quiet mono">xapp-…</span> <span class="callout">FIDDLY ONE</span>`,
				`<div class="hi">Basic Information</div>`,
				`<span class="sbtn ring">Generate Token and Scopes</span>`,
				`<span class="ring" style="font-family:var(--f-mono);padding:0 3px">connections:write</span>`,
				`<input class="t mono" id="app-token" type="password"`,
				`<a id="basic-info" target="_blank" rel="noopener" hidden>open basic information for <span id="app-label"></span> ↗</a>`,
				`<button class="btn off" id="next" type="button" disabled>next → pick your room</button>`,
				// a [hidden] thing stays hidden whatever else its class says
				`.step [hidden]{display:none}`,
				// the script asks the seat, and takes its links from the answers
				`fetch(path, options)`,
				`"/api/setup/token"`,
				`make.href = s.manifest_url;`,
				`info.href = s.app_url;`,
			},
			without: []string{`<div class="strip">`, "⚙ settings", `class="s wait"`},
		},
		{
			name:  "set up",
			setUp: true,
			want: []string{
				`<div class="strip">`,
				`<small>your seat</small>`,
				`<span class="s wait"><span class="dot"></span><b>slack</b> ?</span>`,
				`<span class="s wait"><span class="dot"></span><b>claude</b> ?</span>`,
				`<span class="mono quiet">v-test</span>`,
				`<a class="gear" href="#settings">⚙ settings</a>`,
			},
			without: []string{"open the shop", `<header`, `<ol class="rail">`, `id="make-app"`, "/api/setup"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &server{version: "v-test"}
			s.setUp.Store(tc.setUp)
			srv := serve(t, s)
			res, doc := send(t, srv, http.MethodGet, "/", withCookie(testKey))
			if res.StatusCode != http.StatusOK {
				t.Fatalf("status %d: %s", res.StatusCode, doc)
			}
			// on every screen, and the script as the browser gets it
			want := append(tc.want,
				`<div class="awning"></div><div class="scallop"></div>`,
				`<div class="dead" id="stopped" hidden>`,
				`double-click <b>veganizer</b> again.`,
				`new EventSource('/events')`,
				`fetch('/api/health', {cache: 'no-store'})`,
				`if (!overlay.hidden) location.reload();`,
				`misses >= 2`,
				`overlay.hidden = false;`,
			)
			for _, s := range want {
				if !strings.Contains(doc, s) {
					t.Errorf("no %q", s)
				}
			}
			for _, s := range tc.without {
				if strings.Contains(doc, s) {
					t.Errorf("the page has %q", s)
				}
			}
		})
	}
}
