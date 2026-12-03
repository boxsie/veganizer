package home

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"

	"veganizer/internal/inbox"
	"veganizer/internal/persona"
	"veganizer/internal/slackx"
)

var _ slackx.Handler = (*Service)(nil)

const owner = "U0OWNER"

type note struct{ channel, user, text string }

type fakeChat struct {
	notes    []note
	triggers []string
	modals   []slack.ModalViewRequest
}

func (c *fakeChat) PostEphemeralContext(_ context.Context, channel, user string, opts ...slack.MsgOption) (string, error) {
	_, values, err := slack.UnsafeApplyMsgOptions("", channel, "", opts...)
	c.notes = append(c.notes, note{channel, user, values.Get("text")})
	return "", err
}

func (c *fakeChat) OpenViewContext(_ context.Context, trigger string, view slack.ModalViewRequest) (*slack.ViewResponse, error) {
	c.triggers = append(c.triggers, trigger)
	c.modals = append(c.modals, view)
	return &slack.ViewResponse{}, nil
}

type fakePoster struct {
	in     *inbox.Inbox
	err    error
	posts  []Post
	seen   []inbox.Item // the stored item at the time of each post
	notes  []string
	stops  []string
	redone []inbox.Item
}

func (p *fakePoster) Post(_ context.Context, post Post) error {
	p.posts = append(p.posts, post)
	it, _ := p.in.Get(post.Item.ID)
	p.seen = append(p.seen, it)
	return p.err
}

func (p *fakePoster) Redraft(_ context.Context, it inbox.Item, n string) error {
	p.redone = append(p.redone, it)
	p.notes = append(p.notes, n)
	return p.err
}

func (p *fakePoster) Stop(_ context.Context, it inbox.Item) error {
	p.stops = append(p.stops, it.ID)
	return p.err
}

type rig struct {
	t      *testing.T
	in     *inbox.Inbox
	chat   *fakeChat
	poster *fakePoster
	clock  *fakeClock
	views  *fakeViews
	svc    *Service
	convs  []string
	saves  int
}

func newRig(t *testing.T) *rig {
	in := inbox.New(inbox.Options{DefaultBudget: 1})
	r := &rig{t: t, in: in, chat: &fakeChat{}, poster: &fakePoster{in: in},
		clock: newFakeClock(), views: &fakeViews{}}
	pub := &Publisher{API: r.views, UserID: owner, Clock: r.clock}
	r.svc = &Service{
		Inbox:         in,
		Personas:      persona.New(in, persona.Defaults(room.ID, reviews.ID)),
		Poster:        r.poster,
		API:           r.chat,
		Publisher:     pub,
		OwnerID:       owner,
		NoticeChannel: room.ID,
		Build:         r.build,
		Save:          func() error { r.saves++; return nil },
	}
	pub.Render = func() slack.HomeTabViewRequest { return Render(r.svc.State(), r.clock.Now()) }
	return r
}

func (r *rig) build() State {
	st := mockState()
	for _, it := range r.in.Open() {
		row := Row{Item: it, Channel: room, From: "riley", To: "your claude"}
		if it.Kind == inbox.KindReview {
			row.Channel = reviews
		}
		st.Items = append(st.Items, row)
	}
	for _, id := range r.convs {
		if c, ok := r.in.Conversation(id); ok && !c.Ended && (c.Stopped || c.HasHeld) {
			st.Items = append(st.Items, Row{Conv: &c, Channel: room})
		}
	}
	return st
}

