package home

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/inbox"
	"veganizer/internal/persona"
)

// Post is one message the owner approved. It posts under Persona.Name as the
// username and Persona.IconEmoji as the icon_emoji.
type Post struct {
	Item    inbox.Item // zero for a held conversation draft
	ConvID  string
	Text    string
	Persona inbox.Persona
}

// Poster does what a click asks of the world outside the inbox.
type Poster interface {
	// Post sends an approved message.
	Post(ctx context.Context, p Post) error
	// Redraft asks claude for a new draft, following the owner's note.
	Redraft(ctx context.Context, it inbox.Item, note string) error
	// Stop ends the drafting or review in progress.
	Stop(ctx context.Context, it inbox.Item) error
}

// Decliner is a Poster that also tells the asker when a question is rejected.
type Decliner interface {
	Decline(ctx context.Context, it inbox.Item) error
}

// ChatAPI is the part of the slack client that answers clicks.
type ChatAPI interface {
	PostEphemeralContext(ctx context.Context, channelID, userID string, options ...slack.MsgOption) (string, error)
	OpenViewContext(ctx context.Context, triggerID string, view slack.ModalViewRequest) (*slack.ViewResponse, error)
}

const alreadyHandled = "already handled"

var (
	errUnavailable = errors.New("not available yet")
	errNoRedraft   = errors.New("redraft isn't available here")
)

// Service handles the owner's home tab events; it is a slackx.Handler.
type Service struct {
	Inbox    *inbox.Inbox
	Personas *persona.Personas
	// Poster may be nil while posting is not wired: approve, retry, edit, stop
	// and cancel then answer "not available yet" and change nothing.
	Poster    Poster
	API       ChatAPI
	Publisher *Publisher
	OwnerID   string
	// NoticeChannel is where ephemeral answers to the owner go; the owner's id
	// when empty.
	NoticeChannel string
	Build         func() State
	Save          func() error // optional; run after a change
	Log           *log.Logger  // optional
	// Settings is the persona settings tab; when nil its actions answer "not
	// available yet".
	Settings *persona.Settings
	// Channels lists the channels the bot is in; optional.
	Channels func(context.Context) ([]persona.ChannelRef, error)
	// BotUserID is the bot's user id, which a join event is matched against.
	BotUserID string
	// Identify looks up BotUserID and the names in Settings. It is optional and
	// runs before anything that needs them, on the goroutine handling the event.
	Identify func(context.Context)

	mu           sync.Mutex
	showAll      bool
	settingsOpen bool
}

// View is the tab as it should look now: the settings while the owner has them
// open, the waiting area otherwise.
func (s *Service) View(now time.Time) slack.HomeTabViewRequest {
	s.mu.Lock()
	open := s.settingsOpen
	s.mu.Unlock()
	if open && s.Settings != nil {
		return s.Settings.View()
	}
	return Render(s.State(), now)
}

// State is the built state with the owner's view choices applied.
func (s *Service) State() State {
	st := s.Build()
	s.mu.Lock()
	defer s.mu.Unlock()
	st.ShowAll = s.showAll
	return st
}

// EventsAPI publishes the tab when the owner opens it, and keeps the settings'
// channel list up with the channels the bot joins and leaves.
func (s *Service) EventsAPI(ctx context.Context, evt slackevents.EventsAPIEvent) {
	switch e := evt.InnerEvent.Data.(type) {
	case *slackevents.AppHomeOpenedEvent:
		if e.User == s.OwnerID {
			s.Publisher.Now(ctx)
		}
	case *slackevents.MemberJoinedChannelEvent:
		if s.Settings == nil {
			return
		}
		s.identify(ctx)
		if s.BotUserID != "" && e.User == s.BotUserID {
			s.Settings.Join(persona.ChannelRef{ID: e.Channel})
			s.changed()
		}
	case *slackevents.ChannelLeftEvent:
		s.left(e.Channel)
	case *slackevents.GroupLeftEvent:
		s.left(e.Channel)
	}
}

