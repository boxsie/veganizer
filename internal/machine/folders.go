package machine

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// The limits of the search for git folders.
const (
	folderDepth = 3 // levels below home
	folderCap   = 30
	folderTime  = 2 * time.Second
)

// skippedDirs are not searched, and neither are dot-folders such as .cache.
var skippedDirs = []string{"Library", "AppData", "node_modules", "vendor"}

// GitFolders lists the folders with a .git up to three levels under home, the
// one whose .git changed last first, and at most the 30 newest of those it found.
// The search stops after two seconds, and passes over what it can't read.
func GitFolders(home string) []string {
	return gitFolders(home, time.Now, folderCap, folderTime)
}

func gitFolders(home string, now func() time.Time, limit int, budget time.Duration) []string {
	type repo struct {
		dir     string
		changed time.Time
	}
	var repos []repo
	deadline := now().Add(budget)
	// The walk function only ever skips, so there is no error to report.
	_ = filepath.WalkDir(home, func(dir string, d fs.DirEntry, err error) error {
		if now().After(deadline) {
			return fs.SkipAll
		}
		// SkipDir on a file would skip the rest of its folder.
		if d != nil && !d.IsDir() {
			return nil
		}
		if err != nil {
			return fs.SkipDir
		}
		if dir == home {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || slices.Contains(skippedDirs, d.Name()) {
			return fs.SkipDir
		}
		// A worktree or submodule has a .git file instead of a folder.
		if git, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			repos = append(repos, repo{dir, git.ModTime()})
			return fs.SkipDir
		}
		rel, err := filepath.Rel(home, dir)
		if err != nil || strings.Count(rel, string(filepath.Separator))+1 >= folderDepth {
			return fs.SkipDir
		}
		return nil
	})
	sort.SliceStable(repos, func(i, j int) bool { return repos[i].changed.After(repos[j].changed) })
	repos = repos[:min(len(repos), limit)]
	dirs := make([]string, len(repos))
	for i, r := range repos {
		dirs[i] = r.dir
	}
	return dirs
}
