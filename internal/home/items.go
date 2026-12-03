// Package home renders the seat's waiting area as a slack app home tab and
// handles its clicks. The frames in testdata are the signed-off mock.
package home

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"veganizer/internal/inbox"
	"veganizer/internal/persona"
)

// Channel is a slack channel as the tab links to it.
type Channel struct {
	ID, Name string
	URL      string // without a URL and name the tab uses a <#id> mention
}

func (c Channel) link() string {
	if c.URL != "" && c.Name != "" {
		return "<" + c.URL + "|#" + c.Name + ">"
	}
	return "<#" + c.ID + ">"
}

// Row is one open entry: an inbox item, or a conversation held at its turn
// budget. Whoever builds the State supplies the words the inbox does not store.
type Row struct {
	// Item is the inbox item. For a conversation row only Persona and
	// CreatedAt are used.
	Item inbox.Item
	// Conv is set for a conversation row.
	Conv *inbox.Conversation

	From, To string // "riley", "your claude"
	Channel  Channel
	Question string
	// Turns and Budget feed an item row's meter; a zero budget hides it.
	Turns, Budget int
	Detail        []string // mrkdwn context elements
	ReviewLine    string   // what triggered a review
	Comments      string   // size of a review draft, e.g. "3 comments"

	PRURL, PRLabel, Author string

	Sources []string // files read for the draft, listed in the edit modal
}

// ID is the conversation id for a conversation row, else the item id.
func (r Row) ID() string {
	if r.Conv != nil {
		return r.Conv.ID
	}
	return r.Item.ID
}

// Version is what a click on the row is checked against.
func (r Row) Version() int {
	if r.Conv != nil {
		return r.Conv.Version
	}
	return r.Item.Version
}

func (r Row) isReview() bool   { return r.Conv == nil && r.Item.Kind == inbox.KindReview }
func (r Row) isQuestion() bool { return r.Conv == nil && r.Item.Kind == inbox.KindQuestion }
func (r Row) isOutgoing() bool { return r.Conv != nil || r.Item.Kind == inbox.KindOutgoing }

// draft is the text that approving the row would post.
func (r Row) draft() string {
	if r.Conv != nil {
		return r.Conv.Held
	}
	return r.Item.Draft
}

// quote is the question shown under the row's title. An outgoing question is
// its own draft.
func (r Row) quote() string {
	if r.isOutgoing() && r.draft() != "" {
		return r.draft()
	}
	return r.Question
}

func (r Row) meter() string {
	if r.Conv != nil {
		return meter(r.Conv.Turns, r.Conv.Budget)
	}
	return meter(r.Turns, r.Budget)
}

// Done is one resolved line.
type Done struct{ Text string }

// State is everything the tab shows.
type State struct {
	Owner, Other  string
	SeatLine      string
	Room, Reviews Channel
	DefaultBudget int
	ShowAll       bool
	Items         []Row // open rows, in display order within each list
	Resolved      []Done
}

// Row returns the open row with the given id.
func (st State) Row(id string) (Row, bool) {
	for _, r := range st.Items {
		if r.ID() == id {
			return r, true
		}
	}
	return Row{}, false
}

// These emoji carry the variation selector U+FE0F, as in the mock; the golden
// tests fail if an editor drops it.
const (
	writing = "✍️"
	pencil  = "✏️"
	gear    = "⚙️"
)

// statusWord is the row's state as an emoji and a bold word.
func statusWord(r Row) string {
	if r.Conv != nil {
		switch {
		case !r.Conv.Stopped:
			return "📝 *held, not sent*"
		case r.Conv.HasHeld:
			return "🛑 *stopped · held, not sent*"
		}
		return "🛑 *stopped*"
	}
	switch r.Item.State {
	case inbox.StateDrafting:
		return writing + " *drafting…*"
	case inbox.StateReviewing:
		return "⏳ *reviewing…*"
	case inbox.StateWaiting:
		return "⏳ *waiting*"
	case inbox.StateNeedsOK:
		return "📝 *needs your ok to send*"
	case inbox.StateDraftReady:
		if r.isReview() {
			return writing + " *review draft ready*"
		}
		return writing + " *draft ready*"
	case inbox.StateEditing:
		return pencil + " *editing*"
	case inbox.StateApproved:
		return "✅ *approved, not posted yet*"
	case inbox.StateAnswered:
		return "✅ *answered*"
	case inbox.StateRejected, inbox.StateRejectedByMe:
		return "🚫 *rejected*"
	case inbox.StateRejectedByOther:
		return "🚫 *rejected by them*"
	case inbox.StateWithdrawn:
		return "🚫 *withdrawn*"
	case inbox.StateCancelled:
		return "🚫 *cancelled*"
	}
	return "*" + string(r.Item.State) + "*"
}

// meter draws n of budget turns, or nothing without a budget.
func meter(n, budget int) string {
	if budget <= 0 {
		return ""
	}
	filled := min(max(n, 0), budget)
	return "turn " + strings.Repeat("▰", filled) + strings.Repeat("▱", budget-filled) +
		fmt.Sprintf(" %d/%d", n, budget)
}

// cut shortens s to at most n characters, ending in … when it had to.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// quoted renders s as a mrkdwn block quote.
func quoted(s string) string {
	return "> " + strings.ReplaceAll(s, "\n", "\n> ")
}

// posterName is the icon and name a post appears under, e.g. "🦉 biscuit".
func posterName(p inbox.Persona) string {
	icon := p.Icon
	if icon == "" {
		icon = p.IconEmoji
	}
	return strings.TrimSpace(icon + " " + p.Name)
}

// postsAs names the poster in bold with its personality.
func postsAs(p inbox.Persona) string {
	s := "*" + posterName(p) + "*"
	if preset, ok := persona.Lookup(p.Personality); ok {
		s += " (" + preset.Label + ")"
	}
	return s
}