// left drops a channel the bot is no longer in.
func (s *Service) left(channelID string) {
	if s.Settings == nil {
		return
	}
	s.Settings.Leave(channelID)
	s.changed()
}

// Interactive handles the owner's clicks on the tab and its modals.
func (s *Service) Interactive(ctx context.Context, cb slack.InteractionCallback) {
	if cb.User.ID != s.OwnerID {
		return
	}
	switch {
	case cb.Type == slack.InteractionTypeBlockActions && cb.View.Type == slack.VTHomeTab:
		for _, a := range cb.ActionCallback.BlockActions {
			s.click(ctx, cb, a)
		}
	case cb.Type == slack.InteractionTypeViewSubmission && cb.View.CallbackID == editCallbackID:
		s.submit(ctx, cb.View)
	case cb.Type == slack.InteractionTypeViewSubmission && cb.View.CallbackID == persona.NameCallbackID:
		s.submitName(ctx, cb.View)
	}
}

// target is what a row id points at in the inbox.
type target struct {
	item   inbox.Item
	conv   inbox.Conversation
	isConv bool
}

func (t target) version() int {
	if t.isConv {
		return t.conv.Version
	}
	return t.item.Version
}

// target finds an item or conversation that can still be acted on.
func (s *Service) target(id string) (target, bool) {
	if it, ok := s.Inbox.Get(id); ok {
		return target{item: it}, it.State != inbox.StateResolved
	}
	if c, ok := s.Inbox.Conversation(id); ok {
		return target{conv: c, isConv: true}, !c.Ended
	}
	return target{}, false
}

func (s *Service) click(ctx context.Context, cb slack.InteractionCallback, a *slack.BlockAction) {
	value := a.Value
	if a.ActionID == actItemMenu || a.ActionID == actSeatMenu || a.ActionID == persona.ActionPersonality {
		value = a.SelectedOption.Value
	}

	// Find the row the click is about.
	id, turns, held := value, 0, false
	switch a.ActionID {
	case actRefresh:
		s.Publisher.Now(ctx)
		return
	case actOpenPR:
		return // the button's url opens the pr
	case actSeatMenu:
		switch value {
		case optSettings:
			s.settingsClick(ctx, cb.TriggerID, a.ActionID, value)
		case optShowAll:
			s.mu.Lock()
			s.showAll = !s.showAll
			s.mu.Unlock()
			s.Publisher.Changed()
		default:
			s.tell(ctx, errUnavailable.Error())
		}
		return
	case persona.ActionHome, persona.ActionRefreshChannels, persona.ActionPersonality,
		persona.ActionEditName, persona.ActionReset:
		s.settingsClick(ctx, cb.TriggerID, a.ActionID, value)
		return
	case actItemMenu:
		_, id, _ = strings.Cut(value, ":")
	case actBudgetAdd:
		i := strings.LastIndex(value, ":")
		n, err := strconv.Atoi(value[i+1:])
		if i < 0 || err != nil {
			s.logf("home: bad %s value %q", a.ActionID, value)
			return
		}
		id, turns = value[:i], n
	case actApprove, actEdit:
		id, held = strings.CutSuffix(value, heldSuffix)
	case actReject, actStop, actCancelReview, actEndConvo, actRetry:
	default:
		s.tell(ctx, errUnavailable.Error())
		return
	}

	// Refuse a click on anything that changed since the view was published.
	var meta viewMeta
	if err := json.Unmarshal([]byte(cb.View.PrivateMetadata), &meta); err != nil {
		s.logf("home: view metadata: %v", err)
	}
	seen, shown := meta.V[id]
	t, ok := s.target(id)
	wantConv := held || a.ActionID == actBudgetAdd || a.ActionID == actEndConvo
	if !ok || !shown || seen != t.version() || (a.ActionID != actItemMenu && wantConv != t.isConv) {
		s.tell(ctx, alreadyHandled)
		return
	}

	var err error
	switch a.ActionID {
	case actApprove:
		if held {
			err = s.sendHeld(ctx, t.conv)
		} else {
			err = s.approve(ctx, t.item)
		}
	case actEdit:
		if err = s.openEdit(ctx, cb.TriggerID, id); err == nil {
			return // nothing changes until the modal is submitted
		}
	case actRetry:
		err = s.retry(ctx, t.item)
	case actReject:
		err = s.reject(ctx, t.item)
	case actStop:
		err = s.stop(ctx, t.item, inbox.StateDrafting, inbox.StateRejected)
	case actCancelReview:
		err = s.stop(ctx, t.item, inbox.StateReviewing, inbox.StateCancelled)
	case actBudgetAdd:
		err = s.Inbox.AddTurns(id, turns)
	case actEndConvo:
		err = s.Inbox.End(id)
	case actItemMenu:
		err = errUnavailable
	}
	s.finish(ctx, err)
}

