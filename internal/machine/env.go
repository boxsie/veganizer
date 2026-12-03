package machine

import (
	"slices"
	"strings"
)

// mcpToolTimeout is 30 minutes in ms. Claude's default is about a minute, which
// would cut off a permission card the user is still reading.
const mcpToolTimeout = "MCP_TOOL_TIMEOUT=1800000"

// droppedEnv are the variables a child doesn't get from the seat. The API key
// would beat the user's claude.ai login, and a parent claude's markers make a
// child think it is nested. PATH and MCP_TOOL_TIMEOUT are set anew.
var droppedEnv = []string{
	"ANTHROPIC_API_KEY",
	"CLAUDECODE",
	"CLAUDE_CODE_ENTRYPOINT",
	"CLAUDE_CODE_SSE_PORT",
	"PATH",
	"MCP_TOOL_TIMEOUT",
}

// ChildEnv is the environment of the programs the seat starts.
func (m *Machine) ChildEnv() []string {
	var env []string
	for _, entry := range m.environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !slices.ContainsFunc(droppedEnv, func(drop string) bool { return m.sameKey(key, drop) }) {
			env = append(env, entry)
		}
	}
	return append(env, "PATH="+m.PATH(), mcpToolTimeout)
}

// sameKey compares environment variable names, whose case windows ignores.
func (m *Machine) sameKey(a, b string) bool {
	if m.goos == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
