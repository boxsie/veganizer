package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"
)

// installer is what `seat install` takes from the machine it runs on.
type installer struct {
	goos           string
	exe            string // the running binary
	getenv         func(string) string
	rename         func(from, to string) error
	stdout, stderr io.Writer
}

func runInstall(args []string) int {
	if len(args) > 0 {
		usage()
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "seat: install: %v\n", err)
		return 1
	}
	return installer{goos: runtime.GOOS, exe: exe, getenv: os.Getenv, rename: os.Rename,
		stdout: os.Stdout, stderr: os.Stderr}.run()
}

// run puts the running binary at the install path, unless it is already the file
// there, and says what to do next. It returns the exit code.
func (in installer) run() int {
	dest, err := in.target()
	if err == nil && !sameFile(in.exe, dest) {
		err = in.place(dest)
	}
	if err != nil {
		fmt.Fprintf(in.stderr, "seat: install: %v\n", err)
		return 1
	}
	in.report(dest)
	return 0
}

// target is where the seat is installed.
func (in installer) target() (string, error) {
	env, rest := "HOME", filepath.Join(".local", "bin", "seat")
	if in.goos == "windows" {
		env, rest = "LOCALAPPDATA", filepath.Join("Programs", "veganizer", "veganizer.exe")
	}
	root := in.getenv(env)
	if root == "" {
		return "", fmt.Errorf("%s is not set", env)
	}
	return filepath.Join(root, rest), nil
}

func sameFile(a, b string) bool {
	ai, aerr := os.Stat(a)
	bi, berr := os.Stat(b)
	return aerr == nil && berr == nil && os.SameFile(ai, bi)
}

// place copies the running binary to a temporary file beside dest and renames
// that into place, so a copy that fails leaves dest as it was.
func (in installer) place(dest string) error {
	src, err := os.Open(in.exe)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(dest)+".new-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // already gone once renamed

	_, err = io.Copy(tmp, src)
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return fmt.Errorf("copy to %s: %w", dest, err)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	if in.goos == "windows" {
		return in.swap(tmp.Name(), dest)
	}
	return in.rename(tmp.Name(), dest)
}

// swap moves tmp to dest on windows, where a running exe can't be overwritten but
// can be renamed: the old copy is moved aside first, and back if tmp can't take
// its place.
func (in installer) swap(tmp, dest string) error {
	removeLeftovers(dest)
	aside := ""
	if _, err := os.Lstat(dest); err == nil {
		aside = freeAside(dest)
		if err := in.rename(dest, aside); err != nil {
			return fmt.Errorf("move the old copy aside: %w", err)
		}
	}
	err := in.rename(tmp, dest)
	if err != nil && aside != "" {
		if back := in.rename(aside, dest); back != nil {
			return errors.Join(err, fmt.Errorf("the previous copy is left at %s: %w", aside, back))
		}
	}
	return err
}

// removeLeftovers deletes the copies earlier installs moved aside. One that is
// still running can't be deleted and stays for a later install.
func removeLeftovers(dest string) {
	dir := filepath.Dir(dest)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(dest)+".old") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// freeAside is the first of dest.old, dest.old1, … that no leftover holds.
func freeAside(dest string) string {
	name := dest + ".old"
	for i := 1; ; i++ {
		if _, err := os.Lstat(name); err != nil {
			return name
		}
		name = dest + ".old" + strconv.Itoa(i)
	}
}

// report prints where the seat is, whether its folder is on PATH and, last, what
// to do next. It changes no shell file; the user adds the PATH line.
func (in installer) report(dest string) {
	dir := filepath.Dir(dest)
	fmt.Fprintf(in.stdout, "installed: %s\n", dest)
	next := strings.TrimSuffix(filepath.Base(dest), ".exe") // as typed once on PATH
	if in.onPath(dir) {
		fmt.Fprintf(in.stdout, "%s is on PATH\n", dir)
	} else {
		how := "add this line to your shell's startup file"
		line := `export PATH="$HOME/.local/bin:$PATH"`
		if in.goos == "windows" {
			how = "to add it, run this line in PowerShell"
			line = "[Environment]::SetEnvironmentVariable('Path', " +
				"[Environment]::GetEnvironmentVariable('Path', 'User') + " + psQuote(";"+dir) + ", 'User')"
		}
		fmt.Fprintf(in.stdout, "%s is not on PATH; %s:\n  %s\n", dir, how, line)
		next = in.command(dest)
	}
	if in.goos == "windows" {
		// the release build is a GUI program: a command typed here would show nothing
		fmt.Fprint(in.stdout, "next:\n  open veganizer from the Start menu\n")
		return
	}
	// the bare command opens the app
	fmt.Fprintf(in.stdout, "next:\n  %s\n", next)
}

// onPath reports whether dir is one of PATH's folders. Windows ignores case.
func (in installer) onPath(dir string) bool {
	sep := ":"
	if in.goos == "windows" {
		sep = ";"
	}
	for _, entry := range strings.Split(in.getenv("PATH"), sep) {
		if in.goos == "windows" {
			if strings.EqualFold(filepath.Clean(strings.Trim(entry, `"`)), dir) {
				return true
			}
		} else if filepath.Clean(entry) == dir {
			return true
		}
	}
	return false
}

// command is path as typed at a prompt (PowerShell's on windows), quoted if it
// needs to be.
func (in installer) command(path string) string {
	plain := "/._-~"
	if in.goos == "windows" {
		plain += `\:`
	}
	quote := strings.ContainsFunc(path, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(plain, r)
	})
	switch {
	case !quote:
		return path
	case in.goos == "windows":
		return "& " + psQuote(path)
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

// psQuote is s as a PowerShell single-quoted string.
func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
