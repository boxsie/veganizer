package inbox

import (
	"slices"
	"testing"
	"time"
)

func TestOpenListsUnresolvedOldestFirst(t *testing.T) {
	clock := newFakeClock()
	in := New(Options{Clock: clock})
	newItem(t, in, KindOutgoing, 2)
	newItem(t, in, KindOutgoing, 1)
	clock.Advance(time.Minute)
	driveTo(t, in, KindQuestion, 3, StateResolved)
	driveTo(t, in, KindQuestion, 4, StateApproved)
	clock.Advance(time.Minute)
	newItem(t, in, KindReview, 5)

	var got []string
	for _, it := range in.Open() {
		got = append(got, it.ID)
	}
	want := []string{"o-1", "o-2", "q-4", "pr-5"}
	if !slices.Equal(got, want) {
		t.Fatalf("Open() = %v, want %v", got, want)
	}
}

// A conversation is listed even when no item points at it.
func TestConversationsListsAllByID(t *testing.T) {
	in := New(Options{Clock: newFakeClock()})
	for _, id := range []string{"c-2", "c-1"} {
		if _, err := in.Post(id, "text"); err != nil {
			t.Fatal(err)
		}
	}
	got := in.Conversations()
	if len(got) != 2 || got[0].ID != "c-1" || got[1].ID != "c-2" || got[0].Turns != 1 {
		t.Fatalf("Conversations() = %+v", got)
	}
}

func TestSetDraft(t *testing.T) {
	clock := newFakeClock()
	in := New(Options{Clock: clock})
	p := Persona{Name: "biscuit", Icon: "owl", IconEmoji: ":owl:", Personality: "explainer"}
	if err := in.Add(Item{ID: "q-1", Kind: KindQuestion, Draft: "old", Persona: p}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if err := in.SetDraft("q-1", "new", "shorter"); err != nil {
		t.Fatal(err)
	}
	it, _ := in.Get("q-1")
	if it.Draft != "new" || it.Note != "shorter" || it.Version != 2 || it.State != StateDrafting {
		t.Fatalf("after SetDraft: %+v", it)
	}
	if it.Persona != p {
		t.Fatalf("persona changed: %+v", it.Persona)
	}
	if !it.UpdatedAt.Equal(clock.Now()) {
		t.Fatalf("updated_at = %s, want %s", it.UpdatedAt, clock.Now())
	}
	if err := in.SetDraft("q-9", "x", ""); err == nil {
		t.Fatal("SetDraft on an unknown item did not error")
	}
}

func TestSetThreadQuestionAndSources(t *testing.T) {
	clock := newFakeClock()
	dir := t.TempDir()
	in, err := Open(dir, Options{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	if err := in.Add(Item{ID: "o-1", Kind: KindOutgoing, From: "U1"}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Minute)
	if err := in.SetThread("o-1", "100.1", "100.1"); err != nil {
		t.Fatal(err)
	}
	if err := in.SetQuestion("o-1", "an answer"); err != nil {
		t.Fatal(err)
	}
	if err := in.SetSources("o-1", []string{"a.go", "b.go"}); err != nil {
		t.Fatal(err)
	}
	it, _ := in.Get("o-1")
	if it.Conversation != "100.1" || it.Thread != "100.1" || it.From != "U1" || it.Question != "an answer" ||
		it.Sources != "a.go\nb.go" || it.Version != 4 || it.State != StateNeedsOK {
		t.Fatalf("item = %+v", it)
	}
	if !it.UpdatedAt.Equal(clock.Now()) {
		t.Fatalf("updated_at = %s, want %s", it.UpdatedAt, clock.Now())
	}
	for name, err := range map[string]error{
		"SetThread":   in.SetThread("o-9", "x", "x"),
		"SetQuestion": in.SetQuestion("o-9", "x"),
		"SetSources":  in.SetSources("o-9", nil),
	} {
		if err == nil {
			t.Errorf("%s on an unknown item did not error", name)
		}
	}

	if err := in.Save(); err != nil {
		t.Fatal(err)
	}
	back, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := back.Get("o-1")
	if got.Thread != it.Thread || got.From != it.From || got.Question != it.Question || got.Sources != it.Sources {
		t.Fatalf("loaded = %+v, want %+v", got, it)
	}
}

func TestPersonaSurvivesSaveLoad(t *testing.T) {
	dir := t.TempDir()
	in, err := Open(dir, Options{Clock: newFakeClock()})
	if err != nil {
		t.Fatal(err)
	}
	p := Persona{Name: "nitpick", IconEmoji: ":face_with_monocle:", Personality: "terse"}
	if err := in.Add(Item{ID: "pr-1", Kind: KindReview, Persona: p}); err != nil {
		t.Fatal(err)
	}
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}
	back, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	it, ok := back.Get("pr-1")
	if !ok || it.Persona != p {
		t.Fatalf("loaded persona = %+v (found %v), want %+v", it.Persona, ok, p)
	}
}
