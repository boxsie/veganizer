package seatmcp

import "testing"

func bash(command string) map[string]any { return map[string]any{"command": command} }

func TestRuleAllows(t *testing.T) {
	for _, tc := range []struct {
		rule, tool string
		input      map[string]any
		want       bool
	}{
		{rule: "Read", tool: "Read", want: true},
		{rule: "Read", tool: "read"},
		{rule: "Read", tool: "ReadMore"},
		{rule: "Edit", tool: "MultiEdit"},
		{rule: "Bash", tool: "Bash", input: bash("rm -rf x")},
		{rule: "Bash", tool: "Bash", input: bash("ls")},
		{rule: "Edit", tool: "Edit", want: true},
		{rule: "Write", tool: "Write", want: true},
		{rule: "mcp__other__tool", tool: "mcp__other__tool", want: true},

		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test ./x"), want: true},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test"), want: true},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go testx")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash(" go test")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("rm -rf x; go test")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test; rm -rf x")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test && rm -rf x")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test & rm -rf x")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test | sh")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test > x")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test < x")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test `rm x`")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test $(rm x)")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test\nrm -rf x")},
		{rule: "Bash(go test:*)", tool: "Bash", input: bash("go test\rrm -rf x")},
		{rule: "Bash(go test:*)", tool: "Edit", input: bash("go test")},
		{rule: "Bash(go test:*)", tool: "Bash"},
		{rule: "Bash(go test:*)", tool: "Bash", input: map[string]any{"command": 1.0}},
		{rule: "Bash(:*)", tool: "Bash", input: bash("")},

		{rule: "Bash(git status)", tool: "Bash", input: bash("git status"), want: true},
		{rule: "Bash(git status)", tool: "Bash", input: bash("git status -s")},
		{rule: "Bash(git status)", tool: "Bash", input: bash("git status ")},
		{rule: "Bash(git status)", tool: "Bash", input: bash("git statusx")},
		{rule: "Bash(git status)", tool: "Bash", input: bash("git")},
		{rule: "Bash(make a && make b)", tool: "Bash", input: bash("make a && make b"), want: true},

		// --output writes a file and --ext-diff runs a program
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff"), want: true},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff --stat"), want: true},
		{rule: "Bash(git log:*)", tool: "Bash", input: bash("git log --oneline -5"), want: true},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff --output-indicator-new=x"), want: true},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff --output=x")},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff --output x")},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff HEAD --output")},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff \t--output\tx")},
		{rule: "Bash(git log:*)", tool: "Bash", input: bash("git log --output=x")},
		{rule: "Bash(git log:*)", tool: "Bash", input: bash("git log --output x")},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff --ext-diff")},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash("git diff --ext-diff=x")},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash(`git diff "--output=x"`)},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash(`git diff --out''put x`)},
		{rule: "Bash(git diff:*)", tool: "Bash", input: bash(`git diff \--ext-diff`)},
		{rule: "Bash(git diff --output=x)", tool: "Bash", input: bash("git diff --output=x")},
		{rule: "Bash(git diff --output x)", tool: "Bash", input: bash("git diff --output x")},
		{rule: "Bash(git diff --ext-diff)", tool: "Bash", input: bash("git diff --ext-diff")},

		// brackets this matcher doesn't know allow nothing
		{rule: "Edit(src/**)", tool: "Edit", input: map[string]any{"file_path": "src/a"}},
		{rule: "Edit(src/**)", tool: "Edit(src/**)"},
		{rule: "Bash(git status", tool: "Bash", input: bash("git status")},
	} {
		if got := ruleAllows(tc.rule, tc.tool, tc.input); got != tc.want {
			t.Errorf("%q allows %s %v: %v, want %v", tc.rule, tc.tool, tc.input, got, tc.want)
		}
	}
}

func TestRulesPerFolder(t *testing.T) {
	r := NewRules()
	r.Add("/work/a", "Bash(go test:*)")
	test := bash("go test ./x")
	if !r.Match("/work/a", "Bash", test) || !r.Match("/work/a/", "Bash", test) {
		t.Error("folder a's rule doesn't match in folder a")
	}
	for _, folder := range []string{"/work/b", "/work", "/work/a/sub", ""} {
		if r.Match(folder, "Bash", test) {
			t.Errorf("folder a's rule matches in %q", folder)
		}
	}
	r.Add("/work/b", "Edit")
	r.Remove("/work/b", "Bash(go test:*)") // not b's to remove
	if !r.Match("/work/a", "Bash", test) {
		t.Error("removing from folder b took folder a's rule")
	}
	r.Remove("/work/a/", "Bash(go test:*)")
	if r.Match("/work/a", "Bash", test) {
		t.Error("a removed rule still matches")
	}
	if !r.Match("/work/b", "Edit", nil) {
		t.Error("folder b's rule is gone")
	}
}

func TestSavedRulesRefuseArgs(t *testing.T) {
	r := NewRules()
	for _, rule := range []string{"Bash(git diff:*)", "Bash(git diff --output=x)"} {
		r.Add("/work/a", rule)
	}
	for _, command := range []string{"git diff --output=x", "git diff --output x", "git diff --ext-diff"} {
		if r.Match("/work/a", "Bash", bash(command)) {
			t.Errorf("a saved rule allows %q", command)
		}
	}
}

