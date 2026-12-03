package machine

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log"
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeRunner struct {
	calls  []Cmd
	limits []time.Duration           // how long each call had; 0 without a deadline
	answer func(Cmd) ([]byte, error) // nil answers nothing, successfully
}

func (r *fakeRunner) Run(ctx context.Context, c Cmd) ([]byte, error) {
	var limit time.Duration
	if deadline, ok := ctx.Deadline(); ok {
		limit = time.Until(deadline)
	}
	r.calls = append(r.calls, c)
	r.limits = append(r.limits, limit)
	if r.answer == nil {
		return nil, nil
	}
	return r.answer(c)
}

type fakeInfo struct {
	name    string
	mode    fs.FileMode
	changed time.Time
}

func (i fakeInfo) Name() string       { return i.name }
func (i fakeInfo) Size() int64        { return 0 }
func (i fakeInfo) Mode() fs.FileMode  { return i.mode }
func (i fakeInfo) ModTime() time.Time { return i.changed }
func (i fakeInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fakeInfo) Sys() any           { return nil }

// fake is a made-up computer.
type fake struct {
	goos    string
	env     map[string]string
	environ []string
	onPath  map[string]string      // what exec.LookPath finds
	files   map[string]fs.FileMode // what stat finds, with the folders above them
	changed map[string]time.Time   // when a file or folder last changed
	run     fakeRunner
	log     bytes.Buffer
}

func (f *fake) stat(p string) (fs.FileInfo, error) {
	info := fakeInfo{name: path.Base(p), changed: f.changed[p]}
	if mode, ok := f.files[p]; ok {
		info.mode = mode
		return info, nil
	}
	if _, err := f.readDir(p); err != nil {
		return nil, err
	}
	info.mode = fs.ModeDir | 0o755
	return info, nil
}

// readDir lists dir by name, as os.ReadDir does.
func (f *fake) readDir(dir string) ([]fs.DirEntry, error) {
	var names []string
	for p := range f.files {
		if rest, ok := strings.CutPrefix(p, dir+"/"); ok {
			name, _, _ := strings.Cut(rest, "/")
			names = append(names, name)
		}
	}
	if names == nil {
		return nil, fs.ErrNotExist
	}
	slices.Sort(names)
	var entries []fs.DirEntry
	for _, name := range slices.Compact(names) {
		info, err := f.stat(dir + "/" + name)
		if err != nil {
			return nil, err
		}
		entries = append(entries, fs.FileInfoToDirEntry(info))
	}
	return entries, nil
}

// newFake has nothing installed. Off windows its login shell adds
// /opt/tools/bin to the PATH.
func newFake(goos string) *fake {
	f := &fake{goos: goos, onPath: map[string]string{}, files: map[string]fs.FileMode{},
		changed: map[string]time.Time{}}
	if goos == "windows" {
		f.env = map[string]string{
			"PATH":         `C:\Windows;C:\tools`,
			"SHELL":        `C:\git\bin\bash.exe`, // set, and still never run
			"USERPROFILE":  `C:\Users\sam`,
			"LOCALAPPDATA": `C:\Users\sam\AppData\Local`,
			"APPDATA":      `C:\Users\sam\AppData\Roaming`,
		}
		return f
	}
	f.env = map[string]string{"PATH": "/usr/bin:/bin", "HOME": "/home/sam", "SHELL": "/bin/zsh"}
	f.run.answer = func(Cmd) ([]byte, error) { return []byte("/opt/tools/bin:/usr/bin"), nil }
	return f
}

func (f *fake) machine() *Machine {
	return &Machine{
		goos:    f.goos,
		getenv:  func(key string) string { return f.env[key] },
		environ: func() []string { return slices.Clone(f.environ) },
		lookPath: func(name string) (string, error) {
			if p, ok := f.onPath[name]; ok {
				return p, nil
			}
			return "", errors.New("not on PATH")
		},
		stat:    f.stat,
		readDir: f.readDir,
		run:     &f.run,
		log:     log.New(&f.log, "", 0),
	}
}

func direct(p string) Exe     { return Exe{Path: p, Argv: []string{p}} }
func throughCmd(p string) Exe { return Exe{Path: p, Argv: []string{"cmd", "/c", p}} }

