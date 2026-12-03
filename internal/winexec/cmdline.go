// Package winexec builds the child for a program that may be a windows .cmd file,
// which cmd runs and Go's own quoting doesn't fit. It is a leaf, so both machine
// and claude can use it.
package winexec

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

// cmdPrefix starts the command line of a .cmd file. /d skips AutoRun, /v:off
// keeps ! literal, and /s makes cmd strip exactly the outer pair of quotes.
const cmdPrefix = "cmd /d /v:off /s /c "

// Command is the child that runs argv, which must not be empty, with args after
// it. When argv is a .cmd file's, it fails on a value cmd can't be trusted with.
func Command(ctx context.Context, argv, args []string) (*exec.Cmd, error) {
	if !ThroughCmd(argv) {
		return exec.CommandContext(ctx, argv[0], slices.Concat(argv[1:], args)...), nil
	}
	line, err := cmdLine(argv[2], args)
	if err != nil {
		return nil, err
	}
	c := exec.CommandContext(ctx, "cmd", "/d", "/v:off", "/s", "/c", strings.TrimPrefix(line, cmdPrefix))
	setCmdLine(c, line)
	return c, nil
}

// ThroughCmd reports whether argv is {"cmd", "/c", path}: a .cmd file.
func ThroughCmd(argv []string) bool {
	return len(argv) == 3 && strings.EqualFold(argv[0], "cmd") && strings.EqualFold(argv[1], "/c")
}

// cmdLine is the whole windows command line that runs the .cmd file at path with
// args. Go's own quoting is for programs, not for cmd, so each value is quoted
// here: inside quotes cmd takes & ( ) ^ | < > and spaces as they are.
func cmdLine(path string, args []string) (string, error) {
	quoted := make([]string, 0, 1+len(args))
	for _, value := range slices.Concat([]string{path}, args) {
		q, err := cmdQuote(value)
		if err != nil {
			return "", err
		}
		quoted = append(quoted, q)
	}
	return cmdPrefix + `"` + strings.Join(quoted, " ") + `"`, nil
}

// cmdQuote is value in quotes that cmd leaves alone and that the program behind
// the .cmd file reads back exactly: its trailing backslashes are doubled, so
// they don't escape the closing quote. A value cmd can't be trusted with is
// refused: % expands even inside quotes, ! does with delayed expansion, a quote
// ends the quoting, and a line break or NUL ends the line.
func cmdQuote(value string) (string, error) {
	if strings.ContainsAny(value, "\"%!\r\n\x00") {
		return "", fmt.Errorf("%q can't go through cmd: it holds a quote, %%, !, a line break or a NUL", value)
	}
	trailing := len(value) - len(strings.TrimRight(value, `\`))
	return `"` + value + strings.Repeat(`\`, trailing) + `"`, nil
}
