package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/home"
	"veganizer/internal/inbox"
	"veganizer/internal/persona"
)

const (
	owner     = "U0OWNER"
	reviews   = "C0PR"
	link      = "https://github.com/acme/billing-api/pull/412"
	postTS    = "100.1"
	terse     = "terse reviewer: blocking issues first, no praise, no filler."
	looksFine = `{"result":"looks fine"}`
	prDiff    = "diff --git a/main.go b/main.go\n+func added() {}\n"
	prJSON    = `{"title":"add a func","body":"","baseRefName":"main","headRefName":"add"}`
)

type fakeRunner struct {
	started chan struct{} // gets a value when claude starts to block

	mu       sync.Mutex
	missing  string           // a name LookPath doesn't find
	block    bool             // claude waits for its ctx to end
	output   string           // claude's stdout
	fail     map[string]error // by step: "clone", "checkout", "diff", "view" or "claude"
	plant    string           // when set, checkout leaves .veganizer as a symlink to this dir
	cmds     []Cmd
	checkout bool   // claude found the file the clone wrote
	diff     string // .veganizer/pr.diff as claude found it
	meta     string // .veganizer/pr.json as claude found it
	ctxErr   error  // why a blocked claude was ended
}

func (f *fakeRunner) LookPath(name string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == f.missing {
		return "", exec.ErrNotFound
	}
	return "/fake/bin/" + name, nil
}

func (f *fakeRunner) Run(ctx context.Context, c Cmd) ([]byte, error) {
	var step string
	switch {
	case c.Name == "/fake/bin/claude":
		step = "claude"
	case len(c.Args) > 0 && c.Args[0] == "repo":
		step = "clone"
	case len(c.Args) > 1 && c.Args[0] == "pr":
		step = c.Args[1]
	}
	f.mu.Lock()
	f.cmds = append(f.cmds, c)
	if step == "claude" {
		_, err := os.Stat(filepath.Join(c.Dir, "README.md"))
		f.checkout = err == nil
		// A file that can't be read stays empty, which the test catches.
		diff, _ := os.ReadFile(filepath.Join(c.Dir, ".veganizer", "pr.diff"))
		meta, _ := os.ReadFile(filepath.Join(c.Dir, ".veganizer", "pr.json"))
		f.diff, f.meta = string(diff), string(meta)
	}
	block, output, plant, err := f.block, f.output, f.plant, f.fail[step]
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	switch step {
	case "clone":
		// A file in the checkout, so that removing it has to be recursive.
		return nil, os.WriteFile(filepath.Join(c.Args[3], "README.md"), []byte("x"), 0o600)
	case "checkout":
		if plant != "" {
			return nil, os.Symlink(plant, filepath.Join(c.Dir, ".veganizer"))
		}
	case "diff":
		return []byte(prDiff), nil
	case "view":
		return []byte(prJSON), nil
	case "claude":
		if !block {
			return []byte(output), nil
		}
		f.started <- struct{}{}
		<-ctx.Done()
		f.mu.Lock()
		f.ctxErr = ctx.Err()
		f.mu.Unlock()
		return nil, ctx.Err()
	}
	return nil, nil
}

func (f *fakeRunner) ran() []Cmd {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cmds)
}

func (f *fakeRunner) ended() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ctxErr
}

type fakeSlack struct {
	mu       sync.Mutex
	messages map[string]string // channel message text by ts
	reads    []slack.GetConversationHistoryParameters
	posts    []url.Values
}

func (f *fakeSlack) PostMessageContext(_ context.Context, channel string, opts ...slack.MsgOption) (string, string, error) {
	_, values, err := slack.UnsafeApplyMsgOptions("", channel, "", opts...)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, values)
	return channel, "200.1", err
}

func (f *fakeSlack) GetConversationHistoryContext(_ context.Context, p *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads = append(f.reads, *p)
	resp := &slack.GetConversationHistoryResponse{}
	if text, ok := f.messages[p.Latest]; ok {
		resp.Messages = []slack.Message{{Msg: slack.Msg{Timestamp: p.Latest, Text: text}}}
	}
	return resp, nil
}

