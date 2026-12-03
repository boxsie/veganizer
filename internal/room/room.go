// Package room connects the private slack room to the owner's claude session:
// messages become inbox items and are pushed into the session, the session's
// tools make drafts, and what the owner approves is posted.
package room

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/home"
	"veganizer/internal/inbox"
	"veganizer/internal/persona"
)

// declined is what a rejected question's asker is told.
const declined = "declined"

var (
	errNotConnected = errors.New("claude session not connected")
	errBudget       = errors.New("turn budget reached")
)

// ChatAPI is the part of the slack client the room uses.
type ChatAPI interface {
	PostMessageContext(ctx context.Context, channelID string, options ...slack.MsgOption) (string, string, error)
	AuthTestContext(ctx context.Context) (*slack.AuthTestResponse, error)
}

// Pusher sends events into the claude session.
type Pusher interface {
	Push(content string, meta map[string]string) error
	Connected() bool
}

// Room is a slackx.Handler, a home.Poster and a home.Decliner. Set the exported
// fields before the first call.
type Room struct {
	Inbox    *inbox.Inbox
	Personas *persona.Personas
	API      ChatAPI
	Bridge   Pusher

	RoomChannelID string
	OwnerUserID   string
	// BotUserID is our bot's user id; asked of slack once when empty.
	BotUserID      string
	OtherBotUserID string
	DefaultBudget  int

	Changed func()       // optional; republishes the home tab
	Save    func() error // optional; stores the inbox
	Log     *log.Logger  // optional

	// mu also makes a push and the record of how it went one step.
	mu sync.Mutex
	n  int // the last number used in an item id
}

// EventsAPI turns a message in the room into a question for the session, or into
// the answer to one of our asks. app_mention events are left alone: the same
// mention also arrives as a message.
func (r *Room) EventsAPI(ctx context.Context, evt slackevents.EventsAPIEvent) {
	m, ok := evt.InnerEvent.Data.(*slackevents.MessageEvent)
	if !ok || m.Channel != r.RoomChannelID || (m.SubType != "" && m.SubType != "bot_message") {
		return
	}
	thread := cmp.Or(m.ThreadTimeStamp, m.TimeStamp)
	if r.OtherBotUserID != "" && m.User == r.OtherBotUserID {
		if id, ok := r.waiting(thread); ok {
			r.answer(id, m.Text)
			return
		}
	}
	if m.User == r.OwnerUserID {
		return
	}
	me, err := r.botUserID(ctx)
	if err != nil {
		r.logf("room: message %s dropped: %v", m.TimeStamp, err)
		return
	}
	if m.User == me || !strings.Contains(m.Text, "<@"+me+">") {
		return
	}
	r.question(thread, m.User, m.Text)
}

// Interactive does nothing: the home tab handles every click.
func (r *Room) Interactive(context.Context, slack.InteractionCallback) {}

func (r *Room) botUserID(ctx context.Context) (string, error) {
	r.mu.Lock()
	id := r.BotUserID
	r.mu.Unlock()
	if id != "" {
		return id, nil
	}
	resp, err := r.API.AuthTestContext(ctx)
	if err != nil {
		return "", fmt.Errorf("auth.test: %w", err)
	}
	if resp.UserID == "" {
		return "", errors.New("auth.test gave no user id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.BotUserID = resp.UserID
	return resp.UserID, nil
}

// waiting finds the oldest ask in thread that waits for an answer.
func (r *Room) waiting(thread string) (string, bool) {
	for _, it := range r.Inbox.Open() {
		if it.Kind == inbox.KindOutgoing && it.State == inbox.StateWaiting && it.Thread == thread {
			return it.ID, true
		}
	}
	return "", false
}

func (r *Room) answer(id, text string) {
	if err := r.Inbox.SetQuestion(id, text); err != nil {
		r.logf("room: answer to %s: %v", id, err)
		return
	}
	if err := r.Inbox.Transition(id, inbox.StateAnswered); err != nil {
		r.logf("room: answer to %s: %v", id, err)
		return
	}
	r.deliver(id)
	r.publish()
}

func (r *Room) question(thread, from, text string) {
	id, err := r.add("q-", inbox.Item{
		Kind:         inbox.KindQuestion,
		Conversation: thread,
		Thread:       thread,
		From:         from,
		Question:     text,
		Persona:      r.persona(),
	})
	if err != nil {
		r.logf("room: new question: %v", err)
		return
	}
	r.deliver(id)
	r.publish()
}

// add stores it under the next free id.
func (r *Room) add(prefix string, it inbox.Item) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		r.n++
		it.ID = fmt.Sprintf("%s%d", prefix, r.n)
		err := r.Inbox.Add(it)
		if err == nil {
			return it.ID, nil
		}
		if _, dup := r.Inbox.Get(it.ID); !dup {
			return "", err
		}
	}
}

