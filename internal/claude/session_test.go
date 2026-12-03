package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"veganizer/internal/machine"
)

// fakeHost runs the test binary as claude; see TestHelperProcess.
type fakeHost struct {
	mode string // how the fake behaves
}

func (fakeHost) Find(name string) (machine.Exe, error) {
	if name != "claude" {
		return machine.Exe{}, fmt.Errorf("%s not found", name)
	}
	return machine.Exe{Path: os.Args[0], Argv: []string{os.Args[0], "-test.run=^TestHelperProcess$", "--"}}, nil
}

func (h fakeHost) ChildEnv() []string {
	return append(os.Environ(), "VGZ_FAKE_CLAUDE=1", "VGZ_FAKE_MARKER=from-child-env", "VGZ_FAKE_MODE="+h.mode)
}

// TestHelperProcess is not a test: it is the fake claude.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("VGZ_FAKE_CLAUDE") == "" {
		return
	}
	os.Exit(fakeClaude(os.Args[slices.Index(os.Args, "--")+1:], os.Getenv("VGZ_FAKE_MODE")))
}

func fakeClaude(args []string, mode string) int {
	switch {
	case slices.Equal(args, []string{"--help"}):
		switch mode {
		case "no-help":
			return 1
		case "old":
			fmt.Println("  --permission-prompt-tool <tool>")
		default:
			fmt.Println("  --permission-prompts <target>")
		}
		return 0
	case slices.Equal(args, []string{"--version"}):
		fmt.Println("2.1.0 (Claude Code)")
		return 0
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	fmt.Fprintf(os.Stderr, "cwd: %s\n", cwd)
	fmt.Fprintf(os.Stderr, "marker: %s\n", os.Getenv("VGZ_FAKE_MARKER"))
	if at := slices.Index(args, "--resume"); mode == "gone" && at >= 0 {
		fmt.Fprintf(os.Stderr, "No conversation found with session ID: %s\n", args[at+1])
		return 1
	}
	say := func(line any) {
		b, err := json.Marshal(line)
		if err != nil {
			panic(err)
		}
		fmt.Println(string(b))
	}
	type object = map[string]any
	fmt.Println("not json")
	say(object{"type": "system", "subtype": "init", "session_id": "sess-1", "model": "fake-model"})
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return 0 // stdin ended
		}
		fmt.Fprintf(os.Stderr, "stdin: %s", line)
		var turn userLine
		if err := json.Unmarshal(line, &turn); err != nil || len(turn.Message.Content) != 1 {
			fmt.Fprintln(os.Stderr, "not a user turn")
			return 2
		}
		text := turn.Message.Content[0].Text
		say(object{"type": "stream_event", "event": object{
			"type": "content_block_delta", "delta": object{"type": "text_delta", "text": text},
		}})
		say(object{"type": "assistant", "message": object{"content": []object{{"type": "text", "text": text}}}})
		say(object{"type": "result", "subtype": "success", "is_error": false, "result": text})
	}
}

