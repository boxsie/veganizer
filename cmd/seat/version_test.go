package main

import (
	"os/exec"
	"strings"
	"testing"
)

// -X is silently ignored if it names nothing it can set, so this builds and runs
// the real command.
func TestVersionCommand(t *testing.T) {
	for _, tc := range []struct{ name, ldflags, want string }{
		{"unset", "", "dev\n"},
		{"set by ldflags", "-X main.version=1a2b3c4", "1a2b3c4\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "go", "run", "-mod=vendor", "-ldflags="+tc.ldflags, ".", "version")
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("seat version: %v\n%s", err, stderr.String())
			}
			if string(out) != tc.want {
				t.Errorf("seat version printed %q, want %q", out, tc.want)
			}
		})
	}
}