func (f *fakeSlack) posted() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.posts)
}

// fakeChat is home's side of slack; it records what home tells the owner.
type fakeChat struct{ told []string }

func (c *fakeChat) PostEphemeralContext(_ context.Context, channel, _ string, opts ...slack.MsgOption) (string, error) {
	_, values, err := slack.UnsafeApplyMsgOptions("", channel, "", opts...)
	c.told = append(c.told, values.Get("text"))
	return "", err
}

func (c *fakeChat) OpenViewContext(context.Context, string, slack.ModalViewRequest) (*slack.ViewResponse, error) {
	return &slack.ViewResponse{}, nil
}

// idleClock never fires, so home's publisher sends nothing.
type idleClock struct{}

func (idleClock) Now() time.Time                  { return time.Time{} }
func (idleClock) AfterFunc(time.Duration, func()) {}

type rig struct {
	t              *testing.T
	in             *inbox.Inbox
	api            *fakeSlack
	run            *fakeRunner
	svc            *Service
	home           *home.Service // posts and cancels through svc, as in the seat
	chat           *fakeChat
	temp           string
	saves, changes atomic.Int32
}

func newRig(t *testing.T) *rig {
	t.Helper()
	in := inbox.New(inbox.Options{})
	personas := persona.New(in, persona.Defaults("C0ROOM", reviews))
	r := &rig{
		t:    t,
		in:   in,
		api:  &fakeSlack{messages: map[string]string{postTS: "new pr <" + link + "|billing-api #412>"}},
		run:  &fakeRunner{started: make(chan struct{}, 8), output: looksFine, fail: map[string]error{}},
		chat: &fakeChat{},
		temp: t.TempDir(),
	}
	r.svc = &Service{
		Inbox:     in,
		Personas:  personas,
		API:       r.api,
		Runner:    r.run,
		OwnerID:   owner,
		ChannelID: reviews,
		TempBase:  r.temp,
		Save:      func() error { r.saves.Add(1); return nil },
		Changed:   func() { r.changes.Add(1) },
	}
	r.home = &home.Service{
		Inbox:     in,
		Personas:  personas,
		Poster:    r.svc,
		API:       r.chat,
		Publisher: &home.Publisher{UserID: owner, Clock: idleClock{}},
		OwnerID:   owner,
		Build:     func() home.State { return home.State{} },
	}
	t.Cleanup(r.stopAll)
	return r
}

func (r *rig) stopAll() {
	r.svc.mu.Lock()
	var jobs []*job
	for _, j := range r.svc.jobs {
		jobs = append(jobs, j)
	}
	r.svc.mu.Unlock()
	for _, j := range jobs {
		j.cancel()
		<-j.done
	}
}

// wait blocks until the item's review has ended.
func (r *rig) wait(id string) {
	r.t.Helper()
	r.svc.mu.Lock()
	j := r.svc.jobs[id]
	r.svc.mu.Unlock()
	if j == nil {
		r.t.Fatalf("no review was started for %s", id)
	}
	select {
	case <-j.done:
	case <-time.After(10 * time.Second): // only a hung test gets here
		r.t.Fatalf("review %s did not end", id)
	}
}

func (r *rig) waitStarted() {
	r.t.Helper()
	select {
	case <-r.run.started:
	case <-time.After(10 * time.Second): // only a hung test gets here
		r.t.Fatal("claude did not start")
	}
}

// send delivers an inner event the way slack-go parses it off the socket.
func (r *rig) send(inner map[string]any) {
	r.t.Helper()
	raw, err := json.Marshal(map[string]any{"type": "event_callback", "event": inner})
	if err != nil {
		r.t.Fatal(err)
	}
	evt, err := slackevents.ParseEvent(raw, slackevents.OptionNoVerifyToken())
	if err != nil {
		r.t.Fatal(err)
	}
	r.svc.EventsAPI(context.Background(), evt)
}