// start starts the fake claude of d in dir.
func start(t *testing.T, d *Driver, dir string, o Options) *Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	s, err := d.Start(ctx, dir, o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// next is the next event of s.
func next(t *testing.T, s *Session) Event {
	t.Helper()
	select {
	case ev, ok := <-s.Events():
		if !ok {
			t.Fatalf("events closed; stderr %q", s.Stderr())
		}
		return ev
	case <-time.After(30 * time.Second):
		t.Fatalf("no event; stderr %q", s.Stderr())
	}
	return nil
}

// finish stops s, reads what is left and waits for it.
func finish(t *testing.T, s *Session) {
	t.Helper()
	if err := s.Stop(); err != nil {
		t.Errorf("Stop = %v", err)
	}
	for range s.Events() {
	}
	if err := s.Wait(); err != nil {
		t.Errorf("Wait = %v; stderr %q", err, s.Stderr())
	}
}

func TestSessionTurn(t *testing.T) {
	dir := t.TempDir()
	s := start(t, &Driver{Host: fakeHost{}}, dir, testOptions())
	const text = "why are refunds slow on friday?"
	if err := s.Send(text); err != nil {
		t.Fatal(err)
	}
	for _, want := range []Event{
		Init{SessionID: "sess-1", Model: "fake-model"},
		TextDelta{Text: text},
		AssistantText{Text: text},
		Result{Subtype: "success", Text: text},
	} {
		if got := next(t, s); !reflect.DeepEqual(got, want) {
			t.Fatalf("event = %#v, want %#v", got, want)
		}
	}
	if got := s.SessionID(); got != "sess-1" {
		t.Errorf("SessionID = %q", got)
	}
	if err := s.Interrupt(); !errors.Is(err, ErrInterruptOff) {
		t.Errorf("Interrupt = %v, want ErrInterruptOff", err)
	}

	if err := s.Stop(); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if err := s.Wait(); err != nil {
		t.Fatalf("Wait = %v; stderr %q", err, s.Stderr())
	}
	if ev, ok := <-s.Events(); ok {
		t.Errorf("event after the end: %#v", ev)
	}
	if err := s.Stop(); err != nil {
		t.Errorf("Stop again = %v", err)
	}
	if err := s.Send("too late"); err == nil {
		t.Error("Send after Stop did not fail")
	}

	var cwd string
	var stdin []string
	stderr := s.Stderr()
	for _, line := range stderr {
		if rest, ok := strings.CutPrefix(line, "cwd: "); ok {
			cwd = rest
		}
		if rest, ok := strings.CutPrefix(line, "stdin: "); ok {
			stdin = append(stdin, rest)
		}
	}
	// One line: the turn in the stream-json input shape claude code 2.1.332 reads,
	// and nothing from Interrupt.
	want := []string{`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"why are refunds slow on friday?"}]}}`}
	if !slices.Equal(stdin, want) {
		t.Errorf("stdin = %q\nwant %q", stdin, want)
	}
	if !slices.Contains(stderr, "marker: from-child-env") {
		t.Errorf("the child env is not the Host's: stderr %q", stderr)
	}
	wantDir, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if gotDir, err := os.Stat(cwd); err != nil || !os.SameFile(gotDir, wantDir) {
		t.Errorf("claude ran in %q, want %q", cwd, dir)
	}
}

func TestSessionLongLine(t *testing.T) {
	s := start(t, &Driver{Host: fakeHost{}}, t.TempDir(), testOptions())
	text := strings.Repeat("x", 600<<10) // longer than the stdout reader's buffer
	if err := s.Send(text); err != nil {
		t.Fatal(err)
	}
	next(t, s) // Init
	if got, ok := next(t, s).(TextDelta); !ok || got.Text != text {
		t.Errorf("TextDelta of %d bytes, ok %v; want %d bytes", len(got.Text), ok, len(text))
	}
	finish(t, s)
}

func TestStartWhenTheProbeWontRun(t *testing.T) {
	s := start(t, &Driver{Host: fakeHost{mode: "no-help"}}, t.TempDir(), testOptions())
	if got, ok := next(t, s).(Init); !ok {
		t.Errorf("first event = %#v, want Init", got)
	}
	finish(t, s)
}

func TestStartRefusesAnOldClaude(t *testing.T) {
	d := &Driver{Host: fakeHost{mode: "old"}}
	s, err := d.Start(context.Background(), t.TempDir(), testOptions())
	var old *TooOldError
	if s != nil || !errors.As(err, &old) || old.Version != "2.1.0" {
		t.Fatalf("Start = %v, %v; want a TooOldError for 2.1.0", s, err)
	}
	if want := "your claude is too old (v2.1.0), run `claude update`"; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
}

func TestProbeOncePerPath(t *testing.T) {
	d := &Driver{Host: fakeHost{}}
	finish(t, start(t, d, t.TempDir(), testOptions()))
	// Asked again, this claude would be refused.
	d.Host = fakeHost{mode: "old"}
	finish(t, start(t, d, t.TempDir(), testOptions()))
}

func TestResumeOfAGoneSession(t *testing.T) {
	o := testOptions()
	o.Resume = "sess-0"
	s := start(t, &Driver{Host: fakeHost{mode: "gone"}}, t.TempDir(), o)
	for ev := range s.Events() {
		t.Errorf("event %#v", ev)
	}
	var exit *exec.ExitError
	if err := s.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Errorf("Wait = %v, want exit status 1", err)
	}
	if !SessionGone(s.Stderr()) {
		t.Errorf("SessionGone = false; stderr %q", s.Stderr())
	}
}

func TestReadStdoutLastLineWithoutNewline(t *testing.T) {
	s := &Session{events: make(chan Event, 2)}
	s.readStdout(context.Background(), strings.NewReader(`{"type":"result","subtype":"success"}`))
	if got, want := <-s.events, (Result{Subtype: "success"}); !reflect.DeepEqual(got, want) {
		t.Errorf("event = %#v, want %#v", got, want)
	}
	if _, ok := <-s.events; ok {
		t.Error("events still open")
	}
}

func TestReadStdoutDropsEventsOnceCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &Session{events: make(chan Event)} // nobody takes them
	s.readStdout(ctx, strings.NewReader(`{"type":"system","subtype":"init","session_id":"sess-9"}`+"\n"))
	if got := s.SessionID(); got != "sess-9" {
		t.Errorf("SessionID = %q", got)
	}
}

func TestStderrKeepsTheLastLines(t *testing.T) {
	var b strings.Builder
	for i := range stderrLines + 10 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	b.WriteString(strings.Repeat("x", 2<<20) + "\nafter\n") // too long to scan
	r := strings.NewReader(b.String())
	s := &Session{}
	s.readStderr(r)
	got := s.Stderr()
	if len(got) != stderrLines || got[0] != "line 10" || got[len(got)-1] != fmt.Sprintf("line %d", stderrLines+9) {
		t.Errorf("kept %d lines: %q", len(got), got)
	}
	if r.Len() != 0 {
		t.Errorf("%d bytes left unread", r.Len())
	}
}