func (r *Room) persona() inbox.Persona { return r.Personas.For(r.RoomChannelID).ToInbox() }

// needsPush reports whether a session still has to be told about an item: a
// question nobody has drafted, a redraft whose push failed, or the answer to an
// ask.
func needsPush(it inbox.Item) bool {
	if it.Pushed {
		return false
	}
	switch it.Kind {
	case inbox.KindQuestion:
		// A draft clears PushError, so on a drafted question it is about the
		// redraft that came after. The note may be empty.
		return it.State == inbox.StateDrafting && (it.Draft == "" || it.PushError != "")
	case inbox.KindOutgoing:
		return it.State == inbox.StateAnswered
	}
	return false
}

// deliver pushes an item now if a session is connected; if not, OnConnect does.
func (r *Room) deliver(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	it, ok := r.Inbox.Get(id)
	if !ok || !needsPush(it) || !r.Bridge.Connected() {
		return
	}
	r.record(id, r.push(it))
}

// OnConnect pushes, oldest first, the open items no session has had yet.
func (r *Room) OnConnect() {
	r.flush()
	r.publish()
}

func (r *Room) flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, it := range r.Inbox.Open() {
		if needsPush(it) {
			r.record(it.ID, r.push(it))
		}
	}
}

// record stores on an item how its push went. r.mu must be held.
func (r *Room) record(id string, pushErr error) {
	failure := ""
	if pushErr != nil {
		r.logf("room: push %s: %v", id, pushErr)
		failure = pushErr.Error()
	}
	if err := r.Inbox.SetPushed(id, failure); err != nil {
		r.logf("room: %v", err)
	}
}

// PushLost marks an item whose push was taken but didn't get through to the
// session, so the next connect sends it again.
func (r *Room) PushLost(item, reason string) {
	if err := r.lost(item, reason); err != nil {
		r.logf("room: %v", err)
		return
	}
	r.publish()
}

// lost records reason as why item's push failed.
func (r *Room) lost(item, reason string) error {
	// The loss can be told before the record of the push it is about, which would
	// then mark the item pushed; the lock keeps the loss last.
	r.mu.Lock()
	defer r.mu.Unlock()
	// An empty failure would mean pushed.
	return r.Inbox.SetPushed(item, cmp.Or(reason, "unknown error"))
}

// Held is the open items no session has had yet, oldest first.
func (r *Room) Held() []inbox.Item {
	return slices.DeleteFunc(r.Inbox.Open(), func(it inbox.Item) bool { return !needsPush(it) })
}

// push sends an item's question, the note on a question that already has a
// draft, or the answer to an ask, into the session.
func (r *Room) push(it inbox.Item) error {
	if it.Kind == inbox.KindQuestion && it.Draft != "" {
		return r.pushNote(it, it.Note)
	}
	return r.Bridge.Push(r.Personas.Wrap(r.RoomChannelID, it.Question), r.meta(it))
}

// pushNote sends the owner's note on a draft into the session.
func (r *Room) pushNote(it inbox.Item, note string) error {
	meta := r.meta(it)
	meta["kind"] = "redraft"
	return r.Bridge.Push(r.Personas.Wrap(r.RoomChannelID, note), meta)
}

