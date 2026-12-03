package main

import (
	"runtime"
	"slices"
	"strings"
	"time"

	"veganizer/internal/config"
	"veganizer/internal/home"
	"veganizer/internal/inbox"
	"veganizer/internal/persona"
)

// teammate stands in for the other person's name, which no setting holds.
const teammate = "your teammate"

// The context lines of a row nothing can reach claude from.
const (
	noSession    = "claude session not connected"
	notPluggedIn = "claude not plugged in yet"
)

// markSession says so on question and outgoing rows while no claude session is
// connected.
func markSession(st home.State, connected bool) home.State {
	return markLine(st, connected, noSession)
}

// markLine puts line on question and outgoing rows while claude isn't connected.
func markLine(st home.State, connected bool, line string) home.State {
	if connected {
		return st
	}
	st.Items = slices.Clone(st.Items)
	for i, row := range st.Items {
		if row.Conv != nil || (row.Item.Kind != inbox.KindQuestion && row.Item.Kind != inbox.KindOutgoing) {
			continue
		}
		st.Items[i].Detail = append(slices.Clone(row.Detail), line)
	}
	return st
}

// buildState turns the inbox into what the home tab shows. The inbox stores
// little about a review, so those rows are sparse: a later producer adds the pr
// behind one.
func buildState(cfg *config.Config, in *inbox.Inbox, personas *persona.Personas, now time.Time) home.State {
	room := home.Channel{ID: cfg.RoomChannelID}
	reviews := home.Channel{ID: cfg.ReviewChannelID}
	theirClaude := teammate + "'s claude"
	if cfg.OtherBotUserID != "" {
		theirClaude = "<@" + cfg.OtherBotUserID + ">"
	}
	st := home.State{
		Owner:         cfg.OwnerUserID,
		Other:         teammate,
		SeatLine:      "🟢 seat online · <@" + cfg.OwnerUserID + ">'s claude (cli · " + runtime.GOOS + ")",
		Room:          room,
		Reviews:       reviews,
		DefaultBudget: cfg.DefaultBudget,
	}
	clock := func(t time.Time) string { return t.In(now.Location()).Format("15:04") }

	for _, it := range in.Open() {
		row := home.Row{Item: it, Channel: room, Budget: cfg.DefaultBudget, Question: it.Question}
		if it.Sources != "" {
			row.Sources = strings.Split(it.Sources, "\n")
		}
		if c, ok := in.Conversation(it.Conversation); ok {
			row.Turns, row.Budget = c.Turns, c.Budget
		}
		switch it.Kind {
		case inbox.KindReview:
			if reviews.ID != "" {
				row.Channel = reviews
			}
			row.PRLabel = it.ID
			row.Detail = []string{"added " + clock(it.CreatedAt)}
			if it.Note != "" {
				row.Detail = append(row.Detail, it.Note) // why a review failed
			}
		case inbox.KindOutgoing:
			row.From, row.To = "your claude", theirClaude
			verb, at := "drafted ", it.CreatedAt
			if it.State == inbox.StateWaiting {
				verb, at = "sent ", it.UpdatedAt
			}
			row.Detail = []string{verb + clock(at)}
		default:
			row.From, row.To = teammate, "your claude"
			if it.From != "" {
				row.From = "<@" + it.From + ">"
			}
			row.Detail = []string{"asked " + clock(it.CreatedAt)}
		}
		if it.PushError != "" {
			row.Detail = append(row.Detail, "push to claude failed · "+it.PushError)
		}
		if row.Item.Persona == (inbox.Persona{}) {
			row.Item.Persona = personas.For(row.Channel.ID).ToInbox()
		}
		st.Items = append(st.Items, row)
	}

	for _, it := range in.Resolved() {
		st.Resolved = append(st.Resolved, home.Done{Text: it.ID + " · resolved " + clock(it.ResolvedAt)})
	}

	for _, c := range in.Conversations() {
		if c.Ended || (!c.Stopped && !c.HasHeld) {
			continue
		}
		// A held draft shows, and posts, as who it was drafted as.
		poster := c.HeldPersona
		if poster == (inbox.Persona{}) {
			poster = personas.For(room.ID).ToInbox()
		}
		st.Items = append(st.Items, home.Row{
			// A stopped conversation has no time of its own; sorting it as
			// newest keeps it from collapsing.
			Item:    inbox.Item{Persona: poster, CreatedAt: now},
			Conv:    &c,
			From:    "your claude",
			To:      theirClaude,
			Channel: room,
		})
	}
	return st
}
