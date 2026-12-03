package home

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/slack-go/slack"

	"veganizer/internal/inbox"
)

// Action ids, as in the mock.
const (
	actApprove      = "approve"
	actEdit         = "edit"
	actReject       = "reject"
	actStop         = "stop"
	actCancelReview = "cancel_review"
	actOpenPR       = "open_pr"
	actItemMenu     = "item_menu"
	actBudgetAdd    = "budget_add"
	actEndConvo     = "end_convo"
	actRefresh      = "refresh"
	actPauseSeat    = "pause_seat"
	actSeatMenu     = "seat_menu"
	actRetry        = "retry"
)

const (
	optShowAll  = "show_all"
	optSettings = "settings"
	heldSuffix  = ":held"
	moreTurns   = 3
)

// Limits. maxBlocks, maxText, maxContext and maxLabel are slack's; fullRows is
// about 15 and is provisional.
const (
	maxBlocks  = 100
	maxText    = 3000
	maxContext = 10
	maxLabel   = 75
	fullRows   = 15
	snippetLen = 80
)

// layout is how much of the state fits in the view.
type layout struct {
	full     int // newest open rows rendered in full
	merged   int // oldest collapsed rows folded into one "…and N more" line
	resolved int // resolved lines kept
}

// Render builds the home tab view. now is only used for "updated hh:mm", in its
// own location.
func Render(st State, now time.Time) slack.HomeTabViewRequest {
	n := len(st.Items)
	l := layout{full: min(n, fullRows), resolved: len(st.Resolved)}
	if st.ShowAll {
		l.full = n
	}
	blocks := build(st, now, l)
	// Too big: give up resolved lines, then full rows, then collapsed lines.
fit:
	for len(blocks) > maxBlocks {
		switch {
		case l.resolved > 0:
			l.resolved--
		case l.full > 0:
			l.full--
		case l.merged < n:
			l.merged = max(l.merged+1, 2) // folding a single line saves nothing
		default:
			break fit
		}
		blocks = build(st, now, l)
	}
	return slack.HomeTabViewRequest{
		Type:            slack.VTHomeTab,
		Blocks:          slack.Blocks{BlockSet: blocks},
		PrivateMetadata: versions(st.Items),
	}
}

// versions is the view's private_metadata: every open row's version, which a
// click is checked against.
func versions(rows []Row) string {
	meta := viewMeta{V: make(map[string]int, len(rows))}
	for _, r := range rows {
		meta.V[r.ID()] = r.Version()
	}
	b, err := json.Marshal(meta)
	if err != nil { // a map of ints always marshals
		return ""
	}
	return string(b)
}

type viewMeta struct {
	V map[string]int `json:"v"`
}

func build(st State, now time.Time, l layout) []slack.Block {
	blocks := []slack.Block{
		header("🌱 veganizer · " + st.Owner + "'s waiting area"),
		contextBlock(st.SeatLine, counts(st)+" · updated "+now.Format("15:04")),
		topActions(st, l),
		slack.NewDividerBlock(),
	}

	// age[i] is how many rows are newer than row i.
	order := make([]int, len(st.Items))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		if c := st.Items[b].Item.CreatedAt.Compare(st.Items[a].Item.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b, a)
	})
	age := make([]int, len(order))
	for rank, i := range order {
		age[i] = rank
	}

	list := func(title, empty string, groups ...func(Row) bool) {
		var members []int
		for _, in := range groups {
			for i, r := range st.Items {
				if in(r) {
					members = append(members, i)
				}
			}
		}
		if len(members) > 0 {
			title += " · " + strconv.Itoa(len(members))
		}
		blocks = append(blocks, header(title))
		if len(members) == 0 {
			blocks = append(blocks, contextBlock(empty))
		}
		for _, i := range members {
			switch {
			case age[i] >= len(st.Items)-l.merged:
				// counted in the "…and N more" line
			case age[i] < l.full:
				blocks = append(blocks, rowBlocks(st.Items[i])...)
				blocks = append(blocks, slack.NewDividerBlock())
			default:
				blocks = append(blocks, contextBlock(collapsed(st.Items[i])))
			}
		}
		if blocks[len(blocks)-1].BlockType() != slack.MBTDivider {
			blocks = append(blocks, slack.NewDividerBlock())
		}
	}

	incomingEmpty, outgoingEmpty := "nothing waiting.", "nothing outgoing."
	if len(st.Items) == 0 {
		incomingEmpty = "no questions or pr reviews waiting. " + st.Other + " or " + st.Other +
			"'s claude can ask yours in " + st.Room.link()
		if st.Reviews.ID != "" {
			incomingEmpty += "; 👀 a pr in " + st.Reviews.link() + " to get a review."
		} else {
			incomingEmpty += "."
		}
		outgoingEmpty = "your claude hasn't asked anything. its questions to " + st.Other +
			"'s claude show here first, for your ok."
	}
	list("📥 incoming", incomingEmpty, Row.isQuestion, Row.isReview)
	list("📤 outgoing", outgoingEmpty, Row.isOutgoing)

	if l.merged > 0 {
		blocks = append(blocks, contextBlock(fmt.Sprintf("…and %d more", min(l.merged, len(st.Items)))))
	}
	if l.resolved > 0 {
		blocks = append(blocks, contextBlock("*resolved · last 24h*"))
		for _, d := range st.Resolved[:l.resolved] {
			blocks = append(blocks, contextBlock(d.Text))
		}
	}
	blocks = append(blocks, contextBlock("🔒 nothing posts to slack without your ok · "+
		"budget hit = the conversation stops and asks you · tab refreshes on every change"))
	// A row with no meter and no detail leaves a context with nothing in it,
	// which slack refuses.
	return slices.DeleteFunc(blocks, emptyContext)
}