// meta describes an item to the session.
func (r *Room) meta(it inbox.Item) map[string]string {
	from := it.From
	if it.Kind == inbox.KindOutgoing {
		from = r.OtherBotUserID
	}
	turns, budget := 0, cmp.Or(r.DefaultBudget, inbox.DefaultBudget)
	if c, ok := r.Inbox.Conversation(it.Conversation); ok {
		turns, budget = c.Turns, c.Budget
	}
	return map[string]string{
		"item":        it.ID,
		"from":        from,
		"thread":      it.Thread,
		"turn":        fmt.Sprintf("%d/%d", turns, budget),
		"personality": r.Personas.For(r.RoomChannelID).Personality,
	}
}

// Call runs a tool for the session; it is a channel.CallFunc.
func (r *Room) Call(_ context.Context, tool string, args json.RawMessage) (string, error) {
	var out string
	var err error
	switch tool {
	case "draft_reply":
		out, err = r.draftReply(args)
	case "ask_other":
		out, err = r.askOther(args)
	case "inbox":
		out, err = r.list()
	default:
		err = fmt.Errorf("unknown tool %q", tool)
	}
	if err != nil {
		return "", err
	}
	r.publish()
	return out, nil
}

// draftReply stores claude's answer to a question for the owner to approve, or
// holds it when the conversation is at its turn budget. Nothing is posted.
func (r *Room) draftReply(args json.RawMessage) (string, error) {
	var in struct {
		Item    string   `json:"item"`
		Text    string   `json:"text"`
		Sources []string `json:"sources"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", fmt.Errorf("draft_reply arguments: %w", err)
	}
	it, ok := r.Inbox.Get(in.Item)
	switch {
	case !ok:
		return "", fmt.Errorf("no item %q", in.Item)
	case it.Kind != inbox.KindQuestion || it.State != inbox.StateDrafting:
		return "", fmt.Errorf("%s is a %s in %s: draft_reply needs a question in drafting", it.ID, it.Kind, it.State)
	case strings.TrimSpace(in.Text) == "":
		return "", errors.New("draft_reply needs some text")
	case r.ended(it.Conversation):
		return "", errors.New("your owner has ended this conversation")
	}
	held := r.Inbox.ItemStopped(it.ID)
	if held {
		if _, err := r.Inbox.PostAs(it.Conversation, in.Text, it.ID, r.personaOf(it)); err != nil {
			return "", err
		}
	}
	if err := r.Inbox.SetDraft(it.ID, in.Text, it.Note); err != nil {
		return "", err
	}
	if err := r.Inbox.SetSources(it.ID, in.Sources); err != nil {
		return "", err
	}
	if held {
		return "held: turn budget reached, nothing posted", nil
	}
	if err := r.Inbox.Transition(it.ID, inbox.StateDraftReady); err != nil {
		return "", err
	}
	return "ok, waiting for your owner", nil
}

// askOther stores a question for the other claude for the owner to approve.
func (r *Room) askOther(args json.RawMessage) (string, error) {
	var in struct {
		Text   string `json:"text"`
		Thread string `json:"thread"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", fmt.Errorf("ask_other arguments: %w", err)
	}
	if strings.TrimSpace(in.Text) == "" {
		return "", errors.New("ask_other needs some text")
	}
	id, err := r.add("o-", inbox.Item{
		Kind:         inbox.KindOutgoing,
		Conversation: in.Thread,
		Thread:       in.Thread,
		Draft:        in.Text,
		Persona:      r.persona(),
	})
	if err != nil {
		return "", err
	}
	return "ok, " + id + " waits for your owner's ok; nothing posted", nil
}