func reaction(user, name, channel, ts string) map[string]any {
	return map[string]any{"type": "reaction_added", "user": user, "reaction": name,
		"item": map[string]any{"type": "message", "channel": channel, "ts": ts}}
}

func mention(user, text, channel, ts, thread string) map[string]any {
	return map[string]any{"type": "app_mention", "user": user, "text": text, "channel": channel,
		"ts": ts, "thread_ts": thread}
}

func ownerEyes() map[string]any { return reaction(owner, "eyes", reviews, postTS) }

// click presses a button on the home tab as the owner.
func (r *rig) click(action, id string) {
	r.t.Helper()
	it := r.item(id)
	var cb slack.InteractionCallback
	cb.Type = slack.InteractionTypeBlockActions
	cb.User.ID = owner
	cb.View.Type = slack.VTHomeTab
	cb.View.PrivateMetadata = fmt.Sprintf(`{"v":{%q:%d}}`, id, it.Version)
	cb.ActionCallback.BlockActions = []*slack.BlockAction{{ActionID: action, Value: id}}
	r.home.Interactive(context.Background(), cb)
	if len(r.chat.told) != 0 {
		r.t.Fatalf("%s %s: owner was told %q", action, id, r.chat.told)
	}
}

func (r *rig) item(id string) inbox.Item {
	r.t.Helper()
	it, ok := r.in.Get(id)
	if !ok {
		r.t.Fatalf("no item %s; open: %+v", id, r.in.Open())
	}
	return it
}

// only asserts that id is the one open item and is in state.
func (r *rig) only(id string, state inbox.State) {
	r.t.Helper()
	open := r.in.Open()
	if len(open) != 1 || open[0].ID != id || open[0].Kind != inbox.KindReview || open[0].State != state {
		r.t.Fatalf("open = %+v, want only %s in %s", open, id, state)
	}
}

func (r *rig) none() {
	r.t.Helper()
	if open := r.in.Open(); len(open) != 0 {
		r.t.Fatalf("open = %+v, want none", open)
	}
	if cmds := r.run.ran(); len(cmds) != 0 {
		r.t.Fatalf("ran %+v, want nothing", cmds)
	}
}

func (r *rig) cleanedUp() {
	r.t.Helper()
	left, err := os.ReadDir(r.temp)
	if err != nil {
		r.t.Fatal(err)
	}
	if len(left) != 0 {
		r.t.Fatalf("checkout left behind: %v", left)
	}
}

func (r *rig) nothingPosted() {
	r.t.Helper()
	if posts := r.api.posted(); len(posts) != 0 {
		r.t.Fatalf("posted %v, want nothing", posts)
	}
}

func TestOwnerEyesStartsOneReview(t *testing.T) {
	r := newRig(t)
	r.run.block = true
	r.api.messages["100.2"] = "lunch? https://github.com/acme/billing-api/issues/3"

	for _, e := range []map[string]any{
		reaction("U0OTHER", "eyes", reviews, postTS),
		reaction(owner, "+1", reviews, postTS),
		reaction(owner, "eyes", reviews, "100.2"),
		reaction(owner, "eyes", "C0ROOM", postTS),
		reaction(owner, "eyes", reviews, "999.9"), // no such channel message
	} {
		r.send(e)
		r.none()
	}

	r.send(ownerEyes())
	r.only("pr-412", inbox.StateReviewing)
	if p := r.item("pr-412").Persona; p.Name != "nitpick" || p.IconEmoji != ":face_with_monocle:" {
		t.Errorf("persona = %+v", p)
	}
	if r.saves.Load() == 0 || r.changes.Load() == 0 {
		t.Errorf("saves = %d, changes = %d, want both after the new item", r.saves.Load(), r.changes.Load())
	}
	want := slack.GetConversationHistoryParameters{
		ChannelID: reviews, Latest: postTS, Oldest: postTS, Inclusive: true, Limit: 1}
	if got := r.api.reads[len(r.api.reads)-1]; got != want {
		t.Errorf("history read = %+v, want %+v", got, want)
	}

	r.send(ownerEyes())
	// The same pull request from another post, spelled differently.
	r.api.messages["100.3"] = "again https://github.com/Acme/Billing-API/pull/412/files"
	r.send(reaction(owner, "eyes", reviews, "100.3"))
	r.only("pr-412", inbox.StateReviewing)
}

