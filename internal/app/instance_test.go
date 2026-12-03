package app

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// seatUp runs a seat and returns the url it opened the browser at. stop ends it
// and waits for Run to return; the end of the test does so too.
func seatUp(t *testing.T, o Options) (url string, stop func()) {
	t.Helper()
	opened := make(chan string, 1)
	o.Open = func(url string) error {
		opened <- url
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, o) }()
	select {
	case url = <-opened:
	case err := <-done:
		cancel()
		t.Fatalf("Run returned %v without opening the browser", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("the browser was never opened")
	}
	stopped := false
	stop = func() {
		t.Helper()
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run = %v, want nil", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run didn't return")
		}
	}
	t.Cleanup(stop)
	return url, stop
}

func readInstance(t *testing.T, dir string) instance {
	t.Helper()
	in, err := load(filepath.Join(dir, "app.json"))
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// countingListen is net.Listen that notes what it was asked for.
func countingListen(asked *[]string) func(string, string) (net.Listener, error) {
	return func(network, addr string) (net.Listener, error) {
		*asked = append(*asked, network+" "+addr)
		return net.Listen(network, addr)
	}
}

func TestFreshStart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state") // Run makes it
	var asked []string
	url, stop := seatUp(t, Options{StateDir: dir, Version: "v-test", Listen: countingListen(&asked)})
	if want := []string{"tcp 127.0.0.1:0"}; !slices.Equal(asked, want) {
		t.Errorf("listened on %q, want %q", asked, want)
	}

	path := filepath.Join(dir, "app.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]any
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"pid", "port", "key"} {
		if _, ok := keys[key]; !ok {
			t.Errorf("app.json has no %q: %s", key, data)
		}
	}
	if len(keys) != 3 {
		t.Errorf("app.json = %s", data)
	}
	if runtime.GOOS != "windows" { // windows has no such modes
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("app.json mode %o, want 600", got)
		}
	}
	in := readInstance(t, dir)
	if in.PID != os.Getpid() || in.Port <= 0 || len(in.Key) != 64 {
		t.Errorf("app.json = %s", data)
	}
	if want := fmt.Sprintf("http://127.0.0.1:%d/?k=%s", in.Port, in.Key); url != want {
		t.Errorf("opened %q, want %q", url, want)
	}

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	get := func(url string) (int, string) {
		t.Helper()
		res, err := client.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(body)
	}
	if status, doc := get(url); status != http.StatusOK || !strings.Contains(doc, "v-test") {
		t.Errorf("GET the opened url: %d\n%s", status, doc)
	}

	// a closed tab ends its stream and not the seat
	events := func() io.ReadCloser {
		t.Helper()
		res, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/events", in.Port))
		if err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(res.Body).ReadString('\n'); err != nil || line != "event: hello\n" {
			t.Fatalf("events: %d %q %v", res.StatusCode, line, err)
		}
		return res.Body
	}
	if err := events().Close(); err != nil {
		t.Fatal(err)
	}
	if status, _ := get(fmt.Sprintf("http://127.0.0.1:%d/", in.Port)); status != http.StatusOK {
		t.Errorf("GET / after a tab closed: %d", status)
	}

	// an open tab doesn't hold up the stop
	open := events()
	defer func() { _ = open.Close() }()
	began := time.Now()
	stop()
	// a stream left running would hold Shutdown for all of shutdownTimeout
	if took := time.Since(began); took >= shutdownTimeout {
		t.Errorf("stopping took %v with an event stream open", took)
	}
	// app.json, mcp.json and brief.md stay until the next seat rewrites them,
	// with no temporary file beside any
	for sub, want := range map[string][]string{".": {"app.json", "claude"}, "claude": {"brief.md", "mcp.json"}} {
		entries, err := os.ReadDir(filepath.Join(dir, sub))
		if err != nil {
			t.Fatal(err)
		}
		var left []string
		for _, e := range entries {
			left = append(left, e.Name())
		}
		if !slices.Equal(left, want) {
			t.Errorf("left in %s of the state dir: %q, want %q", sub, left, want)
		}
	}
}