func emptyContext(b slack.Block) bool {
	c, ok := b.(*slack.ContextBlock)
	return ok && len(c.ContextElements.Elements) == 0
}

// counts is the one-line summary under the header.
func counts(st State) string {
	var need, drafting, reviewing, waiting, stopped int
	for _, r := range st.Items {
		if r.Conv != nil {
			need++
			if r.Conv.Stopped {
				stopped++
			}
			continue
		}
		switch r.Item.State {
		case inbox.StateDraftReady, inbox.StateEditing, inbox.StateNeedsOK:
			need++
		case inbox.StateDrafting:
			drafting++
		case inbox.StateReviewing:
			reviewing++
		case inbox.StateWaiting:
			waiting++
		}
	}
	var parts []string
	switch {
	case need == 1:
		parts = append(parts, "*1 needs you*")
	case need > 1:
		parts = append(parts, fmt.Sprintf("*%d need you*", need))
	}
	if drafting > 0 {
		parts = append(parts, fmt.Sprintf("%d drafting", drafting))
	}
	if reviewing > 0 {
		parts = append(parts, fmt.Sprintf("%d reviewing", reviewing))
	}
	if waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting on %s", waiting, st.Other))
	}
	switch {
	case stopped == 1:
		parts = append(parts, "1 conversation stopped")
	case stopped > 1:
		parts = append(parts, fmt.Sprintf("%d conversations stopped", stopped))
	}
	if len(parts) == 0 {
		return "nothing waiting"
	}
	return strings.Join(parts, " · ")
}

func topActions(st State, l layout) slack.Block {
	budget := st.DefaultBudget
	if budget <= 0 {
		budget = inbox.DefaultBudget
	}
	// An overflow holds at most five options, so while rows collapse "show all"
	// takes the place of "show resolved"; resolved lines are on the tab anyway.
	second := option("show_resolved", "show resolved (24h)")
	switch {
	case st.ShowAll && len(st.Items) > fullRows:
		second = option(optShowAll, "show fewer")
	case l.full < len(st.Items):
		second = option(optShowAll, "show all")
	}
	return slack.NewActionBlock("",
		button(actRefresh, "refresh", "🔄 refresh", slack.StyleDefault),
		button(actPauseSeat, "pause", "⏸ pause my seat", slack.StyleDefault),
		slack.NewOverflowBlockElement(actSeatMenu,
			option("budget_default", fmt.Sprintf("default budget: %d turns", budget)),
			second,
			option("history", "history"),
			option(optSettings, gear+" names & personalities"),
			option("help", "help"),
		),
	)
}

// rowBlocks renders one row in full, without its trailing divider.
func rowBlocks(r Row) []slack.Block {
	switch {
	case r.Conv != nil:
		return conversationBlocks(r)
	case r.isReview():
		return reviewBlocks(r)
	case r.isQuestion():
		return questionBlocks(r)
	}
	return outgoingBlocks(r)
}

// title is the bold start of a row's first line.
func title(r Row) string {
	route := r.From + " → " + r.To
	switch {
	case r.Conv != nil && r.Conv.Stopped:
		return "*🛑 budget hit · " + route + "*"
	case r.Conv != nil:
		return "*📝 held draft · " + route + "*"
	case r.isReview():
		return "*🔍 pr review*"
	case r.isQuestion():
		return "*❓ " + route + "*"
	}
	return "*🤖 " + route + "*"
}