func TestNoReviewChannelStartsNothing(t *testing.T) {
	r := newRig(t)
	r.svc.ChannelID = ""
	r.send(reaction(owner, "eyes", "", postTS))
	r.send(mention(owner, link, "", "101.1", ""))
	r.none()
}

// slackevents' own mapping holds values; the parser hands out pointers.
func TestValueEventsAreHandled(t *testing.T) {
	for name, data := range map[string]any{
		"reaction": slackevents.ReactionAddedEvent{User: owner, Reaction: "eyes",
			Item: slackevents.Item{Channel: reviews, Timestamp: postTS}},
		"mention": slackevents.AppMentionEvent{User: owner, Channel: reviews, Text: link, TimeStamp: "101.1"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.run.block = true
			r.svc.EventsAPI(context.Background(), slackevents.EventsAPIEvent{
				InnerEvent: slackevents.EventsAPIInnerEvent{Data: data}})
			r.only("pr-412", inbox.StateReviewing)
		})
	}
}

func TestMentionThatStartsNothing(t *testing.T) {
	r := newRig(t)
	r.api.messages["100.2"] = "no link here"
	for _, e := range []map[string]any{
		mention("U0OTHER", "<@U0BOT> "+link, reviews, "101.1", ""),
		mention("U0OTHER", "<@U0BOT> look", reviews, "101.2", postTS),
		mention(owner, "<@U0BOT> hello", reviews, "101.3", ""),
		mention(owner, "<@U0BOT> <"+link+">", "C0ROOM", "101.4", ""),
		mention(owner, "<@U0BOT> look", "C0ROOM", "101.5", postTS),
		mention(owner, "<@U0BOT> look", reviews, "101.6", "100.2"),
	} {
		r.send(e)
		r.none()
	}
}

func TestOwnerMentionStartsOneReview(t *testing.T) {
	for _, c := range []struct {
		name, text, thread, wantThread string
	}{
		{"link in the text", "<@U0BOT> <" + link + ">", "", "101.1"},
		{"link in a thread reply", "<@U0BOT> <" + link + ">", "50.1", "50.1"},
		{"reply under a pr post", "<@U0BOT> review this", postTS, postTS},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.send(mention(owner, c.text, reviews, "101.1", c.thread))
			r.wait("pr-412")
			r.only("pr-412", inbox.StateDraftReady)

			// Open as a draft, it still takes no second review.
			r.send(mention(owner, c.text, reviews, "101.1", c.thread))
			r.send(ownerEyes())
			r.only("pr-412", inbox.StateDraftReady)

			r.click("approve", "pr-412")
			posts := r.api.posted()
			if len(posts) != 1 || posts[0].Get("thread_ts") != c.wantThread {
				t.Fatalf("posts = %v, want one in thread %s", posts, c.wantThread)
			}
		})
	}
}

func TestEyesAndMentionGiveOneReview(t *testing.T) {
	m := mention(owner, "<@U0BOT> "+link, reviews, "101.1", "")
	for name, events := range map[string][]map[string]any{
		"eyes first":    {ownerEyes(), m},
		"mention first": {m, ownerEyes()},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.run.block = true
			for _, e := range events {
				r.send(e)
			}
			r.only("pr-412", inbox.StateReviewing)
		})
	}
}

