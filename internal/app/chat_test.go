package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"veganizer/internal/claude"
	"veganizer/internal/machine"
	"veganizer/internal/onboard"
	"veganizer/internal/seatmcp"
)

// chatHost runs the test binary as claude; see TestHelperProcess.
type chatHost struct {
	release string // the file the fake waits for when asked to "ask"
}

func (chatHost) Find(name string) (machine.Exe, error) {
	if name != "claude" {
		return machine.Exe{}, fmt.Errorf("%s not found", name)
	}
	return machine.Exe{Path: os.Args[0], Argv: []string{os.Args[0], "-test.run=^TestHelperProcess$", "--"}}, nil
}

func (h chatHost) ChildEnv() []string {
	return append(os.Environ(), "VGZ_FAKE_CHAT=1", "VGZ_FAKE_RELEASE="+h.release)
}

// TestHelperProcess is not a test: it is the fake claude.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("VGZ_FAKE_CHAT") == "" {
		return
	}
	args := os.Args[slices.Index(os.Args, "--")+1:]
	os.Exit(fakeChatClaude(args, os.Getenv("VGZ_FAKE_RELEASE")))
}

// fakeChatClaude says it is the session it was told to resume. A fresh one is the
// session that the file next-session in its folder names, or else sess-1. Told to
// resume sess-gone, it says there is no such conversation and ends. It answers
// each turn by what it says:
//
//	argv   it says what it was started with
//	ask    it says something, starts a command and waits for the release file
//	auth   it fails as a logged-out claude does
//	cwd    it says what folder it runs in
//	die    it ends
//	other  it echoes the words and reads a file, greps and runs a command
//
// A turn from the room, one that starts <veganizer-room, is answered by what the
// last line of its body says.
//
// With VGZ_FAKE_RECORD naming a file, it adds to it as it goes: "start", its
// folder and its arguments; "in" and the turn's item, or else its text, for each
// line as it is read, mid-turn too, and for a room turn "text" and the whole of
// it, quoted; "result" and the same as "in" ahead of each result; and "end" and
// its folder once its stdin ends.
func fakeChatClaude(args []string, release string) int {
	switch {
	case slices.Equal(args, []string{"--help"}):
		fmt.Println("  --permission-prompts <target>")
		return 0
	case slices.Equal(args, []string{"--version"}):
		fmt.Println("2.1.332 (Claude Code)")
		return 0
	}
	fmt.Fprintf(os.Stderr, "argv: %s\n", strings.Join(args, " "))

	type object = map[string]any
	say := func(line any) {
		b, err := json.Marshal(line)
		if err != nil {
			panic(err)
		}
		fmt.Println(string(b))
	}
	delta := func(text string) {
		say(object{"type": "stream_event", "event": object{
			"type": "content_block_delta", "delta": object{"type": "text_delta", "text": text},
		}})
	}
	assistant := func(block object) {
		say(object{"type": "assistant", "message": object{"content": []object{block}}})
	}
	cwd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = resolved
	}
	record := func(format string, values ...any) {
		path := os.Getenv("VGZ_FAKE_RECORD")
		if path == "" {
			return
		}
		// one write each: two claudes add to the same file
		if err := appendLine(path, fmt.Appendf(nil, format, values...)); err != nil {
			panic(err)
		}
	}
	current := "" // what the record calls the turn under way
	use := func(id, name string, input object) {
		assistant(object{"type": "tool_use", "id": id, "name": name, "input": input})
	}
	came := func(id string, content any) {
		say(object{"type": "user", "message": object{"content": []object{
			{"type": "tool_result", "tool_use_id": id, "content": content},
		}}})
	}
	answered := func(text string) {
		assistant(object{"type": "text", "text": text})
		record("result %s", current)
		say(object{"type": "result", "subtype": "success", "is_error": false, "result": text})
	}

	record("start %s %s", cwd, strings.Join(args, " "))

	var session string
	if at := slices.Index(args, "--resume"); at >= 0 && at+1 < len(args) {
		session = args[at+1]
	}
	switch session {
	case "sess-gone":
		fmt.Fprintln(os.Stderr, "No conversation found with session ID: sess-gone")
		return 1
	case "":
		session = "sess-1"
		if next, err := os.ReadFile("next-session"); err == nil {
			session = strings.TrimSpace(string(next))
		}
	}

	say(object{"type": "system", "subtype": "init", "session_id": session, "model": "fake-model"})
	lines := make(chan []byte)
	go func() {
		in := bufio.NewReader(os.Stdin)
		for {
			line, err := in.ReadBytes('\n')
			if err != nil {
				close(lines)
				return
			}
			lines <- line
		}
	}()
	type turnRead struct{ name, text string }
	var waiting []turnRead // read, mid-turn too, and still to be answered
	// take reads one line of stdin into waiting
	take := func(line []byte) {
		var turn struct {
			Message struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &turn); err != nil || len(turn.Message.Content) != 1 {
			fmt.Fprintln(os.Stderr, "not a user turn")
			os.Exit(2)
		}
		text := turn.Message.Content[0].Text
		name := text
		if _, rest, found := strings.Cut(text, `<veganizer-room item="`); found {
			name, _, _ = strings.Cut(rest, `"`)
			record("text %q", text)
		}
		record("in %s", name)
		waiting = append(waiting, turnRead{name, text})
	}
	ended := func() int {
		record("end %s", cwd)
		return 0
	}
	for {
		if len(waiting) == 0 {
			line, open := <-lines
			if !open {
				return ended()
			}
			take(line)
		}
		text := waiting[0].text
		current, waiting = waiting[0].name, waiting[1:]
		if body := strings.Split(text, "\n"); strings.HasPrefix(text, "<veganizer-room") && len(body) > 2 {
			text = body[len(body)-2]
		}
		switch text {
		case "argv":
			answered(strings.Join(args, " "))
		case "ask":
			delta("let me check. ")
			use("toolu_ask", "Bash", object{"command": "go test ./x"})
			for os.Remove(release) != nil {
				select {
				case line, open := <-lines:
					if !open {
						return ended() // stdin ended mid-turn
					}
					take(line)
				case <-time.After(10 * time.Millisecond):
				}
			}
			came("toolu_ask", "ok")
			delta("it ")
			delta("passed.")
			answered("let me check. it passed.")
		case "auth":
			record("result %s", current)
			say(object{"type": "result", "subtype": "success", "is_error": true,
				"result": "Failed to authenticate. API Error: 401"})
		case "cwd":
			dir, err := os.Getwd()
			if err != nil {
				panic(err)
			}
			answered(dir)
		case "die":
			fmt.Fprintln(os.Stderr, "the fake fell over")
			return 1
		default:
			delta("you said: ")
			delta(text)
			use("toolu_read", "Read", object{"file_path": "/code/retry.go"})
			came("toolu_read", "one\ntwo\nthree\n")
			use("toolu_grep", "Grep", object{"pattern": "backoff"})
			came("toolu_grep", []object{{"type": "text", "text": "a.go:1\nb.go:2"}})
			use("toolu_bash", "Bash", object{"command": "go test ./x"})
			came("toolu_bash", "ok")
			delta(" done.")
			answered("you said: " + text + " done.")
		}
	}
}

// chatMachine is a computer whose claude and gh are as the test says, and that
// counts how often each is asked.
type chatMachine struct {
	mu      sync.Mutex
	status  machine.ClaudeStatus
	asked   int
	gh      machine.GhStatus
	ghAsked int
	picked  string // what the folder picker answers; empty is a cancel
}

func (m *chatMachine) GhStatus(context.Context) machine.GhStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ghAsked++
	return m.gh
}