func TestFindOrder(t *testing.T) {
	// In the order they win. The first is what exec.LookPath finds.
	unix := []Exe{
		direct("/somewhere/claude"),
		direct("/opt/tools/bin/claude"), // the login shell's PATH
		direct("/home/sam/.local/bin/claude"),
		direct("/home/sam/.claude/local/claude"),
		direct("/opt/homebrew/bin/claude"),
		direct("/usr/local/bin/claude"),
		direct("/home/sam/.nvm/versions/node/v22.3.0/bin/claude"),
		direct("/home/sam/.volta/bin/claude"),
		direct("/home/sam/.bun/bin/claude"),
	}
	windows := []Exe{
		direct(`C:\somewhere\claude.exe`),
		direct(`C:\Users\sam\.local\bin\claude.exe`),
		throughCmd(`C:\Users\sam\.local\bin\claude.cmd`),
		direct(`C:\Users\sam\AppData\Local\Programs\claude.exe`),
		throughCmd(`C:\Users\sam\AppData\Local\Programs\claude.cmd`),
		direct(`C:\Users\sam\AppData\Local\Programs\claude\claude.exe`),
		throughCmd(`C:\Users\sam\AppData\Local\Programs\claude\claude.cmd`),
		direct(`C:\Users\sam\AppData\Roaming\npm\claude.exe`),
		throughCmd(`C:\Users\sam\AppData\Roaming\npm\claude.cmd`),
	}
	for goos, spots := range map[string][]Exe{"darwin": unix, "linux": unix, "windows": windows} {
		find := func(t *testing.T, present []Exe, want Exe) {
			t.Helper()
			f := newFake(goos)
			for _, exe := range present {
				switch {
				case exe.Path == spots[0].Path:
					f.onPath["claude"] = exe.Path
				case goos == "windows":
					f.files[exe.Path] = 0o666
				default:
					f.files[exe.Path] = 0o755
				}
			}
			got, err := f.machine().Find("claude")
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("with %v: Find = %+v, %v; want %+v", present, got, err, want)
			}
			if goos == "windows" && len(f.run.calls) != 0 {
				t.Errorf("windows ran %+v", f.run.calls)
			}
		}
		t.Run(goos, func(t *testing.T) {
			for i, want := range spots {
				find(t, spots[i:i+1], want) // the only hit
				find(t, spots[i:], want)    // beats every later one
			}
		})
	}
}

func TestFindUnderNvmVoltaAndBun(t *testing.T) {
	const node = "/home/sam/.nvm/versions/node/"
	at := func(hour int) time.Time { return time.Date(2026, 11, 27, hour, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		name    string
		files   []string
		changed map[string]time.Time
		want    string
	}{
		{"the newer node", []string{node + "v20.1.0/bin/claude", node + "v22.3.0/bin/claude"},
			// The version decides, not the time.
			map[string]time.Time{node + "v20.1.0": at(2), node + "v22.3.0": at(1)},
			node + "v22.3.0/bin/claude"},
		{"versions compare as numbers",
			[]string{node + "v9.11.2/bin/claude", node + "v22.9.0/bin/claude", node + "v22.10.0/bin/claude"},
			nil, node + "v22.10.0/bin/claude"},
		{"a version beats another name", []string{node + "mine/bin/claude", node + "v8.0.0/bin/claude"},
			map[string]time.Time{node + "mine": at(2), node + "v8.0.0": at(1)},
			node + "v8.0.0/bin/claude"},
		{"other names go by time", []string{node + "a/bin/claude", node + "b/bin/claude"},
			map[string]time.Time{node + "a": at(1), node + "b": at(2)},
			node + "b/bin/claude"},
		{"an older node that has it", []string{node + "v20.1.0/bin/claude", node + "v22.3.0/bin/node"},
			nil, node + "v20.1.0/bin/claude"},
		{"nvm before volta", []string{"/home/sam/.volta/bin/claude", node + "v20.1.0/bin/claude"},
			nil, node + "v20.1.0/bin/claude"},
		{"volta before bun", []string{"/home/sam/.bun/bin/claude", "/home/sam/.volta/bin/claude"},
			nil, "/home/sam/.volta/bin/claude"},
		{"volta", []string{"/home/sam/.volta/bin/claude"}, nil, "/home/sam/.volta/bin/claude"},
		{"bun", []string{"/home/sam/.bun/bin/claude"}, nil, "/home/sam/.bun/bin/claude"},
	} {
		for _, goos := range []string{"darwin", "linux"} {
			t.Run(goos+"/"+tc.name, func(t *testing.T) {
				f := newFake(goos)
				for _, file := range tc.files {
					f.files[file] = 0o755
				}
				f.changed = tc.changed
				got, err := f.machine().Find("claude")
				if err != nil || !reflect.DeepEqual(got, direct(tc.want)) {
					t.Errorf("Find = %+v, %v; want %s", got, err, tc.want)
				}
				if len(f.run.calls) != 1 || slices.Contains(f.run.calls[0].Args, "-i") {
					t.Errorf("ran %+v, want one login shell without -i", f.run.calls)
				}
			})
		}
	}
}

func TestPATHHasTheNodesNewestFirst(t *testing.T) {
	f := newFake("linux")
	delete(f.env, "SHELL")
	f.files["/home/sam/.nvm/versions/node/v20.1.0/bin/node"] = 0o755
	f.files["/home/sam/.nvm/versions/node/v22.3.0/bin/node"] = 0o755
	f.files["/home/sam/.nvm/versions/node/.DS_Store"] = 0o644 // not a folder
	want := "/usr/bin:/bin:/home/sam/.local/bin:/home/sam/.claude/local:/opt/homebrew/bin:/usr/local/bin:" +
		"/home/sam/.nvm/versions/node/v22.3.0/bin:/home/sam/.nvm/versions/node/v20.1.0/bin:" +
		"/home/sam/.volta/bin:/home/sam/.bun/bin"
	if got := f.machine().PATH(); got != want {
		t.Errorf("PATH = %q, want %q", got, want)
	}
}

func TestFindCmdInAnyCase(t *testing.T) {
	f := newFake("windows")
	f.onPath["claude"] = `C:\tools\CLAUDE.CMD`
	got, err := f.machine().Find("claude")
	want := []string{"cmd", "/c", `C:\tools\CLAUDE.CMD`}
	if err != nil || !slices.Equal(got.Argv, want) {
		t.Errorf("Find = %+v, %v; want argv %q", got, err, want)
	}
}

func TestFindNothing(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			got, err := newFake(goos).machine().Find("claude")
			if err == nil || err.Error() != "claude not found" {
				t.Errorf("Find = %+v, %v; want claude not found", got, err)
			}
		})
	}
}