func (s *Service) submit(ctx context.Context, view slack.View) {
	id, version, mode, text, note, err := ParseEdit(view)
	if err != nil {
		s.logf("%v", err)
		s.tell(ctx, "couldn't read that edit")
		return
	}
	t, ok := s.target(id)
	if !ok || t.version() != version || (t.isConv && !t.conv.HasHeld) {
		s.tell(ctx, alreadyHandled)
		return
	}
	switch {
	case mode == modeRedraft && (t.isConv || t.item.Kind != inbox.KindQuestion):
		err = errNoRedraft
	case s.Poster == nil:
		err = errUnavailable
	case mode == modeRedraft:
		err = s.redraft(ctx, t.item, note)
	case t.isConv:
		err = s.postEditedHeld(ctx, t.conv, text)
	default:
		err = s.postEdited(ctx, t.item, text)
	}
	s.finish(ctx, err)
}

// settingsClick handles the settings entry of the seat menu and the clicks on
// the settings tab. None of them is about an inbox row, so none is checked for
// staleness.
func (s *Service) settingsClick(ctx context.Context, triggerID, action, value string) {
	if s.Settings == nil {
		s.tell(ctx, errUnavailable.Error())
		return
	}
	if action == persona.ActionHome {
		s.setSettingsOpen(false)
		s.Publisher.Now(ctx)
		return
	}
	s.identify(ctx)
	switch action {
	case actSeatMenu:
		s.setSettingsOpen(true)
		s.refreshChannels(ctx)
		s.Publisher.Now(ctx)
	case persona.ActionRefreshChannels:
		s.refreshChannels(ctx)
		s.Publisher.Now(ctx)
	case persona.ActionPersonality:
		i := strings.LastIndex(value, ":")
		if i < 0 {
			s.logf("home: bad %s value %q", action, value)
			return
		}
		s.finish(ctx, s.Settings.SetPersonality(value[:i], value[i+1:]))
	case persona.ActionEditName:
		if _, err := s.API.OpenViewContext(ctx, triggerID, s.Settings.NameModal(value, time.Now())); err != nil {
			s.logf("home: open the name editor: %v", err)
			s.tell(ctx, "couldn't open the name editor: "+err.Error())
		}
	case persona.ActionReset:
		s.Settings.Reset(value)
		s.finish(ctx, nil)
	}
}

// submitName stores what the name modal was saved with.
func (s *Service) submitName(ctx context.Context, view slack.View) {
	if s.Settings == nil {
		s.tell(ctx, errUnavailable.Error())
		return
	}
	s.identify(ctx)
	channel, name, icon, suffix, err := persona.ParseNameModal(view)
	if err != nil {
		s.logf("%v", err)
		s.tell(ctx, "couldn't read that edit")
		return
	}
	s.Settings.SetName(channel, name, icon, suffix)
	s.finish(ctx, nil)
}

func (s *Service) setSettingsOpen(open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settingsOpen = open
}

// refreshChannels lists the bot's channels again. A failure keeps the old list.
func (s *Service) refreshChannels(ctx context.Context) {
	if s.Channels == nil {
		return
	}
	refs, err := s.Channels(ctx)
	if err != nil {
		s.logf("home: list channels: %v", err)
		s.tell(ctx, "couldn't list the channels: "+err.Error())
		return
	}
	s.Settings.SetChannels(refs)
}

