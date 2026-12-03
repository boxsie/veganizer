package machine

import (
	"slices"
	"testing"
)

func TestChildEnv(t *testing.T) {
	unix := []string{
		"HOME=/home/sam",
		"PATH=/usr/bin:/bin",
		"ANTHROPIC_API_KEY=sk-test",
		"CLAUDECODE=1",
		"CLAUDE_CODE_ENTRYPOINT=cli",
		"CLAUDE_CODE_SSE_PORT=1234",
		"MCP_TOOL_TIMEOUT=60000",
		"path=kept", // another variable off windows
		"LANG=C.UTF-8",
	}
	unixWant := []string{
		"HOME=/home/sam",
		"path=kept",
		"LANG=C.UTF-8",
		"PATH=/usr/bin:/bin:/opt/tools/bin:/home/sam/.local/bin:/home/sam/.claude/local:/opt/homebrew/bin:/usr/local/bin:" +
			"/home/sam/.volta/bin:/home/sam/.bun/bin",
		"MCP_TOOL_TIMEOUT=1800000",
	}
	windowsWant := []string{
		`=C:=C:\Users\sam`,
		`SystemRoot=C:\Windows`,
		`PATH=C:\Windows;C:\tools;C:\Users\sam\.local\bin;C:\Users\sam\AppData\Local\Programs;` +
			`C:\Users\sam\AppData\Local\Programs\claude;C:\Users\sam\AppData\Local\Programs\gh;` +
			`C:\Users\sam\AppData\Roaming\npm`,
		"MCP_TOOL_TIMEOUT=1800000",
	}
	for _, tc := range []struct {
		goos, name    string
		environ, want []string
	}{
		{"darwin", "darwin", unix, unixWant},
		{"linux", "linux", unix, unixWant},
		{"windows", "windows Path", []string{
			`=C:=C:\Users\sam`,
			`Path=C:\Windows;C:\tools`,
			"ANTHROPIC_API_KEY=sk-test",
			"CLAUDECODE=1",
			"CLAUDE_CODE_ENTRYPOINT=cli",
			"CLAUDE_CODE_SSE_PORT=1234",
			"MCP_TOOL_TIMEOUT=60000",
			`SystemRoot=C:\Windows`,
		}, windowsWant},
		{"windows", "windows other cases", []string{
			`=C:=C:\Users\sam`,
			`path=C:\Windows;C:\tools`,
			"anthropic_api_key=sk-test",
			"ClaudeCode=1",
			"claude_code_entrypoint=cli",
			"Claude_Code_Sse_Port=1234",
			"mcp_tool_timeout=60000",
			`SystemRoot=C:\Windows`,
		}, windowsWant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(tc.goos)
			f.environ = tc.environ
			if got := f.machine().ChildEnv(); !slices.Equal(got, tc.want) {
				t.Errorf("ChildEnv = %q\nwant %q", got, tc.want)
			}
		})
	}
}

func TestPATHHasEachEntryOnce(t *testing.T) {
	f := newFake("darwin")
	f.env["PATH"] = "/usr/bin::/bin:/usr/bin"
	f.run.answer = func(Cmd) ([]byte, error) { return []byte("/opt/tools/bin:/bin:/usr/local/bin\n"), nil }
	want := "/usr/bin:/bin:/opt/tools/bin:/usr/local/bin:/home/sam/.local/bin:/home/sam/.claude/local:/opt/homebrew/bin:" +
		"/home/sam/.volta/bin:/home/sam/.bun/bin"
	if got := f.machine().PATH(); got != want {
		t.Errorf("darwin PATH = %q, want %q", got, want)
	}

	// Windows paths differ in case and still name one folder.
	f = newFake("windows")
	f.env["PATH"] = `C:\tools;c:\users\sam\appdata\roaming\NPM;C:\Tools;`
	want = `C:\tools;c:\users\sam\appdata\roaming\NPM;C:\Users\sam\.local\bin;C:\Users\sam\AppData\Local\Programs;` +
		`C:\Users\sam\AppData\Local\Programs\claude;C:\Users\sam\AppData\Local\Programs\gh`
	if got := f.machine().PATH(); got != want {
		t.Errorf("windows PATH = %q, want %q", got, want)
	}
	if len(f.run.calls) != 0 {
		t.Errorf("windows ran %+v", f.run.calls)
	}
}
