package inbox

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time { return c.t }

func (c *fakeClock) Advance(d time.Duration) { c.t = c.t.Add(d) }

// paths drives a fresh item from its initial state to each listed state.
var paths = map[Kind]map[State][]State{
	KindQuestion: {
		StateDrafting:   nil,
		StateDraftReady: {StateDraftReady},
		StateEditing:    {StateDraftReady, StateEditing},
		StateApproved:   {StateDraftReady, StateApproved},
		StateRejected:   {StateRejected},
		StateResolved:   {StateRejected, StateResolved},
	},
	KindReview: {
		StateReviewing:  nil,
		StateDraftReady: {StateDraftReady},
		StateApproved:   {StateDraftReady, StateApproved},
		StateCancelled:  {StateCancelled},
		StateRejected:   {StateDraftReady, StateRejected},
		StateResolved:   {StateCancelled, StateResolved},
	},
	KindOutgoing: {
		StateNeedsOK:         nil,
		StateWaiting:         {StateWaiting},
		StateAnswered:        {StateWaiting, StateAnswered},
		StateRejectedByOther: {StateWaiting, StateRejectedByOther},
		StateRejectedByMe:    {StateRejectedByMe},
		StateWithdrawn:       {StateWaiting, StateWithdrawn},
		StateResolved:        {StateRejectedByMe, StateResolved},
	},
}

var prefixes = map[Kind]string{KindQuestion: "q-", KindReview: "pr-", KindOutgoing: "o-"}

func newItem(t *testing.T, in *Inbox, kind Kind, n int) string {
	t.Helper()
	id := fmt.Sprintf("%s%d", prefixes[kind], n)
	if err := in.Add(Item{ID: id, Kind: kind}); err != nil {
		t.Fatal(err)
	}
	return id
}

func driveTo(t *testing.T, in *Inbox, kind Kind, n int, to State) string {
	t.Helper()
	id := newItem(t, in, kind, n)
	for _, s := range paths[kind][to] {
		if err := in.Transition(id, s); err != nil {
			t.Fatalf("%s: step to %s: %v", id, s, err)
		}
	}
	return id
}

func TestAllowedTransitions(t *testing.T) {
	table := []struct {
		kind     Kind
		from, to State
	}{
		{KindQuestion, StateDrafting, StateDraftReady},
		{KindQuestion, StateDraftReady, StateApproved},
		{KindQuestion, StateApproved, StateResolved},
		{KindQuestion, StateDraftReady, StateEditing},
		{KindQuestion, StateEditing, StateApproved},
		{KindQuestion, StateEditing, StateDrafting},
		{KindQuestion, StateDrafting, StateRejected},
		{KindQuestion, StateDraftReady, StateRejected},
		{KindQuestion, StateRejected, StateResolved},
		{KindReview, StateReviewing, StateDraftReady},
		{KindReview, StateDraftReady, StateApproved},
		{KindReview, StateApproved, StateResolved},
		{KindReview, StateReviewing, StateCancelled},
		{KindReview, StateCancelled, StateResolved},
		{KindReview, StateDraftReady, StateRejected},
		{KindReview, StateRejected, StateResolved},
		{KindOutgoing, StateNeedsOK, StateWaiting},
		{KindOutgoing, StateWaiting, StateAnswered},
		{KindOutgoing, StateWaiting, StateRejectedByOther},
		{KindOutgoing, StateAnswered, StateResolved},
		{KindOutgoing, StateRejectedByOther, StateResolved},
		{KindOutgoing, StateNeedsOK, StateRejectedByMe},
		{KindOutgoing, StateRejectedByMe, StateResolved},
		{KindOutgoing, StateWaiting, StateWithdrawn},
		{KindOutgoing, StateWithdrawn, StateResolved},
	}
	if len(table) != 25 {
		t.Fatalf("table has %d rows, want 25", len(table))
	}
	count := 0
	for _, targets := range transitions {
		for _, to := range targets {
			count += len(to)
		}
	}
	if count != 25 {
		t.Fatalf("machine has %d transitions, want 25", count)
	}
	for i, tc := range table {
		t.Run(fmt.Sprintf("%s/%s->%s", tc.kind, tc.from, tc.to), func(t *testing.T) {
			in := New(Options{Clock: newFakeClock()})
			id := driveTo(t, in, tc.kind, i+1, tc.from)
			if !Allowed(tc.kind, tc.from, tc.to) {
				t.Fatal("Allowed says no")
			}
			if err := in.Transition(id, tc.to); err != nil {
				t.Fatal(err)
			}
			it, _ := in.Get(id)
			if it.State != tc.to {
				t.Fatalf("state = %s, want %s", it.State, tc.to)
			}
		})
	}
}

