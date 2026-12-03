package machine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func write(t *testing.T, file string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

// gitRepo makes dir a repository whose .git folder last changed at changed.
func gitRepo(t *testing.T, dir string, changed time.Time) {
	t.Helper()
	git := filepath.Join(dir, ".git")
	if err := os.MkdirAll(git, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(git, changed, changed); err != nil {
		t.Fatal(err)
	}
}

func TestGitFolders(t *testing.T) {
	home := t.TempDir()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	at := func(rel string) string { return filepath.Join(home, filepath.FromSlash(rel)) }
	ago := func(hours int) time.Time { return now.Add(-time.Duration(hours) * time.Hour) }

	// Home is never listed, though it is searched.
	gitRepo(t, home, now)
	// Plain files sorting before folders mustn't end the search of their folder.
	write(t, at("0.txt"))
	write(t, at("b/0.txt"))
	gitRepo(t, at("a"), ago(3))
	gitRepo(t, at("b/two"), ago(2))
	gitRepo(t, at("c/deep/three"), ago(1))
	// A worktree has a .git file.
	write(t, at("work/tree/.git"))
	if err := os.Chtimes(at("work/tree/.git"), ago(4), ago(4)); err != nil {
		t.Fatal(err)
	}
	// All newer than the ones wanted, so listing any would show.
	for _, left := range []string{
		"d/e/f/four", // too deep
		"a/nested",   // inside a repository
		"Library/x",
		"AppData/x",
		"node_modules/x",
		"vendor/x",
		".cache/x",
		".hidden/x",
		".dotfiles",
		"b/vendor",
		"c/deep/node_modules",
	} {
		gitRepo(t, at(left), now)
	}

	want := []string{at("c/deep/three"), at("b/two"), at("a"), at("work/tree")}
	if got := GitFolders(home); !slices.Equal(got, want) {
		t.Errorf("GitFolders = %q\nwant %q", got, want)
	}
}

func TestGitFoldersNone(t *testing.T) {
	for _, home := range []string{t.TempDir(), filepath.Join(t.TempDir(), "missing")} {
		if got := GitFolders(home); len(got) != 0 {
			t.Errorf("GitFolders(%s) = %q", home, got)
		}
	}
}

func TestGitFoldersListsTheThirtyNewest(t *testing.T) {
	home := t.TempDir()
	start := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	var want []string // newest first
	// The walk goes by name, so it meets the oldest first.
	for i := range 40 {
		dir := filepath.Join(home, fmt.Sprintf("r%02d", i))
		gitRepo(t, dir, start.Add(time.Duration(i)*time.Hour))
		want = append(want, dir)
	}
	slices.Reverse(want)
	want = want[:30]
	if got := GitFolders(home); !slices.Equal(got, want) {
		t.Errorf("GitFolders = %q\nwant %q", got, want)
	}
}

func TestGitFoldersStopsAfterTwoSeconds(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"a", "b", "c"} {
		gitRepo(t, filepath.Join(home, name), time.Now())
	}
	// The clock is read to set the deadline, at home and at a; then it jumps.
	start, reads := time.Now(), 0
	clock := func() time.Time {
		reads++
		if reads > 3 {
			return start.Add(folderTime + time.Millisecond)
		}
		return start
	}
	want := []string{filepath.Join(home, "a")}
	if got := gitFolders(home, clock, folderCap, folderTime); !slices.Equal(got, want) {
		t.Errorf("gitFolders = %q, want %q", got, want)
	}
	if folderTime != 2*time.Second {
		t.Errorf("the search has %v, want 2s", folderTime)
	}
}
