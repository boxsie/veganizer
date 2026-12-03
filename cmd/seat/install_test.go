package main

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var installOSes = []string{"windows", "darwin", "linux"}

// startMenuNext is how a windows install ends.
const startMenuNext = "next:\n  open veganizer from the Start menu\n"

// installHome is a temp home for one os value, and the installer that sees it.
type installHome struct {
	installer
	home, dest     string
	env            map[string]string
	stdout, stderr *strings.Builder
}

func newInstallHome(t *testing.T, goos string) *installHome {
	t.Helper()
	h := &installHome{home: t.TempDir(), stdout: &strings.Builder{}, stderr: &strings.Builder{}}
	local := filepath.Join(h.home, "AppData", "Local")
	h.env = map[string]string{"HOME": h.home, "LOCALAPPDATA": local, "PATH": ""}
	h.dest = filepath.Join(h.home, ".local", "bin", "seat")
	if goos == "windows" {
		h.dest = filepath.Join(local, "Programs", "veganizer", "veganizer.exe")
	}
	h.installer = installer{goos: goos, getenv: func(k string) string { return h.env[k] },
		rename: os.Rename, stdout: h.stdout, stderr: h.stderr}
	return h
}

// from makes the running binary a new file holding content.
func (h *installHome) from(t *testing.T, content string) {
	t.Helper()
	h.exe = filepath.Join(t.TempDir(), "download")
	writeFile(t, h.exe, content)
}

