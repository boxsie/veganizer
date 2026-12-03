package inbox

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"
)

// ErrInvalidTransition is wrapped by every refused transition.
var ErrInvalidTransition = errors.New("invalid transition")

var transitions = map[Kind]map[State][]State{
	KindQuestion: {
		StateDrafting:   {StateDraftReady, StateRejected},
		StateDraftReady: {StateApproved, StateEditing, StateRejected},
		StateApproved:   {StateResolved},
		StateEditing:    {StateApproved, StateDrafting},
		StateRejected:   {StateResolved},
	},
	KindReview: {
		StateReviewing:  {StateDraftReady, StateCancelled},
		StateDraftReady: {StateApproved, StateRejected},
		StateApproved:   {StateResolved},
		StateCancelled:  {StateResolved},
		StateRejected:   {StateResolved},
	},
	KindOutgoing: {
		StateNeedsOK:         {StateWaiting, StateRejectedByMe},
		StateWaiting:         {StateAnswered, StateRejectedByOther, StateWithdrawn},
		StateAnswered:        {StateResolved},
		StateRejectedByOther: {StateResolved},
		StateRejectedByMe:    {StateResolved},
		StateWithdrawn:       {StateResolved},
	},
}

// Allowed reports whether kind may move from one state to another.
func Allowed(kind Kind, from, to State) bool {
	return slices.Contains(transitions[kind][from], to)
}

// Transition moves an item to a new state, or errors and changes nothing.
func (in *Inbox) Transition(id string, to State) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.transition(id, to)
}

// transition is Transition for a caller that holds in.mu.
func (in *Inbox) transition(id string, to State) error {
	it, ok := in.items[id]
	if !ok {
		return fmt.Errorf("inbox: unknown item %q", id)
	}
	if !Allowed(it.Kind, it.State, to) {
		return fmt.Errorf("inbox: %s %s -> %s: %w", it.Kind, it.State, to, ErrInvalidTransition)
	}
	now := in.clock.Now()
	it.State = to
	it.Version++
	it.UpdatedAt = now
	switch to {
	case StateRejected:
		// A held draft sent later would post the answer after the rejection.
		if c, ok := in.convs[it.Conversation]; ok && c.HeldItem == id {
			c.dropHeld()
			c.Version++
		}
	case StateResolved:
		it.ResolvedAt = now
		it.PushError = ""
	}
	return nil
}

// Resolved returns items resolved in the last 24h, newest first, at most 10.
func (in *Inbox) Resolved() []Item {
	in.mu.Lock()
	defer in.mu.Unlock()
	cutoff := in.clock.Now().Add(-24 * time.Hour)
	var out []Item
	for _, it := range in.items {
		if it.State == StateResolved && !it.ResolvedAt.Before(cutoff) {
			out = append(out, *it)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ResolvedAt.Equal(out[j].ResolvedAt) {
			return out[i].ResolvedAt.After(out[j].ResolvedAt)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}
