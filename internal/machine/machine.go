// Package machine is what the seat asks of the computer it runs on: where claude
// and gh are, even when a double-clicked app starts with a thin PATH, whether
// they are logged in, the git folders under home and the OS folder picker.
package machine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"veganizer/internal/winexec"
)

// waitDelay is how long Run still waits for a command's output once it was
// killed or has exited, so a child it left behind can't hang the caller.
// Provisional.
const waitDelay = 5 * time.Second

// Cmd is one external command.
type Cmd struct {
	Name string
	Args []string
	Dir  string   // the seat's own working directory when empty
	Env  []string // the seat's own environment when nil
}

// Runner runs external commands; tests fake it.
type Runner interface {
	// Run runs c until it ends or ctx is done, and returns its stdout.
	Run(ctx context.Context, c Cmd) ([]byte, error)
}

// ExitError is a command that ran and did not exit 0.
type ExitError struct {
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	if e.Stderr == "" {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return fmt.Sprintf("exit status %d: %s", e.Code, e.Stderr)
}

// OSRunner runs real commands.
type OSRunner struct{}

// Run runs c; a command that exits non-zero fails with an *ExitError.
func (OSRunner) Run(ctx context.Context, c Cmd) ([]byte, error) {
	cmd, err := command(ctx, c)
	if err != nil {
		return nil, err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err = cmd.Run()
	// ErrWaitDelay means the command succeeded and only a leftover child still
	// held its output open.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = &ExitError{Code: exit.ExitCode(), Stderr: strings.TrimSpace(stderr.String())}
	}
	return stdout.Bytes(), err
}

// command is the child that runs c. A .cmd file, which an Exe starts as
// {cmd, /c, path}, gets winexec's cmd-safe command line.
func command(ctx context.Context, c Cmd) (*exec.Cmd, error) {
	argv := slices.Concat([]string{c.Name}, c.Args)
	n := 1 // how much of argv comes before the program's own arguments
	if len(argv) >= 3 && winexec.ThroughCmd(argv[:3]) {
		n = 3
	}
	cmd, err := winexec.Command(ctx, argv[:n], argv[n:])
	if err != nil {
		return nil, err
	}
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	cmd.WaitDelay = waitDelay
	return cmd, nil
}

// Machine is the computer the seat runs on. Its OS is a field, so tests cover
// every OS from any of them.
type Machine struct {
	goos     string
	getenv   func(string) string
	environ  func() []string
	lookPath func(string) (string, error)
	stat     func(string) (fs.FileInfo, error)
	readDir  func(string) ([]fs.DirEntry, error)
	run      Runner
	log      *log.Logger

	shellOnce sync.Once
	shellPATH string // the login shell's PATH, once shellOnce is done
}

// New is the real machine. A nil logger logs nothing.
func New(logger *log.Logger) *Machine {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &Machine{
		goos:     runtime.GOOS,
		getenv:   os.Getenv,
		environ:  os.Environ,
		lookPath: exec.LookPath,
		stat:     os.Stat,
		readDir:  os.ReadDir,
		run:      OSRunner{},
		log:      logger,
	}
}

// join joins path elements the way m's OS writes them.
func (m *Machine) join(elem ...string) string {
	if m.goos == "windows" {
		return strings.Join(elem, `\`)
	}
	return path.Join(elem...)
}

// listSep separates the entries of m's PATH.
func (m *Machine) listSep() string {
	if m.goos == "windows" {
		return ";"
	}
	return ":"
}