func (s *Service) identify(ctx context.Context) {
	if s.Identify != nil {
		s.Identify(ctx)
	}
}

// finish reports a failure to the owner, saves and republishes.
func (s *Service) finish(ctx context.Context, err error) {
	switch {
	case err == nil:
	case errors.Is(err, errUnavailable), errors.Is(err, errNoRedraft):
		s.tell(ctx, err.Error())
	default:
		s.logf("home: %v", err)
		s.tell(ctx, "couldn't do that: "+err.Error())
	}
	s.changed()
}

// changed saves and republishes.
func (s *Service) changed() {
	if s.Save != nil {
		if err := s.Save(); err != nil {
			s.logf("home: save: %v", err)
		}
	}
	s.Publisher.Changed()
}

// approve posts an item's draft.
func (s *Service) approve(ctx context.Context, it inbox.Item) error {
	if s.Poster == nil {
		return errUnavailable
	}
	if it.Kind == inbox.KindOutgoing {
		// Post first: a question that did not go out must not show as waiting.
		if !inbox.Allowed(it.Kind, it.State, inbox.StateWaiting) {
			return invalid(it)
		}
		if err := s.post(ctx, it); err != nil {
			return fmt.Errorf("posting failed, nothing changed: %w", err)
		}
		return s.Inbox.Transition(it.ID, inbox.StateWaiting)
	}
	if err := s.Inbox.Transition(it.ID, inbox.StateApproved); err != nil {
		return err
	}
	approved, _ := s.Inbox.Get(it.ID)
	if err := s.post(ctx, approved); err != nil {
		return fmt.Errorf("approved, but posting failed: %w", err)
	}
	return s.Inbox.Transition(it.ID, inbox.StateResolved)
}

// retry posts an approved item again, after its post failed.
func (s *Service) retry(ctx context.Context, it inbox.Item) error {
	if s.Poster == nil {
		return errUnavailable
	}
	if it.State != inbox.StateApproved {
		return invalid(it)
	}
	if err := s.post(ctx, it); err != nil {
		return fmt.Errorf("posting failed again, still approved: %w", err)
	}
	return s.Inbox.Transition(it.ID, inbox.StateResolved)
}

func (s *Service) post(ctx context.Context, it inbox.Item) error {
	return s.Poster.Post(ctx, Post{
		Item:    it,
		ConvID:  it.Conversation,
		Text:    it.Draft,
		Persona: s.personaFor(it.ID, it.Persona),
	})
}

// personaFor is the persona a draft was made with, or the row's channel's when
// none was stored.
func (s *Service) personaFor(id string, stored inbox.Persona) inbox.Persona {
	if stored != (inbox.Persona{}) || s.Personas == nil {
		return stored
	}
	row, _ := s.State().Row(id)
	return s.Personas.For(row.Channel.ID).ToInbox()
}

// sendHeld posts a conversation's held draft as one extra turn.
func (s *Service) sendHeld(ctx context.Context, c inbox.Conversation) error {
	if s.Poster == nil {
		return errUnavailable
	}
	if !c.HasHeld {
		return fmt.Errorf("conversation %s holds no draft", c.ID)
	}
	as := c.HeldPersona
	if as == (inbox.Persona{}) {
		row, _ := s.State().Row(c.ID)
		as = s.personaFor(c.ID, row.Item.Persona)
	}
	p := Post{ConvID: c.ID, Text: c.Held, Persona: as}
	// Post first: SendHeld drops the text, so it only runs once that worked.
	if err := s.Poster.Post(ctx, p); err != nil {
		return fmt.Errorf("posting failed, the draft is still held: %w", err)
	}
	_, err := s.Inbox.SendHeld(c.ID)
	return err
}

func (s *Service) openEdit(ctx context.Context, triggerID, id string) error {
	if s.Poster == nil {
		return errUnavailable
	}
	row, ok := s.State().Row(id)
	if !ok {
		return fmt.Errorf("no row %s to edit", id)
	}
	if _, err := s.API.OpenViewContext(ctx, triggerID, EditModal(row)); err != nil {
		return fmt.Errorf("open the editor: %w", err)
	}
	return nil
}

