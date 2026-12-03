package machine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// ClaudeStatus is what the seat knows about claude on this machine.
type ClaudeStatus struct {
	Installed  bool   `json:"installed"`
	Version    string `json:"version"`
	LoggedIn   bool   `json:"loggedIn"`
	AuthMethod string `json:"authMethod"`
	Said       string `json:"said"` // what a failing claude wrote to stderr
}

// GhStatus is what the seat knows about gh on this machine.
type GhStatus struct {
	Found    bool `json:"found"`
	LoggedIn bool `json:"loggedIn"`
}

// ClaudeStatus finds claude and asks it for its version and login state.
func (m *Machine) ClaudeStatus(ctx context.Context) ClaudeStatus {
	claude, err := m.Find("claude")
	if err != nil {
		m.log.Printf("claude: %v", err)
		return ClaudeStatus{}
	}
	s := m.askClaude(ctx, claude)
	// Said stays out of the log: it is whatever claude chose to write.
	m.log.Printf("claude: path=%q installed=%t version=%q loggedIn=%t authMethod=%q",
		claude.Path, s.Installed, s.Version, s.LoggedIn, s.AuthMethod)
	return s
}

func (m *Machine) askClaude(ctx context.Context, claude Exe) ClaudeStatus {
	s := ClaudeStatus{Installed: true}
	out, err := m.probe(ctx, claude, "--version")
	if err != nil {
		s.Said = said(err)
		return s
	}
	// "2.1.332 (Claude Code)"
	if fields := strings.Fields(string(out)); len(fields) > 0 {
		s.Version = strings.TrimPrefix(fields[0], "v")
	}

	out, err = m.probe(ctx, claude, "auth", "status", "--json")
	// Only these two fields are decoded: the output also names the user's email
	// and organisation, which the seat must not keep.
	var auth struct {
		LoggedIn   bool   `json:"loggedIn"`
		AuthMethod string `json:"authMethod"`
	}
	parsed := json.Unmarshal(out, &auth) == nil
	if parsed {
		s.AuthMethod = auth.AuthMethod
	}
	s.LoggedIn = parsed && auth.LoggedIn && err == nil
	if err != nil {
		s.Said = said(err)
	}
	return s
}

// GhStatus finds gh and asks whether it is logged in.
func (m *Machine) GhStatus(ctx context.Context) GhStatus {
	gh, err := m.Find("gh")
	if err != nil {
		return GhStatus{}
	}
	_, err = m.probe(ctx, gh, "auth", "status")
	return GhStatus{Found: true, LoggedIn: err == nil}
}

// probe runs e with args and returns its stdout.
func (m *Machine) probe(ctx context.Context, e Exe, args ...string) ([]byte, error) {
	argv := slices.Concat(e.Argv, args)
	return m.run.Run(ctx, Cmd{Name: argv[0], Args: argv[1:], Env: m.ChildEnv()})
}

// said is what a failed command had to say: its stderr when it ran, else why it
// didn't.
func said(err error) string {
	var exit *ExitError
	if errors.As(err, &exit) {
		return exit.Stderr
	}
	return err.Error()
}