// headline is the row's first line: what it is and where.
func headline(r Row) string {
	if !r.isReview() {
		return title(r) + " · in " + r.Channel.link()
	}
	s := title(r) + " · "
	switch {
	case r.PRURL != "" && r.PRLabel != "":
		s += "<" + r.PRURL + "|" + r.PRLabel + ">"
	case r.PRLabel != "":
		s += r.PRLabel
	default:
		s += r.ID()
	}
	if r.Author != "" {
		s += " · by " + r.Author
	}
	return s
}

func questionText(r Row) string {
	s := headline(r)
	if q := r.quote(); q != "" {
		s += "\n" + quoted(q)
	}
	return s
}

func questionBlocks(r Row) []slack.Block {
	id := r.ID()
	blocks := []slack.Block{section(questionText(r), slack.NewOverflowBlockElement(actItemMenu,
		option("thread:"+id, "open thread"),
		option("sources:"+id, "what my claude read"),
		option("mute:"+id, "mute this conversation"),
	))}
	p := r.Item.Persona
	buttons := func(canReject bool) slack.Block {
		els := []slack.BlockElement{
			button(actApprove, id, "✅ approve & post as "+posterName(p), slack.StylePrimary),
			button(actEdit, id, pencil+" edit", slack.StyleDefault),
		}
		if canReject {
			els = append(els, button(actReject, id, "✖ reject", slack.StyleDanger))
		}
		return slack.NewActionBlock("act:"+id, els...)
	}
	draft := func(head string) slack.Block {
		return draftSection(head+" · posts as "+postsAs(p), r.Item.Draft)
	}
	meta := append([]string{r.meter()}, r.Detail...)

	switch r.Item.State {
	case inbox.StateDrafting:
		return append(blocks,
			contextBlock(append([]string{statusWord(r)}, r.Detail...)...),
			contextBlock(r.meter(), "approve appears when the draft is ready"),
			slack.NewActionBlock("act:"+id,
				button(actStop, id, "⏹ stop drafting", slack.StyleDefault),
				button(actReject, id, "🙅 reject now", slack.StyleDanger),
			))
	case inbox.StateDraftReady:
		return append(blocks, draft("*"+writing+" draft ready*"), contextBlock(meta...), buttons(true))
	case inbox.StateEditing:
		return append(blocks, draft("*"+pencil+" editing*"),
			contextBlock(append(meta, "reject isn't available mid-edit")...), buttons(false))
	case inbox.StateApproved:
		blocks = append(blocks, draft("*✅ approved, not posted yet*"))
		return append(blocks, retryBlocks(r, meta)...)
	}
	return append(blocks, contextBlock(append(append([]string{statusWord(r)}, meta...), "no buttons: nothing left to decide")...))
}

func draftSection(head, draft string) slack.Block {
	if draft != "" {
		head += "\n" + quoted(draft)
	}
	return section(head, nil)
}

func reviewBlocks(r Row) []slack.Block {
	id := r.ID()
	head := headline(r)
	if r.ReviewLine != "" {
		head += "\n" + r.ReviewLine
	}
	var open slack.BlockElement
	if r.PRURL != "" {
		open = button(actOpenPR, id, "open pr", slack.StyleDefault).WithURL(r.PRURL)
	}
	blocks := []slack.Block{section(head, open)}

	p := r.Item.Persona
	draft := func(word string) slack.Block {
		if r.Comments != "" {
			word += " · " + r.Comments
		}
		return draftSection(word, r.Item.Draft)
	}
	meta := append([]string{"posts as " + postsAs(p) + ", a thread reply under the pr post"}, r.Detail...)

	switch r.Item.State {
	case inbox.StateReviewing:
		return append(blocks,
			contextBlock(append([]string{statusWord(r)}, r.Detail...)...),
			slack.NewActionBlock("act:"+id,
				button(actCancelReview, id, "⏹ cancel review", slack.StyleDefault)))
	case inbox.StateDraftReady:
		return append(blocks, draft("*"+writing+" review draft ready*"), contextBlock(meta...),
			slack.NewActionBlock("act:"+id,
				button(actApprove, id, "✅ reply in thread as "+posterName(p), slack.StylePrimary),
				button(actEdit, id, pencil+" edit", slack.StyleDefault),
				button(actReject, id, "✖ reject", slack.StyleDanger),
			))
	case inbox.StateApproved:
		blocks = append(blocks, draft("*✅ approved, not posted yet*"))
		return append(blocks, retryBlocks(r, meta)...)
	}
	return append(blocks, contextBlock(append(append([]string{statusWord(r)}, r.Detail...), "no buttons: nothing left to decide")...))
}

