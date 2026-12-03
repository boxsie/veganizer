package seatmcp

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// DefaultRules are allowed in every folder, whatever is saved.
var DefaultRules = []string{
	"Read", "Grep", "Glob", "Bash(git log:*)", "Bash(git diff:*)", "Bash(git status)",
}

// shellMeta is what lets a command line do more than the command it starts with:
// chain, pipe, redirect or substitute.
const shellMeta = ";&|<>`$\n\r"

// shellExpands is what makes a shell rewrite a word wherever it is: braces and
// patterns. What runs may then hold arguments the line doesn't show. A ~ does that
// only in some places: see expandsTilde.
const shellExpands = "{}*?["

// Rules are the always-allow rules of each project folder, held in memory. They
// are safe for concurrent use, and a nil *Rules holds none.
//
// A rule is in claude's syntax. A bare name, such as Edit, allows that tool,
// except that a bare Bash, which would allow every command, allows nothing.
// Bash(go test:*) allows the command "go test" with or without arguments, as
// long as the line holds nothing from shellMeta. Bash(git status) allows exactly
// that command. Any other rule with brackets allows nothing.
//
// Neither kind of Bash(…) rule allows a command with an --output or --ext-diff
// argument, which would let an allowed git command write a file or run a program,
// one that holds anything from shellExpands or a ~ that expandsTilde flags, or
// one that RunsMore flags.
type Rules struct {
	mu    sync.Mutex
	saved map[string][]string // by cleaned folder
}

// NewRules returns Rules with nothing saved.
func NewRules() *Rules {
	return &Rules{saved: map[string][]string{}}
}

// Add saves rule for folder.
func (r *Rules) Add(folder, rule string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	folder = filepath.Clean(folder)
	if r.saved == nil {
		r.saved = map[string][]string{}
	}
	if !slices.Contains(r.saved[folder], rule) {
		r.saved[folder] = append(r.saved[folder], rule)
	}
}

// Remove forgets rule for folder. The DefaultRules can't be removed.
func (r *Rules) Remove(folder, rule string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	folder = filepath.Clean(folder)
	if left := slices.DeleteFunc(r.saved[folder], func(s string) bool { return s == rule }); len(left) > 0 {
		r.saved[folder] = left
	} else {
		delete(r.saved, folder)
	}
}

// Match reports whether a default rule, or one saved for folder, allows calling
// tool with input. An empty folder has no saved rules.
func (r *Rules) Match(folder, tool string, input map[string]any) bool {
	allows := func(rule string) bool { return ruleAllows(rule, tool, input) }
	if slices.ContainsFunc(DefaultRules, allows) {
		return true
	}
	if r == nil || folder == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.saved[filepath.Clean(folder)], allows)
}

// ruleAllows reports whether the one rule allows calling tool with input.
func ruleAllows(rule, tool string, input map[string]any) bool {
	name, spec, bracketed := strings.Cut(rule, "(")
	if !bracketed {
		return rule == tool && rule != "Bash"
	}
	spec, closed := strings.CutSuffix(spec, ")")
	if !closed || name != "Bash" || tool != "Bash" {
		return false
	}
	command, ok := input["command"].(string)
	if !ok || hasRefusedArg(command) || strings.ContainsAny(command, shellExpands) ||
		expandsTilde(command) || RunsMore(command) {
		return false
	}
	prefix, open := strings.CutSuffix(spec, ":*")
	if !open {
		return command == spec
	}
	return prefix != "" && !strings.ContainsAny(command, shellMeta) &&
		(command == prefix || strings.HasPrefix(command, prefix+" "))
}

// unquote drops the quotes and backslashes a shell would take out of a word.
var unquote = strings.NewReplacer(`'`, "", `"`, "", `\`, "")

// hasRefusedArg reports whether command has an argument no Bash(…) rule allows.
// Quoting doesn't hide one. It errs toward an ask: the same word inside a longer
// quoted argument counts too.
func hasRefusedArg(command string) bool {
	return slices.ContainsFunc(strings.Fields(unquote.Replace(command)), func(arg string) bool {
		flag, _, _ := strings.Cut(arg, "=")
		return flag == "--output" || flag == "--ext-diff"
	})
}

// expandsTilde reports whether command has a ~ where a shell may expand it: at
// the start of a word, or straight after a = or a :. The ~ in HEAD~1 is neither.
// Like hasRefusedArg it errs toward an ask: quoting doesn't hide one.
func expandsTilde(command string) bool {
	return slices.ContainsFunc(strings.Fields(unquote.Replace(command)), func(word string) bool {
		return strings.HasPrefix(word, "~") || strings.Contains(word, "=~") || strings.Contains(word, ":~")
	})
}

// runners are the shells, interpreters, wrappers and package runners: what comes
// after one says what is run.
var runners = strings.Fields(`sh bash zsh dash fish ksh
	python python3 node deno bun perl ruby php lua
	env sudo doas su xargs eval exec command builtin nohup time timeout nice ionice setsid stdbuf watch
	npx pnpx bunx uvx`)

// findActions are the arguments that make find run a command or delete files.
// Other commands, go test among them, run a program for -exec too.
var findActions = []string{"-exec", "-execdir", "-ok", "-okdir", "-delete"}

// gitRemotes are the git commands that can be told what program to talk to a
// repository with.
var gitRemotes = []string{"fetch", "ls-remote", "clone"}

// RunsMore reports whether command's first words are no guide to what it runs: it
// starts with one of the runners, has one of the findActions anywhere, or is git
// told what config or programs to use. Quoting doesn't hide a word. Like
// hasRefusedArg it errs toward an ask.
func RunsMore(command string) bool {
	words := strings.Fields(unquote.Replace(command))
	if len(words) == 0 {
		return false
	}
	name := path.Base(words[0])
	if slices.Contains(runners, name) || slices.ContainsFunc(words, isFindAction) {
		return true
	}
	if name != "git" {
		return false
	}
	remote := slices.IndexFunc(words, func(word string) bool { return slices.Contains(gitRemotes, word) })
	return slices.ContainsFunc(words, setsGit) || remote >= 0 && slices.ContainsFunc(words[remote:], namesPack)
}

// isFindAction reports whether word is one of the findActions, or -exec spelt with
// two dashes. A value after = doesn't hide it.
func isFindAction(word string) bool {
	flag, _, _ := strings.Cut(word, "=")
	return flag == "--exec" || slices.Contains(findActions, flag)
}

// setsGit reports whether word tells git what config or programs to use.
func setsGit(word string) bool {
	flag, _, _ := strings.Cut(word, "=")
	return strings.HasPrefix(word, "-c") || strings.HasPrefix(word, "--config-env") || flag == "--exec-path"
}

// namesPack reports whether word names the program one of the gitRemotes runs.
func namesPack(word string) bool {
	flag, _, _ := strings.Cut(word, "=")
	return flag == "--upload-pack" || flag == "--receive-pack" || strings.HasPrefix(word, "-u")
}
