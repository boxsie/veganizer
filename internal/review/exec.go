package review

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// waitDelay is how long Run still waits for a command's output once it was
// killed or has exited, so a child it left behind can't hang the review.
// Provisional.
const waitDelay = 5 * time.Second

// Cmd is one external command.
type Cmd struct {
	Name string
	Args []string
	Dir  string // the seat's own working directory when empty
}

// Runner finds and runs external commands; tests fake it.
type Runner interface {
	LookPath(name string) (string, error)
	// Run runs c until it ends or ctx is done, and returns its stdout.
	Run(ctx context.Context, c Cmd) ([]byte, error)
}

// OSRunner runs real commands.
type OSRunner struct{}

// LookPath finds name on PATH.
func (OSRunner) LookPath(name string) (string, error) { return exec.LookPath(name) }

// Run runs c; a failure carries what the command wrote to stderr.
func (OSRunner) Run(ctx context.Context, c Cmd) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = waitDelay
	err := cmd.Run()
	// ErrWaitDelay means the command succeeded and only a leftover child still
	// held its output open.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return stdout.Bytes(), err
}
