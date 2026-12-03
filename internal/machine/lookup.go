package machine

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// shellTimeout is how long the login shell has to print its PATH.
const shellTimeout = 5 * time.Second

// Exe is a program that was found.
type Exe struct {
	Path string
	Argv []string // what to run, before the program's own arguments
}

// exeAt is the program at p. Windows starts a .cmd file through cmd.
func exeAt(p string) Exe {
	if strings.HasSuffix(strings.ToLower(p), ".cmd") {
		return Exe{Path: p, Argv: []string{"cmd", "/c", p}}
	}
	return Exe{Path: p, Argv: []string{p}}
}

// Find looks for name on the seat's own PATH, then on the login shell's PATH
// (not on windows), then in the places it is usually installed.
func (m *Machine) Find(name string) (Exe, error) {
	if p, err := m.lookPath(name); err == nil {
		return exeAt(p), nil
	}
	for _, dir := range m.shellDirs() {
		// A relative entry would mean whatever folder the seat is in.
		if !path.IsAbs(dir) {
			continue
		}
		if p := m.join(dir, name); m.runnable(p) {
			return exeAt(p), nil
		}
	}
	files := []string{name}
	if m.goos == "windows" {
		files = []string{name + ".exe", name + ".cmd"}
	}
	for _, dir := range m.spotDirs(name) {
		for _, file := range files {
			if p := m.join(dir, file); m.runnable(p) {
				return exeAt(p), nil
			}
		}
	}
	return Exe{}, fmt.Errorf("%s not found", name)
}

// PATH is the seat's own PATH with the login shell's entries and the usual
// install places added after it, each entry once.
func (m *Machine) PATH() string {
	sep := m.listSep()
	all := slices.Concat(strings.Split(m.getenv("PATH"), sep), m.shellDirs(), m.spotDirs("claude", "gh"))
	var dirs []string
	seen := map[string]bool{}
	for _, dir := range all {
		key := dir
		if m.goos == "windows" {
			key = strings.ToLower(dir)
		}
		if dir == "" || seen[key] {
			continue
		}
		seen[key] = true
		dirs = append(dirs, dir)
	}
	return strings.Join(dirs, sep)
}

// shellDirs are the entries of the login shell's PATH. The shell is asked once;
// there are none on windows, or when it can't be asked.
func (m *Machine) shellDirs() []string {
	if m.goos == "windows" {
		return nil
	}
	m.shellOnce.Do(m.readShellPATH)
	return strings.Split(m.shellPATH, ":")
}

func (m *Machine) readShellPATH() {
	shell := m.getenv("SHELL")
	if shell == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), shellTimeout)
	defer cancel()
	out, err := m.run.Run(ctx, Cmd{Name: shell, Args: []string{"-l", "-c", `printf %s "$PATH"`}})
	if err != nil {
		return
	}
	m.shellPATH = strings.TrimSpace(string(out))
}

// spotDirs are the places programs are installed to that a thin PATH misses. On
// windows each of names may also have its own folder under Programs.
func (m *Machine) spotDirs(names ...string) []string {
	var dirs []string
	if m.goos == "windows" {
		if profile := m.getenv("USERPROFILE"); profile != "" {
			dirs = append(dirs, m.join(profile, ".local", "bin"))
		}
		if local := m.getenv("LOCALAPPDATA"); local != "" {
			programs := m.join(local, "Programs")
			dirs = append(dirs, programs)
			for _, name := range names {
				dirs = append(dirs, m.join(programs, name))
			}
		}
		if roaming := m.getenv("APPDATA"); roaming != "" {
			dirs = append(dirs, m.join(roaming, "npm"))
		}
		return dirs
	}
	home := m.getenv("HOME")
	if home != "" {
		dirs = append(dirs, m.join(home, ".local", "bin"), m.join(home, ".claude", "local"))
	}
	dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin")
	if home != "" {
		// nvm usually sets its PATH in .zshrc or .bashrc, which the login shell
		// doesn't read.
		dirs = append(dirs, m.nvmDirs(home)...)
		dirs = append(dirs, m.join(home, ".volta", "bin"), m.join(home, ".bun", "bin"))
	}
	return dirs
}

// nvmDirs are the bin folders of the nodes nvm installed under home, the newest
// version first. Folders not named for a version come last; they, and equal
// versions, go by the time they last changed.
func (m *Machine) nvmDirs(home string) []string {
	root := m.join(home, ".nvm", "versions", "node")
	entries, err := m.readDir(root)
	if err != nil {
		return nil
	}
	type node struct {
		dir     string
		version []int
		changed time.Time
	}
	var nodes []node
	for _, entry := range entries {
		dir := m.join(root, entry.Name())
		info, err := m.stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		nodes = append(nodes, node{m.join(dir, "bin"), nodeVersion(entry.Name()), info.ModTime()})
	}
	slices.SortStableFunc(nodes, func(a, b node) int {
		if c := slices.Compare(b.version, a.version); c != 0 {
			return c
		}
		return b.changed.Compare(a.changed)
	})
	dirs := make([]string, len(nodes))
	for i, n := range nodes {
		dirs[i] = n.dir
	}
	return dirs
}

// nodeVersion is the numbers in a folder name such as v22.3.0, or nil when the
// name isn't a version.
func nodeVersion(name string) []int {
	var version []int
	for part := range strings.SplitSeq(strings.TrimPrefix(name, "v"), ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil
		}
		version = append(version, n)
	}
	return version
}

// runnable reports whether p is a file that can be run. Windows has no execute
// bit, so there any file counts.
func (m *Machine) runnable(p string) bool {
	info, err := m.stat(p)
	if err != nil || info.IsDir() {
		return false
	}
	return m.goos == "windows" || info.Mode()&0o111 != 0
}