func (m *chatMachine) setGh(gh machine.GhStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gh = gh
}

func (m *chatMachine) ghTimes() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ghAsked
}

func (m *chatMachine) ClaudeStatus(context.Context) machine.ClaudeStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.asked++
	return m.status
}

func (m *chatMachine) PickFolder(context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.picked, nil
}

func (m *chatMachine) pick(dir string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.picked = dir
}

func (m *chatMachine) set(status machine.ClaudeStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = status
}

func (m *chatMachine) times() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.asked
}

var loggedInClaude = machine.ClaudeStatus{Installed: true, Version: "2.1.332", LoggedIn: true}

// chatSeat is a running, set-up seat with a fake claude and an open event stream.
type chatSeat struct {
	state   string // the state dir
	config  string // seat.json
	project string // the folder seat.json names at the start
	release string // see chatHost
	base    string // the seat's address
	client  *http.Client
	machine *chatMachine
	frames  chan frame
	logged  *lockedBuffer // the seat's log
}

// newChatSeat starts a seat on a claude that is as status says, with the rules
// saved already saved for its project folder.
func newChatSeat(t *testing.T, status machine.ClaudeStatus, saved ...string) *chatSeat {
	t.Helper()
	return seededChatSeat(t, status, "", saved...)
}

// seededChatSeat is newChatSeat with session, unless it is empty, saved as the one
// to resume in the project folder.
func seededChatSeat(t *testing.T, status machine.ClaudeStatus, session string, saved ...string) *chatSeat {
	t.Helper()
	return chatSeatWith(t, status, session, nil, saved...)
}

// chatSeatWith is seededChatSeat with side as the seat's slack side; nil is none.
func chatSeatWith(t *testing.T, status machine.ClaudeStatus, session string,
	side func(context.Context, SlackSink) error, saved ...string) *chatSeat {
	t.Helper()
	return chatSeatEdited(t, status, session, side, nil, saved...)
}

// chatSeatEdited is chatSeatWith with edit, unless it is nil, having its say on
// the seat's options before it starts. Its slack is a fake one, which doesn't
// know seat.json's token unless edit puts testBot there.
func chatSeatEdited(t *testing.T, status machine.ClaudeStatus, session string,
	side func(context.Context, SlackSink) error, edit func(*Options), saved ...string) *chatSeat {
	t.Helper()
	// config.Load reads the real environment
	t.Setenv("VEGANIZER_BOT_TOKEN", "")
	t.Setenv("VEGANIZER_APP_TOKEN", "")
	c := &chatSeat{
		state:   filepath.Join(t.TempDir(), "state"),
		config:  filepath.Join(t.TempDir(), "seat.json"),
		project: t.TempDir(),
		release: filepath.Join(t.TempDir(), "release"),
		machine: &chatMachine{status: status},
		logged:  &lockedBuffer{},
	}
	c.moveTo(t, c.project)
	store, err := loadChatStore(filepath.Join(c.state, "claude", "chat.json"))
	if err != nil {
		t.Fatal(err)
	}
	if session != "" {
		if err := store.saveSession(c.project, session); err != nil {
			t.Fatal(err)
		}
	}
	for _, rule := range saved {
		if err := store.saveRule(c.project, rule); err != nil {
			t.Fatal(err)
		}
	}
	options := Options{
		StateDir: c.state, SetUp: true, ConfigPath: c.config,
		Machine: c.machine, Claude: chatHost{release: c.release}, Slack: side,
		SlackAPI: newFakeSlack(t).url, // never the real one
		Log:      log.New(c.logged, "", 0),
	}
	if edit != nil {
		edit(&options)
	}
	opened, _ := seatUp(t, options)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c.client = &http.Client{Jar: jar, Timeout: 30 * time.Second}
	res, err := c.client.Get(opened) // takes the cookie
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	c.base, _, _ = strings.Cut(opened, "/?")
	c.frames = c.stream(t)
	return c
}

// stream opens an event stream, as a tab does.
func (c *chatSeat) stream(t *testing.T) chan frame {
	t.Helper()
	stream := &http.Client{Jar: c.client.Jar} // no timeout: it stays open
	res, err := stream.Get(c.base + "/events")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() }) // ahead of the seat's stop
	frames := make(chan frame, 1000)
	go readFrames(res.Body, frames)
	return frames
}

// readFrames sends each event of an event stream to frames, and closes it at the
// end. What isn't an event, hello included, is passed over.
func readFrames(r io.Reader, frames chan<- frame) {
	defer close(frames)
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	var f frame
	for sc.Scan() {
		if kind, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
			f = frame{kind: kind}
		}
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok && f.kind != "hello" {
			if json.Unmarshal([]byte(data), &f.data) != nil {
				return
			}
			frames <- f
		}
	}
}

