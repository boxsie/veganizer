package inbox

import "testing"

func stoppedAtSix(t *testing.T) *Inbox {
	t.Helper()
	in := New(Options{Clock: newFakeClock()})
	for i := range 6 {
		ok, err := in.Post("c-9", "turn")
		if err != nil || !ok {
			t.Fatalf("post %d: ok=%v err=%v", i+1, ok, err)
		}
	}
	c, _ := in.Conversation("c-9")
	if !c.Stopped || c.Turns != 6 || c.Budget != 6 {
		t.Fatalf("after 6 posts: %+v", c)
	}
	return in
}

func TestBudgetHoldAndSendHeld(t *testing.T) {
	in := stoppedAtSix(t)
	ok, err := in.Post("c-9", "seventh")
	if err != nil || ok {
		t.Fatalf("7th post: ok=%v err=%v", ok, err)
	}
	c, _ := in.Conversation("c-9")
	if !c.HasHeld || c.Held != "seventh" || c.Turns != 6 {
		t.Fatalf("after hold: %+v", c)
	}
	if _, err := in.Post("c-9", "eighth"); err == nil {
		t.Fatal("second hold: want error")
	}
	text, err := in.SendHeld("c-9")
	if err != nil || text != "seventh" {
		t.Fatalf("SendHeld: %q %v", text, err)
	}
	c, _ = in.Conversation("c-9")
	if c.Budget != 7 || c.Turns != 7 || c.HasHeld || c.Held != "" {
		t.Fatalf("after send: %+v", c)
	}
}

func TestBudgetAddTurns(t *testing.T) {
	in := stoppedAtSix(t)
	if _, err := in.Post("c-9", "held"); err != nil {
		t.Fatal(err)
	}
	if err := in.AddTurns("c-9", 3); err != nil {
		t.Fatal(err)
	}
	c, _ := in.Conversation("c-9")
	if c.Stopped || !c.HasHeld || c.Budget != 9 {
		t.Fatalf("after add: %+v", c)
	}
	for i := range 3 {
		ok, err := in.Post("c-9", "more")
		if err != nil || !ok {
			t.Fatalf("post %d: ok=%v err=%v", i+1, ok, err)
		}
	}
	c, _ = in.Conversation("c-9")
	if !c.Stopped || c.Turns != 9 {
		t.Fatalf("after 3 more: %+v", c)
	}
}

func TestBudgetEditAndEnd(t *testing.T) {
	in := stoppedAtSix(t)
	if err := in.EditHeld("c-9", "x"); err == nil {
		t.Fatal("edit with nothing held: want error")
	}
	if _, err := in.Post("c-9", "held"); err != nil {
		t.Fatal(err)
	}
	if err := in.EditHeld("c-9", "edited"); err != nil {
		t.Fatal(err)
	}
	if c, _ := in.Conversation("c-9"); c.Held != "edited" {
		t.Fatalf("held = %q", c.Held)
	}
	if err := in.End("c-9"); err != nil {
		t.Fatal(err)
	}
	c, _ := in.Conversation("c-9")
	if c.Turns != 6 || !c.Ended || c.Stopped || c.HasHeld {
		t.Fatalf("after end: %+v", c)
	}
}

func TestBudgetInvalidCallsChangeNothing(t *testing.T) {
	in := stoppedAtSix(t)
	before, _ := in.Conversation("c-9")
	if _, err := in.SendHeld("c-9"); err == nil {
		t.Fatal("SendHeld with nothing held: want error")
	}
	if err := in.AddTurns("c-9", 0); err == nil {
		t.Fatal("AddTurns(0): want error")
	}
	if err := in.AddTurns("c-404", 1); err == nil {
		t.Fatal("AddTurns unknown: want error")
	}
	if after, _ := in.Conversation("c-9"); after != before {
		t.Fatalf("changed: %+v -> %+v", before, after)
	}
	if err := in.End("c-9"); err != nil {
		t.Fatal(err)
	}
	ended, _ := in.Conversation("c-9")
	if _, err := in.Post("c-9", "late"); err == nil {
		t.Fatal("Post after End: want error")
	}
	if after, _ := in.Conversation("c-9"); after != ended {
		t.Fatalf("changed after failed post: %+v -> %+v", ended, after)
	}
}