// add puts an item in the inbox and drives it through the given states.
func (r *rig) add(it inbox.Item, states ...inbox.State) {
	r.t.Helper()
	if err := r.in.Add(it); err != nil {
		r.t.Fatal(err)
	}
	for _, s := range states {
		if err := r.in.Transition(it.ID, s); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *rig) ready(id string) {
	r.add(inbox.Item{ID: id, Kind: inbox.KindQuestion, Draft: "draft", Persona: biscuit}, inbox.StateDraftReady)
}

// held makes conversation c-1 stopped at its budget with a held draft.
func (r *rig) held() {
	r.t.Helper()
	for _, text := range []string{"first", "held text"} {
		if _, err := r.in.Post("c-1", text); err != nil {
			r.t.Fatal(err)
		}
	}
	r.convs = []string{"c-1"}
}

func (r *rig) get(id string) inbox.Item {
	r.t.Helper()
	it, ok := r.in.Get(id)
	if !ok {
		r.t.Fatalf("no item %s", id)
	}
	return it
}

// meta is the private_metadata of the view as it would be published now.
func (r *rig) meta() string { return Render(r.svc.State(), r.clock.Now()).PrivateMetadata }

func (r *rig) clickWith(meta, action, value string) {
	a := &slack.BlockAction{ActionID: action, Value: value}
	if action == "item_menu" || action == "seat_menu" {
		a = &slack.BlockAction{ActionID: action, SelectedOption: slack.OptionBlockObject{Value: value}}
	}
	r.svc.Interactive(context.Background(), slack.InteractionCallback{
		Type:           slack.InteractionTypeBlockActions,
		User:           slack.User{ID: owner},
		TriggerID:      "trigger-1",
		View:           slack.View{Type: slack.VTHomeTab, PrivateMetadata: meta},
		ActionCallback: slack.ActionCallbacks{BlockActions: []*slack.BlockAction{a}},
	})
}

func (r *rig) click(action, value string) { r.clickWith(r.meta(), action, value) }

func (r *rig) submit(privateMetadata, mode, text, n string) {
	r.svc.Interactive(context.Background(), slack.InteractionCallback{
		Type: slack.InteractionTypeViewSubmission,
		User: slack.User{ID: owner},
		View: slack.View{
			Type:            slack.VTModal,
			CallbackID:      "edit_draft",
			PrivateMetadata: privateMetadata,
			State: &slack.ViewState{Values: map[string]map[string]slack.BlockAction{
				"draft": {"text": {Value: text}},
				"mode":  {"mode": {SelectedOption: slack.OptionBlockObject{Value: mode}}},
				"note":  {"note": {Value: n}},
			}},
		},
	})
}

// openEditor clicks edit and returns the modal's private_metadata.
func (r *rig) openEditor(value string) string {
	r.t.Helper()
	r.click("edit", value)
	if len(r.chat.modals) != 1 || r.chat.triggers[0] != "trigger-1" {
		r.t.Fatalf("modals = %d, notes = %v", len(r.chat.modals), r.chat.notes)
	}
	return r.chat.modals[0].PrivateMetadata
}

func (r *rig) wantNote(text string) {
	r.t.Helper()
	want := []note{{room.ID, owner, text}}
	if !slices.Equal(r.chat.notes, want) {
		r.t.Fatalf("ephemerals = %+v, want %+v", r.chat.notes, want)
	}
}

// publishes runs the debounce timer and reports how many views went out.
func (r *rig) publishes() int {
	r.clock.Advance(time.Second)
	return len(r.views.reqs)
}

func TestStaleClickIsRefused(t *testing.T) {
	for _, action := range []string{"approve", "edit", "reject"} {
		t.Run(action, func(t *testing.T) {
			r := newRig(t)
			r.ready("q-41")
			if err := r.in.SetDraft("q-41", "newer", ""); err != nil {
				t.Fatal(err)
			}
			before := r.get("q-41")
			if before.Version != 3 {
				t.Fatalf("version = %d", before.Version)
			}
			r.clickWith(`{"v":{"q-41":2}}`, action, "q-41")
			r.wantNote("already handled")
			if after := r.get("q-41"); after != before {
				t.Fatalf("item changed: %+v", after)
			}
			if len(r.poster.posts) != 0 || len(r.chat.modals) != 0 {
				t.Fatal("a stale click acted")
			}
		})
	}
}

func TestClickOnResolvedOrGoneItemIsRefused(t *testing.T) {
	r := newRig(t)
	r.add(inbox.Item{ID: "q-1", Kind: inbox.KindQuestion}, inbox.StateRejected, inbox.StateResolved)
	before := r.get("q-1")
	// The version matches, so only its being resolved can refuse it.
	r.clickWith(fmt.Sprintf(`{"v":{"q-1":%d}}`, before.Version), "approve", "q-1")
	r.wantNote("already handled")
	if after := r.get("q-1"); after != before {
		t.Fatalf("item changed: %+v", after)
	}

	r.chat.notes = nil
	r.clickWith(`{"v":{"q-9":1}}`, "reject", "q-9")
	r.wantNote("already handled")
}

func TestApprovePostsWithStoredPersona(t *testing.T) {
	r := newRig(t)
	stored := inbox.Persona{Name: "crumb", Icon: "🍞", IconEmoji: ":bread:", Personality: "goblin"}
	r.add(inbox.Item{ID: "q-1", Kind: inbox.KindQuestion, Draft: "answer", Persona: stored}, inbox.StateDraftReady)
	// Settings changed after the draft was made do not apply to it.
	r.in.SetChannel(room.ID, inbox.Channel{Name: "other"})

	r.click("approve", "q-1")
	if len(r.poster.posts) != 1 {
		t.Fatalf("posts = %v, notes = %v", r.poster.posts, r.chat.notes)
	}
	if p := r.poster.posts[0]; p.Persona != stored || p.Text != "answer" || p.Item.ID != "q-1" {
		t.Fatalf("post = %+v", p)
	}
	if s := r.poster.seen[0].State; s != inbox.StateApproved {
		t.Errorf("state while posting = %s", s)
	}
	if s := r.get("q-1").State; s != inbox.StateResolved {
		t.Errorf("state after posting = %s", s)
	}
	if r.saves != 1 || r.publishes() != 1 || len(r.chat.notes) != 0 {
		t.Errorf("saves %d, publishes %d, notes %v", r.saves, len(r.views.reqs), r.chat.notes)
	}
}

func TestApproveWithoutStoredPersonaUsesChannel(t *testing.T) {
	r := newRig(t)
	r.add(inbox.Item{ID: "pr-1", Kind: inbox.KindReview, Draft: "lgtm"}, inbox.StateDraftReady)
	r.click("approve", "pr-1")
	if len(r.poster.posts) != 1 || r.poster.posts[0].Persona != nitpick {
		t.Fatalf("posts = %+v", r.poster.posts)
	}
}

func TestFailedPostLeavesAnswerApproved(t *testing.T) {
	r := newRig(t)
	r.ready("q-1")
	r.poster.err = errors.New("slack is down")
	r.click("approve", "q-1")
	if s := r.get("q-1").State; s != inbox.StateApproved {
		t.Fatalf("state = %s", s)
	}
	r.wantNote("couldn't do that: approved, but posting failed: slack is down")
}

func TestRetryPostsAFailedAnswerAgain(t *testing.T) {
	r := newRig(t)
	r.ready("q-1")
	r.poster.err = errors.New("slack is down")
	r.click("approve", "q-1")
	r.chat.notes = nil

	r.click("retry", "q-1")
	r.wantNote("couldn't do that: posting failed again, still approved: slack is down")
	if s := r.get("q-1").State; s != inbox.StateApproved || len(r.poster.posts) != 2 {
		t.Fatalf("after a failed retry: %s, %d posts", s, len(r.poster.posts))
	}

	r.chat.notes = nil
	r.poster.err = nil
	r.click("retry", "q-1")
	if len(r.poster.posts) != 3 || len(r.chat.notes) != 0 {
		t.Fatalf("posts = %+v, notes = %v", r.poster.posts, r.chat.notes)
	}
	if p := r.poster.posts[2]; p.Item.ID != "q-1" || p.Text != "draft" || p.Persona != biscuit {
		t.Fatalf("post = %+v", p)
	}
	if s := r.get("q-1").State; s != inbox.StateResolved {
		t.Fatalf("state = %s", s)
	}
}

func TestRetryNeedsAnApprovedItem(t *testing.T) {
	r := newRig(t)
	r.ready("q-1")
	before := r.get("q-1")
	r.click("retry", "q-1")
	r.wantNote("couldn't do that: q-1 is draft_ready: invalid transition")
	if len(r.poster.posts) != 0 || r.get("q-1") != before {
		t.Fatalf("posts = %+v, item = %+v", r.poster.posts, r.get("q-1"))
	}
}

func TestOutgoingWaitsOnlyOnceSent(t *testing.T) {
	r := newRig(t)
	r.add(inbox.Item{ID: "o-1", Kind: inbox.KindOutgoing, Draft: "ask", Persona: biscuit})
	r.poster.err = errors.New("slack is down")
	r.click("approve", "o-1")
	if s := r.get("o-1").State; s != inbox.StateNeedsOK {
		t.Fatalf("after a failed post: %s", s)
	}
	r.poster.err = nil
	r.click("approve", "o-1")
	if s := r.get("o-1").State; s != inbox.StateWaiting {
		t.Fatalf("after posting: %s", s)
	}
}

func TestEditSubmitPost(t *testing.T) {
	for name, postErr := range map[string]error{"posted": nil, "post fails": errors.New("down")} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.ready("q-1")
			r.poster.err = postErr
			before := r.get("q-1")
			meta := r.openEditor("q-1")
			if r.get("q-1") != before {
				t.Fatal("opening the editor changed the item")
			}
			r.submit(meta, "post", "edited", "")
			if len(r.poster.posts) != 1 || r.poster.posts[0].Text != "edited" || r.poster.posts[0].Persona != biscuit {
				t.Fatalf("posts = %+v, notes = %v", r.poster.posts, r.chat.notes)
			}
			if got := r.poster.seen[0]; got.State != inbox.StateApproved || got.Draft != "edited" {
				t.Errorf("while posting: %s %q", got.State, got.Draft)
			}
			want := inbox.StateResolved
			if postErr != nil {
				want = inbox.StateApproved
			}
			if got := r.get("q-1"); got.State != want || got.Draft != "edited" {
				t.Errorf("after: %s %q, want %s", got.State, got.Draft, want)
			}
		})
	}
}