func TestWorkerRunsCommandsAndDrafts(t *testing.T) {
	r := newRig(t)
	r.send(ownerEyes())
	r.wait("pr-412")

	cmds := r.run.ran()
	if len(cmds) != 5 || len(cmds[0].Args) != 6 {
		t.Fatalf("cmds = %+v", cmds)
	}
	tmp := cmds[0].Args[3]
	if filepath.Dir(tmp) != filepath.Clean(r.temp) || !strings.HasPrefix(filepath.Base(tmp), "veganizer-review-") {
		t.Errorf("checkout dir = %s, want veganizer-review-* in %s", tmp, r.temp)
	}
	prompt := strings.TrimSpace(reviewPrompt)
	for i, want := range []Cmd{
		{Name: "/fake/bin/gh", Args: []string{"repo", "clone", "acme/billing-api", tmp, "--", "--depth=50"}},
		{Name: "/fake/bin/gh", Args: []string{"pr", "checkout", "412"}, Dir: tmp},
		{Name: "/fake/bin/gh", Args: []string{"pr", "diff", "412"}, Dir: tmp},
		{Name: "/fake/bin/gh", Args: []string{"pr", "view", "412", "--json", "title,body,baseRefName,headRefName"}, Dir: tmp},
		{Name: "/fake/bin/claude", Dir: tmp, Args: []string{
			"-p", prompt, "--output-format", "json", "--append-system-prompt", terse,
			"--setting-sources=", "--strict-mcp-config", "--tools", "Read,Grep,Glob",
			"--allowedTools", "Read(./**)", "Grep(./**)", "Glob(./**)", "--permission-mode", "default"}},
	} {
		got := cmds[i]
		if got.Name != want.Name || got.Dir != want.Dir || !slices.Equal(got.Args, want.Args) {
			t.Errorf("cmd %d = %+v, want %+v", i, got, want)
		}
		for _, a := range got.Args {
			if strings.HasPrefix(a, "--resume") || strings.HasPrefix(a, "--continue") {
				t.Errorf("cmd %d has %q", i, a)
			}
		}
	}
	argv := strings.Join(append([]string{cmds[4].Name}, cmds[4].Args...), " ")
	for _, want := range []string{"--setting-sources= --strict-mcp-config",
		"--tools Read,Grep,Glob --allowedTools Read(./**) Grep(./**) Glob(./**) --permission-mode"} {
		if !strings.Contains(argv, want) {
			t.Errorf("claude argv = %q, want %q", argv, want)
		}
	}
	args := cmds[4].Args
	// one can vanish through a .cmd file
	if slices.Contains(args, "") {
		t.Errorf("claude argv = %q, want no empty argument", args)
	}
	// a bare one reads any file the user can
	allowed := args[slices.Index(args, "--allowedTools")+1:]
	for _, bare := range []string{"Read", "Grep", "Glob"} {
		if slices.Contains(allowed, bare) {
			t.Errorf("the review's claude may %s anywhere", bare)
		}
	}
	if strings.Contains(argv, "Bash") {
		t.Errorf("claude argv = %q, want no Bash", argv)
	}
	if r.run.diff != prDiff || r.run.meta != prJSON {
		t.Errorf("claude found diff %q and metadata %q", r.run.diff, r.run.meta)
	}
	for _, file := range []string{".veganizer/pr.diff", ".veganizer/pr.json"} {
		if !strings.Contains(prompt, file) {
			t.Errorf("prompt = %q, want it to name %s", prompt, file)
		}
	}
	if got := r.svc.Personas.For(reviews).Instruction; got != terse {
		t.Errorf("review channel instruction = %q", got)
	}
	if prompt == "" || strings.Contains(prompt, terse) || strings.ContainsAny(prompt, "\r\n") {
		t.Errorf("prompt = %q, want one line without the instruction", prompt)
	}
	if !r.run.checkout {
		t.Error("claude ran without the cloned files")
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkout still there: %v", err)
	}
	r.cleanedUp()

	r.only("pr-412", inbox.StateDraftReady)
	if it := r.item("pr-412"); it.Draft != "looks fine" || it.Note != "" {
		t.Errorf("item = %+v", it)
	}
	if r.saves.Load() < 2 || r.changes.Load() < 2 {
		t.Errorf("saves = %d, changes = %d, want both again after the draft", r.saves.Load(), r.changes.Load())
	}
	r.nothingPosted()
}

