package claude

import (
	"slices"
	"strings"
	"testing"
)

func testOptions() Options {
	return Options{
		MCPConfig: "/state/claude/mcp.json",
		BriefFile: "/state/claude/brief.md",
	}
}

func TestArgv(t *testing.T) {
	fresh := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--include-partial-messages",
		"--permission-mode", "default",
		"--permission-prompts", "host",
		"--permission-prompt-tool", "mcp__veganizer__permission",
		"--strict-mcp-config",
		"--mcp-config", "/state/claude/mcp.json",
		"--allowedTools", "Read", "Grep", "Glob",
		"--append-system-prompt-file", "/state/claude/brief.md",
	}
	resumed := testOptions()
	resumed.Resume = "sess-1"
	// the room's: no prompt tool, and nothing allowed beyond reading and the room
	room := Options{MCPConfig: "/state/claude/room-mcp.json", BriefFile: "/state/claude/brief.md", Room: true}
	roomFresh := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
		"--setting-sources=",
		"--permission-mode", "default",
		"--tools", "Read,Grep,Glob",
		"--strict-mcp-config",
		"--mcp-config", "/state/claude/room-mcp.json",
		"--allowedTools", "Read(./**)", "Grep(./**)", "Glob(./**)",
		"mcp__veganizer__draft_reply", "mcp__veganizer__ask_other", "mcp__veganizer__inbox",
		"--append-system-prompt-file", "/state/claude/brief.md",
	}
	roomResumed := room
	roomResumed.Resume = "room-1"
	for _, tc := range []struct {
		name string
		o    Options
		want []string
	}{
		{"fresh", testOptions(), fresh},
		{"resumed", resumed, slices.Concat(fresh, []string{"--resume", "sess-1"})},
		{"room", room, roomFresh},
		{"room resumed", roomResumed, slices.Concat(roomFresh, []string{"--resume", "room-1"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Argv(tc.o)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Argv = %q\nwant %q", got, tc.want)
			}
			variadics := []string{"--mcp-config", "--allowedTools"}
			if tc.o.Room {
				variadics = append(variadics, "--tools")
				for _, flag := range []string{"--permission-prompt-tool", "--permission-prompts", "--include-partial-messages"} {
					if slices.Contains(got, flag) {
						t.Errorf("the room's claude has %s", flag)
					}
				}
				// the user's own settings would bring their allow rules with them
				if !slices.Contains(got, "--setting-sources=") ||
					slices.ContainsFunc(got, func(a string) bool { return strings.Contains(a, "user") }) {
					t.Errorf("the room's claude may load settings: %q", got)
				}
				// one can vanish through a .cmd file
				if slices.Contains(got, "") {
					t.Errorf("the room's argv holds an empty argument: %q", got)
				}
				// a bare one reads any file the user can
				allowed := got[slices.Index(got, "--allowedTools")+1:]
				for _, bare := range []string{"Read", "Grep", "Glob"} {
					if slices.Contains(allowed, bare) {
						t.Errorf("the room's claude may %s anywhere", bare)
					}
				}
			}
			for _, variadic := range variadics {
				at := slices.Index(got, variadic)
				if at < 0 {
					t.Fatalf("no %s", variadic)
				}
				if !slices.ContainsFunc(got[at+1:], func(a string) bool { return strings.HasPrefix(a, "--") }) {
					t.Errorf("no flag follows %s", variadic)
				}
			}
			at := slices.Index(got, "--resume")
			if tc.o.Resume == "" && at >= 0 {
				t.Error("--resume without a session")
			}
			if tc.o.Resume != "" && at != len(got)-2 {
				t.Errorf("--resume at %d of %d, want it last", at, len(got))
			}
			for _, arg := range got {
				if arg == "why are refunds slow on friday?" || strings.Contains(arg, "Bearer") {
					t.Errorf("argv holds %q", arg)
				}
				if arg == "--model" || arg == "--effort" {
					t.Errorf("argv sets %s", arg)
				}
			}
		})
	}
}

func TestArgvRefuses(t *testing.T) {
	for name, spoil := range map[string]func(*Options){
		"no MCP config":     func(o *Options) { o.MCPConfig = "" },
		"no brief":          func(o *Options) { o.BriefFile = "" },
		"an id like a flag": func(o *Options) { o.Resume = "-x" },
	} {
		t.Run(name, func(t *testing.T) {
			o := testOptions()
			spoil(&o)
			if got, err := Argv(o); err == nil {
				t.Errorf("Argv = %q, want an error", got)
			}
		})
	}
}