// install runs the install and returns what it printed.
func (h *installHome) install(t *testing.T) string {
	t.Helper()
	h.stdout.Reset()
	if code := h.run(); code != 0 {
		t.Fatalf("install exited %d: %s", code, h.stderr)
	}
	return h.stdout.String()
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// files is the content of every file under root, by path.
func files(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		out[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Each step compares every file under the home, so an edit to a shell file or to
// claude's config, or a stray temporary file, fails it.
func TestInstall(t *testing.T) {
	for _, goos := range installOSes {
		t.Run(goos, func(t *testing.T) {
			h := newInstallHome(t, goos)
			want := map[string]string{}
			for _, name := range []string{".profile", ".bashrc", ".zshrc", ".claude.json"} {
				path := filepath.Join(h.home, name)
				writeFile(t, path, "mine: "+name)
				want[path] = "mine: " + name
			}

			previous := ""
			for _, content := range []string{"first", "second", "third"} {
				h.from(t, content)
				out := h.install(t)
				if !strings.Contains(out, "installed: "+h.dest+"\n") {
					t.Errorf("%s: output lacks the path:\n%s", content, out)
				}
				want[h.dest] = content
				// Only windows keeps the old copy, and only the latest one.
				if goos == "windows" && previous != "" {
					want[h.dest+".old"] = previous
				}
				previous = content
				if got := files(t, h.home); !maps.Equal(got, want) {
					t.Fatalf("%s: files = %q, want %q", content, got, want)
				}
				info, err := os.Stat(h.dest)
				if err != nil {
					t.Fatal(err)
				}
				// a windows host has no such mode bits
				if runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
					t.Errorf("%s: mode = %v", content, info.Mode())
				}
			}
		})
	}
}

func TestInstallFromInstalledPath(t *testing.T) {
	for _, goos := range installOSes {
		t.Run(goos, func(t *testing.T) {
			h := newInstallHome(t, goos)
			writeFile(t, h.dest, "installed")
			writeFile(t, h.dest+".old", "leftover")
			before, err := os.Stat(h.dest)
			if err != nil {
				t.Fatal(err)
			}
			want := files(t, h.home)

			h.exe = h.dest
			out := h.install(t)
			after, err := os.Stat(h.dest)
			if err != nil {
				t.Fatal(err)
			}
			if !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
				t.Errorf("the installed file changed: %v then %v", before, after)
			}
			if got := files(t, h.home); !maps.Equal(got, want) {
				t.Errorf("files = %q, want %q", got, want)
			}
			// PATH is empty, so the next command is the installed path
			end := "\n  " + h.dest + "\n"
			if goos == "windows" {
				end = startMenuNext
			}
			if !strings.Contains(out, "installed: "+h.dest+"\n") || !strings.HasSuffix(out, end) {
				t.Errorf("output:\n%s", out)
			}
		})
	}
}

// A directory with something in it stands for a leftover windows won't delete.
func TestInstallIgnoresStuckLeftover(t *testing.T) {
	h := newInstallHome(t, "windows")
	writeFile(t, h.dest, "old")
	stuck := filepath.Join(h.dest+".old", "held")
	writeFile(t, stuck, "stuck")
	writeFile(t, h.dest+".old7", "removable")
	h.from(t, "new")
	h.install(t)
	want := map[string]string{h.dest: "new", stuck: "stuck", h.dest + ".old1": "old"}
	if got := files(t, h.home); !maps.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
}

// An earlier install called the program seat.exe. What it left stays as it was,
// through a first install and an upgrade.
func TestInstallLeavesSeatExe(t *testing.T) {
	h := newInstallHome(t, "windows")
	dir := filepath.Dir(h.dest)
	want := map[string]string{}
	for _, name := range []string{"seat.exe", "seat.exe.old", "seat.exe.new-x"} {
		path := filepath.Join(dir, name)
		writeFile(t, path, "earlier: "+name)
		want[path] = "earlier: " + name
	}
	for _, content := range []string{"new", "newer"} {
		h.from(t, content)
		h.install(t)
	}
	want[filepath.Join(dir, "veganizer.exe")] = "newer"
	want[filepath.Join(dir, "veganizer.exe.old")] = "new"
	if got := files(t, h.home); !maps.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
}

func TestInstallFailedCopy(t *testing.T) {
	for _, goos := range installOSes {
		for name, exe := range map[string]func(*testing.T) string{
			"no source": func(t *testing.T) string { return filepath.Join(t.TempDir(), "gone") },
			// a directory opens but can't be read, so the copy itself fails
			"unreadable source": func(t *testing.T) string { return t.TempDir() },
		} {
			t.Run(goos+"/"+name, func(t *testing.T) {
				h := newInstallHome(t, goos)
				writeFile(t, h.dest, "previous")
				h.exe = exe(t)
				if code := h.run(); code == 0 {
					t.Error("exit code 0")
				}
				if h.stderr.Len() == 0 || h.stdout.Len() != 0 {
					t.Errorf("stdout %q, stderr %q", h.stdout, h.stderr)
				}
				want := map[string]string{h.dest: "previous"}
				if got := files(t, h.home); !maps.Equal(got, want) {
					t.Errorf("files = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestInstallFailedRename(t *testing.T) {
	for _, goos := range installOSes {
		t.Run(goos, func(t *testing.T) {
			h := newInstallHome(t, goos)
			writeFile(t, h.dest, "previous")
			h.from(t, "new")
			h.rename = func(from, to string) error {
				if strings.Contains(from, ".new-") {
					return errors.New("refused")
				}
				return os.Rename(from, to)
			}
			if code := h.run(); code == 0 {
				t.Error("exit code 0")
			}
			want := map[string]string{h.dest: "previous"}
			if got := files(t, h.home); !maps.Equal(got, want) {
				t.Errorf("files = %q, want %q", got, want)
			}
		})
	}
}

func TestInstallPATH(t *testing.T) {
	for _, goos := range installOSes {
		t.Run(goos, func(t *testing.T) {
			h := newInstallHome(t, goos)
			h.from(t, "seat")
			dir := filepath.Dir(h.dest)
			sep, line := ":", `export PATH="$HOME/.local/bin:$PATH"`
			if goos == "windows" {
				sep, line = ";", "[Environment]::SetEnvironmentVariable('Path', "+
					"[Environment]::GetEnvironmentVariable('Path', 'User') + ';"+dir+"', 'User')"
			}

			h.env["PATH"] = "/usr/bin" + sep + dir + "-other"
			out := h.install(t)
			end := "\nnext:\n  " + h.dest + "\n"
			if goos == "windows" {
				end = "\n" + startMenuNext
			}
			if !strings.Contains(out, dir+" is not on PATH") || !strings.Contains(out, "\n  "+line+"\n") ||
				!strings.HasSuffix(out, end) {
				t.Errorf("off PATH:\n%s", out)
			}

			entry := dir + string(filepath.Separator)
			if goos == "windows" {
				entry = strings.ToUpper(entry)
			}
			h.env["PATH"] = "/usr/bin" + sep + entry
			out = h.install(t)
			end = "\nnext:\n  seat\n"
			if goos == "windows" {
				end = "\n" + startMenuNext
			}
			if !strings.Contains(out, dir+" is on PATH\n") || strings.Contains(out, line) ||
				!strings.HasSuffix(out, end) {
				t.Errorf("on PATH:\n%s", out)
			}
		})
	}
}

// The windows program has no console for a typed command to show in.
func TestInstallWindowsNextStep(t *testing.T) {
	for name, onPath := range map[string]bool{"on PATH": true, "off PATH": false} {
		t.Run(name, func(t *testing.T) {
			h := newInstallHome(t, "windows")
			h.from(t, "seat")
			if onPath {
				h.env["PATH"] = filepath.Dir(h.dest)
			}
			out := h.install(t)
			if got := strings.Contains(out, " is not on PATH"); got == onPath {
				t.Fatalf("not %s:\n%s", name, out)
			}
			if !strings.HasSuffix(out, "next:\n  open veganizer from the Start menu\n") ||
				strings.Contains(out, "veganizer setup") || strings.Contains(out, " setup\n") {
				t.Errorf("output:\n%s", out)
			}
		})
	}
}

func TestInstallQuotesNextCommand(t *testing.T) {
	for _, tc := range []struct{ goos, path, want string }{
		{"linux", "/home/a/.local/bin/seat", "/home/a/.local/bin/seat"},
		{"darwin", "/Users/a b's/.local/bin/seat", `'/Users/a b'\''s/.local/bin/seat'`},
		{"windows", `C:\Users\a\seat.exe`, `C:\Users\a\seat.exe`},
		{"windows", `C:\Users\a b's\seat.exe`, `& 'C:\Users\a b''s\seat.exe'`},
	} {
		if got := (installer{goos: tc.goos}).command(tc.path); got != tc.want {
			t.Errorf("%s %q: %q, want %q", tc.goos, tc.path, got, tc.want)
		}
	}
}

func TestInstallNeedsAHome(t *testing.T) {
	for _, goos := range installOSes {
		h := newInstallHome(t, goos)
		h.from(t, "seat")
		clear(h.env)
		if code := h.run(); code == 0 || !strings.Contains(h.stderr.String(), "is not set") {
			t.Errorf("%s: exit %d, stderr %q", goos, code, h.stderr)
		}
	}
}
