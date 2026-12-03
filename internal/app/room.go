package app

// This file is the room's claude: a claude of its own that takes what comes from
// the slack room, read-only and in the room folder, one turn at a time. It shares
// the chat's brief, store and way of finding claude, and nothing of the chat's
// claude: not its process, its folder or its session.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"veganizer/internal/channel"
	"veganizer/internal/claude"
	"veganizer/internal/machine"
	"veganizer/internal/seatmcp"
)

// roomIdle is how long the room's claude stays with nothing queued. Tests shorten
// it.
var roomIdle = 5 * time.Minute

// Why a turn didn't get through, in the words the home tab shows.
var (
	errNoRoomFolder = errors.New("seat.json names no room folder")
	errClaudeAway   = errors.New("claude isn't installed or logged in")
	errUnplugged    = errors.New("the slack side stopped")
)

// RoomSink is what a SlackSink with a claude for the room has besides: the sink a
// seat with a page gives its slack side is one.
type RoomSink interface {
	// PlugRoom connects the slack room to the room's claude. It returns where the
	// room pushes its messages, and the unplug for when the room stops.
	PlugRoom(RoomLink) (RoomPusher, func())
	// RoomChanged tells the app that the room's rows are other than they were.
	RoomChanged()
}

var _ RoomSink = (*chat)(nil)

// RoomPusher takes the room's messages to the room's claude.
type RoomPusher interface {
	// Push queues a message, without waiting for claude. meta names its item,
	// from, thread and turn, and its kind if it is a redraft.
	Push(content string, meta map[string]string) error
	// Connected reports whether claude is there to take messages.
	Connected() bool
}

// RoomLink is what the app asks of the slack room. All of it is set. Its funcs
// may be called from any goroutine.
type RoomLink struct {
	Call      channel.CallFunc                // runs the room tools claude calls
	OnConnect func()                          // pushes what is held: claude is back
	Lost      func(item, reason string)       // a push of item didn't get through
	Draft     func(item string) (Draft, bool) // item's draft; the app adds the channel and the links
	View      func() RoomView                 // the rail's rows
}

// RoomView is what the rail shows of the room.
type RoomView struct {
	Held     []RoomRow // waiting for claude
	InFlight []RoomRow // questions waiting on the other claude
}

// RoomRow is one of the rail's rows about the room: who it is from, or who it
// waits on.
type RoomRow struct {
	Item string `json:"item"`
	Who  string `json:"who"`
	Text string `json:"text"`
	Turn Turn   `json:"turn"`
}

// roomClaude is the room's claude and what is queued for it. It is a RoomPusher.
type roomClaude struct {
	c         *chat
	mcpConfig string // its --mcp-config file, written at each start
	port      int    // the seat's
	bearer    string // the room's

	wake chan struct{} // something was queued, or claude was found missing
	quit chan struct{} // closed by close
	done chan struct{} // closed once the worker has ended

	driver *claude.Driver // the worker's alone

	// mu guards what follows. chat.mu may be held when it is taken, never the
	// other way round, and no RoomLink func is called under it.
	mu      sync.Mutex
	plugged *roomPlug // nil is no room
	queue   []roomTurn
	current *roomTurn  // the one the worker has in hand
	lost    []lostTurn // lost with no room plugged to tell
	away    bool       // claude was last found missing or logged out
	closed  bool
	kill    context.CancelFunc // ends the newest claude's process
}

// roomPlug is one plugging in of a room.
type roomPlug struct {
	link RoomLink
	gone bool           // being unplugged; guarded by roomClaude.mu
	busy sync.WaitGroup // the calls into link under way
}

// roomTurn is one message on its way to claude.
type roomTurn struct {
	item     string
	text     string // as claude gets it
	question *RoomQ // its card; nil for a redraft, which has none
}

// lostTurn is a turn that didn't get through, and why.
type lostTurn struct{ item, reason string }

// roomProc is a running room claude.
type roomProc struct {
	session *claude.Session
	dir     string             // the folder it runs in
	resumed string             // the session it was started to resume; empty is a fresh one
	kill    context.CancelFunc // ends its process
	results chan claude.Result // the end of the turn it was last given
	done    chan struct{}      // closed once it has ended and err is set
	err     error              // how it ended
}