func TestEditSubmitRedraft(t *testing.T) {
	r := newRig(t)
	r.ready("q-1")
	r.submit(r.openEditor("q-1"), "redraft", "draft", "shorter please")
	got := r.get("q-1")
	if got.State != inbox.StateDrafting || got.Note != "shorter please" || got.Draft != "draft" {
		t.Fatalf("item = %+v, notes = %v", got, r.chat.notes)
	}
	if len(r.poster.posts) != 0 || !slices.Equal(r.poster.notes, []string{"shorter please"}) || r.poster.redone[0] != got {
		t.Fatalf("poster = %+v", r.poster)
	}
}

func TestRedraftRefusedForReview(t *testing.T) {
	r := newRig(t)
	r.add(inbox.Item{ID: "pr-1", Kind: inbox.KindReview, Draft: "d", Persona: nitpick}, inbox.StateDraftReady)
	before := r.get("pr-1")
	r.submit(r.openEditor("pr-1"), "redraft", "d", "again")
	r.wantNote("redraft isn't available here")
	if r.get("pr-1") != before {
		t.Fatal("item changed")
	}
}

func TestEditSubmitForReviewAndOutgoing(t *testing.T) {
	r := newRig(t)
	r.add(inbox.Item{ID: "pr-1", Kind: inbox.KindReview, Draft: "d", Persona: nitpick}, inbox.StateDraftReady)
	r.submit(r.openEditor("pr-1"), "post", "edited review", "")
	r.chat.modals, r.chat.triggers = nil, nil
	r.add(inbox.Item{ID: "o-1", Kind: inbox.KindOutgoing, Draft: "d", Persona: biscuit})
	r.submit(r.openEditor("o-1"), "post", "edited ask", "")
	if len(r.poster.posts) != 2 || r.poster.posts[0].Text != "edited review" || r.poster.posts[1].Text != "edited ask" {
		t.Fatalf("posts = %+v, notes = %v", r.poster.posts, r.chat.notes)
	}
	if a, b := r.get("pr-1").State, r.get("o-1").State; a != inbox.StateResolved || b != inbox.StateWaiting {
		t.Fatalf("states = %s, %s", a, b)
	}
}

