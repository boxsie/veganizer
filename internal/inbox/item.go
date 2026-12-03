package inbox

import (
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kind is the kind of an inbox item.
type Kind string

const (
	KindQuestion Kind = "question"
	KindReview   Kind = "review"
	KindOutgoing Kind = "outgoing"
)

// State is the state of an inbox item.
type State string

const (
	StateDrafting        State = "drafting"
	StateDraftReady      State = "draft_ready"
	StateEditing         State = "editing"
	StateApproved        State = "approved"
	StateRejected        State = "rejected"
	StateResolved        State = "resolved"
	StateReviewing       State = "reviewing"
	StateCancelled       State = "cancelled"
	StateNeedsOK         State = "needs_ok"
	StateWaiting         State = "waiting"
	StateAnswered        State = "answered"
	StateRejectedByOther State = "rejected_by_other"
	StateRejectedByMe    State = "rejected_by_me"
	StateWithdrawn       State = "withdrawn"
)

// Item is one entry in the inbox.
type Item struct {
	ID           string    `json:"id"`
	Kind         Kind      `json:"kind"`
	Conversation string    `json:"conversation,omitempty"`
	State        State     `json:"state"`
	Version      int       `json:"version"`
	Draft        string    `json:"draft,omitempty"`
	Note         string    `json:"note,omitempty"`
	Persona      Persona   `json:"persona,omitzero"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	ResolvedAt   time.Time `json:"resolved_at,omitzero"`

	Thread string `json:"thread,omitempty"` // slack thread ts
	From   string `json:"from,omitempty"`   // asker's user id
	// Question is what was asked; on an answered outgoing item, the answer.
	Question string `json:"question,omitempty"`
	// Sources are the files read for the draft, one per line. A string keeps
	// Item comparable.
	Sources string `json:"sources,omitempty"`
	// Pushed is set once the item's push reached the claude session; PushError
	// is why the last try did not, until the item gets a draft or resolves.
	Pushed    bool   `json:"pushed,omitempty"`
	PushError string `json:"push_error,omitempty"`
}

// Persona is the poster a draft was made with.
type Persona struct {
	Name        string `json:"name"`
	Icon        string `json:"icon"`
	IconEmoji   string `json:"icon_emoji"`
	Personality string `json:"personality"`
}

// Channel holds per-channel seat settings.
type Channel struct {
	Name        string `json:"name"`
	Icon        string `json:"icon"`
	Suffix      string `json:"suffix"`
	Personality string `json:"personality"`
}

// Inbox holds items, conversations and channel settings.
type Inbox struct {
	mu            sync.Mutex
	saveMu        sync.Mutex
	clock         Clock
	defaultBudget int
	log           *slog.Logger
	dir           string
	rename        func(oldpath, newpath string) error
	items         map[string]*Item
	convs         map[string]*Conversation
	channels      map[string]Channel
}

var kindPrefix = map[Kind]string{
	KindQuestion: "q-",
	KindReview:   "pr-",
	KindOutgoing: "o-",
}

var initialState = map[Kind]State{
	KindQuestion: StateDrafting,
	KindReview:   StateReviewing,
	KindOutgoing: StateNeedsOK,
}

// Add inserts a new item in the initial state of its kind.
func (in *Inbox) Add(it Item) error {
	prefix, ok := kindPrefix[it.Kind]
	if !ok {
		return fmt.Errorf("inbox: unknown kind %q", it.Kind)
	}
	if !strings.HasPrefix(it.ID, prefix) || len(it.ID) == len(prefix) {
		return fmt.Errorf("inbox: id %q does not match kind %q (want prefix %q)", it.ID, it.Kind, prefix)
	}
	in.mu.Lock()
	defer in.mu.Unlock()
	if _, dup := in.items[it.ID]; dup {
		return fmt.Errorf("inbox: duplicate id %q", it.ID)
	}
	now := in.clock.Now()
	it.State = initialState[it.Kind]
	it.Version = 1
	it.CreatedAt = now
	it.UpdatedAt = now
	it.ResolvedAt = time.Time{}
	in.items[it.ID] = &it
	return nil
}

// Get returns a copy of the item.
func (in *Inbox) Get(id string) (Item, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	it, ok := in.items[id]
	if !ok {
		return Item{}, false
	}
	return *it, true
}

// Open returns every item that is not resolved, oldest first.
func (in *Inbox) Open() []Item {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []Item
	for _, it := range in.items {
		if it.State != StateResolved {
			out = append(out, *it)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Conversations returns a copy of every conversation, sorted by id.
func (in *Inbox) Conversations() []Conversation {
	in.mu.Lock()
	defer in.mu.Unlock()
	var out []Conversation
	for _, c := range in.convs {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// SetDraft replaces an item's draft and note and bumps its version. The state
// does not change. A draft forgets an earlier push failure.
func (in *Inbox) SetDraft(id, draft, note string) error {
	return in.update(id, func(it *Item) {
		it.Draft = draft
		it.Note = note
		if draft != "" {
			it.PushError = ""
		}
	})
}

// SetThread sets the conversation an item counts against and the slack thread it
// lives in.
func (in *Inbox) SetThread(id, conv, thread string) error {
	return in.update(id, func(it *Item) {
		it.Conversation = conv
		it.Thread = thread
	})
}

// SetQuestion replaces what an item was asked, or answered with.
func (in *Inbox) SetQuestion(id, question string) error {
	return in.update(id, func(it *Item) { it.Question = question })
}

// SetSources records the files read for an item's draft.
func (in *Inbox) SetSources(id string, sources []string) error {
	return in.update(id, func(it *Item) { it.Sources = strings.Join(sources, "\n") })
}

// SetPushed records how a push of an item went: an empty failure marks it
// pushed, anything else is why it was not. Neither the version nor updated_at
// moves, so buttons already published stay good.
func (in *Inbox) SetPushed(id, failure string) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	it, ok := in.items[id]
	if !ok {
		return fmt.Errorf("inbox: unknown item %q", id)
	}
	it.Pushed = failure == ""
	it.PushError = failure
	return nil
}

// update changes one item, bumping its version. The state does not change.
func (in *Inbox) update(id string, change func(*Item)) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	it, ok := in.items[id]
	if !ok {
		return fmt.Errorf("inbox: unknown item %q", id)
	}
	change(it)
	it.Version++
	it.UpdatedAt = in.clock.Now()
	return nil
}

// SetChannel stores settings for a channel id.
func (in *Inbox) SetChannel(id string, ch Channel) {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.channels[id] = ch
}

// Channel returns a copy of the settings for a channel id.
func (in *Inbox) Channel(id string) (Channel, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	ch, ok := in.channels[id]
	return ch, ok
}

// Channels returns a copy of all channel settings.
func (in *Inbox) Channels() map[string]Channel {
	in.mu.Lock()
	defer in.mu.Unlock()
	out := make(map[string]Channel, len(in.channels))
	for k, v := range in.channels {
		out[k] = v
	}
	return out
}