// postEdited approves an item with the text from the modal. An empty box, which
// only a too-long draft allows, keeps the draft.
func (s *Service) postEdited(ctx context.Context, it inbox.Item, text string) error {
	if strings.TrimSpace(text) == "" {
		text = it.Draft
	}
	switch {
	case it.Kind == inbox.KindQuestion:
		if it.State != inbox.StateEditing {
			if err := s.Inbox.Transition(it.ID, inbox.StateEditing); err != nil {
				return err
			}
		}
	case it.Kind == inbox.KindReview && it.State != inbox.StateDraftReady,
		it.Kind == inbox.KindOutgoing && it.State != inbox.StateNeedsOK:
		return invalid(it)
	}
	if err := s.Inbox.SetDraft(it.ID, text, ""); err != nil {
		return err
	}
	edited, _ := s.Inbox.Get(it.ID)
	return s.approve(ctx, edited)
}

func (s *Service) postEditedHeld(ctx context.Context, c inbox.Conversation, text string) error {
	if strings.TrimSpace(text) != "" {
		if err := s.Inbox.EditHeld(c.ID, text); err != nil {
			return err
		}
	}
	edited, _ := s.Inbox.Conversation(c.ID)
	return s.sendHeld(ctx, edited)
}

// redraft sends a question back to claude with the owner's note.
func (s *Service) redraft(ctx context.Context, it inbox.Item, note string) error {
	if it.State != inbox.StateEditing {
		if err := s.Inbox.Transition(it.ID, inbox.StateEditing); err != nil {
			return err
		}
	}
	if err := s.Inbox.SetDraft(it.ID, it.Draft, note); err != nil {
		return err
	}
	if err := s.Inbox.Transition(it.ID, inbox.StateDrafting); err != nil {
		return err
	}
	drafting, _ := s.Inbox.Get(it.ID)
	if err := s.Poster.Redraft(ctx, drafting, note); err != nil {
		return fmt.Errorf("back to drafting, but your claude didn't get the note: %w", err)
	}
	return nil
}

// reject resolves an item without posting its draft. A question's asker is told
// first, when the Poster can do that.
func (s *Service) reject(ctx context.Context, it inbox.Item) error {
	to := inbox.StateRejected
	if it.Kind == inbox.KindOutgoing {
		to = inbox.StateRejectedByMe
	}
	if d, ok := s.Poster.(Decliner); ok && it.Kind == inbox.KindQuestion {
		// Nothing is said about a question that cannot be rejected.
		if !inbox.Allowed(it.Kind, it.State, to) {
			return invalid(it)
		}
		if err := d.Decline(ctx, it); err != nil {
			return fmt.Errorf("declining failed, nothing changed: %w", err)
		}
	}
	if err := s.Inbox.Transition(it.ID, to); err != nil {
		return err
	}
	return s.Inbox.Transition(it.ID, inbox.StateResolved)
}

// stop halts the work on an item in state from, then resolves it through to.
func (s *Service) stop(ctx context.Context, it inbox.Item, from, to inbox.State) error {
	if s.Poster == nil {
		return errUnavailable
	}
	if it.State != from {
		return invalid(it)
	}
	if err := s.Poster.Stop(ctx, it); err != nil {
		return fmt.Errorf("stop: %w", err)
	}
	if err := s.Inbox.Transition(it.ID, to); err != nil {
		return err
	}
	return s.Inbox.Transition(it.ID, inbox.StateResolved)
}

func invalid(it inbox.Item) error {
	return fmt.Errorf("%s is %s: %w", it.ID, it.State, inbox.ErrInvalidTransition)
}

// tell sends the owner a message only they see.
func (s *Service) tell(ctx context.Context, text string) {
	channel := s.NoticeChannel
	if channel == "" {
		channel = s.OwnerID
	}
	if _, err := s.API.PostEphemeralContext(ctx, channel, s.OwnerID, slack.MsgOptionText(text, true)); err != nil {
		s.logf("home: tell owner %q: %v", text, err)
	}
}

func (s *Service) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log.Printf(format, args...)
	}
}