func TestStaleSubmitIsRefused(t *testing.T) {
	r := newRig(t)
	r.ready("q-1")
	meta := r.openEditor("q-1")
	if err := r.in.SetDraft("q-1", "newer", ""); err != nil {
		t.Fatal(err)
	}
	before := r.get("q-1")
	r.submit(meta, "post", "edited", "")
	r.wantNote("already handled")
	if r.get("q-1") != before || len(r.poster.posts) != 0 {
		t.Fatal("a stale submit acted")
	}
}

func TestEmptyBoxPostsTheStoredDraft(t *testing.T) {
	r := newRig(t)
	r.ready("q-1")
	r.submit(r.openEditor("q-1"), "post", "", "")
	if len(r.poster.posts) != 1 || r.poster.posts[0].Text != "draft" {
		t.Fatalf("posts = %+v", r.poster.posts)
	}
}

func TestRejectStopAndCancel(t *testing.T) {
	r := newRig(t)
	r.ready("q-1")
	r.add(inbox.Item{ID: "q-2", Kind: inbox.KindQuestion})
	r.add(inbox.Item{ID: "pr-3", Kind: inbox.KindReview})
	r.add(inbox.Item{ID: "o-4", Kind: inbox.KindOutgoing})
	r.click("reject", "q-1")
	r.click("stop", "q-2")
	r.click("cancel_review", "pr-3")
	r.click("reject", "o-4")
	for _, id := range []string{"q-1", "q-2", "pr-3", "o-4"} {
		if s := r.get(id).State; s != inbox.StateResolved {
			t.Errorf("%s = %s", id, s)
		}
	}
	if !slices.Equal(r.poster.stops, []string{"q-2", "pr-3"}) || len(r.poster.posts) != 0 || len(r.chat.notes) != 0 {
		t.Errorf("stops %v, posts %v, notes %v", r.poster.stops, r.poster.posts, r.chat.notes)
	}
}

