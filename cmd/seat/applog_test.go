package main

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// writeLog writes line to l and fails the test unless all of it went in.
func writeLog(t *testing.T, l *rotatingLog, line string) {
	t.Helper()
	if n, err := l.Write([]byte(line)); err != nil || n != len(line) {
		t.Fatalf("write %q: %d, %v", line, n, err)
	}
}

// openTestLog opens a log that is closed when the test ends.
func openTestLog(t *testing.T, path string, max int64) *rotatingLog {
	t.Helper()
	l, err := openLog(path, max)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	return l
}

func TestLogMax(t *testing.T) {
	if logMax != 5*1024*1024 {
		t.Errorf("logMax = %d, want 5 MB", logMax)
	}
}

// The windows program and the mac app have no terminal.
func TestLogsToFile(t *testing.T) {
	for goos, want := range map[string]bool{"darwin": true, "windows": true, "linux": false} {
		if got := logsToFile(goos); got != want {
			t.Errorf("logsToFile(%q) = %v, want %v", goos, got, want)
		}
	}
}

func TestOpenLogMakesTheFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "veganizer", "state")
	path := filepath.Join(dir, "seat.log")
	l := openTestLog(t, path, 100)

	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	// a windows host has no such mode bits
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Errorf("folder mode = %v", info.Mode())
	}
	for _, step := range []struct{ line, want string }{
		{"one\n", "one\n"},
		{"two\n", "one\ntwo\n"},
	} {
		writeLog(t, l, step.line)
		want := map[string]string{path: step.want}
		if got := files(t, dir); !maps.Equal(got, want) {
			t.Errorf("files = %q, want %q", got, want)
		}
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v", info.Mode())
	}
}

func TestLogRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seat.log")
	l := openTestLog(t, path, 10)

	for _, step := range []struct {
		line, now, before string
	}{
		{"aaaa\n", "aaaa\n", ""},
		{"bbbb\n", "aaaa\nbbbb\n", ""}, // exactly the cap stays
		{"cc\n", "cc\n", "aaaa\nbbbb\n"},
		{"dddddd\n", "cc\ndddddd\n", "aaaa\nbbbb\n"},
		{"e\n", "e\n", "cc\ndddddd\n"}, // replaces the older .1
		{"longer than the cap\n", "longer than the cap\n", "e\n"},
	} {
		writeLog(t, l, step.line)
		want := map[string]string{path: step.now}
		if step.before != "" {
			want[path+".1"] = step.before
		}
		if got := files(t, dir); !maps.Equal(got, want) {
			t.Fatalf("after %q: files = %q, want %q", step.line, got, want)
		}
	}
}

func TestLogCountsWhatIsThere(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seat.log")
	first, err := openLog(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	writeLog(t, first, "12345678\n")
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	l := openTestLog(t, path, 10)
	writeLog(t, l, "ab\n")
	want := map[string]string{path: "ab\n", path + ".1": "12345678\n"}
	if got := files(t, dir); !maps.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
}

// A directory with something in it stands for a .1 that can't be replaced.
func TestLogKeepsWritingWhenItCannotRotate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "seat.log")
	held := filepath.Join(path+".1", "held")
	writeFile(t, held, "stuck")
	l := openTestLog(t, path, 10)

	writeLog(t, l, "12345678\n")
	writeLog(t, l, "ab\n")
	want := map[string]string{path: "12345678\nab\n", held: "stuck"}
	if got := files(t, dir); !maps.Equal(got, want) {
		t.Errorf("files = %q, want %q", got, want)
	}
}

func TestOpenLogFails(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "state")
	writeFile(t, blocker, "a file, not a folder")
	if l, err := openLog(filepath.Join(blocker, "seat.log"), 10); err == nil {
		t.Errorf("opened %v under a file", l.path)
	}
}