func TestMCPConfig(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "claude", "mcp.json")
	var logged strings.Builder
	var bearers []string
	for range 2 {
		called := make(chan string, 1)
		_, stop := seatUp(t, Options{
			StateDir: dir,
			Log:      log.New(&logged, "", 0),
			Call: func(_ context.Context, tool string, _ json.RawMessage) (string, error) {
				called <- tool
				return "nothing open", nil
			},
		})
		in := readInstance(t, dir)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			MCPServers map[string]mcpServer `json:"mcpServers"`
		}
		if err := json.Unmarshal(data, &config); err != nil {
			t.Fatal(err)
		}
		auth := config.MCPServers["veganizer"].Headers["Authorization"]
		bearer, ok := strings.CutPrefix(auth, "Bearer ")
		if raw, err := hex.DecodeString(bearer); !ok || err != nil || len(raw) != 32 || bearer == in.Key {
			t.Fatalf("Authorization = %q, want a bearer of its own, 32 bytes in hex", auth)
		}
		url := fmt.Sprintf("http://127.0.0.1:%d/mcp", in.Port)
		want := `{"mcpServers":{"veganizer":{"type":"http","url":"` + url +
			`","headers":{"Authorization":"Bearer ` + bearer + `"}}}}`
		if string(data) != want {
			t.Errorf("mcp.json = %s, want %s", data, want)
		}
		if runtime.GOOS != "windows" { // windows has no such modes
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("mcp.json mode %o, want 600", got)
			}
		}

		// what the file says gets a client to the room
		cs, err := mcpConnect(t, url, auth, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "inbox"})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case tool := <-called:
			if tool != "inbox" {
				t.Errorf("the room was asked for %q", tool)
			}
		default:
			t.Error("the room was never called")
		}
		if err := cs.Close(); err != nil {
			t.Log(err) // the stop below ends whatever is left
		}
		stop()

		// the next start replaces the file, however it was left
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		bearers = append(bearers, bearer)
	}
	if bearers[0] == bearers[1] {
		t.Error("the second start kept the bearer")
	}
	for _, bearer := range bearers {
		if strings.Contains(logged.String(), bearer) {
			t.Errorf("the bearer is in the log:\n%s", logged.String())
		}
	}
	if !strings.Contains(logged.String(), "serving on") {
		t.Errorf("nothing was logged:\n%s", logged.String())
	}
}

func TestSecondStart(t *testing.T) {
	dir := t.TempDir()
	first, _ := seatUp(t, Options{StateDir: dir})
	before := readInstance(t, dir)

	var opened []string
	listens := 0
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Options{
		StateDir: dir,
		Open: func(url string) error {
			opened = append(opened, url)
			return nil
		},
		Listen: func(string, string) (net.Listener, error) {
			listens++
			return nil, errors.New("a second seat must not listen")
		},
	})
	if err != nil {
		t.Errorf("second Run = %v", err)
	}
	if listens != 0 {
		t.Errorf("listened %d times", listens)
	}
	if want := []string{first}; !slices.Equal(opened, want) {
		t.Errorf("opened %q, want %q", opened, want)
	}
	if after := readInstance(t, dir); after != before {
		t.Errorf("app.json went from %+v to %+v", before, after)
	}
}

