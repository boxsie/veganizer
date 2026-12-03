package claude

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"veganizer/internal/machine"
)

// probeTimeout is how long claude has to answer each question of the probe.
// Provisional: no run has timed a real claude.
const probeTimeout = 10 * time.Second

// TooOldError is a claude that doesn't know --permission-prompts.
type TooOldError struct {
	Version string // "unknown" when claude didn't say
}

func (e *TooOldError) Error() string {
	return fmt.Sprintf("your claude is too old (v%s), run `claude update`", e.Version)
}

// probe fails with a *TooOldError when claude's help lacks --permission-prompts.
// Help that can't be had says nothing, so claude is then started anyway.
func probe(help, version func() ([]byte, error)) error {
	out, err := help()
	if err != nil || bytes.Contains(out, []byte("--permission-prompts")) {
		return nil
	}
	v := "unknown"
	if out, err := version(); err == nil {
		// It prints "2.1.332 (Claude Code)".
		if fields := strings.Fields(string(out)); len(fields) > 0 {
			v = strings.TrimPrefix(fields[0], "v")
		}
	}
	return &TooOldError{Version: v}
}

// check probes the claude at exe, once for each path.
func (d *Driver) check(ctx context.Context, exe machine.Exe, env []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if said, ok := d.probed[exe.Path]; ok {
		return said
	}
	ask := func(flag string) func() ([]byte, error) {
		return func() ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, probeTimeout)
			defer cancel()
			c, err := command(ctx, exe, []string{flag}, "", env)
			if err != nil {
				return nil, err
			}
			return c.Output()
		}
	}
	said := probe(ask("--help"), ask("--version"))
	// A caller that gave up learned nothing about claude.
	if ctx.Err() == nil {
		if d.probed == nil {
			d.probed = map[string]error{}
		}
		d.probed[exe.Path] = said
	}
	return said
}
