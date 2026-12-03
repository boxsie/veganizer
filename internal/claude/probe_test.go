package claude

import (
	"errors"
	"testing"
)

func TestProbe(t *testing.T) {
	prints := func(out string) func() ([]byte, error) {
		return func() ([]byte, error) { return []byte(out), nil }
	}
	fails := func() ([]byte, error) { return nil, errors.New("won't run") }
	// A near miss: this flag's name is not --permission-prompts.
	old := prints("  --permission-prompt-tool <tool>\n")
	current := prints("  --permission-prompts <target>\n")
	for _, tc := range []struct {
		name          string
		help, version func() ([]byte, error)
		want          string // the error; none when empty
	}{
		{"too old", old, prints("2.1.0 (Claude Code)\n"), "your claude is too old (v2.1.0), run `claude update`"},
		{"v prefix", old, prints("v1.0.3\n"), "your claude is too old (v1.0.3), run `claude update`"},
		{"no version", old, fails, "your claude is too old (vunknown), run `claude update`"},
		{"empty version", old, prints("\n"), "your claude is too old (vunknown), run `claude update`"},
		{"help won't run", fails, prints("2.1.0 (Claude Code)\n"), ""},
		{"has the flag", current, fails, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := probe(tc.help, tc.version)
			if tc.want == "" {
				if err != nil {
					t.Errorf("probe = %v, want nil", err)
				}
				return
			}
			var tooOld *TooOldError
			if !errors.As(err, &tooOld) || err.Error() != tc.want {
				t.Errorf("probe = %v, want %q", err, tc.want)
			}
		})
	}
}