func TestDisallowedTransitions(t *testing.T) {
	cases := []struct {
		name string
		kind Kind
		from State
		to   State
	}{
		{"resolved->drafting", KindQuestion, StateResolved, StateDrafting},
		{"needs_ok->answered", KindOutgoing, StateNeedsOK, StateAnswered},
		{"reviewing->approved", KindReview, StateReviewing, StateApproved},
		{"drafting->approved", KindQuestion, StateDrafting, StateApproved},
		{"question->needs_ok", KindQuestion, StateDrafting, StateNeedsOK},
		{"rejected_by_me->waiting", KindOutgoing, StateRejectedByMe, StateWaiting},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := New(Options{Clock: newFakeClock()})
			id := driveTo(t, in, tc.kind, i+1, tc.from)
			before, _ := in.Get(id)
			err := in.Transition(id, tc.to)
			if err == nil {
				t.Fatal("want error")
			}
			if !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("error %v does not wrap ErrInvalidTransition", err)
			}
			after, _ := in.Get(id)
			if after != before {
				t.Fatalf("item changed: %+v -> %+v", before, after)
			}
		})
	}
	in := New(Options{Clock: newFakeClock()})
	if err := in.Transition("q-404", StateResolved); err == nil {
		t.Fatal("unknown id: want error")
	}
}

func TestVersionBumpsOncePerTransition(t *testing.T) {
	full := map[Kind][]State{
		KindQuestion: {StateDraftReady, StateEditing, StateDrafting, StateDraftReady, StateApproved, StateResolved},
		KindReview:   {StateDraftReady, StateApproved, StateResolved},
		KindOutgoing: {StateWaiting, StateAnswered, StateResolved},
	}
	for kind, steps := range full {
		in := New(Options{Clock: newFakeClock()})
		id := newItem(t, in, kind, 1)
		it, _ := in.Get(id)
		if it.Version != 1 {
			t.Fatalf("%s: initial version %d, want 1", kind, it.Version)
		}
		for _, s := range steps {
			prev := it.Version
			if err := in.Transition(id, s); err != nil {
				t.Fatalf("%s -> %s: %v", kind, s, err)
			}
			it, _ = in.Get(id)
			if it.Version != prev+1 {
				t.Fatalf("%s -> %s: version %d, want %d", kind, s, it.Version, prev+1)
			}
		}
	}
}

func TestAddValidation(t *testing.T) {
	in := New(Options{Clock: newFakeClock()})
	if err := in.Add(Item{ID: "pr-1", Kind: KindQuestion}); err == nil {
		t.Fatal("prefix/kind mismatch: want error")
	}
	if err := in.Add(Item{ID: "q-1", Kind: KindQuestion}); err != nil {
		t.Fatal(err)
	}
	if err := in.Add(Item{ID: "q-1", Kind: KindQuestion}); err == nil {
		t.Fatal("duplicate: want error")
	}
	want := map[Kind]State{KindQuestion: StateDrafting, KindReview: StateReviewing, KindOutgoing: StateNeedsOK}
	for i, k := range []Kind{KindQuestion, KindReview, KindOutgoing} {
		id := newItem(t, in, k, 100+i)
		it, _ := in.Get(id)
		if it.State != want[k] || it.Version != 1 {
			t.Fatalf("%s: got %s v%d", k, it.State, it.Version)
		}
	}
}

func TestResolvedLastTenWithin24h(t *testing.T) {
	clk := newFakeClock()
	in := New(Options{Clock: clk})
	n := 0
	resolve := func() {
		n++
		driveTo(t, in, KindQuestion, n, StateResolved)
	}
	resolve()
	clk.Advance(time.Hour)
	resolve()
	clk.Advance(25 * time.Hour) // both are now older than 24h
	for range 12 {
		clk.Advance(time.Hour)
		resolve()
	}
	got := in.Resolved()
	if len(got) != 10 {
		t.Fatalf("len = %d, want 10", len(got))
	}
	cutoff := clk.Now().Add(-24 * time.Hour)
	for i, it := range got {
		if it.ResolvedAt.Before(cutoff) {
			t.Fatalf("%s resolved too long ago", it.ID)
		}
		if i > 0 && !it.ResolvedAt.Before(got[i-1].ResolvedAt) {
			t.Fatalf("not descending at %d", i)
		}
	}
	if got[0].ID != "q-14" {
		t.Fatalf("newest = %s, want q-14", got[0].ID)
	}
}
