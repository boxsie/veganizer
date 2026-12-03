//go:build !windows

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	launchExe = "/Applications/veganizer.app/Contents/MacOS/veganizer"
	launchURL = "http://127.0.0.1:1234/?k=abc"
)

// fakeLaunch is a launcher on a machine that only notes what it is asked, with a
// clock that moves when the launcher sleeps.
type fakeLaunch struct {
	launcher
	began, clock   time.Time
	up             func() bool // whether a seat answers
	started        []*exec.Cmd
	opened, alerts []string
}

func newFakeLaunch(t *testing.T) *fakeLaunch {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	began := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	f := &fakeLaunch{began: began, clock: began, up: func() bool { return false }}
	f.launcher = launcher{
		exe:      launchExe,
		stateDir: dir,
		logPath:  filepath.Join(dir, "seat.log"),
		live: func(context.Context) (string, bool) {
			if f.up() {
				return launchURL, true
			}
			return "", false
		},
		start: func(cmd *exec.Cmd) error {
			f.started = append(f.started, cmd)
			return nil
		},
		open: func(url string) error {
			f.opened = append(f.opened, url)
			return nil
		},
		alert:   func(msg string) { f.alerts = append(f.alerts, msg) },
		now:     func() time.Time { return f.clock },
		sleep:   func(d time.Duration) { f.clock = f.clock.Add(d) },
		timeout: launchTimeout,
	}
	return f
}

// assertFailed checks that a launch that ended with code alerted once, naming the
// log, and that the log says why.
func (f *fakeLaunch) assertFailed(t *testing.T, code int, why string) {
	t.Helper()
	if code == 0 {
		t.Error("exit code 0")
	}
	if len(f.alerts) != 1 || !strings.Contains(f.alerts[0], f.logPath) || strings.Contains(f.alerts[0], "\n") {
		t.Errorf("alerts = %q, want one line naming %s", f.alerts, f.logPath)
	}
	if got, err := os.ReadFile(f.logPath); err != nil || !strings.Contains(string(got), why) {
		t.Errorf("log = %q, %v, want %q in it", got, err, why)
	}
}

func TestLaunchRunningSeat(t *testing.T) {
	f := newFakeLaunch(t)
	f.up = func() bool { return true }
	if code := f.run(t.Context()); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if want := []string{launchURL}; !slices.Equal(f.opened, want) {
		t.Errorf("opened %q, want %q", f.opened, want)
	}
	if len(f.started) != 0 || len(f.alerts) != 0 {
		t.Errorf("started %v, alerts %q", f.started, f.alerts)
	}
}

func TestLaunchStartsASeat(t *testing.T) {
	f := newFakeLaunch(t)
	looks := 0 // since the start
	f.up = func() bool {
		if len(f.started) == 0 {
			return false
		}
		looks++
		return looks > 3
	}
	if code := f.run(t.Context()); code != 0 {
		t.Errorf("exit code %d, want 0", code)
	}
	if want := []string{launchURL}; !slices.Equal(f.opened, want) {
		t.Errorf("opened %q, want %q", f.opened, want)
	}
	if len(f.alerts) != 0 {
		t.Errorf("alerts = %q", f.alerts)
	}
	if len(f.started) != 1 {
		t.Fatalf("started %d seats, want 1", len(f.started))
	}
	cmd := f.started[0]
	if cmd.Path != launchExe {
		t.Errorf("path = %q, want %q", cmd.Path, launchExe)
	}
	if want := []string{launchExe, "app", "--serve"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("args = %q, want %q", cmd.Args, want)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		t.Errorf("SysProcAttr = %+v, want Setsid", cmd.SysProcAttr)
	}
	if cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil || cmd.ExtraFiles != nil {
		t.Errorf("the seat inherits %v, %v, %v, %v", cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.ExtraFiles)
	}
}

func TestLaunchNoAnswer(t *testing.T) {
	f := newFakeLaunch(t)
	code := f.run(t.Context())
	f.assertFailed(t, code, "no answer")
	if len(f.started) != 1 || len(f.opened) != 0 {
		t.Errorf("started %d seats, opened %q", len(f.started), f.opened)
	}
	// it gives up after 10s, within one wait of it
	if waited := f.clock.Sub(f.began); waited < 10*time.Second || waited > 10*time.Second+launchPoll {
		t.Errorf("gave up after %v, want 10s", waited)
	}
}

func TestLaunchStartFails(t *testing.T) {
	f := newFakeLaunch(t)
	f.start = func(*exec.Cmd) error { return errors.New("no such program") }
	code := f.run(t.Context())
	f.assertFailed(t, code, "no such program")
	if len(f.opened) != 0 {
		t.Errorf("opened %q", f.opened)
	}
}

func TestLaunchBrowserFails(t *testing.T) {
	f := newFakeLaunch(t)
	f.up = func() bool { return true }
	f.open = func(string) error { return errors.New("no browser") }
	code := f.run(t.Context())
	f.assertFailed(t, code, "no browser")
}

func TestBareApp(t *testing.T) {
	appItself := reflect.ValueOf(runApp).Pointer()
	for goos, isApp := range map[string]bool{"darwin": false, "linux": true, "windows": true} {
		if got := reflect.ValueOf(bareApp(goos)).Pointer() == appItself; got != isApp {
			t.Errorf("bareApp(%q) is runApp: %v, want %v", goos, got, isApp)
		}
	}
	if reflect.ValueOf(bareApp("darwin")).Pointer() != reflect.ValueOf(runLauncher).Pointer() {
		t.Error("bareApp(darwin) is not the launcher")
	}
}

func TestAlertScript(t *testing.T) {
	got := alertScript(`see "a\b"`)
	if want := `display alert "veganizer" message "see \"a\\b\""`; got != want {
		t.Errorf("alertScript = %s, want %s", got, want)
	}
}