func TestSendHeldDraft(t *testing.T) {
	r := newRig(t)
	r.held()
	r.poster.err = errors.New("down")
	r.click("approve", "c-1:held")
	if c, _ := r.in.Conversation("c-1"); !c.HasHeld || c.Held != "held text" {
		t.Fatalf("a failed post lost the held draft: %+v", c)
	}
	r.poster.err = nil
	r.click("approve", "c-1:held")
	c, _ := r.in.Conversation("c-1")
	if c.HasHeld || c.Turns != 2 {
		t.Fatalf("conversation = %+v", c)
	}
	last := r.poster.posts[len(r.poster.posts)-1]
	if last.ConvID != "c-1" || last.Text != "held text" || last.Persona != biscuit {
		t.Fatalf("post = %+v", last)
	}
}

func TestHeldDraftPostsAsWhoDraftedIt(t *testing.T) {
	r := newRig(t)
	crumb := inbox.Persona{Name: "crumb", Icon: "🍞", IconEmoji: ":bread:", Personality: "goblin"}
	if _, err := r.in.Post("c-1", "first"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.in.PostAs("c-1", "held text", "", crumb); err != nil {
		t.Fatal(err)
	}
	r.convs = []string{"c-1"}

	r.submit(r.openEditor("c-1:held"), "post", "edited held", "")
	if len(r.poster.posts) != 1 || r.poster.posts[0].Persona != crumb || r.poster.posts[0].Text != "edited held" {
		t.Fatalf("posts = %+v, notes = %v", r.poster.posts, r.chat.notes)
	}
}

func TestEditHeldDraft(t *testing.T) {
	r := newRig(t)
	r.held()
	r.submit(r.openEditor("c-1:held"), "post", "edited held", "")
	if len(r.poster.posts) != 1 || r.poster.posts[0].Text != "edited held" {
		t.Fatalf("posts = %+v, notes = %v", r.poster.posts, r.chat.notes)
	}
}

func TestBudgetAddAndEnd(t *testing.T) {
	r := newRig(t)
	r.held()
	r.click("budget_add", "c-1:3")
	if c, _ := r.in.Conversation("c-1"); c.Budget != 4 || !c.HasHeld {
		t.Fatalf("after budget_add: %+v, notes %v", c, r.chat.notes)
	}
	r.click("end_convo", "c-1")
	if c, _ := r.in.Conversation("c-1"); !c.Ended {
		t.Fatalf("after end_convo: %+v", c)
	}
	if len(r.poster.posts) != 0 {
		t.Fatal("ending posted something")
	}
}

func TestUnavailableClicksChangeNothing(t *testing.T) {
	for _, tc := range [][2]string{
		{"pause_seat", "pause"},
		{"item_menu", "mute:q-1"},
		{"seat_menu", "history"},
	} {
		r := newRig(t)
		r.ready("q-1")
		before := r.get("q-1")
		r.click(tc[0], tc[1])
		r.wantNote("not available yet")
		if r.get("q-1") != before {
			t.Errorf("%v changed the item", tc)
		}
	}
}

func TestWithoutPosterNothingIsApproved(t *testing.T) {
	for _, action := range []string{"approve", "edit"} {
		r := newRig(t)
		r.svc.Poster = nil
		r.ready("q-1")
		before := r.get("q-1")
		r.click(action, "q-1")
		r.wantNote("not available yet")
		if r.get("q-1") != before {
			t.Errorf("%s changed the item", action)
		}
	}
}

func TestOpenPRSaysNothing(t *testing.T) {
	r := newRig(t)
	r.click("open_pr", "pr-1")
	if len(r.chat.notes) != 0 || r.publishes() != 0 {
		t.Fatalf("notes %v, publishes %d", r.chat.notes, len(r.views.reqs))
	}
}

func TestShowAllToggles(t *testing.T) {
	r := newRig(t)
	for _, want := range []bool{true, false} {
		r.click("seat_menu", "show_all")
		if got := r.svc.State().ShowAll; got != want {
			t.Fatalf("ShowAll = %v, want %v", got, want)
		}
	}
}

func TestOtherUsersAreIgnored(t *testing.T) {
	r := newRig(t)
	r.ready("q-1")
	before := r.get("q-1")
	r.svc.Interactive(context.Background(), slack.InteractionCallback{
		Type: slack.InteractionTypeBlockActions,
		User: slack.User{ID: "U0RILEY"},
		View: slack.View{Type: slack.VTHomeTab, PrivateMetadata: r.meta()},
		ActionCallback: slack.ActionCallbacks{BlockActions: []*slack.BlockAction{
			{ActionID: "approve", Value: "q-1"},
		}},
	})
	if r.get("q-1") != before || len(r.chat.notes) != 0 || r.publishes() != 0 {
		t.Fatal("another user's click acted")
	}
}

func TestAppHomeOpenedPublishesForOwnerOnly(t *testing.T) {
	r := newRig(t)
	open := func(user string) {
		raw := json.RawMessage(`{"type":"event_callback","event":{"type":"app_home_opened","user":"` + user + `","tab":"home"}}`)
		evt, err := slackevents.ParseEvent(raw, slackevents.OptionNoVerifyToken())
		if err != nil {
			t.Fatal(err)
		}
		r.svc.EventsAPI(context.Background(), evt)
	}
	open("U0RILEY")
	if n := r.publishes(); n != 0 {
		t.Fatalf("%d publishes for another user", n)
	}
	open(owner)
	if len(r.views.reqs) != 1 || r.views.reqs[0].UserID != owner {
		t.Fatalf("publishes = %+v", r.views.reqs)
	}
}

const botUser = "U0BOT"

// settingsRig is a rig with the persona settings wired; lists counts the channel
// lookups.
type settingsRig struct {
	*rig
	lists   int
	listErr error
}

func newSettingsRig(t *testing.T) *settingsRig {
	r := &settingsRig{rig: newRig(t)}
	r.svc.Settings = &persona.Settings{
		Store:     r.in,
		Personas:  r.svc.Personas,
		Room:      room.ID,
		Review:    reviews.ID,
		Owner:     "morgan",
		Other:     "riley",
		BotHandle: "morgan-claude",
	}
	r.svc.BotUserID = botUser
	r.svc.Channels = func(context.Context) ([]persona.ChannelRef, error) {
		r.lists++
		return []persona.ChannelRef{{ID: room.ID, Name: room.Name, URL: room.URL}}, r.listErr
	}
	r.svc.Publisher.Render = func() slack.HomeTabViewRequest { return r.svc.View(r.clock.Now()) }
	return r
}

// pick chooses an option of a row's personality select.
func (r *settingsRig) pick(value string) {
	a := &slack.BlockAction{ActionID: "personality", SelectedOption: slack.OptionBlockObject{Value: value}}
	r.svc.Interactive(context.Background(), slack.InteractionCallback{
		Type:           slack.InteractionTypeBlockActions,
		User:           slack.User{ID: owner},
		View:           slack.View{Type: slack.VTHomeTab},
		ActionCallback: slack.ActionCallbacks{BlockActions: []*slack.BlockAction{a}},
	})
}

func (r *settingsRig) saveName(user, name, icon string, suffix bool) {
	var ticked []slack.OptionBlockObject
	if suffix {
		ticked = []slack.OptionBlockObject{{Value: "on"}}
	}
	r.svc.Interactive(context.Background(), slack.InteractionCallback{
		Type: slack.InteractionTypeViewSubmission,
		User: slack.User{ID: user},
		View: slack.View{
			Type:            slack.VTModal,
			CallbackID:      "edit_name",
			PrivateMetadata: `{"channel": "C0VEGAN"}`,
			State: &slack.ViewState{Values: map[string]map[string]slack.BlockAction{
				"name":   {"name": {Value: name}},
				"icon":   {"icon": {Value: icon}},
				"suffix": {"suffix": {SelectedOptions: ticked}},
			}},
		},
	})
}

// event delivers an events api event given as its inner json.
func (r *settingsRig) event(inner string) {
	r.t.Helper()
	raw := json.RawMessage(`{"type":"event_callback","event":` + inner + `}`)
	evt, err := slackevents.ParseEvent(raw, slackevents.OptionNoVerifyToken())
	if err != nil {
		r.t.Fatal(err)
	}
	r.svc.EventsAPI(context.Background(), evt)
}

// onSettings reports whether the latest published tab is the settings.
func (r *settingsRig) onSettings() bool {
	r.t.Helper()
	if len(r.views.reqs) == 0 {
		r.t.Fatal("nothing published")
	}
	b, err := json.Marshal(r.views.reqs[len(r.views.reqs)-1].View)
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.Contains(string(b), "claude · per channel")
}

func (r *settingsRig) listed() []string {
	var ids []string
	for _, c := range r.svc.Settings.Channels() {
		ids = append(ids, c.ID)
	}
	return ids
}

func TestSettingsOpenRefreshAndHome(t *testing.T) {
	r := newSettingsRig(t)
	for i, step := range []struct {
		action, value string
		lists         int
		settings      bool
	}{
		{"seat_menu", "settings", 1, true},
		{"refresh_channels", "refresh", 2, true},
		{"home", "home", 2, false},
	} {
		r.click(step.action, step.value)
		if n := r.publishes(); n != i+1 {
			t.Fatalf("%s: %d publishes, want %d", step.action, n, i+1)
		}
		if r.lists != step.lists || r.onSettings() != step.settings {
			t.Fatalf("%s: lists %d, on settings %v", step.action, r.lists, r.onSettings())
		}
	}
	if !slices.Equal(r.listed(), []string{room.ID}) || len(r.chat.notes) != 0 {
		t.Fatalf("channels %v, notes %v", r.listed(), r.chat.notes)
	}
}

func TestFailedChannelLookupKeepsTheList(t *testing.T) {
	r := newSettingsRig(t)
	r.click("seat_menu", "settings")
	r.listErr = errors.New("down")
	r.click("refresh_channels", "refresh")
	r.wantNote("couldn't list the channels: down")
	if !slices.Equal(r.listed(), []string{room.ID}) {
		t.Fatalf("channels = %v", r.listed())
	}
}

func TestPersonalityAndResetClicks(t *testing.T) {
	r := newSettingsRig(t)
	defaults := r.svc.Personas.For(room.ID)
	r.add(inbox.Item{ID: "q-1", Kind: inbox.KindQuestion, Persona: biscuit})
	r.pick(room.ID + ":terse")
	if got := r.svc.Personas.For(room.ID).Personality; got != persona.Terse {
		t.Fatalf("personality = %q, notes %v", got, r.chat.notes)
	}
	if got := r.get("q-1").Persona; got != biscuit {
		t.Errorf("waiting item's persona = %+v", got)
	}
	if r.saves != 1 || r.publishes() != 1 {
		t.Errorf("saves %d, publishes %d", r.saves, len(r.views.reqs))
	}
	r.click("reset_persona", room.ID)
	if got := r.svc.Personas.For(room.ID); got != defaults {
		t.Fatalf("after reset = %+v", got)
	}
	if r.saves != 2 || r.publishes() != 2 || len(r.chat.notes) != 0 {
		t.Errorf("saves %d, publishes %d, notes %v", r.saves, len(r.views.reqs), r.chat.notes)
	}
}

func TestEditNameOpensTheModalAndSaves(t *testing.T) {
	r := newSettingsRig(t)
	identified := 0
	r.svc.Identify = func(context.Context) { identified++ }
	r.click("edit_name", room.ID)
	if len(r.chat.modals) != 1 || r.chat.triggers[0] != "trigger-1" || identified != 1 {
		t.Fatalf("modals %d, identified %d, notes %v", len(r.chat.modals), identified, r.chat.notes)
	}
	if m := r.chat.modals[0]; m.CallbackID != "edit_name" || m.PrivateMetadata != `{"channel": "C0VEGAN"}` {
		t.Fatalf("modal = %+v", m)
	}
	if r.saves != 0 || r.publishes() != 0 {
		t.Fatal("opening the editor changed something")
	}

	r.saveName("U0RILEY", "intruder", ":x:", false)
	if r.saves != 0 {
		t.Fatal("another user's submission acted")
	}
	r.saveName(owner, "biscuit", ":owl:", true)
	if got := r.svc.Personas.For(room.ID).Name; got != "biscuit (morgan's claude)" {
		t.Fatalf("name = %q, notes %v", got, r.chat.notes)
	}
	if r.saves != 1 || r.publishes() != 1 || len(r.chat.notes) != 0 {
		t.Errorf("saves %d, publishes %d, notes %v", r.saves, len(r.views.reqs), r.chat.notes)
	}
}

func TestJoinAndLeaveEvents(t *testing.T) {
	for _, left := range []string{"channel_left", "group_left"} {
		t.Run(left, func(t *testing.T) {
			r := newSettingsRig(t)
			r.event(`{"type":"member_joined_channel","user":"U0RILEY","channel":"C0NEW"}`)
			if len(r.listed()) != 0 || r.publishes() != 0 {
				t.Fatalf("another member's join: %v", r.listed())
			}
			join := `{"type":"member_joined_channel","user":"` + botUser + `","channel":"C0NEW"}`
			r.event(join)
			if !slices.Equal(r.listed(), []string{"C0NEW"}) || r.saves != 1 || r.publishes() != 1 {
				t.Fatalf("join: %v, saves %d", r.listed(), r.saves)
			}
			r.in.SetChannel("C0NEW", inbox.Channel{Name: "crumb"})
			r.event(`{"type":"` + left + `","channel":"C0NEW"}`)
			if len(r.listed()) != 0 || r.saves != 2 || r.publishes() != 2 {
				t.Fatalf("leave: %v, saves %d", r.listed(), r.saves)
			}
			r.event(join)
			if got := r.svc.Personas.For("C0NEW").Name; got != "crumb" || len(r.listed()) != 1 {
				t.Fatalf("rejoin: %v, name %q", r.listed(), got)
			}
		})
	}
}

func TestJoinIdentifiesTheBotFirst(t *testing.T) {
	r := newSettingsRig(t)
	r.svc.BotUserID = ""
	r.svc.Identify = func(context.Context) { r.svc.BotUserID = botUser }
	r.event(`{"type":"member_joined_channel","user":"` + botUser + `","channel":"C0NEW"}`)
	if !slices.Equal(r.listed(), []string{"C0NEW"}) {
		t.Fatalf("channels = %v", r.listed())
	}
}

func TestWithoutSettingsItsActionsAreUnavailable(t *testing.T) {
	for _, tc := range [][2]string{
		{"seat_menu", "settings"},
		{"home", "home"},
		{"refresh_channels", "refresh"},
		{"personality", "C0VEGAN:terse"},
		{"edit_name", "C0VEGAN"},
		{"reset_persona", "C0VEGAN"},
		{"submit", ""},
	} {
		r := newSettingsRig(t)
		r.svc.Settings = nil
		switch tc[0] {
		case "personality":
			r.pick(tc[1])
		case "submit":
			r.saveName(owner, "crumb", ":bread:", false)
		default:
			r.click(tc[0], tc[1])
		}
		r.wantNote("not available yet")
		if _, ok := r.in.Channel(room.ID); ok || r.publishes() != 0 || len(r.chat.modals) != 0 {
			t.Errorf("%v acted", tc)
		}
	}
}