func TestFindPassesOverWhatCantRun(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		f := newFake(goos)
		f.run.answer = func(Cmd) ([]byte, error) { return []byte("bin:.:/opt/tools/bin"), nil }
		// Found through the relative PATH entries "bin" and ".".
		f.files["bin/claude"] = 0o755
		f.files["claude"] = 0o755
		// No execute bit, then a folder.
		f.files["/opt/tools/bin/claude"] = 0o644
		f.files["/home/sam/.local/bin/claude"] = fs.ModeDir | 0o755
		f.files["/usr/local/bin/claude"] = 0o100
		got, err := f.machine().Find("claude")
		if err != nil || got.Path != "/usr/local/bin/claude" {
			t.Errorf("%s: Find = %+v, %v", goos, got, err)
		}
	}
	f := newFake("windows")
	f.files[`C:\Users\sam\.local\bin\claude.exe`] = fs.ModeDir
	f.files[`C:\Users\sam\AppData\Roaming\npm\claude.cmd`] = 0o666
	got, err := f.machine().Find("claude")
	if err != nil || got.Path != `C:\Users\sam\AppData\Roaming\npm\claude.cmd` {
		t.Errorf("windows: Find = %+v, %v", got, err)
	}
}

func TestFindAsksTheLoginShellOnce(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		f := newFake(goos)
		f.files["/opt/tools/bin/claude"] = 0o755
		f.files["/opt/tools/bin/gh"] = 0o755
		m := f.machine()
		for _, name := range []string{"claude", "gh"} {
			if got, err := m.Find(name); err != nil || got.Path != "/opt/tools/bin/"+name {
				t.Errorf("%s: Find(%s) = %+v, %v", goos, name, got, err)
			}
		}
		m.ChildEnv()
		want := []Cmd{{Name: "/bin/zsh", Args: []string{"-l", "-c", `printf %s "$PATH"`}}}
		if !reflect.DeepEqual(f.run.calls, want) {
			t.Fatalf("%s: ran %+v, want %+v", goos, f.run.calls, want)
		}
		if limit := f.run.limits[0]; limit <= 0 || limit > 5*time.Second {
			t.Errorf("%s: the shell had %v, want at most 5s", goos, limit)
		}
	}
}

func TestFindOnPATHLeavesTheShellAlone(t *testing.T) {
	f := newFake("darwin")
	f.onPath["claude"] = "/usr/bin/claude"
	if _, err := f.machine().Find("claude"); err != nil {
		t.Fatal(err)
	}
	if len(f.run.calls) != 0 {
		t.Errorf("ran %+v", f.run.calls)
	}
}

func TestFindWithoutAShell(t *testing.T) {
	for _, tc := range []struct {
		name, shell string
		runs        int
	}{
		{"SHELL unset", "", 0},
		{"the shell fails", "/bin/zsh", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake("darwin")
			f.env["SHELL"] = tc.shell
			f.run.answer = func(Cmd) ([]byte, error) {
				return []byte("/opt/tools/bin"), &ExitError{Code: 1}
			}
			f.files["/opt/tools/bin/claude"] = 0o755
			f.files["/opt/homebrew/bin/claude"] = 0o755
			m := f.machine()
			for range 2 {
				if got, err := m.Find("claude"); err != nil || got.Path != "/opt/homebrew/bin/claude" {
					t.Errorf("Find = %+v, %v", got, err)
				}
			}
			if len(f.run.calls) != tc.runs {
				t.Errorf("ran %+v, want %d runs", f.run.calls, tc.runs)
			}
		})
	}
}

func TestFindGhInItsProgramsFolder(t *testing.T) {
	f := newFake("windows")
	p := `C:\Users\sam\AppData\Local\Programs\gh\gh.exe`
	f.files[p] = 0o666
	got, err := f.machine().Find("gh")
	if err != nil || !reflect.DeepEqual(got, direct(p)) {
		t.Errorf("Find = %+v, %v", got, err)
	}
}
