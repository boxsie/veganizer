package persona

import (
	"strings"
	"testing"

	"veganizer/internal/inbox"
)

const (
	room   = "C0VEGAN"
	review = "C0PR"
)

func TestWrapStartsWithRoomInstruction(t *testing.T) {
	p := New(inbox.New(inbox.Options{}), Defaults(room, review))
	want := "patient explainer: walks through the why, cites file:line."
	got := p.Wrap(room, "q")
	if !strings.HasPrefix(got, want) {
		t.Fatalf("Wrap(room, q) = %q, want prefix %q", got, want)
	}
	if got != want+"\n\nq" {
		t.Fatalf("Wrap(room, q) = %q", got)
	}
}

func TestForWithoutStoredSettingsReturnsDefaults(t *testing.T) {
	p := New(inbox.New(inbox.Options{}), Defaults(room, review))
	wantRoom := Persona{"biscuit", "🦉", ":owl:", "explainer",
		"patient explainer: walks through the why, cites file:line."}
	wantReview := Persona{"nitpick", "🧐", ":face_with_monocle:", "terse",
		"terse reviewer: blocking issues first, no praise, no filler."}
	for id, want := range map[string]Persona{room: wantRoom, review: wantReview, "C0OTHER": wantRoom, "": wantRoom} {
		if got := p.For(id); got != want {
			t.Errorf("For(%q) = %+v, want %+v", id, got, want)
		}
	}
}

func TestForLayersStoredSettings(t *testing.T) {
	in := inbox.New(inbox.Options{})
	p := New(in, Defaults(room, review))

	in.SetChannel(room, inbox.Channel{Name: "crumb", Icon: ":bread:", Personality: Goblin})
	want := Persona{"crumb", ":bread:", ":bread:", "goblin", "chaos goblin: correct answers, unhinged delivery."}
	if got := p.For(room); got != want {
		t.Errorf("For(room) = %+v, want %+v", got, want)
	}

	// Empty and unknown fields keep the default.
	in.SetChannel(review, inbox.Channel{Name: "pedant", Personality: "nope"})
	got := p.For(review)
	if got.Name != "pedant" || got.IconEmoji != ":face_with_monocle:" || got.Personality != Terse {
		t.Errorf("For(review) = %+v", got)
	}
}

func TestSixPresets(t *testing.T) {
	want := map[string]string{
		"explainer": "patient explainer: walks through the why, cites file:line.",
		"terse":     "terse reviewer: blocking issues first, no praise, no filler.",
		"pair":      "pair partner: thinks aloud, asks one clarifying question.",
		"captain":   "release captain: risk, rollback and who's hit, then the fix.",
		"butler":    "dry butler: formal, understated, faintly disappointed.",
		"goblin":    "chaos goblin: correct answers, unhinged delivery.",
	}
	got := Presets()
	if len(got) != len(want) {
		t.Fatalf("%d presets, want %d", len(got), len(want))
	}
	for _, p := range got {
		if p.Instruction() != want[p.Key] {
			t.Errorf("preset %q instruction = %q, want %q", p.Key, p.Instruction(), want[p.Key])
		}
	}
}

func TestInboxRoundTrip(t *testing.T) {
	p := Defaults(room, review).Review
	if got := FromInbox(p.ToInbox()); got != p {
		t.Fatalf("round trip = %+v, want %+v", got, p)
	}
}