// A pull request can ship .veganizer as a symlink; nothing is written through it.
func TestPlantedSymlinkIsNotWrittenThrough(t *testing.T) {
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(t.TempDir(), "probe")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	r := newRig(t)
	r.run.plant = outside
	r.send(ownerEyes())
	r.wait("pr-412")

	r.only("pr-412", inbox.StateDraftReady)
	if r.run.diff != prDiff || r.run.meta != prJSON {
		t.Errorf("claude found diff %q and metadata %q", r.run.diff, r.run.meta)
	}
	left, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("wrote outside the checkout: %v", left)
	}
	r.cleanedUp()
}

func TestApprovePostsInThread(t *testing.T) {
	r := newRig(t)
	r.send(ownerEyes())
	r.wait("pr-412")
	// The draft keeps the persona it was made with.
	r.in.SetChannel(reviews, inbox.Channel{Name: "someone else", Icon: ":ghost:"})

	r.click("approve", "pr-412")
	posts := r.api.posted()
	if len(posts) != 1 {
		t.Fatalf("posts = %v, want one", posts)
	}
	for key, want := range map[string]string{
		"channel":    reviews,
		"thread_ts":  postTS,
		"text":       "looks fine",
		"username":   "nitpick",
		"icon_emoji": ":face_with_monocle:",
	} {
		if got := posts[0].Get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	if it := r.item("pr-412"); it.State != inbox.StateResolved {
		t.Errorf("state = %s", it.State)
	}

	// Once resolved, the same pull request can be reviewed again.
	r.send(ownerEyes())
	r.wait("pr-412-2")
	r.only("pr-412-2", inbox.StateDraftReady)
}

func TestStopCancelsClaudeAndLeavesTheItem(t *testing.T) {
	r := newRig(t)
	r.run.block = true
	r.send(ownerEyes())
	r.waitStarted()

	before := r.item("pr-412")
	if err := r.svc.Stop(context.Background(), before); err != nil {
		t.Fatal(err)
	}
	if err := r.run.ended(); !errors.Is(err, context.Canceled) {
		t.Errorf("claude ctx = %v, want canceled", err)
	}
	// Stop has waited for the job, so the checkout is gone already.
	r.cleanedUp()
	if after := r.item("pr-412"); after != before {
		t.Errorf("item changed: %+v, was %+v", after, before)
	}
	if err := r.in.Transition("pr-412", inbox.StateCancelled); err != nil {
		t.Error(err)
	}
	r.nothingPosted()
}

func TestCancelReviewButton(t *testing.T) {
	r := newRig(t)
	r.run.block = true
	r.send(ownerEyes())
	r.waitStarted()

	r.click("cancel_review", "pr-412")
	if err := r.run.ended(); !errors.Is(err, context.Canceled) {
		t.Errorf("claude ctx = %v, want canceled", err)
	}
	// home takes a cancelled review on to resolved.
	if it := r.item("pr-412"); it.State != inbox.StateResolved || it.Draft != "" || it.Note != "" {
		t.Errorf("item = %+v", it)
	}
	r.cleanedUp()
	r.nothingPosted()
}

func TestTimeout(t *testing.T) {
	r := newRig(t)
	r.run.block = true
	r.svc.Timeout = 10 * time.Millisecond
	r.send(ownerEyes())
	r.wait("pr-412")

	r.only("pr-412", inbox.StateCancelled)
	if it := r.item("pr-412"); it.Note != "review failed: review timed out after 10ms" || it.Draft != "" {
		t.Errorf("item = %+v", it)
	}
	if err := r.run.ended(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("claude ctx = %v, want deadline exceeded", err)
	}
	r.cleanedUp()
	r.nothingPosted()
}

func TestMissingTool(t *testing.T) {
	for _, name := range []string{"gh", "claude"} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.run.missing = name
			r.send(ownerEyes())
			r.wait("pr-412")

			r.only("pr-412", inbox.StateCancelled)
			if note := r.item("pr-412").Note; note != "review failed: "+name+" not found on PATH" {
				t.Errorf("note = %q", note)
			}
			if cmds := r.run.ran(); len(cmds) != 0 {
				t.Errorf("ran %+v, want nothing", cmds)
			}
			r.cleanedUp()
			r.nothingPosted()
		})
	}
}

