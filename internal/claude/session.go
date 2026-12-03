package claude

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sync"
)

// stderrLines is how many of claude's last stderr lines a session keeps.
const stderrLines = 50

// interruptOn switches Interrupt on. It stays off until claude is shown to take
// the interrupt line.
var interruptOn = false

// ErrInterruptOff is Interrupt while it is switched off.
var ErrInterruptOff = errors.New("interrupting claude is switched off")

// Driver starts claude. Its zero value is ready once Host is set.
type Driver struct {
	Host Host

	mu     sync.Mutex
	probed map[string]error // what the probe said, by claude's path
}

// Session is one running claude.
type Session struct {
	stdin  io.WriteCloser
	events chan Event
	done   chan struct{} // closed once claude has ended and err is set
	err    error

	writing sync.Mutex // one line at a time on stdin

	mu        sync.Mutex
	sessionID string
	stderr    []string
}

// Start starts claude in the folder dir, fresh or resuming o.Resume; a session
// can be resumed only in the folder it was started in. claude is killed when ctx
// ends. A claude that is too old fails with a *TooOldError.
func (d *Driver) Start(ctx context.Context, dir string, o Options) (*Session, error) {
	exe, err := d.Host.Find("claude")
	if err != nil {
		return nil, err
	}
	env := d.Host.ChildEnv()
	if err := d.check(ctx, exe, env); err != nil {
		return nil, err
	}
	args, err := Argv(o)
	if err != nil {
		return nil, err
	}
	cmd, err := command(ctx, exe, args, dir, env)
	if err != nil {
		return nil, err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	// Not StdoutPipe and StderrPipe: with writers of our own, WaitDelay covers
	// the output too, so a child claude left behind can't hold the session open.
	stdout, stdoutW := io.Pipe()
	stderr, stderrW := io.Pipe()
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start claude: %w", err)
	}
	s := &Session{stdin: stdin, events: make(chan Event, 64), done: make(chan struct{})}
	var readers sync.WaitGroup
	readers.Go(func() { s.readStdout(ctx, stdout) })
	readers.Go(func() { s.readStderr(stderr) })
	go func() {
		err := cmd.Wait()
		// ErrWaitDelay means claude exited 0 and only a leftover child still
		// held its output open.
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
		// All claude wrote has been handed to the readers: let them end.
		_ = stdoutW.Close()
		_ = stderrW.Close()
		readers.Wait()
		s.err = err
		close(s.done)
	}()
	return s, nil
}

// readStdout sends the events of each line of r, of any length, and closes
// Events at the end. Once ctx has ended, events nobody takes are dropped.
func (s *Session) readStdout(ctx context.Context, r io.Reader) {
	defer close(s.events)
	br := bufio.NewReaderSize(r, 256<<10)
	for {
		// The last line may lack its newline, so decode before looking at err.
		line, err := br.ReadBytes('\n')
		for _, ev := range Decode(line) {
			if started, ok := ev.(Init); ok {
				s.mu.Lock()
				s.sessionID = started.SessionID
				s.mu.Unlock()
			}
			select {
			case s.events <- ev:
			case <-ctx.Done():
			}
		}
		if err != nil {
			return
		}
	}
}

// readStderr keeps the last lines of r.
func (s *Session) readStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		s.mu.Lock()
		if len(s.stderr) == stderrLines {
			s.stderr = slices.Delete(s.stderr, 0, 1)
		}
		s.stderr = append(s.stderr, sc.Text())
		s.mu.Unlock()
	}
	// A line too long to scan ends the loop. Read the rest anyway, so claude
	// never blocks on it.
	_, _ = io.Copy(io.Discard, r)
}

// userLine is a user turn on stdin.
type userLine struct {
	Type    string      `json:"type"`
	Message userMessage `json:"message"`
}

type userMessage struct {
	Role    string      `json:"role"`
	Content []textBlock `json:"content"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// controlLine is a request to claude itself on stdin.
type controlLine struct {
	Type      string         `json:"type"`
	RequestID string         `json:"request_id"`
	Request   controlRequest `json:"request"`
}

type controlRequest struct {
	Subtype string `json:"subtype"`
}

// Send writes a user turn. The turn is over at the next Result.
func (s *Session) Send(text string) error {
	return s.write(userLine{
		Type:    "user",
		Message: userMessage{Role: "user", Content: []textBlock{{Type: "text", Text: text}}},
	})
}

// Interrupt asks claude to end the current turn. It is switched off: it writes
// nothing and returns ErrInterruptOff, so use Stop.
func (s *Session) Interrupt() error {
	if !interruptOn {
		return ErrInterruptOff
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return err
	}
	return s.write(controlLine{
		Type:      "control_request",
		RequestID: "vgz-int-" + hex.EncodeToString(id[:]),
		Request:   controlRequest{Subtype: "interrupt"},
	})
}

// write puts v on stdin as one line of json.
func (s *Session) write(v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.writing.Lock()
	defer s.writing.Unlock()
	_, err = s.stdin.Write(append(line, '\n'))
	return err
}

// Events are what claude says, in order. It closes when claude's output ends.
// Keep reading it until then: output still unread waitDelay after claude has
// exited can be lost.
func (s *Session) Events() <-chan Event { return s.events }

// SessionID is the session to resume later; empty until claude has named it.
func (s *Session) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// Stderr is the last lines claude wrote to stderr.
func (s *Session) Stderr() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.stderr)
}

// Stop ends the session by closing claude's stdin: claude exits, and a later
// Start can resume its SessionID. It is safe to call again.
func (s *Session) Stop() error {
	// os.ErrClosed: stopped before, or claude has already ended.
	if err := s.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	return nil
}

// Wait waits for claude to end, and fails if it did not exit 0. It can't return
// while Events is left unread, unless Start's ctx has ended.
func (s *Session) Wait() error {
	<-s.done
	return s.err
}