func TestStaleStart(t *testing.T) {
	const deadPID = 0x7ffffff0

	// a port where something else says it is another pid
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"app":"veganizer","pid":1}`)
	}))
	defer other.Close()
	taken := other.Listener.Addr().(*net.TCPAddr).Port
	// a port nothing answers on, picked while the one above is held
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	quiet := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	left := func(port int) string {
		return fmt.Sprintf(`{"pid":%d,"port":%d,"key":"old"}`, deadPID, port)
	}
	at := func(port int) string { return fmt.Sprintf("tcp 127.0.0.1:%d", port) }
	for name, tc := range map[string]struct {
		left  string
		asked []string // of Listen
		kept  bool     // the new seat has the old port and key
	}{
		"dead pid, nothing answering": {left(quiet), []string{at(quiet)}, true},
		"another pid answers":         {left(taken), []string{at(taken), at(0)}, false},
		"no port":                     {left(0), []string{at(0)}, false},
		"not json":                    {`{"pid":`, []string{at(0)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "app.json"), []byte(tc.left), 0o600); err != nil {
				t.Fatal(err)
			}
			var asked []string
			url, _ := seatUp(t, Options{StateDir: dir, Listen: countingListen(&asked)})
			if !slices.Equal(asked, tc.asked) {
				t.Errorf("listened on %q, want %q", asked, tc.asked)
			}
			in := readInstance(t, dir)
			if in.PID != os.Getpid() {
				t.Errorf("app.json = %+v, want this pid", in)
			}
			if tc.kept {
				if in.Port != quiet || in.Key != "old" {
					t.Errorf("app.json = %+v, want port %d and the old key", in, quiet)
				}
			} else if in.Port == taken || in.Key == "old" || len(in.Key) != 64 {
				t.Errorf("app.json = %+v, want another port and a new key", in)
			}
			if url != in.url() {
				t.Errorf("opened %q, want %q", url, in.url())
			}
			config, err := os.ReadFile(filepath.Join(dir, "claude", "mcp.json"))
			if err != nil {
				t.Fatal(err)
			}
			if want := fmt.Sprintf(`"url":"http://127.0.0.1:%d/mcp"`, in.Port); !strings.Contains(string(config), want) {
				t.Errorf("mcp.json = %s, want %s", config, want)
			}
		})
	}
}

func TestStartAfterStop(t *testing.T) {
	dir := t.TempDir()
	_, stop := seatUp(t, Options{StateDir: dir})
	first := readInstance(t, dir)
	stop() // cancels Run's ctx: a clean stop

	if got, want := readInstance(t, dir), (instance{Port: first.Port, Key: first.Key}); got != want {
		t.Errorf("app.json after the stop = %+v, want %+v", got, want)
	}
	if runtime.GOOS != "windows" { // windows has no such modes
		info, err := os.Stat(filepath.Join(dir, "app.json"))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Errorf("app.json mode %o, want 600", got)
		}
	}

	var asked []string
	url, _ := seatUp(t, Options{StateDir: dir, Listen: countingListen(&asked)})
	if want := []string{fmt.Sprintf("tcp 127.0.0.1:%d", first.Port)}; !slices.Equal(asked, want) {
		t.Errorf("listened on %q, want %q", asked, want)
	}
	if got := readInstance(t, dir); got != first { // this process again, so the pid too
		t.Errorf("app.json = %+v, want %+v", got, first)
	}
	if url != first.url() {
		t.Errorf("opened %q, want %q", url, first.url())
	}
}

// The settings' quit is the same clean stop as a signal: claude's stdin is
// closed, the slack side ends, Run returns nil with its ctx still live, and
// app.json stays for the next start.
func TestQuit(t *testing.T) {
	// config.Load reads the real environment
	t.Setenv("VEGANIZER_BOT_TOKEN", "")
	t.Setenv("VEGANIZER_APP_TOKEN", "")
	record := filepath.Join(t.TempDir(), "record")
	t.Setenv("VGZ_FAKE_RECORD", record)
	dir, project := filepath.Join(t.TempDir(), "state"), t.TempDir()
	c := &chatSeat{config: filepath.Join(t.TempDir(), "seat.json")}
	c.moveTo(t, project)
	side := newFakeSide()

	opened := make(chan string, 1)
	ran := make(chan struct{})
	var runErr error
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		defer close(ran)
		runErr = Run(ctx, Options{
			StateDir: dir, SetUp: true, ConfigPath: c.config,
			Machine: &chatMachine{status: loggedInClaude}, Claude: chatHost{}, Slack: side.run,
			Open: func(url string) error {
				opened <- url
				return nil
			},
		})
	}()
	t.Cleanup(func() { // for a test that fails before the quit
		cancel()
		<-ran
	})
	var url string
	select {
	case url = <-opened:
	case <-ran:
		t.Fatalf("Run returned %v without opening the browser", runErr)
	case <-time.After(10 * time.Second):
		t.Fatal("the browser was never opened")
	}
	before := readInstance(t, dir)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c.client = &http.Client{Jar: jar, Timeout: 30 * time.Second}
	res, err := c.client.Get(url) // takes the cookie
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	c.base, _, _ = strings.Cut(url, "/?")
	c.frames = c.stream(t)
	side.started(t)
	c.claudeIs(t, "ready")
	c.runsIn(t, project) // claude is up and reading

	c.post(t, "/api/quit", `{}`, http.StatusNoContent)
	select {
	case <-ran:
	case <-time.After(20 * time.Second):
		t.Fatal("Run didn't return after the quit")
	}
	if runErr != nil || ctx.Err() != nil {
		t.Errorf("Run = %v with its ctx %v, want nil and live", runErr, ctx.Err())
	}
	side.stopped(t)
	// the fake says so once its stdin ends
	if want := "end " + realPath(t, project) + "\n"; !strings.Contains(readText(t, record), want) {
		t.Errorf("claude's stdin wasn't closed:\n%s", readText(t, record))
	}
	if got, want := readInstance(t, dir), (instance{Port: before.Port, Key: before.Key}); got != want {
		t.Errorf("app.json after the quit = %+v, want %+v", got, want)
	}
}

// A stopped seat's app.json has pid 0, which an answer with no pid would match.
func TestStoppedSeatIsNotRunning(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	defer other.Close()
	path := filepath.Join(t.TempDir(), "app.json")
	stopped := instance{Port: other.Listener.Addr().(*net.TCPAddr).Port, Key: "old"}
	if err := stopped.save(path); err != nil {
		t.Fatal(err)
	}
	if got, ok := running(t.Context(), http.DefaultClient, path); ok || got != stopped {
		t.Errorf("running = %+v, %v, want %+v, false", got, ok, stopped)
	}
}

func TestRunning(t *testing.T) {
	t.Run("a live seat", func(t *testing.T) {
		dir := t.TempDir()
		url, _ := seatUp(t, Options{StateDir: dir})
		if got, ok := Running(t.Context(), nil, dir); !ok || got != url {
			t.Errorf("Running = %q, %v, want %q, true", got, ok, url)
		}
	})
	t.Run("no app.json", func(t *testing.T) {
		if got, ok := Running(t.Context(), nil, t.TempDir()); ok || got != "" {
			t.Errorf("Running = %q, %v, want nothing", got, ok)
		}
	})
	t.Run("pid 0 on a port that answers", func(t *testing.T) {
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{}`)
		}))
		defer other.Close()
		dir := t.TempDir()
		stopped := instance{Port: other.Listener.Addr().(*net.TCPAddr).Port, Key: "old"}
		if err := stopped.save(filepath.Join(dir, "app.json")); err != nil {
			t.Fatal(err)
		}
		if got, ok := Running(t.Context(), nil, dir); ok || got != "" {
			t.Errorf("Running = %q, %v, want nothing", got, ok)
		}
	})
}