// heldFor is a stopped conversation holding a draft of the drafting question
// q-1, made as crumb.
func heldFor(t *testing.T) (*Inbox, Persona) {
	t.Helper()
	in := stoppedAtSix(t)
	if err := in.Add(Item{ID: "q-1", Kind: KindQuestion, Conversation: "c-9"}); err != nil {
		t.Fatal(err)
	}
	p := Persona{Name: "crumb", Icon: "bread", IconEmoji: ":bread:", Personality: "terse"}
	ok, err := in.PostAs("c-9", "held", "q-1", p)
	if err != nil || ok {
		t.Fatalf("PostAs: ok=%v err=%v", ok, err)
	}
	c, _ := in.Conversation("c-9")
	if !c.HasHeld || c.Held != "held" || c.HeldItem != "q-1" || c.HeldPersona != p {
		t.Fatalf("after hold: %+v", c)
	}
	return in, p
}

func TestSendHeldResolvesItsQuestion(t *testing.T) {
	in, _ := heldFor(t)
	if _, err := in.SendHeld("c-9"); err != nil {
		t.Fatal(err)
	}
	if it, _ := in.Get("q-1"); it.State != StateResolved || it.ResolvedAt.IsZero() {
		t.Fatalf("item = %+v", it)
	}
	if c, _ := in.Conversation("c-9"); c.HasHeld || c.HeldItem != "" || c.HeldPersona != (Persona{}) {
		t.Fatalf("after send: %+v", c)
	}
}

func TestSendHeldLeavesAQuestionNoLongerDrafting(t *testing.T) {
	in, _ := heldFor(t)
	if err := in.Transition("q-1", StateDraftReady); err != nil {
		t.Fatal(err)
	}
	before, _ := in.Get("q-1")
	if _, err := in.SendHeld("c-9"); err != nil {
		t.Fatal(err)
	}
	if after, _ := in.Get("q-1"); after != before {
		t.Fatalf("item changed: %+v -> %+v", before, after)
	}
}

func TestRejectingAQuestionDropsItsHeldDraft(t *testing.T) {
	in, _ := heldFor(t)
	if err := in.Add(Item{ID: "q-2", Kind: KindQuestion, Conversation: "c-9"}); err != nil {
		t.Fatal(err)
	}
	before, _ := in.Conversation("c-9")
	if err := in.Transition("q-2", StateRejected); err != nil {
		t.Fatal(err)
	}
	if after, _ := in.Conversation("c-9"); after != before {
		t.Fatalf("rejecting another question changed: %+v -> %+v", before, after)
	}

	if err := in.Transition("q-1", StateRejected); err != nil {
		t.Fatal(err)
	}
	c, _ := in.Conversation("c-9")
	if c.HasHeld || c.Held != "" || c.HeldItem != "" || c.HeldPersona != (Persona{}) {
		t.Fatalf("after reject: %+v", c)
	}
	if c.Version != before.Version+1 || c.Turns != before.Turns || c.Budget != before.Budget || !c.Stopped {
		t.Fatalf("after reject: %+v, was %+v", c, before)
	}
	if text, err := in.SendHeld("c-9"); err == nil {
		t.Fatalf("SendHeld after reject = %q, want error", text)
	}
}

func TestEndForgetsTheHeldDraftAndLeavesItsItem(t *testing.T) {
	in, _ := heldFor(t)
	before, _ := in.Get("q-1")
	if err := in.End("c-9"); err != nil {
		t.Fatal(err)
	}
	if c, _ := in.Conversation("c-9"); c.HasHeld || c.Held != "" || c.HeldItem != "" || c.HeldPersona != (Persona{}) {
		t.Fatalf("after end: %+v", c)
	}
	if after, _ := in.Get("q-1"); after != before {
		t.Fatalf("item changed: %+v -> %+v", before, after)
	}
}

func TestItemStopped(t *testing.T) {
	in := stoppedAtSix(t)
	if err := in.Add(Item{ID: "q-1", Kind: KindQuestion, Conversation: "c-9"}); err != nil {
		t.Fatal(err)
	}
	if !in.ItemStopped("q-1") {
		t.Fatal("want stopped")
	}
	if it, _ := in.Get("q-1"); it.State != StateDrafting || it.Version != 1 {
		t.Fatalf("item changed: %+v", it)
	}
	if in.ItemStopped("q-404") {
		t.Fatal("unknown item is not stopped")
	}
}
