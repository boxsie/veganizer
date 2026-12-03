//go:build !windows

package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"veganizer/internal/app"
)

const (
	// launchTimeout is how long a seat the launcher starts has to answer.
	launchTimeout = 10 * time.Second
	// launchPoll is the wait between two looks for it. Provisional.
	launchPoll = 100 * time.Millisecond
)

// bareApp is what bare `seat`, or a double-click, does on goos. A mac app that
// is already running gets no second process from a double-click, so there the
// program started with no arguments only gets the page open and ends.
func bareApp(goos string) func(context.Context) int {
	if goos == "darwin" {
		return runLauncher
	}
	return runApp
}

// launcher is what the mac launcher takes from the machine it runs on.
type launcher struct {
	exe      string // the running binary
	stateDir string
	logPath  string

	live  func(context.Context) (url string, ok bool) // is there a seat that answers
	start func(*exec.Cmd) error                       // starts it and lets go of it
	open  func(url string) error                      // opens the browser
	alert func(msg string)                            // tells the person at the mac

	now     func() time.Time
	sleep   func(time.Duration)
	timeout time.Duration // for a started seat to answer
}

// runLauncher is bare `seat` on a mac. It returns the exit code.
func runLauncher(ctx context.Context) int {
	exe, err := os.Executable()
	// a seat.json that is no good is the seat's to log
	stateDir, _, _, cfgErr := appState()
	if stateDir == "" {
		log.Printf("seat: %v", cfgErr)
		showAlert("veganizer didn't start: " + cfgErr.Error()) // there is no log to name
		return 1
	}
	l := launcher{
		exe:      exe,
		stateDir: stateDir,
		logPath:  filepath.Join(stateDir, "seat.log"),
		start:    startDetached,
		open:     app.OpenBrowser,
		alert:    showAlert,
		now:      time.Now,
		sleep:    time.Sleep,
		timeout:  launchTimeout,
	}
	l.live = func(ctx context.Context) (string, bool) { return app.Running(ctx, nil, l.stateDir) }
	if err != nil {
		return l.fail("veganizer didn't start", err.Error())
	}
	return l.run(ctx)
}

// run opens the page of the seat that is running, starting one first if none is.
// It returns the exit code.
func (l launcher) run(ctx context.Context) int {
	if url, ok := l.live(ctx); ok {
		return l.show(url)
	}
	deadline := l.now().Add(l.timeout)
	if err := l.start(childCommand(l.exe)); err != nil {
		return l.fail("veganizer didn't start", err.Error())
	}
	// app.json may be an earlier seat's until the new one writes it, so each look
	// reads it again and asks whoever it names
	for {
		if url, ok := l.live(ctx); ok {
			return l.show(url)
		}
		if !l.now().Before(deadline) {
			return l.fail("veganizer didn't start", "no answer after "+l.timeout.String())
		}
		l.sleep(launchPoll)
	}
}

// show opens the browser at url.
func (l launcher) show(url string) int {
	if err := l.open(url); err != nil {
		return l.fail("veganizer couldn't open the browser", err.Error())
	}
	return 0
}

// fail puts what went wrong and why in the log, if it can, alerts with what went
// wrong and where the log is, and returns the exit code.
func (l launcher) fail(what, why string) int {
	if lw, err := openLog(l.logPath, logMax); err == nil {
		log.New(lw, "seat: ", log.LstdFlags).Printf("%s: %s", what, why)
		_ = lw.Close()
	}
	l.alert(what + "; see " + l.logPath)
	return 1
}

// childCommand is the seat that exe starts. It has a session of its own, so it
// outlives the launcher, and inherits no stdin, stdout or stderr: left nil, they
// are the null device.
func childCommand(exe string) *exec.Cmd {
	cmd := exec.Command(exe, "app", "--serve")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

// startDetached starts cmd and doesn't wait for it.
func startDetached(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release() // it has started, whatever this says
	return nil
}

// showAlert shows msg in a mac alert and waits for it to be dismissed. There is
// nowhere else to say that it couldn't be shown.
func showAlert(msg string) {
	_ = exec.Command("osascript", "-e", alertScript(msg)).Run()
}

// alertScript is the AppleScript that shows msg.
func alertScript(msg string) string {
	quoted := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(msg)
	return `display alert "veganizer" message "` + quoted + `"`
}
