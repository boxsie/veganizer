package app

import (
	"bytes"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"testing"
)

// demoSteps is every step the demo can play.
func demoSteps() []step {
	steps := demoOpening("v-test")
	for _, typed := range slices.Sorted(maps.Keys(demoScenes)) {
		steps = append(steps, demoScenes[typed]...)
	}
	steps = append(steps, demoChat("why are refunds slow on friday?")...)
	for _, answer := range []string{"allow", "always", "deny"} {
		steps = append(steps, demoAnswer(answer, demoAskID)...)
	}
	return append(steps, demoStop...)
}

func TestDemoRoundTrip(t *testing.T) {
	for i, st := range demoSteps() {
		kind := st.ev.Kind
		into, ok := blank(kind)
		if !slices.Contains(kinds, kind) || !ok {
			t.Errorf("step %d: %q is not a defined kind", i, kind)
			continue
		}
		if got, want := reflect.TypeOf(st.ev.Data), reflect.TypeOf(into).Elem(); got != want {
			t.Errorf("step %d: %s carries a %v, want %v", i, kind, got, want)
			continue
		}
		sent, err := json.Marshal(st.ev.Data)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		decoder := json.NewDecoder(bytes.NewReader(sent))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(into); err != nil {
			t.Errorf("step %d: decode %s %s: %v", i, kind, sent, err)
			continue
		}
		again, err := json.Marshal(into)
		if err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		if !bytes.Equal(sent, again) {
			t.Errorf("step %d: %s came back as %s, sent %s", i, kind, again, sent)
		}
	}
}

// The permission card is asked mid-turn: the turn doesn't end while it is open,
// so the page goes on offering stop.
func TestDemoTurnWaitsForAsk(t *testing.T) {
	chat := demoChat("hello")
	if slices.Contains(scriptKinds(chat), KindTurnEnd) {
		t.Errorf("the chat ends its own turn: %q", scriptKinds(chat))
	}
	ends := map[string][]step{"stop": demoStop}
	for _, answer := range []string{"allow", "always", "deny"} {
		ends[answer] = demoAnswer(answer, demoAskID)
	}
	for name, end := range ends {
		open := map[string]bool{}
		asked, claude := false, ""
		script := slices.Concat(chat, end)
		for i, st := range script {
			switch st.ev.Kind {
			case KindAsk:
				open[st.ev.Data.(Ask).ID] = true
				asked = true
			case KindAskDone:
				delete(open, st.ev.Data.(AskDone).ID)
			case KindStatus:
				claude = st.ev.Data.(Status).Claude
			case KindTurnEnd:
				if len(open) > 0 {
					t.Errorf("%s: step %d ends the turn with %v unanswered", name, i, slices.Collect(maps.Keys(open)))
				}
				// or the strip would go on saying it is at work
				if claude != "ready" {
					t.Errorf("%s: step %d ends the turn with claude %q, want ready", name, i, claude)
				}
			}
		}
		if !asked || script[len(script)-1].ev.Kind != KindTurnEnd {
			t.Errorf("%s: want an ask and a turn that ends: %q", name, scriptKinds(script))
		}
	}
}

func TestKinds(t *testing.T) {
	want := []string{
		"user_msg", "claude_delta", "claude_text", "tool_start", "tool_end", "ask", "ask_done",
		"room_q", "draft", "status", "trouble", "turn_end", "history",
	}
	if !slices.Equal(kinds, want) {
		t.Errorf("kinds = %q, want %q", kinds, want)
	}
	played := map[string]bool{}
	for _, st := range demoSteps() {
		played[st.ev.Kind] = true
	}
	for _, kind := range kinds {
		if !played[kind] {
			t.Errorf("the demo never plays %s", kind)
		}
	}
	for kind := range played {
		if !slices.Contains(kinds, kind) {
			t.Errorf("the demo plays %q, which is no kind", kind)
		}
	}
	if _, ok := blank("nothing"); ok {
		t.Error("blank knows a kind that isn't one")
	}
}

func TestEventFields(t *testing.T) {
	fields := map[string][]string{
		"user_msg":     {"text"},
		"claude_delta": {"text"},
		"claude_text":  {"text"},
		"tool_start":   {"id", "label"},
		"tool_end":     {"id", "summary", "error"},
		"ask":          {"id", "tool", "what", "folder", "rule"},
		"ask_done":     {"id", "answer"},
		"room_q":       {"item", "who", "channel", "time", "text", "turn"},
		"draft":        {"item", "channel", "persona", "text", "turn", "approve_url", "approve_web"},
		"status": {"slack", "claude", "folder", "room_folder", "version", "answered_today", "recent",
			"slack_bot", "slack_room", "teammate", "held", "in_flight"},
		"trouble":  {"key", "title", "line", "action", "said", "fresh", "retry", "since", "token", "link"},
		"turn_end": nil,
		"history":  {"folder", "events"},
	}
	for _, kind := range kinds {
		v, ok := blank(kind)
		if !ok {
			t.Errorf("no type for %s", kind)
			continue
		}
		typ := reflect.TypeOf(v).Elem()
		var got []string
		for i := range typ.NumField() {
			got = append(got, typ.Field(i).Tag.Get("json"))
		}
		if !slices.Equal(got, fields[kind]) {
			t.Errorf("%s has the fields %q, want %q", kind, got, fields[kind])
		}
	}
	turn, err := json.Marshal(Turn{N: 2, Of: 6})
	if err != nil || string(turn) != `{"n":2,"of":6}` {
		t.Errorf("a turn is %s (%v)", turn, err)
	}
	row, err := json.Marshal(RoomRow{Item: "o-1", Who: "them", Text: "why?", Turn: Turn{N: 1, Of: 6}})
	if err != nil || string(row) != `{"item":"o-1","who":"them","text":"why?","turn":{"n":1,"of":6}}` {
		t.Errorf("a room row is %s (%v)", row, err)
	}
	logged, err := json.Marshal(Logged{Kind: KindTurnEnd, Data: json.RawMessage(`{}`)})
	if err != nil || string(logged) != `{"kind":"turn_end","data":{}}` {
		t.Errorf("a logged event is %s (%v)", logged, err)
	}
}

func TestFrame(t *testing.T) {
	for _, tc := range []struct {
		ev   Event
		want string
	}{
		{
			Event{Kind: KindToolEnd, Data: ToolEnd{ID: "t1", Summary: "two\nlines", Error: true}},
			"event: tool_end\ndata: {\"id\":\"t1\",\"summary\":\"two\\nlines\",\"error\":true}\n\n",
		},
		{Event{Kind: KindTurnEnd, Data: TurnEnd{}}, "event: turn_end\ndata: {}\n\n"},
	} {
		if got := tc.ev.frame(); got != tc.want {
			t.Errorf("frame = %q, want %q", got, tc.want)
		}
	}
}