// newRoomClaude is the room's claude beside the chat c. It starts no process
// until something is pushed, and none after close.
func newRoomClaude(c *chat, mcpConfig string, port int, bearer string) *roomClaude {
	rc := &roomClaude{
		c: c, mcpConfig: mcpConfig, port: port, bearer: bearer,
		wake: make(chan struct{}, 1), quit: make(chan struct{}), done: make(chan struct{}),
		driver: &claude.Driver{Host: c.host},
	}
	go rc.run()
	return rc
}

// PlugRoom connects the slack room l to the room's claude. It returns where the
// room pushes its messages, and the unplug for when the room stops. A room that
// starts while claude is there pushes what it holds itself.
func (c *chat) PlugRoom(l RoomLink) (RoomPusher, func()) {
	p := c.room.plug(l)
	c.RoomChanged()
	return c.room, sync.OnceFunc(func() {
		c.room.unplug(p)
		c.RoomChanged()
	})
}

// sawClaude takes what a check of claude found, wherever it ran. One that is
// installed and logged in is news to a room that last found it away: it sends
// what it holds.
func (c *chat) sawClaude(st machine.ClaudeStatus) {
	if st.Installed && st.LoggedIn {
		c.room.saw(true)
	}
}

// RoomChanged puts the room's rows, as they are now, on every page.
func (c *chat) RoomChanged() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publishLocked(KindStatus, c.statusDataLocked())
}

// roomCall runs one of claude's room tools in the plugged room. A draft_reply
// that worked puts the draft on the page and counts as answered.
func (c *chat) roomCall(ctx context.Context, tool string, args json.RawMessage) (string, error) {
	link, done, ok := c.room.use()
	if !ok {
		return "", seatmcp.ErrNoRoom
	}
	defer done()
	out, err := link.Call(ctx, tool, args)
	if err == nil && tool == "draft_reply" {
		c.drafted(link, args)
	}
	return out, err
}