func TestFailedReview(t *testing.T) {
	boom := errors.New("boom")
	for _, c := range []struct {
		name, step, output, want string
		ran                      int
	}{
		{name: "clone", step: "clone", want: "gh repo clone: boom", ran: 1},
		{name: "checkout", step: "checkout", want: "gh pr checkout: boom", ran: 2},
		{name: "diff", step: "diff", want: "gh pr diff: boom", ran: 3},
		{name: "view", step: "view", want: "gh pr view: boom", ran: 4},
		{name: "claude", step: "claude", want: "claude: boom", ran: 5},
		{name: "not json", output: "looks fine", want: "read claude's output", ran: 5},
		{name: "wrong shape", output: `{"result":7}`, want: "read claude's output", ran: 5},
		{name: "no result", output: `{}`, want: "claude returned no result", ran: 5},
		{name: "empty result", output: `{"result":""}`, want: "claude returned no result", ran: 5},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t)
			r.run.output = c.output
			if c.step != "" {
				r.run.fail[c.step] = boom
			}
			r.send(ownerEyes())
			r.wait("pr-412")

			r.only("pr-412", inbox.StateCancelled)
			it := r.item("pr-412")
			if !strings.HasPrefix(it.Note, "review failed: ") || !strings.Contains(it.Note, c.want) || it.Draft != "" {
				t.Errorf("item = %+v, want a note with %q", it, c.want)
			}
			cmds := r.run.ran()
			if got := len(cmds); got != c.ran {
				t.Errorf("ran %d commands, want %d", got, c.ran)
			}
			// Claude is the fifth command; an earlier failure never gets to it.
			claude := slices.ContainsFunc(cmds, func(cmd Cmd) bool { return cmd.Name == "/fake/bin/claude" })
			if claude != (c.ran == 5) {
				t.Errorf("claude ran = %t: %+v", claude, cmds)
			}
			r.cleanedUp()
			r.nothingPosted()
		})
	}
}

func TestAskingAgainAfterAFailure(t *testing.T) {
	r := newRig(t)
	r.run.fail["claude"] = errors.New("boom")
	r.send(ownerEyes())
	r.wait("pr-412")

	delete(r.run.fail, "claude")
	r.run.block = true
	r.send(ownerEyes())
	r.only("pr-412-2", inbox.StateReviewing)
	if it := r.item("pr-412"); it.State != inbox.StateResolved {
		t.Errorf("failed review = %+v, want resolved", it)
	}

	// The same number in another repo is another review.
	r.send(mention(owner, "https://github.com/acme/web/pull/412", reviews, "101.1", ""))
	if it := r.item("pr-412-3"); it.State != inbox.StateReviewing {
		t.Errorf("other repo = %+v", it)
	}
	if it := r.item("pr-412-2"); it.State != inbox.StateReviewing {
		t.Errorf("first repo = %+v", it)
	}
}

// After a restart the service knows nothing about an item made before it.
func TestItemFromBeforeARestart(t *testing.T) {
	r := newRig(t)
	if err := r.in.Add(inbox.Item{ID: "pr-412", Kind: inbox.KindReview}); err != nil {
		t.Fatal(err)
	}
	it := r.item("pr-412")
	err := r.svc.Post(context.Background(), home.Post{Item: it, Text: "x"})
	if err == nil || !strings.Contains(err.Error(), "don't know the pr post for pr-412") {
		t.Errorf("post: %v", err)
	}
	if err := r.svc.Redraft(context.Background(), it, "note"); err == nil {
		t.Error("redraft of a review worked")
	}
	r.click("cancel_review", "pr-412")
	if got := r.item("pr-412"); got.State != inbox.StateResolved {
		t.Errorf("state = %s", got.State)
	}
	r.nothingPosted()
}
