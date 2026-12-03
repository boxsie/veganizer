package app

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"veganizer/internal/channel"
	"veganizer/internal/claude"
	"veganizer/internal/config"
	"veganizer/internal/machine"
	"veganizer/internal/seatmcp"
)

const (
	// probeTimeout is how long a recorded seat has to answer before it counts as
	// gone. Provisional: one on the same machine answers in milliseconds.
	probeTimeout = time.Second

	// shutdownTimeout is how long open requests have to finish when the seat
	// stops. Provisional: the event streams end at once. A stream or an ask that
	// claude holds open on /mcp is cut off when it runs out.
	shutdownTimeout = 2 * time.Second
)

// Options is what Run needs.
type Options struct {
	StateDir string // where app.json and the claude folder go
	Version  string
	SetUp    bool                   // seat.json is saved
	Demo     bool                   // play the canned chat: no claude and no slack behind it
	Open     func(url string) error // opens the browser

	Call       channel.CallFunc    // runs claude's room tools; nil is the room the slack side plugs in
	Permission *seatmcp.Permission // decides claude's asks; nil is seatmcp.NewPermission()

	Listen func(network, addr string) (net.Listener, error) // nil is net.Listen
	Client *http.Client                                     // asks a recorded seat if it is alive; nil is http.DefaultClient
	Log    *log.Logger                                      // nil is silent

	SlackAPI string // slack's web api; empty is the real one, tests set it

	ConfigPath string          // seat.json: setup reads and saves it
	Machine    Machine         // what setup asks of this computer; nil is machine.New(Log)
	Folders    func() []string // the git folders setup offers; nil is those under home

	Claude claude.Host // how the chat finds and starts claude; nil is machine.New(Log)

	// Slack runs the slack side from seat.json, telling sink how it is, until ctx
	// is done. It is started once the seat is set up, and started again after a
	// save. nil is no slack side, and the demo has none.
	Slack func(ctx context.Context, sink SlackSink) error

	now func() time.Time // what "answered today" goes by; nil is time.Now, tests set it
}

// instance is app.json: how to find the running seat and get into it.
type instance struct {
	PID  int    `json:"pid"`
	Port int    `json:"port"`
	Key  string `json:"key"`
}

// url lets a browser in: it carries the key.
func (in instance) url() string {
	return fmt.Sprintf("http://127.0.0.1:%d/?k=%s", in.Port, in.Key)
}

// Run opens the browser at the seat that app.json names, if that one answers, and
// returns. Otherwise it is the seat, on the port and key of a leftover app.json
// if that port is free: it serves the page and claude's /mcp, records itself in
// app.json, writes claude/mcp.json and, outside the demo, claude/brief.md, opens
// the browser and blocks until ctx is done or the page's settings quit it,
// running the chat's claude and the room's meanwhile. The room's
// claude/room-mcp.json is written as it starts. app.json outlasts it, for the next
// start.
func Run(ctx context.Context, o Options) error {
	logger := o.Log
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	path := filepath.Join(o.StateDir, "app.json")
	last, ok := running(ctx, cmp.Or(o.Client, http.DefaultClient), path)
	if ok {
		logger.Printf("already running (pid %d): opening the browser", last.PID)
		if err := o.Open(last.url()); err != nil {
			return fmt.Errorf("app: open the browser: %w", err)
		}
		return nil
	}

	if err := os.MkdirAll(o.StateDir, 0o700); err != nil {
		return fmt.Errorf("app: make the state dir: %w", err)
	}
	bearer, err := newSecret()
	if err != nil {
		return fmt.Errorf("app: make the bearer: %w", err)
	}
	roomBearer, err := newSecret()
	if err != nil {
		return fmt.Errorf("app: make the room's bearer: %w", err)
	}
	listen := o.Listen
	if listen == nil {
		listen = net.Listen
	}
	ln, key, err := listenAfter(listen, last)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }() // already closed once served
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return fmt.Errorf("app: listening on %v, not a tcp port", ln.Addr())
	}
	in := instance{PID: os.Getpid(), Port: addr.Port, Key: key}
	if err := in.save(path); err != nil {
		return fmt.Errorf("app: write %s: %w", path, err)
	}
	defer forget(path, in.PID)
	mcpPath := filepath.Join(o.StateDir, "claude", "mcp.json")
	if err := saveMCPConfig(mcpPath, in.Port, bearer); err != nil {
		return fmt.Errorf("app: write %s: %w", mcpPath, err)
	}

	// the settings' quit ends the seat as a signal does: by ending ctx, and so by
	// the one stop below
	ctx, quit := context.WithCancel(ctx)
	defer quit()
	serving, stop := context.WithCancel(ctx)
	defer stop()
	permission := o.Permission
	if permission == nil {
		permission = seatmcp.NewPermission()
	}
	s := &server{
		key: in.Key, port: in.Port, pid: in.PID, version: o.Version, stop: serving.Done(),
		bearer: bearer, roomBearer: roomBearer,
		slackAPI: o.SlackAPI, log: logger, demo: o.Demo, feed: newFeed(),
		configPath: o.ConfigPath, machine: o.Machine, folders: o.Folders, serving: serving, quit: quit,
	}
	call := o.Call
	if call == nil {
		// s.chat is set before serving, and the demo has none
		call = func(ctx context.Context, tool string, args json.RawMessage) (string, error) {
			if s.chat == nil {
				return "", seatmcp.ErrNoRoom
			}
			return s.chat.roomCall(ctx, tool, args)
		}
	}
	s.mcp = seatmcp.Handler(seatmcp.NewServer(call, permission))
	if !o.Demo && o.Slack != nil {
		s.kick = make(chan struct{}, 1)
	}
	thisMachine := machine.New(logger)
	if s.machine == nil {
		s.machine = thisMachine
	}
	if s.folders == nil {
		s.folders = func() []string { return homeFolders(logger) }
	}
	s.setUp.Store(o.SetUp)
	if o.SetUp && o.ConfigPath != "" {
		if cfg, err := config.Load(o.ConfigPath); err != nil {
			logger.Printf("%v", err) // the strip does without the name
		} else {
			s.firstName.Store(&cfg.FirstName)
		}
	}
	if !o.Demo {
		host := o.Claude
		if host == nil {
			host = thisMachine
		}
		// before serving: it sets how permission decides
		if s.chat, err = newChat(serving, s, host, permission, o.StateDir); err != nil {
			return err
		}
		if o.now != nil {
			s.chat.now = o.now
		}
	}
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second, ErrorLog: logger}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	var slackSide sync.WaitGroup
	if s.kick != nil {
		slackSide.Go(func() { s.runSlack(serving, o.Slack, s.chat) })
	}
	defer func() {
		stop() // Shutdown waits for the event streams, which wait for this
		slackSide.Wait()
		if s.chat != nil {
			s.chat.close() // claude ends, and the asks it holds open on /mcp
		}
		wait, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(wait) // whatever is still open, Close ends
		_ = srv.Close()
		s.endWatches()
	}()

	// the key and the bearers stay out of the log
	logger.Printf("serving on 127.0.0.1:%d", in.Port)
	if err := o.Open(in.url()); err != nil {
		// a seat nobody can see is no use
		return fmt.Errorf("app: open the browser: %w", err)
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-failed:
		return fmt.Errorf("app: serve: %w", err)
	}
}

