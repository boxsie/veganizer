package inbox

import (
	"errors"
	"fmt"
)

// DefaultBudget is the turn budget used when none is configured.
const DefaultBudget = 6

// Conversation is the thread that turns count against.
type Conversation struct {
	ID      string `json:"id"`
	Budget  int    `json:"budget"`
	Turns   int    `json:"turns"`
	Stopped bool   `json:"stopped"`
	Ended   bool   `json:"ended"`
	Held    string `json:"held,omitempty"`
	HasHeld bool   `json:"has_held,omitempty"`
	// HeldPersona is the poster the held draft was made with, and HeldItem the
	// item it answers. Both are zero when PostAs was not told them.
	HeldPersona Persona `json:"held_persona,omitzero"`
	HeldItem    string  `json:"held_item,omitempty"`
	Version     int     `json:"version"`
}

var errNoConv = errors.New("inbox: unknown conversation")

// Post records a turn. It returns false when the conversation is stopped and
// the text was held instead of posted.
func (in *Inbox) Post(convID, text string) (bool, error) {
	return in.PostAs(convID, text, "", Persona{})
}

// PostAs is Post for a draft of itemID made as p; a held draft keeps both.
func (in *Inbox) PostAs(convID, text, itemID string, p Persona) (bool, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	c, ok := in.convs[convID]
	if !ok {
		c = &Conversation{ID: convID, Budget: in.defaultBudget}
	} else if c.Ended {
		return false, fmt.Errorf("inbox: conversation %q has ended", convID)
	}
	if c.Stopped {
		if c.HasHeld {
			return false, fmt.Errorf("inbox: conversation %q already holds a draft", convID)
		}
		c.Held = text
		c.HasHeld = true
		c.HeldItem = itemID
		c.HeldPersona = p
		c.Version++
		in.convs[convID] = c
		return false, nil
	}
	c.Turns++
	if c.Turns >= c.Budget {
		c.Stopped = true
	}
	c.Version++
	in.convs[convID] = c
	return true, nil
}

// AddTurns raises the budget by n. A held draft stays held.
func (in *Inbox) AddTurns(convID string, n int) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if n <= 0 {
		return fmt.Errorf("inbox: add_turns needs n > 0, got %d", n)
	}
	c, ok := in.convs[convID]
	if !ok {
		return fmt.Errorf("%w %q", errNoConv, convID)
	}
	if c.Ended {
		return fmt.Errorf("inbox: conversation %q has ended", convID)
	}
	c.Budget += n
	c.Stopped = c.Turns >= c.Budget
	c.Version++
	return nil
}

// SendHeld posts the held draft as one extra turn, raising the budget by 1. A
// question still drafting that the draft answers is resolved.
func (in *Inbox) SendHeld(convID string) (string, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	c, ok := in.convs[convID]
	if !ok {
		return "", fmt.Errorf("%w %q", errNoConv, convID)
	}
	if !c.HasHeld {
		return "", fmt.Errorf("inbox: conversation %q holds no draft", convID)
	}
	if it, ok := in.items[c.HeldItem]; ok && it.Kind == KindQuestion && it.State == StateDrafting {
		// The owner's ok covered the draft, so the question takes the usual way
		// from drafting to resolved.
		for _, to := range []State{StateDraftReady, StateApproved, StateResolved} {
			if err := in.transition(it.ID, to); err != nil {
				return "", err
			}
		}
	}
	text := c.Held
	c.Turns++
	c.Budget++
	c.dropHeld()
	c.Stopped = c.Turns >= c.Budget
	c.Version++
	return text, nil
}

// EditHeld replaces the held draft.
func (in *Inbox) EditHeld(convID, text string) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	c, ok := in.convs[convID]
	if !ok {
		return fmt.Errorf("%w %q", errNoConv, convID)
	}
	if !c.HasHeld {
		return fmt.Errorf("inbox: conversation %q holds no draft", convID)
	}
	c.Held = text
	c.Version++
	return nil
}

// End resolves the conversation without posting anything.
func (in *Inbox) End(convID string) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	c, ok := in.convs[convID]
	if !ok {
		return fmt.Errorf("%w %q", errNoConv, convID)
	}
	if c.Ended {
		return fmt.Errorf("inbox: conversation %q has already ended", convID)
	}
	c.dropHeld()
	c.Ended = true
	c.Stopped = false
	c.Version++
	return nil
}

// dropHeld forgets the held draft and what was stored with it.
func (c *Conversation) dropHeld() {
	c.Held = ""
	c.HasHeld = false
	c.HeldItem = ""
	c.HeldPersona = Persona{}
}

// Conversation returns a copy of the conversation.
func (in *Inbox) Conversation(id string) (Conversation, bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	c, ok := in.convs[id]
	if !ok {
		return Conversation{}, false
	}
	return *c, true
}

// ItemStopped reports whether the item's conversation is stopped.
func (in *Inbox) ItemStopped(id string) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	it, ok := in.items[id]
	if !ok {
		return false
	}
	c, ok := in.convs[it.Conversation]
	return ok && c.Stopped
}