// moveTo makes dir the project folder that seat.json names.
func (c *chatSeat) moveTo(t *testing.T, dir string) {
	t.Helper()
	data, err := json.Marshal(map[string]string{
		"owner_user_id": "U0OWNER", "bot_token": "xoxb-a", "app_token": "xapp-a",
		"room_channel_id": "C0ROOM", "project_dir": dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeSeat(t, c.config, string(data))
}

// next is the next event of the stream.
func (c *chatSeat) next(t *testing.T) func() frame {
	return func() frame {
		t.Helper()
		select {
		case f, open := <-c.frames:
			if !open {
				t.Fatal("the stream ended")
			}
			return f
		case <-time.After(30 * time.Second):
			t.Fatal("no event")
		}
		return frame{}
	}
}

// until reads events up to and including the first of kind.
func (c *chatSeat) until(t *testing.T, kind string) []frame {
	t.Helper()
	return until(c.next(t), kind)
}

// claudeIs reads events up to the strip saying word.
func (c *chatSeat) claudeIs(t *testing.T, word string) {
	t.Helper()
	next := c.next(t)
	for {
		if f := next(); f.kind == KindStatus && f.data["claude"] == word {
			return
		}
	}
}

// post makes one of the page's POSTs, which has to be answered with status.
func (c *chatSeat) post(t *testing.T, path, body string, status int) {
	t.Helper()
	res, err := c.client.Post(c.base+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != status {
		got, _ := io.ReadAll(res.Body)
		t.Fatalf("POST %s %s: %d %q, want %d", path, body, res.StatusCode, got, status)
	}
}

// say sends text to claude.
func (c *chatSeat) say(t *testing.T, text string) {
	t.Helper()
	c.post(t, "/api/chat/send", `{"text":"`+text+`"}`, http.StatusNoContent)
}

// argv sends the turn that asks the fake what it was started with.
func (c *chatSeat) argv(t *testing.T) string {
	t.Helper()
	return c.reply(t, "argv")
}

// reply is what claude says to the turn text.
func (c *chatSeat) reply(t *testing.T, text string) string {
	t.Helper()
	c.say(t, text)
	for _, f := range c.until(t, KindTurnEnd) {
		if f.kind == KindClaudeText {
			said, _ := f.data["text"].(string)
			return said
		}
	}
	t.Fatalf("the fake didn't answer %q", text)
	return ""
}

// runsIn checks that claude is running in dir.
func (c *chatSeat) runsIn(t *testing.T, dir string) {
	t.Helper()
	follow := func(path string) string {
		t.Helper()
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			t.Fatal(err)
		}
		return target
	}
	if got := c.reply(t, "cwd"); follow(got) != follow(dir) {
		t.Errorf("claude runs in %s, want %s", got, dir)
	}
}

// switchTo posts a switch of folders that body asks for, and reads up to the new
// folder's claude being ready.
func (c *chatSeat) switchTo(t *testing.T, body string) []frame {
	t.Helper()
	c.post(t, "/api/chat/folder", body, http.StatusNoContent)
	frames := c.until(t, KindHistory)
	next := c.next(t)
	for {
		f := next()
		frames = append(frames, f)
		if f.kind == KindStatus && f.data["claude"] == "ready" {
			return frames
		}
	}
}

// kept is what chat.json holds now.
func (c *chatSeat) kept(t *testing.T) *chatStore {
	t.Helper()
	store, err := loadChatStore(filepath.Join(c.state, "claude", "chat.json"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// dirBody is the popover's POST for dir.
func dirBody(t *testing.T, dir string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"dir": dir})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// pastOf is the folder and the events of the one history among frames.
func pastOf(t *testing.T, frames []frame) (folder string, events []frame) {
	t.Helper()
	histories := ofKind(frames, KindHistory)
	if len(histories) != 1 {
		t.Fatalf("%d histories in %q, want one", len(histories), kindsOf(frames))
	}
	folder, _ = histories[0].data["folder"].(string)
	list, ok := histories[0].data["events"].([]any)
	if !ok {
		t.Fatalf("a history with no list of events: %v", histories[0].data)
	}
	for _, item := range list {
		event, _ := item.(map[string]any)
		kind, _ := event["kind"].(string)
		data, ok := event["data"].(map[string]any)
		if kind == "" || !ok {
			t.Fatalf("not a logged event: %v", item)
		}
		events = append(events, frame{kind: kind, data: data})
	}
	return folder, events
}

// userSaid is what the person said in events.
func userSaid(events []frame) []string {
	var said []string
	for _, f := range ofKind(events, KindUserMsg) {
		text, _ := f.data["text"].(string)
		said = append(said, text)
	}
	return said
}

// stringsOf is a decoded json list of strings.
func stringsOf(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		text, _ := item.(string)
		out = append(out, text)
	}
	return out
}

// letGo lets a fake that is waiting go on.
func (c *chatSeat) letGo(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(c.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// mcp connects to the seat's MCP server as claude would, from its mcp.json.
func (c *chatSeat) mcp(t *testing.T) *mcp.ClientSession {
	t.Helper()
	var file struct {
		MCPServers map[string]mcpServer `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(readText(t, filepath.Join(c.state, "claude", "mcp.json"))), &file); err != nil {
		t.Fatal(err)
	}
	server := file.MCPServers["veganizer"]
	cs, err := mcpConnect(t, server.URL, server.Headers["Authorization"], nil)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// permit asks the permission tool about a command and sends what it answers.
func permit(t *testing.T, cs *mcp.ClientSession, command string) <-chan string {
	t.Helper()
	args, err := json.Marshal(map[string]any{
		"tool_name": "Bash", "input": map[string]string{"command": command}, "tool_use_id": "toolu_ask",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	reply := make(chan string, 1)
	go func() {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "permission", Arguments: json.RawMessage(args)})
		if err != nil {
			reply <- err.Error()
			return
		}
		if len(res.Content) == 1 {
			if text, ok := res.Content[0].(*mcp.TextContent); ok {
				reply <- text.Text
				return
			}
		}
		reply <- "not one text content"
	}()
	return reply
}

// behaviour is the permission tool's yes or no.
func behaviour(t *testing.T, reply <-chan string) string {
	t.Helper()
	select {
	case text := <-reply:
		var got struct {
			Behavior string `json:"behavior"`
		}
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("the permission tool answered %q", text)
		}
		return got.Behavior
	case <-time.After(30 * time.Second):
		t.Fatal("the permission tool didn't answer")
		return ""
	}
}

// ofKind is the frames of the kind.
func ofKind(frames []frame, kind string) []frame {
	return slices.DeleteFunc(slices.Clone(frames), func(f frame) bool { return f.kind != kind })
}

// asked starts a turn that stops to ask, up to the ask: claude is mid-answer, and
// the permission tool is called about command. It returns what was read, the ask
// and where the tool's answer will come.
func (c *chatSeat) asked(t *testing.T, cs *mcp.ClientSession, command string) ([]frame, frame, <-chan string) {
	t.Helper()
	c.say(t, "ask")
	frames := c.until(t, KindToolStart)
	reply := permit(t, cs, command)
	frames = append(frames, c.until(t, KindAsk)...)
	return frames, frames[len(frames)-1], reply
}

func TestChatTurn(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready") // opening the page started claude
	c.say(t, "why are refunds slow?")
	frames := c.until(t, KindTurnEnd)

	var got []string
	var words []string
	for _, f := range frames {
		switch f.kind {
		case KindUserMsg:
			got = append(got, fmt.Sprintf("user %v", f.data["text"]))
		case KindClaudeDelta:
			got = append(got, fmt.Sprintf("delta %v", f.data["text"]))
		case KindClaudeText:
			got = append(got, fmt.Sprintf("text %v", f.data["text"]))
		case KindToolStart:
			got = append(got, fmt.Sprintf("start %v %v", f.data["id"], f.data["label"]))
		case KindToolEnd:
			got = append(got, fmt.Sprintf("end %v %v %v", f.data["id"], f.data["summary"], f.data["error"]))
		case KindStatus:
			word, _ := f.data["claude"].(string)
			words = append(words, word)
			if f.data["folder"] != c.project {
				t.Errorf("the strip's folder = %v, want %s", f.data["folder"], c.project)
			}
		case KindTurnEnd:
			got = append(got, "turn end")
		default:
			t.Errorf("a %s: %v", f.kind, f.data)
		}
	}
	// a command takes as long as it takes: only the shape of its summary is held
	seconds := regexp.MustCompile(`^end toolu_bash \d+s false$`)
	for i, line := range got {
		if seconds.MatchString(line) {
			got[i] = "end toolu_bash Ns false"
		}
	}
	want := []string{
		"user why are refunds slow?",
		"delta you said: ",
		"delta why are refunds slow?",
		"start toolu_read read /code/retry.go",
		"end toolu_read 3 lines false",
		`start toolu_grep grep "backoff"`,
		"end toolu_grep 2 hits false",
		"start toolu_bash running go test ./x",
		"end toolu_bash Ns false",
		"delta  done.",
		"text you said: why are refunds slow? done.",
		"turn end",
	}
	if !slices.Equal(got, want) {
		t.Errorf("the turn = %q\nwant %q", got, want)
	}
	if !slices.Contains(words, "working…") || words[len(words)-1] != "ready" {
		t.Errorf("the strip said %q, want working… and then ready", words)
	}

	brief := filepath.Join(c.state, "claude", "brief.md")
	if got := readText(t, brief); got != claudeBrief {
		t.Errorf("brief.md = %q", got)
	}
	argv := c.argv(t)
	for _, want := range []string{
		"--mcp-config " + filepath.Join(c.state, "claude", "mcp.json"), "--append-system-prompt-file " + brief,
	} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv = %q, want %q", argv, want)
		}
	}
	if strings.Contains(argv, "--resume") {
		t.Errorf("a first start resumes: %q", argv)
	}
	if n := c.machine.times(); n != 1 {
		t.Errorf("claude's status was asked %d times for one claude", n)
	}
}

// The card comes mid-answer: ask, its answer, the rest of the answer and only
// then the end of the turn.
func TestChatAsk(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	cs := c.mcp(t)
	for answer, want := range map[string]string{"allow": "allow", "deny": "deny"} {
		before, ask, reply := c.asked(t, cs, "make build")
		id, _ := ask.data["id"].(string)
		if id == "" || ask.data["tool"] != "Bash" || ask.data["what"] != "make build" ||
			ask.data["folder"] != c.project || ask.data["rule"] != "Bash(make build:*)" {
			t.Errorf("ask = %v", ask.data)
		}
		if got := kindsOf(before); !slices.Contains(got, KindClaudeDelta) || slices.Contains(got, KindTurnEnd) {
			t.Errorf("up to the ask: %q, want a delta and no turn_end", got)
		}
		c.post(t, "/api/chat/"+answer, `{"id":"`+id+`"}`, http.StatusNoContent)
		done := c.next(t)()
		if done.kind != KindAskDone || done.data["id"] != id || done.data["answer"] != answer {
			t.Errorf("%s: %s %v, want its ask_done", answer, done.kind, done.data)
		}
		if got := behaviour(t, reply); got != want {
			t.Errorf("%s: the tool answered %q", answer, got)
		}
		c.letGo(t)
		rest := slices.DeleteFunc(kindsOf(c.until(t, KindTurnEnd)), func(k string) bool { return k == KindStatus })
		order := []string{KindToolEnd, KindClaudeDelta, KindClaudeDelta, KindClaudeText, KindTurnEnd}
		if !slices.Equal(rest, order) {
			t.Errorf("%s: after ask_done %q, want %q", answer, rest, order)
		}
		// a card answered is closed
		c.post(t, "/api/chat/allow", `{"id":"`+id+`"}`, http.StatusConflict)
	}
}

func TestChatAlwaysAllow(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	cs := c.mcp(t)
	a, b := c.project, t.TempDir()
	const rule = "Bash(go test:*)"

	_, ask, reply := c.asked(t, cs, "go test ./x")
	id, _ := ask.data["id"].(string)
	c.post(t, "/api/chat/always", `{"id":"`+id+`"}`, http.StatusNoContent)
	if done := c.next(t)(); done.kind != KindAskDone || done.data["answer"] != "always" {
		t.Errorf("always: %s %v", done.kind, done.data)
	}
	if got := behaviour(t, reply); got != "allow" {
		t.Errorf("always: the tool answered %q", got)
	}
	c.letGo(t)
	c.until(t, KindTurnEnd)

	path := filepath.Join(c.state, "claude", "chat.json")
	store, err := loadChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.folder(a); !slices.Equal(got.Rules, []string{rule}) || got.SessionID != "sess-1" {
		t.Errorf("chat.json keeps %+v for %s: %s", got, a, readText(t, path))
	}
	if !store.rules().Match(a, "Bash", map[string]any{"command": "go test ./y"}) {
		t.Errorf("the reloaded rules don't allow what was saved: %s", readText(t, path))
	}

	// the next one like it gets no card
	c.say(t, "ask")
	frames := c.until(t, KindToolStart)
	if got := behaviour(t, permit(t, cs, "go test ./y")); got != "allow" {
		t.Errorf("a saved rule: the tool answered %q", got)
	}
	c.letGo(t)
	frames = append(frames, c.until(t, KindTurnEnd)...)
	if cards := ofKind(frames, KindAsk); len(cards) != 0 {
		t.Errorf("a saved rule still showed %v", cards)
	}

	// another folder, another claude: a's rule says nothing there
	c.moveTo(t, b)
	c.post(t, "/api/chat/stop", `{}`, http.StatusNoContent)
	c.until(t, KindTurnEnd)
	_, ask, reply = c.asked(t, cs, "go test ./x")
	if ask.data["folder"] != b {
		t.Errorf("after the switch the card's folder = %v, want %s", ask.data["folder"], b)
	}
	id, _ = ask.data["id"].(string)
	c.post(t, "/api/chat/deny", `{"id":"`+id+`"}`, http.StatusNoContent)
	if got := behaviour(t, reply); got != "deny" {
		t.Errorf("in the other folder the tool answered %q", got)
	}
	c.letGo(t)
	c.until(t, KindTurnEnd)
	// a's session didn't go to b
	if argv := c.argv(t); strings.Contains(argv, "--resume") {
		t.Errorf("in %s claude was started with %q", b, argv)
	}

	// back in a, claude resumes a's session, and the seat holds a's rule again
	c.moveTo(t, a)
	c.post(t, "/api/chat/stop", `{}`, http.StatusNoContent)
	c.until(t, KindTurnEnd)
	if argv := c.argv(t); strings.Contains(argv, rule) || !strings.HasSuffix(argv, " --resume sess-1") {
		t.Errorf("in %s claude was started with %q, want its session and not %s", a, argv, rule)
	}
	c.say(t, "ask")
	frames = c.until(t, KindToolStart)
	if got := behaviour(t, permit(t, cs, "go test ./z")); got != "allow" {
		t.Errorf("back in %s the tool answered %q", a, got)
	}
	c.letGo(t)
	frames = append(frames, c.until(t, KindTurnEnd)...)
	if cards := ofKind(frames, KindAsk); len(cards) != 0 {
		t.Errorf("back in %s a saved rule still showed %v", a, cards)
	}
}

// claude runs what --allowedTools covers without asking, so no Bash rule goes
// there: the seat answers each command mid-turn, with a card or without one.
func TestChatSeatDecidesBash(t *testing.T) {
	c := newChatSeat(t, loggedInClaude, "Bash(go test:*)", "Edit")
	c.claudeIs(t, "ready")

	args := strings.Fields(c.argv(t))
	at := slices.Index(args, "--allowedTools")
	if at < 0 {
		t.Fatalf("no --allowedTools in %q", args)
	}
	values := args[at+1:]
	if end := slices.IndexFunc(values, func(a string) bool { return strings.HasPrefix(a, "--") }); end >= 0 {
		values = values[:end]
	}
	if slices.ContainsFunc(values, func(a string) bool { return strings.HasPrefix(a, "Bash") }) ||
		!slices.Equal(values, []string{"Read", "Grep", "Glob"}) {
		t.Errorf("--allowedTools = %q, want Read, Grep and Glob only", values)
	}

	cs := c.mcp(t)
	for _, tc := range []struct {
		command string
		card    bool
	}{
		{command: "git diff"}, // a default rule
		{command: "git diff --output=x", card: true},
		{command: "go test ./..."}, // the saved rule
		{command: "go test ./... ; rm -rf x", card: true},
	} {
		if tc.card {
			_, ask, reply := c.asked(t, cs, tc.command)
			if ask.data["what"] != tc.command {
				t.Errorf("%q: the card asks about %v", tc.command, ask.data["what"])
			}
			id, _ := ask.data["id"].(string)
			c.post(t, "/api/chat/deny", `{"id":"`+id+`"}`, http.StatusNoContent)
			if got := behaviour(t, reply); got != "deny" {
				t.Errorf("%q: the tool answered %q", tc.command, got)
			}
			c.letGo(t)
			c.until(t, KindTurnEnd)
			continue
		}
		c.say(t, "ask")
		frames := c.until(t, KindToolStart)
		// answered while claude is mid-turn, with nobody pressing anything
		if got := behaviour(t, permit(t, cs, tc.command)); got != "allow" {
			t.Errorf("%q: the tool answered %q", tc.command, got)
		}
		c.letGo(t)
		frames = append(frames, c.until(t, KindTurnEnd)...)
		if cards := ofKind(frames, KindAsk); len(cards) != 0 {
			t.Errorf("%q: showed %v, want no card", tc.command, cards)
		}
	}
}

func TestChatStop(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	cs := c.mcp(t)
	_, ask, reply := c.asked(t, cs, "make build")

	c.post(t, "/api/chat/stop", `{}`, http.StatusNoContent)
	stopped := c.until(t, KindTurnEnd)
	if got, want := kindsOf(stopped), []string{KindAskDone, KindToolEnd, KindStatus, KindTurnEnd}; !slices.Equal(got, want) {
		t.Fatalf("stop: %q, want %q", got, want)
	}
	if done := stopped[0].data; done["id"] != ask.data["id"] || done["answer"] != "deny" {
		t.Errorf("stop closed the card with %v", done)
	}
	if end := stopped[1].data; end["id"] != "toolu_ask" || end["summary"] != "stopped" || end["error"] != true {
		t.Errorf("stop ended the tool with %v", end)
	}
	if stopped[2].data["claude"] != "ready" {
		t.Errorf("after a stop claude is %v", stopped[2].data["claude"])
	}
	if got := behaviour(t, reply); got != "deny" {
		t.Errorf("stop: the tool answered %q", got)
	}

	if argv := c.argv(t); !strings.HasSuffix(argv, " --resume sess-1") {
		t.Errorf("after a stop claude was started with %q, want it to resume sess-1", argv)
	}
}

func TestChatClaudeMissingThenLoggedOut(t *testing.T) {
	c := newChatSeat(t, machine.ClaudeStatus{})
	trouble := func(key, word string) frame {
		t.Helper()
		frames := c.until(t, KindTrouble)
		card := frames[len(frames)-1]
		if card.data["key"] != key {
			t.Errorf("trouble = %v, want %s", card.data, key)
		}
		said := ofKind(frames, KindStatus)
		if len(said) == 0 || said[len(said)-1].data["claude"] != word {
			t.Errorf("%s: the strip said %v, want %q", key, said, word)
		}
		return card
	}
	trouble("no_claude", "not installed")
	asked := c.machine.times()
	c.post(t, "/api/chat/send", `{"text":"hello"}`, http.StatusServiceUnavailable)
	trouble("no_claude", "not installed")

	c.machine.set(machine.ClaudeStatus{Installed: true, Said: "no credentials here"})
	c.post(t, "/api/chat/check", `{}`, http.StatusNoContent)
	card := trouble("not_logged_in", "not logged in")
	line, _ := card.data["line"].(string)
	for _, want := range []string{"no credentials here", "open a terminal once and run `claude auth login`"} {
		if !strings.Contains(line, want) {
			t.Errorf("the card says %q, want %q", line, want)
		}
	}
	if got := c.machine.times(); got != asked+2 {
		t.Errorf("claude's status was asked %d times after the first, want 2", got-asked)
	}

	c.machine.set(loggedInClaude)
	c.post(t, "/api/chat/check", `{}`, http.StatusNoContent)
	c.claudeIs(t, "ready")
}

func TestChatLoginFailsMidTurn(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	c.say(t, "auth")
	frames := c.until(t, KindTurnEnd)
	cards := ofKind(frames, KindTrouble)
	if len(cards) != 1 || cards[0].data["key"] != "not_logged_in" {
		t.Fatalf("cards = %v, want one not_logged_in", cards)
	}
	if line, _ := cards[0].data["line"].(string); !strings.Contains(line, "Failed to authenticate") ||
		!strings.Contains(line, loginStep) {
		t.Errorf("the card says %q", line)
	}
	said := ofKind(frames, KindStatus)
	if got := said[len(said)-1].data["claude"]; got != "not logged in" {
		t.Errorf("the turn ends with claude %v, want not logged in", got)
	}
}

func TestChatClaudeDies(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	c.say(t, "die")
	frames := c.until(t, KindTrouble)
	card := frames[len(frames)-1]
	if line, _ := card.data["line"].(string); card.data["key"] != "session_ended" ||
		!strings.Contains(line, "the fake fell over") {
		t.Errorf("card = %v", card.data)
	}
	if slices.Contains(kindsOf(frames), KindTurnEnd) {
		t.Errorf("a turn_end with no result and no stop: %q", kindsOf(frames))
	}
	// the next message starts another, on the same session
	if argv := c.argv(t); !strings.HasSuffix(argv, " --resume sess-1") {
		t.Errorf("started again with %q", argv)
	}
}

func TestChatSwitchFolders(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	a, b := c.project, t.TempDir()
	writeSeat(t, filepath.Join(b, "next-session"), "sess-b")

	if argv := c.argv(t); strings.Contains(argv, "--resume") {
		t.Errorf("in %s claude was first started with %q", a, argv)
	}
	c.runsIn(t, a)
	c.reply(t, "hello from a")

	c.machine.pick(b)
	frames := c.switchTo(t, `{"choose":true}`)
	if folder, events := pastOf(t, frames); folder != b || len(events) != 0 {
		t.Errorf("a folder with no chat yet has the history of %s: %v", folder, events)
	}
	if argv := c.argv(t); strings.Contains(argv, "--resume") {
		t.Errorf("in %s claude was first started with %q", b, argv)
	}
	c.runsIn(t, b)
	c.reply(t, "hello from b")
	if cfg, err := onboard.Saved(c.config); err != nil || cfg.ProjectDir != b {
		t.Errorf("seat.json names %q (%v), want %s", cfg.ProjectDir, err, b)
	}
	store := c.kept(t)
	if idA, idB := store.folder(a).SessionID, store.folder(b).SessionID; idA != "sess-1" || idB != "sess-b" {
		t.Errorf("chat.json keeps %q for a and %q for b, want sess-1 and sess-b", idA, idB)
	}

	frames = c.switchTo(t, dirBody(t, a))
	// the claude that was live ends its turn before the page changes folder
	if got := kindsOf(frames); slices.Index(got, KindTurnEnd) < 0 ||
		slices.Index(got, KindTurnEnd) > slices.Index(got, KindHistory) {
		t.Errorf("a switch sent %q, want a turn_end and then the history", got)
	}
	folder, events := pastOf(t, frames)
	if want := []string{"argv", "cwd", "hello from a"}; folder != a || !slices.Equal(userSaid(events), want) {
		t.Errorf("the history of %s has %q, want that of %s with %q", folder, userSaid(events), a, want)
	}
	got := kindsOf(events)
	for _, kind := range []string{KindUserMsg, KindClaudeText, KindToolStart, KindToolEnd, KindTurnEnd} {
		if !slices.Contains(got, kind) {
			t.Errorf("the history has no %s: %q", kind, got)
		}
	}
	for _, kind := range []string{KindClaudeDelta, KindStatus, KindTrouble, KindHistory} {
		if slices.Contains(got, kind) {
			t.Errorf("the history has a %s: %q", kind, got)
		}
	}
	if argv := c.argv(t); !strings.HasSuffix(argv, " --resume sess-1") {
		t.Errorf("back in %s claude was started with %q, want it to resume sess-1", a, argv)
	}
	c.runsIn(t, a)

	// a tab opened now gets the same chat
	tab := &chatSeat{frames: c.stream(t)}
	next := tab.next(t)
	status, past := next(), next()
	if status.kind != KindStatus || status.data["folder"] != a ||
		!slices.Equal(stringsOf(status.data["recent"]), []string{a, b}) {
		t.Errorf("a new tab opens with %s %v", status.kind, status.data)
	}
	if folder, events := pastOf(t, []frame{past}); folder != a || !slices.Contains(userSaid(events), "hello from a") ||
		slices.Contains(userSaid(events), "hello from b") {
		t.Errorf("a new tab gets the history of %s: %q", folder, userSaid(events))
	}
}

func TestChatAskKeepsItsFolderOnSwitch(t *testing.T) {
	c := newChatSeat(t, loggedInClaude, "Bash(go test:*)")
	c.claudeIs(t, "ready")
	cs := c.mcp(t)
	a, b := c.project, t.TempDir()

	_, ask, reply := c.asked(t, cs, "make build")
	id, _ := ask.data["id"].(string)
	if ask.data["folder"] != a {
		t.Errorf("the card's folder = %v, want %s", ask.data["folder"], a)
	}
	c.machine.pick(b)
	frames := c.switchTo(t, `{"choose":true}`)
	done := ofKind(frames, KindAskDone)
	if len(done) != 1 || done[0].data["id"] != id || done[0].data["answer"] != "deny" {
		t.Errorf("the switch closed the card with %v", done)
	}
	if got := behaviour(t, reply); got != "deny" {
		t.Errorf("the switch: the tool answered %q", got)
	}
	c.post(t, "/api/chat/allow", `{"id":"`+id+`"}`, http.StatusConflict)

	// a's rule says nothing in b: the same command asks there
	_, ask, reply = c.asked(t, cs, "go test ./x")
	if ask.data["folder"] != b {
		t.Errorf("after the switch the card's folder = %v, want %s", ask.data["folder"], b)
	}
	other, _ := ask.data["id"].(string)
	c.post(t, "/api/chat/deny", `{"id":"`+other+`"}`, http.StatusNoContent)
	if got := behaviour(t, reply); got != "deny" {
		t.Errorf("in the other folder the tool answered %q", got)
	}
	c.letGo(t)
	c.until(t, KindTurnEnd)

	// the card and how it closed are in a's history, and nothing of b's
	_, events := pastOf(t, c.switchTo(t, dirBody(t, a)))
	asks, closed := ofKind(events, KindAsk), ofKind(events, KindAskDone)
	if len(asks) != 1 || asks[0].data["id"] != id || asks[0].data["folder"] != a ||
		len(closed) != 1 || closed[0].data["id"] != id {
		t.Errorf("a's history has the cards %v closed by %v", asks, closed)
	}
}

func TestChatSessionEnded(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	die := func() {
		t.Helper()
		c.say(t, "die")
		frames := c.until(t, KindTrouble)
		card := frames[len(frames)-1].data
		said, _ := card["said"].(string)
		if card["key"] != "session_ended" || card["action"] != "pick up where it left off" || card["fresh"] != false ||
			!strings.Contains(said, "the fake fell over") {
			t.Errorf("card = %v", card)
		}
		if slices.Contains(kindsOf(frames), KindTurnEnd) {
			t.Errorf("a turn_end with no result and no stop: %q", kindsOf(frames))
		}
		statuses := ofKind(frames, KindStatus)
		if got := statuses[len(statuses)-1].data["claude"]; got != "session ended" {
			t.Errorf("the strip says %v", got)
		}
	}

	die()
	c.post(t, "/api/chat/resume", `{}`, http.StatusNoContent)
	c.claudeIs(t, "ready")
	if argv := c.argv(t); !strings.HasSuffix(argv, " --resume sess-1") {
		t.Errorf("picked up with %q", argv)
	}

	die()
	writeSeat(t, filepath.Join(c.project, "next-session"), "sess-2")
	c.post(t, "/api/chat/fresh", `{}`, http.StatusNoContent)
	c.claudeIs(t, "ready")
	if argv := c.argv(t); strings.Contains(argv, "--resume") {
		t.Errorf("a fresh chat resumes: %q", argv)
	}
	if got := c.kept(t).folder(c.project).SessionID; got != "sess-2" {
		t.Errorf("chat.json keeps %q, want the fresh chat's sess-2", got)
	}

	// fresh with a claude that is live ends it first
	writeSeat(t, filepath.Join(c.project, "next-session"), "sess-3")
	c.post(t, "/api/chat/fresh", `{}`, http.StatusNoContent)
	c.until(t, KindTurnEnd)
	c.claudeIs(t, "ready")
	if argv := c.argv(t); strings.Contains(argv, "--resume") {
		t.Errorf("a second fresh chat resumes: %q", argv)
	}
	if got := c.kept(t).folder(c.project).SessionID; got != "sess-3" {
		t.Errorf("chat.json keeps %q, want sess-3", got)
	}
}

func TestChatSessionGone(t *testing.T) {
	c := seededChatSeat(t, loggedInClaude, "sess-gone")
	frames := c.until(t, KindTrouble) // opening the page tried to resume it
	card := frames[len(frames)-1].data
	said, _ := card["said"].(string)
	if card["key"] != "session_ended" || card["fresh"] != true || card["action"] != "start a fresh chat" ||
		!strings.Contains(said, "No conversation found with session ID: sess-gone") {
		t.Errorf("card = %v", card)
	}
	if got := c.kept(t).folder(c.project).SessionID; got != "" {
		t.Errorf("chat.json still keeps %q", got)
	}
	c.post(t, "/api/chat/fresh", `{}`, http.StatusNoContent)
	c.claudeIs(t, "ready")
	if argv := c.argv(t); strings.Contains(argv, "--resume") {
		t.Errorf("a fresh chat resumes: %q", argv)
	}
	if got := c.kept(t).folder(c.project).SessionID; got != "sess-1" {
		t.Errorf("chat.json keeps %q, want sess-1", got)
	}
}

// reload opens another tab on a chat whose session has ended. The tab has to open
// with the strip saying so, the history and the card, which is returned, and no
// claude is to be started for it.
func (c *chatSeat) reload(t *testing.T) map[string]any {
	t.Helper()
	tab := &chatSeat{frames: c.stream(t)}
	frames := tab.until(t, KindTrouble)
	if got, want := kindsOf(frames), []string{KindStatus, KindHistory, KindTrouble}; !slices.Equal(got, want) {
		t.Fatalf("a reloaded tab opens with %q, want %q", got, want)
	}
	if got := frames[0].data["claude"]; got != "session ended" {
		t.Errorf("a reloaded tab's strip says %v, want session ended", got)
	}
	// a start for this tab would show here. Provisional: nothing here can wait for
	// the chat's goroutines, so this is only time enough for one to have begun
	grace := time.After(500 * time.Millisecond)
	for {
		select {
		case f, open := <-tab.frames:
			if !open {
				t.Fatal("the stream ended")
			}
			if f.kind == KindStatus && f.data["claude"] == "ready" {
				t.Fatal("a reloaded tab started claude")
			}
		case <-grace:
			return frames[len(frames)-1].data
		}
	}
}

// startsIn is how many claudes the fake's record says were started.
func startsIn(t *testing.T, record string) int {
	t.Helper()
	var starts int
	for _, line := range strings.Split(readText(t, record), "\n") {
		if strings.HasPrefix(line, "start ") {
			starts++
		}
	}
	return starts
}

func TestChatReloadKeepsSessionEnded(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record")
	t.Setenv("VGZ_FAKE_RECORD", record)
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	// dies, then reloads: the tab gets the card that was shown, and starts nothing
	dieAndReload := func(started int) {
		t.Helper()
		c.say(t, "die")
		frames := c.until(t, KindTrouble)
		card := c.reload(t)
		said, _ := card["said"].(string)
		if card["key"] != "session_ended" || card["fresh"] != false || card["action"] != "pick up where it left off" ||
			!strings.Contains(said, "the fake fell over") {
			t.Errorf("a reloaded tab's card = %v", card)
		}
		if first := frames[len(frames)-1].data; fmt.Sprint(card) != fmt.Sprint(first) {
			t.Errorf("a reloaded tab's card = %v, want %v", card, first)
		}
		if got := startsIn(t, record); got != started {
			t.Errorf("claude was started %d times, want %d", got, started)
		}
	}

	dieAndReload(1)
	c.post(t, "/api/chat/resume", `{}`, http.StatusNoContent)
	c.claudeIs(t, "ready")
	if argv := c.argv(t); !strings.HasSuffix(argv, " --resume sess-1") {
		t.Errorf("picked up with %q", argv)
	}

	dieAndReload(2)
	c.post(t, "/api/chat/fresh", `{}`, http.StatusNoContent)
	c.claudeIs(t, "ready")
	if argv := c.argv(t); strings.Contains(argv, "--resume") {
		t.Errorf("a fresh chat resumes: %q", argv)
	}
}

func TestChatReloadKeepsSessionGone(t *testing.T) {
	record := filepath.Join(t.TempDir(), "record")
	t.Setenv("VGZ_FAKE_RECORD", record)
	c := seededChatSeat(t, loggedInClaude, "sess-gone")
	c.until(t, KindTrouble) // opening the page tried to resume it

	card := c.reload(t)
	said, _ := card["said"].(string)
	if card["key"] != "session_ended" || card["fresh"] != true || card["action"] != "start a fresh chat" ||
		!strings.Contains(said, "No conversation found with session ID: sess-gone") {
		t.Errorf("a reloaded tab's card = %v", card)
	}
	if got := startsIn(t, record); got != 1 {
		t.Errorf("claude was started %d times, want once", got)
	}
	c.post(t, "/api/chat/fresh", `{}`, http.StatusNoContent)
	c.claudeIs(t, "ready")
	if argv := c.argv(t); strings.Contains(argv, "--resume") {
		t.Errorf("a fresh chat resumes: %q", argv)
	}
}

func TestChatSwitchLeavesSessionEnded(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	c.say(t, "die")
	c.until(t, KindTrouble)
	c.reload(t)

	b := t.TempDir()
	c.machine.pick(b)
	c.switchTo(t, `{"choose":true}`)
	c.runsIn(t, b)
}

func TestChatPickerAddsRecent(t *testing.T) {
	c := newChatSeat(t, loggedInClaude)
	c.claudeIs(t, "ready")
	a, b, room := c.project, t.TempDir(), t.TempDir()
	var keys map[string]string
	if err := json.Unmarshal([]byte(readText(t, c.config)), &keys); err != nil {
		t.Fatal(err)
	}
	keys["room_dir"] = room
	data, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	writeSeat(t, c.config, string(data))

	// a cancelled picker changes nothing
	c.post(t, "/api/chat/folder", `{"choose":true}`, http.StatusNoContent)
	// only a recent folder is taken by name, and one thing at a time
	for _, body := range []string{dirBody(t, b), `{}`, `{"choose":true,"dir":"x"}`} {
		c.post(t, "/api/chat/folder", body, http.StatusBadRequest)
	}
	if got := c.kept(t).recent(); !slices.Equal(got, []string{a}) {
		t.Errorf("recent = %q, want %s only", got, a)
	}
	if cfg, err := onboard.Saved(c.config); err != nil || cfg.ProjectDir != a {
		t.Errorf("seat.json names %q (%v), want %s", cfg.ProjectDir, err, a)
	}

	c.machine.pick(b + string(filepath.Separator)) // as the mac's picker answers
	frames := c.switchTo(t, `{"choose":true}`)
	status := frames[len(frames)-1].data
	if status["folder"] != b || status["room_folder"] != room ||
		!slices.Equal(stringsOf(status["recent"]), []string{b, a}) {
		t.Errorf("status = %v, want %s first of the recent folders and %s the room's", status, b, room)
	}
	if got := c.kept(t).recent(); !slices.Equal(got, []string{b, a}) {
		t.Errorf("chat.json's recent = %q", got)
	}
	if cfg, err := onboard.Saved(c.config); err != nil || cfg.ProjectDir != b || cfg.RoomDir != room {
		t.Errorf("seat.json = %+v (%v)", cfg, err)
	}
}

func TestChatLog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state", "chats")
	a, b := filepath.Clean("/code/a"), filepath.Clean("/code/b")
	file := func(folder string) string {
		sum := sha256.Sum256([]byte(folder))
		return filepath.Join(dir, hex.EncodeToString(sum[:])+".jsonl")
	}
	add := func(l *chatLog, folder, text string) {
		t.Helper()
		if err := l.add(folder, KindUserMsg, UserMsg{Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	// load reads as a seat that has just started would
	load := func(folder string) []string {
		t.Helper()
		events, err := newChatLog(dir).load(folder)
		if err != nil || events == nil {
			t.Fatalf("load %s: %v, %v", folder, events, err)
		}
		var texts []string
		for _, event := range events {
			var said UserMsg
			if err := json.Unmarshal(event.Data, &said); err != nil || event.Kind != KindUserMsg {
				t.Fatalf("%s: a %s %s (%v)", folder, event.Kind, event.Data, err)
			}
			texts = append(texts, said.Text)
		}
		return texts
	}
	if got := load(a); len(got) != 0 {
		t.Errorf("a folder with no chat has %q", got)
	}

	l := newChatLog(dir)
	var wantA, wantB []string
	for i := range 510 {
		add(l, a, strconv.Itoa(i))
		wantA = append(wantA, strconv.Itoa(i))
		if i%100 == 0 { // the other folder's, in between
			add(l, b+string(filepath.Separator), "b"+strconv.Itoa(i))
			wantB = append(wantB, "b"+strconv.Itoa(i))
		}
	}
	if got := load(a); !slices.Equal(got, wantA[10:]) {
		t.Errorf("a has %d events, %q, want the last 500 in order", len(got), got)
	}
	if got := load(b); !slices.Equal(got, wantB) {
		t.Errorf("b has %q, want %q", got, wantB)
	}
	data, err := os.ReadFile(file(a))
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(data, []byte("\n")); n != 500 {
		t.Errorf("a's file has %d lines, want 500", n)
	}
	if runtime.GOOS != "windows" { // windows has no such modes
		for path, want := range map[string]fs.FileMode{dir: 0o700, file(a): 0o600, file(b): 0o600} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != want {
				t.Errorf("%s: mode %o, want %o", path, got, want)
			}
		}
	}

	// what can't be read is passed over, and a line cut short doesn't take the
	// next one with it
	c := filepath.Clean("/code/c")
	writeSeat(t, file(c), `{"kind":"user_msg","data":{"text":"one"}}`+"\nnot json\n{}\n"+`{"kind":"user_msg","da`)
	if got := load(c); !slices.Equal(got, []string{"one"}) {
		t.Errorf("a broken file gives %q", got)
	}
	add(newChatLog(dir), c, "two")
	if got := load(c); !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("after an add to a broken file: %q", got)
	}
}

func TestChatStoreRecent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude", "chat.json")
	st, err := loadChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := st.recent(); got == nil || len(got) != 0 {
		t.Errorf("a new store's recent = %#v, want an empty list", got)
	}
	dirs := func(ns ...int) []string {
		var out []string
		for _, n := range ns {
			out = append(out, filepath.Clean("/code/"+strconv.Itoa(n)))
		}
		return out
	}
	for i := range 10 {
		if err := st.addRecent("/code/" + strconv.Itoa(i) + "/"); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := st.recent(), dirs(9, 8, 7, 6, 5, 4, 3, 2); !slices.Equal(got, want) {
		t.Errorf("recent = %q, want %q", got, want)
	}
	if err := st.addRecent("/code/5"); err != nil {
		t.Fatal(err)
	}
	want := dirs(5, 9, 8, 7, 6, 4, 3, 2)
	got := st.recent()
	if !slices.Equal(got, want) {
		t.Errorf("recent = %q, want %q", got, want)
	}
	got[0] = "changed"
	if got := st.recent(); !slices.Equal(got, want) {
		t.Errorf("a change to what recent gave reached the store: %q", got)
	}

	// a session is forgotten only while it is still the one saved
	dir := dirs(5)[0]
	if err := st.saveSession(dir, "sess-new"); err != nil {
		t.Fatal(err)
	}
	if err := st.forgetSession(dir, "sess-old"); err != nil {
		t.Fatal(err)
	}
	again, err := loadChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(again.recent(), want) || again.folder(dir).SessionID != "sess-new" {
		t.Errorf("reloaded: %q, session %q", again.recent(), again.folder(dir).SessionID)
	}
	if err := again.forgetSession(dir, "sess-new"); err != nil {
		t.Fatal(err)
	}
	if again, err = loadChatStore(path); err != nil || again.folder(dir).SessionID != "" {
		t.Errorf("after forgetting it: %q (%v)", again.folder(dir).SessionID, err)
	}

	// a file from before there were recent folders has none
	writeSeat(t, path, `{"folders":{}}`)
	if old, err := loadChatStore(path); err != nil || len(old.recent()) != 0 {
		t.Errorf("an older file: %q (%v)", old.recent(), err)
	}
}

func TestAPITrouble(t *testing.T) {
	for text, want := range map[string]struct{ word, key string }{
		"Failed to authenticate. API Error: 401": {"not logged in", "not_logged_in"},
		"API Error: 401 invalid x-api-key":       {"not logged in", "not_logged_in"},
		"API Error: 529 overloaded":              {"api error", "claude_error"},
		"You've hit your limit":                  {"usage limit", "usage_limit"},
	} {
		word, card := apiTrouble(text)
		if word != want.word || card.Key != want.key || !strings.Contains(card.Line, text) {
			t.Errorf("%q: %q %+v, want %q %s", text, word, card, want.word, want.key)
		}
		if said := strings.ToLower(card.Title + card.Line); want.key != "usage_limit" && strings.Contains(said, "usage limit") {
			t.Errorf("%q is called a usage limit: %+v", text, card)
		}
	}
}

// The same holds for a message claude marked and for a failed result.
func TestAuthIsNotAUsageLimit(t *testing.T) {
	const text = "Failed to authenticate. API Error: 401"
	for name, ev := range map[string]claude.Event{
		"usage limit": claude.UsageLimit{Text: text},
		"result":      claude.Result{Subtype: "success", IsError: true, Text: text},
	} {
		t.Run(name, func(t *testing.T) {
			c := &chat{feed: newFeed(), store: &chatStore{}, tools: map[string]openTool{}}
			live := &liveClaude{}
			c.live = live
			pushed := c.feed.subscribe()
			c.take(live, ev)
			var keys []string
			for range len(pushed) {
				if card, ok := (<-pushed).Data.(Trouble); ok {
					keys = append(keys, card.Key)
				}
			}
			if !slices.Equal(keys, []string{"not_logged_in"}) || c.word != "not logged in" {
				t.Errorf("cards %q, claude %q", keys, c.word)
			}
		})
	}
}

func TestClaudeEnded(t *testing.T) {
	card := claudeEnded(errors.New("exit status 1"),
		[]string{"1", "2", "3", "4", "5", "No conversation found with session ID: sess-0"})
	const said = "2\n3\n4\n5\nNo conversation found with session ID: sess-0"
	if want := (Trouble{
		Key: "session_ended", Title: "claude couldn't find the conversation to pick up.",
		Line: "exit status 1\nclaude said: " + said, Action: "start a fresh chat", Said: said, Fresh: true,
	}); card != want {
		t.Errorf("card = %+v, want %+v", card, want)
	}
	if card, want := claudeEnded(nil, nil), (Trouble{
		Key: "session_ended", Title: "claude stopped unexpectedly.", Action: "pick up where it left off",
	}); card != want {
		t.Errorf("with nothing said: %+v", card)
	}
}

func TestRuleFor(t *testing.T) {
	bash := func(command string) seatmcp.Ask {
		input, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		return seatmcp.Ask{Tool: "Bash", Input: input}
	}
	for command, want := range map[string]string{
		"go test ./x":         "Bash(go test:*)",
		"go test":             "Bash(go test:*)",
		"ls":                  "Bash(ls:*)",
		"git push origin":     "Bash(git push:*)",
		"":                    "",
		"   ":                 "",
		"make; rm -rf x":      "",
		"make && make test":   "",
		"cat a | sh":          "",
		"echo x > f":          "",
		"sort < f":            "",
		"echo `id`":           "",
		"echo $HOME":          "",
		"ls\nrm x":            "",
		"git diff --output=x": "",
		"git diff --output x": "",
		"git log --ext-diff":  "",
		`git diff "--output"`: "",
		`grep "a b" f`:        "",
		"date +%s":            "",
		"echo hi!":            "",
		"(cd x":               "",
		"rm *":                "",
		" ls":                 "",                // the rule wouldn't allow it the next time
		"go  test":            "",                // nor this
		`grep -r "a b"`:       "Bash(grep -r:*)", // the quote isn't in the rule
		"git diff":            "Bash(git diff:*)",
		"go test ./...":       "Bash(go test:*)",
		"ls -la":              "Bash(ls -la:*)",
		// the first words don't say what these run or delete
		"bash -c ls":                "",
		"/bin/sh -c ls":             "",
		"'bash' -c ls":              "",
		"python3 -c x":              "",
		"env FOO=1 ls":              "",
		"sudo ls":                   "",
		"xargs rm":                  "",
		"find . -exec rm {} +":      "",
		"find . -delete":            "",
		"git -c core.pager=x log":   "",
		"git --exec-path=/x status": "",
	} {
		if got := ruleFor(bash(command)); got != want {
			t.Errorf("%q: rule %q, want %q", command, got, want)
		}
	}
	for _, input := range []string{`{}`, `{"command":7}`, `not json`} {
		if got := ruleFor(seatmcp.Ask{Tool: "Bash", Input: json.RawMessage(input)}); got != "" {
			t.Errorf("Bash with %s: rule %q, want none", input, got)
		}
	}
	for tool, want := range map[string]string{
		"Edit": "Edit", "mcp__veganizer__inbox": "mcp__veganizer__inbox",
		`say"`: "", "100%": "", "now!": "",
	} {
		if got := ruleFor(seatmcp.Ask{Tool: tool, Input: json.RawMessage(`{}`)}); got != want {
			t.Errorf("%s: rule %q, want %q", tool, got, want)
		}
	}
}

func TestChatStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude", "chat.json")
	st, err := loadChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("loading made %s (%v)", path, err)
	}
	for _, err := range []error{
		st.saveSession("/code/a/", "sess-a"),
		st.saveRule("/code/a", "Edit"),
		st.saveRule("/code/a", "Edit"),
		st.saveRule("/code/b", "Write"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Clean("/code/a")
	var file chatFile
	if err := json.Unmarshal([]byte(readText(t, path)), &file); err != nil {
		t.Fatal(err)
	}
	if got := file.Folders[dir]; got.SessionID != "sess-a" || !slices.Equal(got.Rules, []string{"Edit"}) {
		t.Errorf("chat.json = %s", readText(t, path))
	}
	again, err := loadChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	rules := again.rules()
	if !rules.Match(dir, "Edit", nil) || rules.Match(dir, "Write", nil) || again.folder(dir).SessionID != "sess-a" {
		t.Errorf("reloaded: %+v", again.folder(dir))
	}

	// a broken file is said to be, and holds nothing
	writeSeat(t, path, "not json")
	broken, err := loadChatStore(path)
	if err == nil || broken == nil || broken.folder(dir).SessionID != "" {
		t.Errorf("a broken file: %v", err)
	}
}
