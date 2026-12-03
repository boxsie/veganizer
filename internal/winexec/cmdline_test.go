package winexec

import "testing"

const npmClaude = `C:\Program Files (x86)\nodejs\claude.cmd`

func TestCmdLine(t *testing.T) {
	got, err := cmdLine(npmClaude, []string{
		"--allowedTools", "Bash(go test:*)", "a&b^c|d", "<in >out", "",
		`C:\state dir\`, `two\\`, `in\the\middle`,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `cmd /d /v:off /s /c ""C:\Program Files (x86)\nodejs\claude.cmd" ` +
		`"--allowedTools" "Bash(go test:*)" "a&b^c|d" "<in >out" "" ` +
		`"C:\state dir\\" "two\\\\" "in\the\middle""`
	if got != want {
		t.Errorf("cmdLine = %s\nwant      %s", got, want)
	}
}

func TestCmdLineRefuses(t *testing.T) {
	for _, bad := range []string{"100%", "%PATH%", "now!", `say "hi"`, "two\nlines", "a\rb", "a\x00b"} {
		if got, err := cmdLine(npmClaude, []string{"--resume", bad}); err == nil {
			t.Errorf("cmdLine with %q = %s, want an error", bad, got)
		}
		if got, err := cmdLine(`C:\`+bad+`\claude.cmd`, nil); err == nil {
			t.Errorf("cmdLine with a path holding %q = %s, want an error", bad, got)
		}
	}
}