// drafted shows the draft that a draft_reply with args just made, and counts it.
func (c *chat) drafted(link RoomLink, args json.RawMessage) {
	var in struct {
		Item string `json:"item"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		c.log.Printf("room: draft_reply: %v", err)
		return
	}
	draft, found := link.Draft(in.Item)
	_, dir, err := c.project()
	if err != nil {
		c.log.Printf("room: %v", err) // the draft is shown, and kept in no history
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if day := c.today(); c.answeredOn != day {
		c.answeredOn, c.answered = day, 0
	}
	c.answered++
	if found {
		draft.Channel = c.slack.room
		draft.ApproveURL, draft.ApproveWeb = c.slack.homeTab()
		c.publishRoomLocked(dir, KindDraft, draft)
	}
	c.publishLocked(KindStatus, c.statusDataLocked())
}

// roomAsked shows the card of a question the room's claude, in dir, was given: by
// the asker's name, and without a mention of our bot at the front. Where slack
// can't be asked, the id and the whole text stay.
func (c *chat) roomAsked(dir string, q RoomQ) {
	// ahead of c.mu: nothing waits for slack while holding it
	if api, token, ok := c.slackClient(); ok {
		q.Who = c.names.user(c.ctx, api, q.Who)
		if bot := c.names.bot(c.ctx, api, token); bot != "" {
			if rest, found := strings.CutPrefix(q.Text, "<@"+bot+">"); found {
				q.Text = strings.TrimLeftFunc(rest, unicode.IsSpace)
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	q.Channel, q.Time = c.slack.room, c.clock().Format("15:04")
	c.publishRoomLocked(dir, KindRoomQ, q)
}

// publishRoomLocked sends an event of the room's to every page, whatever folder
// it shows, and keeps it in the history of the room's folder, dir; an empty dir
// keeps it nowhere. c.mu is held.
func (c *chat) publishRoomLocked(dir, kind string, data any) {
	if dir != "" {
		if err := c.history.add(dir, kind, data); err != nil {
			c.log.Printf("room: keep the history: %v", err)
		}
	}
	c.feed.publish(Event{Kind: kind, Data: data})
}

// clock is the time now, here.
func (c *chat) clock() time.Time {
	if c.now == nil {
		return time.Now()
	}
	return c.now().Local()
}

// today is the date here: what answered_today is counted by.
func (c *chat) today() string { return c.clock().Format(time.DateOnly) }

// roomTurnOf is the turn that carries a push: content in the tag the brief
// explains, with what meta says of it.
func roomTurnOf(content string, meta map[string]string) roomTurn {
	var text strings.Builder
	text.WriteString("<veganizer-room")
	for _, name := range []string{"item", "from", "thread", "turn"} {
		fmt.Fprintf(&text, " %s=%q", name, meta[name])
	}
	kind, kinded := meta["kind"]
	if kinded {
		fmt.Fprintf(&text, " kind=%q", kind)
	}
	text.WriteString(">\n" + content + "\n</veganizer-room>")
	t := roomTurn{item: meta["item"], text: text.String()}
	if kind != "redraft" {
		// the card quotes the message without the persona's instruction ahead of it
		_, said, found := strings.Cut(content, "\n\n")
		if !found {
			said = content
		}
		n, of, _ := strings.Cut(meta["turn"], "/")
		var turn Turn
		turn.N, _ = strconv.Atoi(n) // one that can't be read shows no meter
		turn.Of, _ = strconv.Atoi(of)
		t.question = &RoomQ{Item: t.item, Who: meta["from"], Text: said, Turn: turn}
	}
	return t
}

// Push queues a message for the room's claude. It never waits for it.
func (rc *roomClaude) Push(content string, meta map[string]string) error {
	t := roomTurnOf(content, meta)
	rc.mu.Lock()
	defer rc.mu.Unlock()
	switch {
	case rc.closed:
		return errStopping
	case rc.plugged == nil:
		return seatmcp.ErrNoRoom
	}
	rc.queue = append(rc.queue, t)
	rc.signal()
	return nil
}

// Connected reports whether claude is there, as far as was last found: it is
// until a check says it is missing or logged out.
func (rc *roomClaude) Connected() bool {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return !rc.away
}

// saw takes what a check of claude found: well is installed and logged in. Once
// claude is back, the room is told to push what it holds.
func (rc *roomClaude) saw(well bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	back := rc.away && well
	rc.away = !well
	if !well {
		rc.signal()
	}
	if p := rc.plugged; back && !rc.closed && p != nil && !p.gone {
		p.busy.Go(p.link.OnConnect) // it pushes, which takes rc.mu
	}
}

// signal wakes the worker.
func (rc *roomClaude) signal() {
	select {
	case rc.wake <- struct{}{}:
	default: // it is waking already
	}
}

// plug makes link the room, and tells it what was lost while there was none.
func (rc *roomClaude) plug(link RoomLink) *roomPlug {
	p := &roomPlug{link: link}
	rc.mu.Lock()
	rc.plugged = p
	lost := rc.lost
	rc.lost = nil
	p.busy.Add(1)
	rc.mu.Unlock()
	defer p.busy.Done()
	for _, t := range lost {
		link.Lost(t.item, t.reason)
	}
	return p
}

// unplug takes p's room away, once the calls into it are over. What is still
// queued goes back to it as lost. The turn under way goes on, for the next room
// to hear of, unless the seat is stopping: then it is lost too.
func (rc *roomClaude) unplug(p *roomPlug) {
	rc.mu.Lock()
	if rc.plugged != p {
		rc.mu.Unlock()
		return
	}
	p.gone = true
	rc.mu.Unlock()
	p.busy.Wait()

	rc.mu.Lock()
	rc.plugged = nil
	var lost []lostTurn
	if rc.c.ctx.Err() != nil {
		lost, rc.lost = rc.lost, nil
		if rc.current != nil {
			lost = append(lost, lostTurn{rc.current.item, errStopping.Error()})
		}
	}
	for _, t := range rc.queue {
		lost = append(lost, lostTurn{t.item, errUnplugged.Error()})
	}
	rc.queue = nil
	rc.mu.Unlock()
	for _, t := range lost {
		p.link.Lost(t.item, t.reason)
	}
}

// use is the plugged room, which stays until done is called; false is none.
func (rc *roomClaude) use() (link RoomLink, done func(), ok bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	p := rc.plugged
	if p == nil || p.gone {
		return RoomLink{}, nil, false
	}
	p.busy.Add(1)
	return p.link, p.busy.Done, true
}

// view is the rail's rows; none with no room.
func (rc *roomClaude) view() RoomView {
	link, done, ok := rc.use()
	if !ok {
		return RoomView{}
	}
	defer done()
	return link.View()
}

// lose tells the room that turns didn't get through, oldest first, so that it
// holds them for the next time. With no room, the next one is told.
func (rc *roomClaude) lose(why error, turns ...roomTurn) {
	for _, t := range turns {
		rc.mu.Lock()
		p := rc.plugged
		if p == nil || p.gone {
			rc.lost = append(rc.lost, lostTurn{t.item, why.Error()})
			rc.mu.Unlock()
			continue
		}
		p.busy.Add(1)
		rc.mu.Unlock()
		p.link.Lost(t.item, why.Error())
		p.busy.Done()
	}
}

// take takes the oldest queued turn in hand.
func (rc *roomClaude) take() (roomTurn, bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	rc.current = nil
	if rc.closed || len(rc.queue) == 0 {
		return roomTurn{}, false
	}
	t := rc.queue[0]
	rc.queue = slices.Delete(rc.queue, 0, 1)
	rc.current = &t
	return t, true
}

// drain takes everything queued.
func (rc *roomClaude) drain() []roomTurn {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	queued := rc.queue
	rc.queue = nil
	return queued
}

// run is the worker: it gives the queued turns to claude one after another, and
// ends a claude that has had nothing to do for roomIdle.
func (rc *roomClaude) run() {
	defer close(rc.done)
	var live *roomProc // nil is none
	for {
		if t, ok := rc.take(); ok {
			live = rc.give(live, t)
			continue
		}
		var idle <-chan time.Time
		var ended <-chan struct{}
		if live != nil {
			idle, ended = time.After(roomIdle), live.done
		}
		select {
		case <-rc.quit:
			rc.end(live)
			rc.lose(errStopping, rc.drain()...)
			return
		case <-rc.wake:
			if live != nil && !rc.Connected() {
				rc.end(live)
				live = nil
			}
		case <-idle:
			rc.end(live)
			live = nil
		case <-ended:
			live = nil
		}
	}
}

// give writes t to a claude in the room folder, live if it will do and a new one
// if not, and waits for the turn to end. It returns the claude that is left.
func (rc *roomClaude) give(live *roomProc, t roomTurn) *roomProc {
	_, dir, err := rc.c.project()
	switch {
	case err != nil:
	case dir == "":
		err = errNoRoomFolder
	case !rc.Connected():
		err = errClaudeAway
	}
	// one that can't be used, or runs in what is the room folder no longer
	if live != nil && (err != nil || live.dir != dir || live.ended()) {
		rc.end(live)
		live = nil
	}
	if err == nil && live == nil {
		live, err = rc.start(dir)
	}
	if err != nil {
		rc.c.log.Printf("room: %v", err)
		rc.lose(err, append([]roomTurn{t}, rc.drain()...)...)
		return nil
	}

	// no result is owed: one that is here answers nothing
	select {
	case <-live.results:
	default:
	}
	if err := live.session.Send(t.text); err != nil {
		rc.end(live)
		rc.c.log.Printf("room: send %s: %v", t.item, err)
		rc.lose(fmt.Errorf("claude didn't take it: %w", err), t)
		return nil
	}
	if t.question != nil {
		rc.c.roomAsked(dir, *t.question)
	}
	select {
	case r := <-live.results:
		return rc.finished(live, t, r)
	case <-live.done:
		// it may have finished the turn and then ended
		select {
		case r := <-live.results:
			return rc.finished(live, t, r)
		default:
		}
		why := live.why()
		rc.c.log.Printf("room: %s: %v", t.item, why)
		rc.lose(why, t)
		return nil
	case <-rc.quit:
		rc.end(live)
		rc.lose(errStopping, t)
		return nil
	}
}

// finished deals with the result r of t's turn, and returns the claude that is
// left.
func (rc *roomClaude) finished(live *roomProc, t roomTurn, r claude.Result) *roomProc {
	if !r.Failed() {
		return live
	}
	auth := r.Failure() == claude.Auth
	rc.end(live) // so that all it wrote to stderr is in
	switch {
	case auth:
		rc.saw(false)
		rc.lose(errClaudeAway, append([]roomTurn{t}, rc.drain()...)...)
	case live.refused():
		rc.lose(live.why(), t)
	default:
		// what claude wrote stays out of the log
		rc.c.log.Printf("room: claude couldn't finish the turn for %s (%s)", t.item, r.Subtype)
	}
	return nil
}

// start asks after claude and, if it is well, starts one in dir on the session
// saved for it.
func (rc *roomClaude) start(dir string) (*roomProc, error) {
	ctx, cancel := context.WithTimeout(rc.c.ctx, claudeTimeout)
	status := rc.c.machine.ClaudeStatus(ctx)
	cancel()
	if rc.c.ctx.Err() != nil {
		return nil, errStopping
	}
	well := status.Installed && status.LoggedIn
	rc.saw(well)
	if !well {
		return nil, errClaudeAway
	}

	// not ended by the seat stopping: close lets claude end by itself first
	life, kill := context.WithCancel(context.WithoutCancel(rc.c.ctx))
	rc.mu.Lock()
	if rc.closed {
		rc.mu.Unlock()
		kill()
		return nil, errStopping
	}
	rc.kill = kill
	rc.mu.Unlock()

	if err := saveMCPConfig(rc.mcpConfig, rc.port, rc.bearer); err != nil {
		kill()
		return nil, fmt.Errorf("write %s: %w", rc.mcpConfig, err)
	}
	resume := rc.c.store.roomSession(dir)
	session, err := rc.driver.Start(life, dir, claude.Options{
		Room:      true,
		MCPConfig: rc.mcpConfig,
		BriefFile: rc.c.briefFile,
		Resume:    resume,
	})
	if err != nil {
		kill()
		// as for the chat's: a new driver asks claude again what it can do
		rc.driver = &claude.Driver{Host: rc.c.host}
		return nil, err
	}
	p := &roomProc{
		session: session, dir: dir, resumed: resume, kill: kill,
		results: make(chan claude.Result, 1), done: make(chan struct{}),
	}
	go rc.read(p)
	return p, nil
}

// read deals with all p says, until it ends. Only its session's name and the end
// of a turn matter here: the rest goes nowhere.
func (rc *roomClaude) read(p *roomProc) {
	defer close(p.done)
	defer p.kill()
	for ev := range p.session.Events() {
		switch e := ev.(type) {
		case claude.Init:
			if e.SessionID == "" {
				continue
			}
			if err := rc.c.store.saveRoomSession(p.dir, e.SessionID); err != nil {
				rc.c.log.Printf("room: save the session: %v", err)
			}
		case claude.Result:
			select {
			case p.results <- e:
			default: // one turn at a time: nothing waits for a second
			}
		}
	}
	p.err = p.session.Wait()
	// a dead id is dropped, or every start after this one would be refused too
	if p.refused() {
		if err := rc.c.store.forgetRoomSession(p.dir, p.resumed); err != nil {
			rc.c.log.Printf("room: drop the session: %v", err)
		}
	}
}

// end ends p, if there is one, and waits until all it said has been dealt with.
func (rc *roomClaude) end(p *roomProc) {
	if p == nil {
		return
	}
	if err := p.session.Stop(); err != nil {
		rc.c.log.Printf("room: stop claude: %v", err)
	}
	select {
	case <-p.done:
	case <-time.After(stopGrace):
		p.kill()
		<-p.done
	}
}

// close ends the room's claude and its worker.
func (rc *roomClaude) close() {
	rc.mu.Lock()
	closed, kill := rc.closed, rc.kill
	rc.closed = true
	rc.mu.Unlock()
	if !closed {
		close(rc.quit)
	}
	select {
	case <-rc.done:
	case <-time.After(stopGrace):
		if kill != nil {
			kill() // the worker may be stuck writing to a claude that isn't reading
		}
		<-rc.done
	}
}

// ended reports whether p's process is over.
func (p *roomProc) ended() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// refused reports whether p, which has ended, said the session it was to resume
// is gone.
func (p *roomProc) refused() bool {
	return p.resumed != "" && claude.SessionGone(p.session.Stderr())
}

// why is why p, which has ended, didn't answer.
func (p *roomProc) why() error {
	switch {
	case p.refused():
		return errors.New("claude couldn't find the room's conversation")
	case p.err != nil:
		return fmt.Errorf("claude ended before it answered: %w", p.err)
	}
	return errors.New("claude ended before it answered")
}