// list is the open items as json, for a session that missed a push.
func (r *Room) list() (string, error) {
	type entry struct {
		ID       string      `json:"id"`
		Kind     inbox.Kind  `json:"kind"`
		State    inbox.State `json:"state"`
		From     string      `json:"from"`
		Thread   string      `json:"thread"`
		Question string      `json:"question"`
		Draft    string      `json:"draft"`
	}
	entries := []entry{}
	for _, it := range r.Inbox.Open() {
		entries = append(entries, entry{it.ID, it.Kind, it.State, it.From, it.Thread, it.Question, it.Draft})
	}
	b, err := json.Marshal(entries)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Post sends what the owner approved: an item's draft, or a conversation's held
// draft.
func (r *Room) Post(ctx context.Context, p home.Post) error {
	it := p.Item
	if it.ID == "" {
		// A held draft goes past the budget on the owner's say; the caller
		// counts the turn.
		_, err := r.send(ctx, p.Persona, p.ConvID, p.Text)
		return err
	}
	if r.Inbox.ItemStopped(it.ID) {
		return errBudget
	}
	if r.ended(it.Conversation) {
		return errors.New("the conversation has ended")
	}
	text := p.Text
	switch it.Kind {
	case inbox.KindQuestion:
		if it.Thread == "" {
			return fmt.Errorf("%s has no thread to answer in", it.ID)
		}
	case inbox.KindOutgoing:
		if r.OtherBotUserID == "" {
			return errors.New("other_bot_user_id is not set")
		}
		text = "<@" + r.OtherBotUserID + "> " + text
	default:
		return fmt.Errorf("posting a %s is not available yet", it.Kind)
	}
	ts, err := r.send(ctx, p.Persona, it.Thread, text)
	if err != nil {
		return err
	}
	// The message is out, so a failure from here on is only logged: reporting a
	// failed post would invite a second one.
	conv := it.Conversation
	if it.Kind == inbox.KindOutgoing && it.Thread == "" {
		// A new ask starts the thread its answer will come in.
		conv = ts
		if err := r.Inbox.SetThread(it.ID, ts, ts); err != nil {
			r.logf("room: %v", err)
		}
	}
	if _, err := r.Inbox.Post(cmp.Or(conv, it.Thread), p.Text); err != nil {
		r.logf("room: count the turn of %s: %v", it.ID, err)
	}
	return nil
}

// Decline tells the asker their question was rejected. It counts no turn.
func (r *Room) Decline(ctx context.Context, it inbox.Item) error {
	if it.Thread == "" {
		return nil // nowhere to say it
	}
	_, err := r.send(ctx, r.personaOf(it), it.Thread, declined)
	return err
}

// personaOf is the persona an item was made with, or the room's current one when
// none was stored.
func (r *Room) personaOf(it inbox.Item) inbox.Persona {
	if it.Persona != (inbox.Persona{}) {
		return it.Persona
	}
	return r.persona()
}

// send posts text in the room as p, in thread unless that is empty.
func (r *Room) send(ctx context.Context, p inbox.Persona, thread, text string) (string, error) {
	opts := []slack.MsgOption{
		slack.MsgOptionText(text, false),
		slack.MsgOptionUsername(p.Name),
		slack.MsgOptionIconEmoji(p.IconEmoji),
	}
	if thread != "" {
		opts = append(opts, slack.MsgOptionTS(thread))
	}
	_, ts, err := r.API.PostMessageContext(ctx, r.RoomChannelID, opts...)
	if err != nil {
		return "", fmt.Errorf("chat.postMessage: %w", err)
	}
	return ts, nil
}

// Redraft pushes the owner's note on a draft into the session. A failure is
// stored on the item, so the next connect sends the note again.
func (r *Room) Redraft(_ context.Context, it inbox.Item, note string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := errNotConnected
	if r.Bridge.Connected() {
		err = r.pushNote(it, note)
	}
	r.record(it.ID, err)
	if err != nil {
		return errNotConnected
	}
	return nil
}

// Stop does nothing: there is nothing to stop in the session.
func (r *Room) Stop(context.Context, inbox.Item) error { return nil }

// Connected reports whether a claude session is connected.
func (r *Room) Connected() bool { return r.Bridge.Connected() }

func (r *Room) ended(convID string) bool {
	c, ok := r.Inbox.Conversation(convID)
	return ok && c.Ended
}

func (r *Room) publish() {
	if r.Changed != nil {
		r.Changed()
	}
	if r.Save != nil {
		if err := r.Save(); err != nil {
			r.logf("room: save: %v", err)
		}
	}
}

func (r *Room) logf(format string, args ...any) {
	if r.Log != nil {
		r.Log.Printf(format, args...)
	}
}