// homeFolders lists the git folders under this user's home.
func homeFolders(logger *log.Logger) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		logger.Printf("setup: %v", err)
		return nil
	}
	return machine.GitFolders(home)
}

// load reads app.json.
func load(path string) (instance, error) {
	var in instance
	data, err := os.ReadFile(path)
	if err != nil {
		return in, err
	}
	err = json.Unmarshal(data, &in)
	return in, err
}

// listenAfter listens for the seat that follows last and returns the key it is to
// have. It takes last's port and key, so that a tab last left open finds this seat
// and is still let in. If there was no last seat, or its port can't be had, the
// system picks the port and the key is new.
func listenAfter(listen func(network, addr string) (net.Listener, error), last instance) (net.Listener, string, error) {
	if last.Port > 0 { // port 0 would be any port, which gets a new key
		if ln, err := listen("tcp", fmt.Sprintf("127.0.0.1:%d", last.Port)); err == nil {
			return ln, last.Key, nil
		}
	}
	key, err := newSecret()
	if err != nil {
		return nil, "", fmt.Errorf("app: make the key: %w", err)
	}
	ln, err := listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", fmt.Errorf("app: listen: %w", err)
	}
	return ln, key, nil
}

// Running reports whether the seat that app.json in stateDir names answers, and
// if it does, the keyed url that lets a browser into it. A nil client is
// http.DefaultClient.
func Running(ctx context.Context, client *http.Client, stateDir string) (url string, ok bool) {
	in, ok := running(ctx, cmp.Or(client, http.DefaultClient), filepath.Join(stateDir, "app.json"))
	if !ok {
		return "", false
	}
	return in.url(), true
}

// running reads path and reports whether the seat it names answers: something on
// its port says it is that pid. It returns what the file records whether or not
// that one answers. A missing or broken file, or one with no key, names nobody:
// the instance is then zero.
func running(ctx context.Context, client *http.Client, path string) (instance, bool) {
	in, err := load(path)
	if err != nil || in.Key == "" {
		return instance{}, false
	}
	if in.PID == 0 {
		return in, false // a stopped seat; an answer with no pid would match it
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	url := fmt.Sprintf("http://127.0.0.1:%d/api/health", in.Port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return in, false
	}
	res, err := client.Do(req)
	if err != nil {
		return in, false
	}
	defer func() { _ = res.Body.Close() }()
	var h health
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&h) != nil ||
		h.PID != in.PID {
		return in, false
	}
	return in, true
}

// newSecret returns 32 random bytes in hex.
func newSecret() (string, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	return hex.EncodeToString(secret), nil
}

// save writes in to path, readable by this user only.
func (in instance) save(path string) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return writePrivate(path, data)
}

// mcpServer is one entry of claude's --mcp-config file.
type mcpServer struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

// saveMCPConfig writes the --mcp-config file that points claude at this seat. It
// holds the bearer, which is why it is a file and not an argument, and it is
// readable by this user only. Its directory is made if need be.
func saveMCPConfig(path string, port int, bearer string) error {
	data, err := json.Marshal(map[string]map[string]mcpServer{"mcpServers": {"veganizer": {
		Type:    "http",
		URL:     fmt.Sprintf("http://127.0.0.1:%d/mcp", port),
		Headers: map[string]string{"Authorization": "Bearer " + bearer},
	}}})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return writePrivate(path, data)
}

// writePrivate writes data to path, readable by this user only. A reader sees the
// old file or the new one, never half of one.
func writePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp") // 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // already gone once renamed
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// forget takes pid out of app.json if it still names pid: a later seat's stays
// as it is. The file stays, with pid 0 and the same port and key, so the next
// start can take both and a tab left open finds it.
func forget(path string, pid int) {
	if in, err := load(path); err == nil && in.PID == pid {
		in.PID = 0
		_ = in.save(path) // if this fails the old pid stays, and it answers nobody
	}
}
