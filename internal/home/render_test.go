package home

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"

	"veganizer/internal/inbox"
)

// manyState has n draft-ready questions, oldest first, and ten resolved lines.
func manyState(n int) State {
	var rows []Row
	for i := range n {
		r := q41()
		r.Item.ID = fmt.Sprintf("q-%d", 100+i)
		r.Item.CreatedAt = clockAt(9, 0).Add(time.Duration(i) * time.Minute)
		rows = append(rows, r)
	}
	st := mockState(rows...)
	for i := range 10 {
		st.Resolved = append(st.Resolved, Done{fmt.Sprintf("✅ q-%d · resolved", i)})
	}
	return st
}

// actionBlocks maps each act:<id> block to the action ids it holds.
func actionBlocks(view slack.HomeTabViewRequest) map[string][]string {
	out := map[string][]string{}
	for _, b := range view.Blocks.BlockSet {
		a, ok := b.(*slack.ActionBlock)
		if !ok || a.BlockID == "" {
			continue
		}
		var ids []string
		for _, el := range a.Elements.ElementSet {
			if btn, ok := el.(*slack.ButtonBlockElement); ok {
				ids = append(ids, btn.ActionID)
			}
		}
		out[a.BlockID] = ids
	}
	return out
}

func seatMenu(t *testing.T, view slack.HomeTabViewRequest) []string {
	t.Helper()
	for _, b := range view.Blocks.BlockSet {
		a, ok := b.(*slack.ActionBlock)
		if !ok {
			continue
		}
		for _, el := range a.Elements.ElementSet {
			if o, ok := el.(*slack.OverflowBlockElement); ok && o.ActionID == "seat_menu" {
				var out []string
				for _, opt := range o.Options {
					out = append(out, opt.Value+"="+opt.Text.Text)
				}
				return out
			}
		}
	}
	t.Fatal("no seat_menu")
	return nil
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func metadata(t *testing.T, view slack.HomeTabViewRequest) map[string]int {
	t.Helper()
	var meta viewMeta
	if err := json.Unmarshal([]byte(view.PrivateMetadata), &meta); err != nil {
		t.Fatal(err)
	}
	return meta.V
}

func TestThirtyItemsFit(t *testing.T) {
	view := Render(manyState(30), clockAt(14, 0))
	if n := len(view.Blocks.BlockSet); n > 100 {
		t.Fatalf("%d blocks, want at most 100", n)
	}
	menu := seatMenu(t, view)
	if !slices.Contains(menu, "show_all=show all") {
		t.Errorf("seat_menu = %v, want show all", menu)
	}
	if len(menu) > 5 {
		t.Errorf("seat_menu has %d options; slack allows 5", len(menu))
	}
	// The newest 15 are full, each older one is a single line.
	acts := actionBlocks(view)
	if len(acts) != 15 {
		t.Errorf("%d rows in full, want 15", len(acts))
	}
	body := asJSON(t, view.Blocks)
	for i := range 30 {
		id := fmt.Sprintf("q-%d", 100+i)
		_, full := acts["act:"+id]
		if full != (i >= 15) {
			t.Errorf("%s full = %v", id, full)
		}
		if !full && strings.Count(body, " · "+id+" · ") != 1 {
			t.Errorf("%s has no collapsed line", id)
		}
	}

	meta := metadata(t, view)
	if len(meta) != 30 {
		t.Errorf("metadata holds %d versions, want 30", len(meta))
	}
	for id, v := range meta {
		if v != 3 {
			t.Errorf("metadata[%s] = %d, want 3", id, v)
		}
	}
	if n := len(view.PrivateMetadata); n > 3000 {
		t.Errorf("metadata is %d chars", n)
	}
}

func TestShowAllAndVeryLongListsStayWithinLimit(t *testing.T) {
	// Twenty rows cannot all be full within 100 blocks, but more than the
	// default fifteen can once the resolved lines give way.
	st := manyState(20)
	st.ShowAll = true
	view := Render(st, clockAt(14, 0))
	if n := len(view.Blocks.BlockSet); n > 100 {
		t.Fatalf("show all: %d blocks", n)
	}
	if got := len(actionBlocks(view)); got <= 15 {
		t.Errorf("show all renders %d rows in full, want more than 15", got)
	}
	if menu := seatMenu(t, view); !slices.Contains(menu, "show_all=show fewer") {
		t.Errorf("seat_menu = %v, want show fewer", menu)
	}

	st = manyState(30)
	st.ShowAll = true
	if n := len(Render(st, clockAt(14, 0)).Blocks.BlockSet); n > 100 {
		t.Fatalf("show all with 30: %d blocks", n)
	}

	view = Render(manyState(200), clockAt(14, 0))
	if n := len(view.Blocks.BlockSet); n > 100 {
		t.Fatalf("200 items: %d blocks", n)
	}
	if body := asJSON(t, view.Blocks); !strings.Contains(body, " more\"") {
		t.Error("200 items: no …and N more line")
	}
	if got := len(metadata(t, view)); got != 200 {
		t.Errorf("200 items: metadata holds %d versions", got)
	}
}

func TestFewItemsHaveNoShowAll(t *testing.T) {
	menu := seatMenu(t, Render(busyState(), clockAt(14, 31)))
	for _, o := range menu {
		if strings.HasPrefix(o, "show_all=") {
			t.Fatalf("seat_menu = %v", menu)
		}
	}
}

func TestLongDraftIsCut(t *testing.T) {
	row := q41()
	row.Item.Draft = strings.Repeat("é", 5000)
	view := Render(mockState(row), clockAt(14, 0))
	found := false
	for _, b := range view.Blocks.BlockSet {
		s, ok := b.(*slack.SectionBlock)
		if !ok || !strings.Contains(s.Text.Text, "draft ready") {
			continue
		}
		found = true
		if n := utf8.RuneCountInString(s.Text.Text); n > 3000 {
			t.Errorf("section is %d chars", n)
		}
		if !strings.HasSuffix(s.Text.Text, "…") {
			t.Error("section does not end in …")
		}
	}
	if !found {
		t.Fatal("no draft section")
	}

	// The modal shows the whole draft and posts it when the box stays empty.
	modal := EditModal(row)
	var shown strings.Builder
	for _, b := range modal.Blocks.BlockSet {
		switch b := b.(type) {
		case *slack.SectionBlock:
			if b.Text.Type == slack.PlainTextType {
				shown.WriteString(b.Text.Text)
			}
		case *slack.InputBlock:
			in, ok := b.Element.(*slack.PlainTextInputBlockElement)
			if ok && b.BlockID == "draft" && (in.InitialValue != "" || !b.Optional || in.MaxLength != 3000) {
				t.Errorf("long draft input = %+v optional %v", in, b.Optional)
			}
		}
	}
	if shown.String() != row.Item.Draft {
		t.Errorf("modal shows %d bytes of %d", shown.Len(), len(row.Item.Draft))
	}
}

func TestDraftingRowsHaveNoApproveOrEdit(t *testing.T) {
	second := draftingRow()
	second.Item.ID = "q-46"
	pr := Row{Item: inbox.Item{ID: "pr-1", Kind: inbox.KindReview, State: inbox.StateReviewing, Version: 1},
		Channel: reviews}
	view := Render(mockState(draftingRow(), second, pr, q41()), clockAt(14, 31))
	acts := actionBlocks(view)
	for _, id := range []string{"act:q-45", "act:q-46", "act:pr-1"} {
		ids, ok := acts[id]
		if !ok {
			t.Fatalf("no %s block", id)
		}
		if slices.Contains(ids, "approve") || slices.Contains(ids, "edit") {
			t.Errorf("%s actions = %v", id, ids)
		}
	}
	if !slices.Contains(acts["act:q-41"], "approve") {
		t.Error("the ready draft lost its approve button")
	}
}

// overflows is every overflow menu of a view: section accessories and elements
// of action blocks.
func overflows(view slack.HomeTabViewRequest) []*slack.OverflowBlockElement {
	var out []*slack.OverflowBlockElement
	for _, b := range view.Blocks.BlockSet {
		switch b := b.(type) {
		case *slack.SectionBlock:
			if b.Accessory != nil && b.Accessory.OverflowElement != nil {
				out = append(out, b.Accessory.OverflowElement)
			}
		case *slack.ActionBlock:
			for _, el := range b.Elements.ElementSet {
				if o, ok := el.(*slack.OverflowBlockElement); ok {
					out = append(out, o)
				}
			}
		}
	}
	return out
}

// approvedRows is a question and a review whose approved post has not gone out.
func approvedRows() (question, review Row) {
	question = q41()
	question.Item.State = inbox.StateApproved
	review = Row{Item: item("pr-1", inbox.KindReview, inbox.StateApproved, 3, 21, "lgtm"), Channel: reviews}
	return question, review
}

// Slack refuses a whole view over an overflow menu of more than five options.
func TestNoOverflowHasMoreThanFiveOptions(t *testing.T) {
	all := manyState(30)
	all.ShowAll = true
	question, review := approvedRows()
	for name, st := range map[string]State{
		"empty":              emptyState(),
		"busy":               busyState(),
		"mid draft":          midDraftState(),
		"budget hit":         budgetHitState(),
		"30 items":           manyState(30),
		"30 items, show all": all,
		"approved":           mockState(question, review),
	} {
		menus := overflows(Render(st, clockAt(14, 41)))
		// The seat menu is always there; a question or outgoing row adds its own.
		want := 1
		for _, r := range st.Items {
			if !r.isReview() {
				want = 2
			}
		}
		if len(menus) < want {
			t.Errorf("%s: found %d overflow menus, want at least %d", name, len(menus), want)
		}
		for _, m := range menus {
			if n := len(m.Options); n > 5 {
				t.Errorf("%s: %s has %d options; slack allows 5", name, m.ActionID, n)
			}
		}
	}
}

func TestApprovedRowsOfferRetry(t *testing.T) {
	question, review := approvedRows()
	view := Render(mockState(question, review), clockAt(14, 41))
	acts := actionBlocks(view)
	for _, id := range []string{"act:q-41", "act:pr-1"} {
		if !slices.Equal(acts[id], []string{"retry"}) {
			t.Errorf("%s actions = %v, want retry", id, acts[id])
		}
	}
	body := asJSON(t, view.Blocks)
	if n := strings.Count(body, "posting didn't go through; retry posts it again"); n != 2 {
		t.Errorf("%d rows say the post failed, want 2", n)
	}
	for _, want := range []string{`"value":"q-41"`, `"value":"pr-1"`, "🔁 retry post"} {
		if !strings.Contains(body, want) {
			t.Errorf("view lacks %s", want)
		}
	}
}

func TestSpentBudgetLeavesRetryOut(t *testing.T) {
	question, review := approvedRows()
	question.Turns, question.Budget = 6, 6
	review.Turns, review.Budget = 7, 6
	view := Render(mockState(question, review), clockAt(14, 41))
	if acts := actionBlocks(view); len(acts) != 0 {
		t.Errorf("actions = %v, want none", acts)
	}
	body := asJSON(t, view.Blocks)
	if n := strings.Count(body, "no retry button: the turn budget is spent, add turns first"); n != 2 {
		t.Errorf("%d rows say why there is no retry, want 2", n)
	}
}

// Slack refuses a context block with nothing in it.
func TestBareRowsRenderNoEmptyContext(t *testing.T) {
	var rows []Row
	for i, s := range []inbox.State{inbox.StateDraftReady, inbox.StateApproved, inbox.StateEditing} {
		rows = append(rows, Row{Item: inbox.Item{ID: fmt.Sprintf("q-%d", i), Kind: inbox.KindQuestion, State: s}})
	}
	for _, b := range Render(mockState(rows...), clockAt(14, 0)).Blocks.BlockSet {
		if emptyContext(b) {
			t.Fatal("empty context block")
		}
	}
}

func TestHeldDraftStaysVisibleAfterMoreTurns(t *testing.T) {
	st := budgetHitState()
	st.Items[0].Conv.Stopped = false
	st.Items[0].Conv.Budget = 9
	view := Render(st, clockAt(14, 41))
	if ids := actionBlocks(view)["act:c-9"]; !slices.Contains(ids, "approve") {
		t.Errorf("actions = %v", ids)
	}
	body := asJSON(t, view.Blocks)
	if strings.Contains(body, "conversation stopped") || strings.Contains(body, "budget hit · your claude") {
		t.Error("a conversation with turns left still shows as stopped")
	}
}