func TestStopLeavesALaterSeat(t *testing.T) {
	dir := t.TempDir()
	_, stop := seatUp(t, Options{StateDir: dir})
	later := instance{PID: os.Getpid() + 1, Port: 1, Key: "later"}
	if err := later.save(filepath.Join(dir, "app.json")); err != nil {
		t.Fatal(err)
	}
	stop()
	if got := readInstance(t, dir); got != later {
		t.Errorf("app.json = %+v, want %+v", got, later)
	}
}

func TestBrowserFails(t *testing.T) {
	dir := t.TempDir()
	broken := errors.New("no browser")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Options{StateDir: dir, Open: func(string) error { return broken }})
	if !errors.Is(err, broken) {
		t.Errorf("Run = %v, want %v", err, broken)
	}
	if in := readInstance(t, dir); in.PID != 0 {
		t.Errorf("app.json = %+v, want pid 0", in)
	}
}

func TestBrowserCommand(t *testing.T) {
	const url = "http://127.0.0.1:1/?k=a"
	for goos, want := range map[string][]string{
		"darwin":  {"open", url},
		"windows": {"rundll32", "url.dll,FileProtocolHandler", url},
		"linux":   {"xdg-open", url},
		"freebsd": {"xdg-open", url},
	} {
		if got := browserCommand(goos, url); !slices.Equal(got, want) {
			t.Errorf("browserCommand(%q) = %q, want %q", goos, got, want)
		}
	}
}
