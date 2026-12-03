package claude

import (
	"errors"
	"fmt"
	"strings"
)

// permissionTool is the MCP tool claude asks before a tool call that neither the
// permission mode nor the allowed list covers.
const permissionTool = "mcp__veganizer__permission"

// safeTools are what claude may always do without asking. No Bash rule is ever
// added to them: claude's own matcher runs what --allowedTools covers without
// asking the seat, so the seat's refusals would never apply. Bash commands, and
// the saved always-allow rules, are the seat's to answer through permissionTool.
var safeTools = []string{"Read", "Grep", "Glob"}

// roomReads are what the room's claude may read without asking: safeTools, each
// only inside the folder it runs in. A bare Read pre-approves any file the user
// can read, and what the room's claude reads can end up in a draft.
var roomReads = []string{"Read(./**)", "Grep(./**)", "Glob(./**)"}

// roomTools are the seat's MCP tools the room's claude may use. The permission
// tool isn't one.
var roomTools = []string{"mcp__veganizer__draft_reply", "mcp__veganizer__ask_other", "mcp__veganizer__inbox"}

// Options are what differs between one start of claude and another.
type Options struct {
	MCPConfig string // the file naming the seat's MCP server; it holds the bearer
	BriefFile string // the file appended to claude's system prompt
	Resume    string // the session to resume; a fresh one when empty

	// Room starts the room's claude, which answers other people: it has safeTools
	// and roomTools only, reads without asking only what roomReads covers, and has
	// nobody to ask for more.
	Room bool
}

// Argv is claude's arguments, without the program itself. There is no prompt
// among them: turns are written to stdin. --tools, --mcp-config and
// --allowedTools take every value up to the next flag, so a flag follows each.
func Argv(o Options) ([]string, error) {
	if o.MCPConfig == "" {
		return nil, errors.New("no MCP config file")
	}
	if o.BriefFile == "" {
		return nil, errors.New("no brief file")
	}
	if strings.HasPrefix(o.Resume, "-") {
		return nil, fmt.Errorf("session id %q reads as a flag", o.Resume)
	}
	args := []string{
		"-p",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
	}
	if o.Room {
		// as for a pr review: no settings load, so neither the folder's nor the
		// user's own allow rules widen the reads, and --tools leaves claude only
		// tools that read. --allowedTools only pre-approves; with no prompt tool
		// the rest is refused. The empty value is joined on with =, as an empty
		// argument of its own can vanish through a .cmd file
		args = append(args,
			"--setting-sources=",
			"--permission-mode", "default",
			"--tools", strings.Join(safeTools, ","),
		)
	} else {
		args = append(args,
			"--include-partial-messages",
			"--permission-mode", "default",
			"--permission-prompts", "host",
			"--permission-prompt-tool", permissionTool,
		)
	}
	args = append(args,
		"--strict-mcp-config",
		"--mcp-config", o.MCPConfig,
		"--allowedTools",
	)
	if o.Room {
		args = append(append(args, roomReads...), roomTools...)
	} else {
		args = append(args, safeTools...)
	}
	args = append(args, "--append-system-prompt-file", o.BriefFile)
	if o.Resume != "" {
		args = append(args, "--resume", o.Resume)
	}
	return args, nil
}
