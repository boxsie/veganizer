package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// loggedInSaid has the shape of `claude auth status --json` on claude code
// 2.1.332. The values are made up, and so are the names of the email and
// organisation fields, which were not recorded.
const loggedInSaid = `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty",` +
	`"loginExpiresAt":"2027-01-01T00:00:00Z","email":"morgan@example.com","orgName":"Example Org","orgId":"org-123"}`

var private = []string{"morgan@example.com", "Example Org", "org-123"}

type reply struct {
	out string
	err error
}

// installedClaude is a linux machine whose claude answers with version and auth.
func installedClaude(version, auth reply) *fake {
	f := newFake("linux")
	delete(f.env, "SHELL")
	f.files["/usr/local/bin/claude"] = 0o755
	f.run.answer = func(c Cmd) ([]byte, error) {
		r := auth
		if slices.Contains(c.Args, "--version") {
			r = version
		}
		return []byte(r.out), r.err
	}
	return f
}

func TestClaudeStatus(t *testing.T) {
	version := reply{out: "2.1.332 (Claude Code)\n"}
	// The logged-out output and exit code of claude code 2.1.332 are assumed:
	// nobody has recorded them yet.
	const stderr = "Not logged in. Run claude auth login."
	loggedOut := &ExitError{Code: 1, Stderr: stderr}
	for _, tc := range []struct {
		name          string
		version, auth reply
		want          ClaudeStatus
		runs          int
	}{
		{"logged in", version, reply{out: loggedInSaid},
			ClaudeStatus{Installed: true, Version: "2.1.332", LoggedIn: true, AuthMethod: "claude.ai"}, 2},
		{"logged out", version, reply{`{"loggedIn":false}`, loggedOut},
			ClaudeStatus{Installed: true, Version: "2.1.332", Said: stderr}, 2},
		{"exit 1 whatever the json says", version, reply{loggedInSaid, loggedOut},
			ClaudeStatus{Installed: true, Version: "2.1.332", AuthMethod: "claude.ai", Said: stderr}, 2},
		{"exit 0 and logged out", version, reply{out: `{"loggedIn":false}`},
			ClaudeStatus{Installed: true, Version: "2.1.332"}, 2},
		{"not json", version, reply{out: "Logged in as morgan@example.com"},
			ClaudeStatus{Installed: true, Version: "2.1.332"}, 2},
		{"a leading v", reply{out: "v2.1.332\n"}, reply{out: loggedInSaid},
			ClaudeStatus{Installed: true, Version: "2.1.332", LoggedIn: true, AuthMethod: "claude.ai"}, 2},
		{"version fails", reply{err: &ExitError{Code: 127, Stderr: "node: not found"}}, reply{},
			ClaudeStatus{Installed: true, Said: "node: not found"}, 1},
		{"version doesn't start", reply{err: errors.New("exec format error")}, reply{},
			ClaudeStatus{Installed: true, Said: "exec format error"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := installedClaude(tc.version, tc.auth)
			got := f.machine().ClaudeStatus(context.Background())
			if got != tc.want {
				t.Errorf("ClaudeStatus = %+v, want %+v", got, tc.want)
			}
			if len(f.run.calls) != tc.runs {
				t.Errorf("ran %+v, want %d runs", f.run.calls, tc.runs)
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			logged := f.log.String()
			if !strings.Contains(logged, "/usr/local/bin/claude") {
				t.Errorf("log = %q, want the path found", logged)
			}
			for _, secret := range private {
				for where, text := range map[string]string{
					"the result": fmt.Sprintf("%+v", got), "its json": string(encoded), "the log": logged,
				} {
					if strings.Contains(text, secret) {
						t.Errorf("%s has %q: %s", where, secret, text)
					}
				}
			}
		})
	}
}

func TestClaudeStatusNotInstalled(t *testing.T) {
	f := newFake("linux")
	delete(f.env, "SHELL")
	got := f.machine().ClaudeStatus(context.Background())
	if got != (ClaudeStatus{}) {
		t.Errorf("ClaudeStatus = %+v, want not installed", got)
	}
	if len(f.run.calls) != 0 {
		t.Errorf("ran %+v", f.run.calls)
	}
}

func TestClaudeStatusCommands(t *testing.T) {
	linux := installedClaude(reply{out: "2.1.332 (Claude Code)"}, reply{out: loggedInSaid})
	windows := newFake("windows")
	shim := `C:\Users\sam\AppData\Roaming\npm\claude.cmd`
	windows.files[shim] = 0o666
	for _, tc := range []struct {
		f    *fake
		name string
		args []string // before claude's own
	}{
		{linux, "/usr/local/bin/claude", nil},
		{windows, "cmd", []string{"/c", shim}},
	} {
		tc.f.environ = []string{"ANTHROPIC_API_KEY=sk-test", "LANG=C"}
		m := tc.f.machine()
		m.ClaudeStatus(context.Background())
		env := m.ChildEnv()
		want := []Cmd{
			{Name: tc.name, Args: slices.Concat(tc.args, []string{"--version"}), Env: env},
			{Name: tc.name, Args: slices.Concat(tc.args, []string{"auth", "status", "--json"}), Env: env},
		}
		if !reflect.DeepEqual(tc.f.run.calls, want) {
			t.Errorf("%s: ran %+v\nwant %+v", tc.f.goos, tc.f.run.calls, want)
		}
	}
}

// npmClaude is a .cmd claude whose path cmd would misread under go's quoting.
const npmClaude = `C:\Program Files (x86)\nodejs\claude.cmd`

func TestClaudeStatusCmdLine(t *testing.T) {
	f := newFake("windows")
	f.onPath["claude"] = npmClaude
	var lines []string
	f.run.answer = func(c Cmd) ([]byte, error) {
		// What OSRunner would start. On windows its Args, joined by spaces, are
		// the command line itself.
		cmd, err := command(context.Background(), c)
		if err != nil {
			return nil, err
		}
		lines = append(lines, strings.Join(cmd.Args, " "))
		return nil, nil
	}
	f.machine().ClaudeStatus(context.Background())
	want := []string{
		`cmd /d /v:off /s /c ""C:\Program Files (x86)\nodejs\claude.cmd" "--version""`,
		`cmd /d /v:off /s /c ""C:\Program Files (x86)\nodejs\claude.cmd" "auth" "status" "--json""`,
	}
	if !slices.Equal(lines, want) {
		t.Errorf("lines = %q\nwant %q", lines, want)
	}
}

func TestProbeRefusesWhatCmdCant(t *testing.T) {
	m := newFake("windows").machine()
	m.run = OSRunner{}
	for _, bad := range []string{`say "hi"`, "50%", "now!"} {
		// Had anything been started, the error would be about that instead.
		_, err := m.probe(context.Background(), exeAt(npmClaude), bad)
		want := fmt.Sprintf("%q can't go through cmd", bad)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("probe with %q: %v, want %s", bad, err, want)
		}
	}
}

func TestGhStatus(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
		err       error
		want      GhStatus
	}{
		{"missing", false, nil, GhStatus{}},
		{"logged out", true, &ExitError{Code: 1, Stderr: "You are not logged into any GitHub hosts."},
			GhStatus{Found: true}},
		{"logged in", true, nil, GhStatus{Found: true, LoggedIn: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake("linux")
			delete(f.env, "SHELL")
			if tc.installed {
				f.files["/usr/local/bin/gh"] = 0o755
			}
			f.run.answer = func(Cmd) ([]byte, error) { return nil, tc.err }
			m := f.machine()
			if got := m.GhStatus(context.Background()); got != tc.want {
				t.Errorf("GhStatus = %+v, want %+v", got, tc.want)
			}
			var want []Cmd
			if tc.installed {
				want = []Cmd{{Name: "/usr/local/bin/gh", Args: []string{"auth", "status"}, Env: m.ChildEnv()}}
			}
			if !reflect.DeepEqual(f.run.calls, want) {
				t.Errorf("ran %+v, want %+v", f.run.calls, want)
			}
		})
	}
}