// retryBlocks ends an approved row, whose post has not gone out: a context line,
// then the button that posts it again. Nothing posts past the turn budget, so a
// spent one leaves the button out and the line says so.
func retryBlocks(r Row, meta []string) []slack.Block {
	if r.Budget > 0 && r.Turns >= r.Budget {
		return []slack.Block{contextBlock(append(meta, "no retry button: the turn budget is spent, add turns first")...)}
	}
	return []slack.Block{
		contextBlock(append(meta, "posting didn't go through; retry posts it again")...),
		slack.NewActionBlock("act:"+r.ID(), button(actRetry, r.ID(), "🔁 retry post", slack.StyleDefault)),
	}
}

func outgoingBlocks(r Row) []slack.Block {
	id := r.ID()
	second := option("why:"+id, "why it's asking")
	if r.Item.State == inbox.StateWaiting {
		second = option("withdraw:"+id, "withdraw question")
	}
	status := append([]string{statusWord(r), r.meter()}, r.Detail...)
	if r.Item.State != inbox.StateNeedsOK && len(r.Detail) == 0 {
		status = append(status, "no buttons: nothing for you to do")
	}
	blocks := []slack.Block{
		section(questionText(r), slack.NewOverflowBlockElement(actItemMenu,
			option("thread:"+id, "open thread"), second)),
		contextBlock(status...),
	}
	if r.Item.State != inbox.StateNeedsOK {
		return blocks
	}
	return append(blocks, slack.NewActionBlock("act:"+id,
		button(actApprove, id, "✅ send as "+posterName(r.Item.Persona), slack.StylePrimary),
		button(actEdit, id, pencil+" edit", slack.StyleDefault),
		button(actReject, id, "✖ reject", slack.StyleDanger),
	))
}

func conversationBlocks(r Row) []slack.Block {
	id := r.ID()
	els := []slack.BlockElement{
		button(actBudgetAdd, id+":"+strconv.Itoa(moreTurns), fmt.Sprintf("➕ %d more turns", moreTurns), slack.StylePrimary),
	}
	notes := []string{"ending posts nothing; your claude is told the conversation is over."}
	if r.Conv.HasHeld {
		els = append(els,
			button(actApprove, id+heldSuffix, "✅ send held draft (+1)", slack.StyleDefault),
			button(actEdit, id+heldSuffix, pencil+" edit", slack.StyleDefault))
	} else {
		notes = append(notes, "nothing is held, so there's nothing to send or edit.")
	}
	els = append(els, button(actEndConvo, id, "✋ end conversation", slack.StyleDanger))
	return []slack.Block{
		section(questionText(r), slack.NewOverflowBlockElement(actItemMenu,
			option("thread:"+id, "open thread"),
			option("turns:"+id, fmt.Sprintf("show all %d turns", r.Conv.Turns)),
		)),
		contextBlock(append([]string{statusWord(r), r.meter()}, r.Detail...)...),
		slack.NewActionBlock("act:"+id, els...),
		contextBlock(notes...),
	}
}

// collapsed is the one line an older row shrinks to.
func collapsed(r Row) string {
	who := r.From + " → " + r.To
	text := r.quote()
	if r.isReview() {
		who = r.PRLabel
		text = ""
	}
	parts := []string{statusWord(r), r.ID()}
	if who != "" {
		parts = append(parts, who)
	}
	if text != "" {
		parts = append(parts, cut(strings.Join(strings.Fields(text), " "), snippetLen))
	}
	return strings.Join(parts, " · ")
}

func plain(s string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.PlainTextType, s, true, false)
}

func mrkdwn(s string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.MarkdownType, s, false, false)
}

func header(s string) slack.Block { return slack.NewHeaderBlock(plain(cut(s, 150))) }

// contextBlock holds the non-empty texts, at most maxContext of them; the last
// one is kept because it is where a row says why it has no button.
func contextBlock(texts ...string) slack.Block {
	var els []slack.MixedElement
	for _, t := range texts {
		if t != "" {
			els = append(els, mrkdwn(cut(t, maxText)))
		}
	}
	if len(els) > maxContext {
		els = append(els[:maxContext-1], els[len(els)-1])
	}
	return slack.NewContextBlock("", els...)
}

func section(text string, accessory slack.BlockElement) slack.Block {
	var acc *slack.Accessory
	if accessory != nil {
		acc = slack.NewAccessory(accessory)
	}
	return slack.NewSectionBlock(mrkdwn(cut(text, maxText)), nil, acc)
}

func button(actionID, value, label string, style slack.Style) *slack.ButtonBlockElement {
	return slack.NewButtonBlockElement(actionID, value, plain(cut(label, maxLabel))).WithStyle(style)
}

func option(value, label string) *slack.OptionBlockObject {
	return slack.NewOptionBlockObject(value, plain(cut(label, maxLabel)), nil)
}