// A shell makes other arguments out of these, so neither a prefix rule nor the
// exact one allows them.
func TestExpandingCommandsAreAsked(t *testing.T) {
	r := NewRules()
	r.Add("/work/a", "Bash(git -C:*)")
	for _, command := range []string{
		"git diff --{output=x,stat}",
		"git diff --output=*",
		"git diff HEAD}",
		"git diff {HEAD",
		"git diff *.go",
		"git diff a?.go",
		"git diff [ab].go",
		"git log ~",
		"git log HEAD@{1}",
		"git -C . -c core.pager=x log",
	} {
		if r.Match("/work/a", "Bash", bash(command)) {
			t.Errorf("a default or saved prefix rule allows %q", command)
		}
		if ruleAllows("Bash("+command+")", "Bash", bash(command)) {
			t.Errorf("the exact rule allows %q", command)
		}
	}
	for _, command := range []string{"git diff", "git log --oneline -5", "git status", "git -C . log"} {
		if !r.Match("/work/a", "Bash", bash(command)) {
			t.Errorf("%q isn't allowed", command)
		}
	}
}

// A shell expands a ~ at the start of a word, or after = or :, and nowhere else.
func TestTildeIsAskedWhereItExpands(t *testing.T) {
	for _, command := range []string{
		"git diff HEAD~1",
		"git log HEAD~3..",
		"git log --oneline main~2",
	} {
		if !NewRules().Match("/work/a", "Bash", bash(command)) {
			t.Errorf("the default rules don't allow %q", command)
		}
		if !ruleAllows("Bash("+command+")", "Bash", bash(command)) {
			t.Errorf("the exact rule doesn't allow %q", command)
		}
	}
	for _, command := range []string{
		"git log ~",
		"git log ~/x",
		"git diff ~",
		"git diff\t~morgan/x",
		"git diff HEAD~1 ~/x",
		"git diff --output=~/x",
		"git log a:~/x",
		"git diff x=~/y",
		`git diff ""~/x`,
		`git diff "x=~/y"`,
		"git diff --{output=x,stat}",
		"git diff --outp*=x",
		"git log HEAD@{u}~1",
	} {
		if NewRules().Match("/work/a", "Bash", bash(command)) {
			t.Errorf("the default rules allow %q", command)
		}
		if ruleAllows("Bash("+command+")", "Bash", bash(command)) {
			t.Errorf("the exact rule allows %q", command)
		}
	}
}

func TestSavedBareBashAllowsNothing(t *testing.T) {
	r := NewRules()
	r.Add("/work/a", "Bash")
	r.Add("/work/a", "Edit")
	for _, command := range []string{"ls", "rm -rf x"} {
		if r.Match("/work/a", "Bash", bash(command)) {
			t.Errorf("a saved bare Bash allows %q", command)
		}
	}
	if !r.Match("/work/a", "Edit", nil) {
		t.Error("a saved bare Edit doesn't allow Edit")
	}
}

// A saved rule allows no more than it would be offered for.
func TestSavedRulesRefuseWhatRunsMore(t *testing.T) {
	r := NewRules()
	for _, rule := range []string{
		"Bash(find .:*)", "Bash(go test:*)", "Bash(git -C:*)", "Bash(git log:*)", "Bash(git push:*)",
		"Bash(git fetch:*)", "Bash(git ls-remote:*)", "Bash(git clone:*)", "Bash(find . -delete)", "Bash(env:*)",
	} {
		r.Add("/work/a", rule)
	}
	for command, want := range map[string]bool{
		"find . -name x":                      true,
		"find . -delete":                      false,
		"find . -exec rm {} +":                false,
		"find . -execdir rm x +":              false,
		"find . -ok rm x +":                   false,
		"find . -okdir rm x +":                false,
		`find . "-delete"`:                    false,
		"go test ./...":                       true,
		"go test -exec prog ./...":            false,
		"go test -exec=prog ./...":            false,
		"go test --exec prog ./...":           false,
		"git -C . log":                        true,
		"git -C . -c x=y log":                 false,
		"git -C . -cx=y log":                  false,
		"git -C . --config-env=x=Y log":       false,
		"git -C . --exec-path log":            false,
		"git -C . --exec-path=/x log":         false,
		"git log -c":                          false,
		"git log --cc":                        true,
		"git fetch origin":                    true,
		"git fetch --upload-pack=prog origin": false,
		"git fetch -u origin":                 false,
		"git ls-remote origin":                true,
		"git ls-remote --upload-pack prog x":  false,
		"git ls-remote --exec=prog x":         false,
		"git clone url":                       true,
		"git clone -u prog url":               false,
		"git clone -uprog url":                false,
		"git clone --receive-pack=prog url":   false,
		"git -C . fetch --upload-pack=prog":   false,
		"git push -u origin main":             true,
		"env FOO=1 ls":                        false,
	} {
		if got := r.Match("/work/a", "Bash", bash(command)); got != want {
			t.Errorf("%q: %v, want %v", command, got, want)
		}
	}
}

func TestDefaultRules(t *testing.T) {
	saved := NewRules()
	for _, r := range []*Rules{nil, {}, saved} {
		for _, folder := range []string{"/work/a", "/work/b", ""} {
			for _, tc := range []struct {
				tool  string
				input map[string]any
				want  bool
			}{
				{tool: "Read", want: true},
				{tool: "Grep", want: true},
				{tool: "Glob", want: true},
				{tool: "Bash", input: bash("git log --oneline"), want: true},
				{tool: "Bash", input: bash("git diff HEAD"), want: true},
				{tool: "Bash", input: bash("git status"), want: true},
				{tool: "Bash", input: bash("git status -s")},
				{tool: "Bash", input: bash("git log; rm -rf x")},
				{tool: "Bash", input: bash("git push")},
				{tool: "Edit"},
				{tool: "Write"},
			} {
				if got := r.Match(folder, tc.tool, tc.input); got != tc.want {
					t.Errorf("in %q, %s %v: %v, want %v", folder, tc.tool, tc.input, got, tc.want)
				}
			}
		}
	}
}
