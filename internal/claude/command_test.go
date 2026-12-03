package claude

import (
	"context"
	"slices"
	"testing"

	"veganizer/internal/machine"
)

const npmClaude = `C:\Program Files (x86)\nodejs\claude.cmd`

func TestCommandThroughCmd(t *testing.T) {
	for _, name := range []string{"cmd", "CMD"} {
		exe := machine.Exe{Path: npmClaude, Argv: []string{name, "/c", npmClaude}}
		c, err := command(context.Background(), exe, []string{"--help"}, "folder", []string{"A=1"})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"cmd", "/d", "/v:off", "/s", "/c", `""C:\Program Files (x86)\nodejs\claude.cmd" "--help""`}
		if !slices.Equal(c.Args, want) {
			t.Errorf("Args = %q\nwant %q", c.Args, want)
		}
		if c.Dir != "folder" || !slices.Equal(c.Env, []string{"A=1"}) || c.WaitDelay != waitDelay {
			t.Errorf("Dir %q, Env %q, WaitDelay %v", c.Dir, c.Env, c.WaitDelay)
		}
		if _, err := command(context.Background(), exe, []string{"50%"}, "", nil); err == nil {
			t.Error("command took an argument cmd can't be trusted with")
		}
	}
}

func TestCommandPlain(t *testing.T) {
	exe := machine.Exe{Path: "/opt/claude", Argv: []string{"/opt/claude"}}
	args := []string{"--allowedTools", `50% "quoted"!`}
	c, err := command(context.Background(), exe, args, "folder", []string{"A=1"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"/opt/claude", "--allowedTools", `50% "quoted"!`}; !slices.Equal(c.Args, want) {
		t.Errorf("Args = %q, want %q", c.Args, want)
	}
	if c.Dir != "folder" || !slices.Equal(c.Env, []string{"A=1"}) || c.WaitDelay != waitDelay {
		t.Errorf("Dir %q, Env %q, WaitDelay %v", c.Dir, c.Env, c.WaitDelay)
	}
	if _, err := command(context.Background(), machine.Exe{Path: "claude"}, nil, "", nil); err == nil {
		t.Error("command ran an Exe with no Argv")
	}
}
