package persona

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"veganizer/internal/inbox"
)

var fixtureChannels = []ChannelRef{
	{ID: review, Name: "pr-reviews", URL: "https://work.slack.com/archives/C0PR"},
	{ID: room, Name: "veganizer", URL: "https://work.slack.com/archives/C0VEGAN"},
}

// newSettings is the mock's fixture over the given inbox.
func newSettings(in *inbox.Inbox) *Settings {
	about := map[string]string{
		room:   "the room · morgan, riley, both claudes",
		review: "pr reviews · 👀 or @-mention",
	}
	s := &Settings{
		Store:     in,
		Personas:  New(in, Defaults(room, review)),
		Room:      room,
		Review:    review,
		Owner:     "morgan",
		Other:     "riley",
		BotHandle: "morgan-claude",
		About:     func(id string) string { return about[id] },
	}
	s.SetChannels(fixtureChannels)
	return s
}

// golden reads one of the mock's frames, which live with the home tab.
func golden(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "home", "testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func sameJSON(t *testing.T, got, want any) {
	t.Helper()
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var norm any
	if err := json.Unmarshal(b, &norm); err != nil {
		t.Fatal(err)
	}
	if reflect.DeepEqual(norm, want) {
		return
	}
	g, _ := json.MarshalIndent(norm, "", "  ")
	w, _ := json.MarshalIndent(want, "", "  ")
	t.Fatalf("--- got\n%s\n--- want\n%s", g, w)
}

func viewText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGoldenSettingsView(t *testing.T) {
	view := newSettings(inbox.New(inbox.Options{})).View()
	if view.Type != slack.VTHomeTab {
		t.Errorf("type = %q", view.Type)
	}
	if got := len(view.Blocks.BlockSet); got != 16 {
		t.Errorf("%d blocks, want 16", got)
	}
	want := golden(t, "6-settings")["blocks"]
	if n := len(want.([]any)); n != 16 {
		t.Errorf("golden has %d blocks, want 16", n)
	}
	sameJSON(t, view.Blocks, want)
}

func TestGoldenNameModal(t *testing.T) {
	now := time.Date(2026, 11, 26, 14, 21, 0, 0, time.UTC)
	modal := newSettings(inbox.New(inbox.Options{})).NameModal(room, now)
	if got := len(modal.Blocks.BlockSet); got != 5 {
		t.Errorf("%d blocks, want 5", got)
	}
	if modal.CallbackID != "edit_name" {
		t.Errorf("callback_id = %q", modal.CallbackID)
	}
	if want := `{"channel": "C0VEGAN"}`; modal.PrivateMetadata != want {
		t.Errorf("private_metadata = %q, want %q", modal.PrivateMetadata, want)
	}
	sameJSON(t, modal, any(golden(t, "7-name-modal")))
}

func TestSamplesAreTheMocks(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "home", "testdata", "6-settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{Explainer, Terse} {
		if s := Sample(key); s == "" || !strings.Contains(string(b), "sample · _"+s+"_") {
			t.Errorf("Sample(%q) = %q is not in the mock", key, s)
		}
	}
	for _, key := range []string{Pair, Captain, Butler, Goblin, "nope"} {
		if s := Sample(key); s != "" {
			t.Errorf("Sample(%q) = %q, want none", key, s)
		}
	}
}

func TestPresetWithoutSampleShowsNoSampleBlock(t *testing.T) {
	s := newSettings(inbox.New(inbox.Options{}))
	if err := s.SetPersonality(room, Goblin); err != nil {
		t.Fatal(err)
	}
	view := s.View()
	if got := len(view.Blocks.BlockSet); got != 15 {
		t.Errorf("%d blocks, want 15", got)
	}
	if n := strings.Count(viewText(t, view), "sample · "); n != 1 {
		t.Errorf("%d samples, want the review channel's only", n)
	}
}

func TestPersonalityAppliesFromTheNextDraft(t *testing.T) {
	in := inbox.New(inbox.Options{})
	s := newSettings(in)
	if err := in.Add(inbox.Item{ID: "q-1", Kind: inbox.KindQuestion, Persona: s.Personas.For(room).ToInbox()}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPersonality(room, Terse); err != nil {
		t.Fatal(err)
	}
	if got := s.Personas.For(room); got.Personality != Terse || got.Name != "biscuit" {
		t.Errorf("For(room) = %+v", got)
	}
	if it, _ := in.Get("q-1"); it.Persona.Personality != Explainer {
		t.Errorf("waiting item's personality = %q", it.Persona.Personality)
	}
	if err := s.SetPersonality(room, "nope"); err == nil {
		t.Error("an unknown personality was accepted")
	}
	if got := s.Personas.For(room).Personality; got != Terse {
		t.Errorf("after a refused change: %q", got)
	}
}

func TestSaveNameWithSuffixThenReset(t *testing.T) {
	in := inbox.New(inbox.Options{})
	s := newSettings(in)
	defaults := s.Personas.For(room)

	s.SetName(room, "biscuit", ":owl:", true)
	if got := s.Personas.For(room).Name; got != "biscuit (morgan's claude)" {
		t.Fatalf("name = %q", got)
	}
	if !strings.Contains(viewText(t, s.View()), "posts as *🦉 biscuit (morgan's claude)* `:owl:`") {
		t.Error("the tab does not show the suffixed name")
	}
	// The editor holds the name without the suffix, so saving again adds one.
	modal := viewText(t, s.NameModal(room, time.Now()))
	for _, want := range []string{`"initial_value":"biscuit"`, `"initial_options"`} {
		if !strings.Contains(modal, want) {
			t.Errorf("modal lacks %s", want)
		}
	}

	// Typed values are kept as they are, valid emoji or not.
	s.SetName(room, "crumb", "not an emoji", false)
	if got := s.Personas.For(room); got.Name != "crumb" || got.IconEmoji != "not an emoji" {
		t.Errorf("For(room) = %+v", got)
	}
	modal = viewText(t, s.NameModal(room, time.Now()))
	if strings.Contains(modal, `"initial_options"`) || !strings.Contains(modal, "*crumb* `APP`") {
		t.Errorf("modal for a name without suffix = %s", modal)
	}

	s.Reset(room)
	if got := s.Personas.For(room); got != defaults {
		t.Errorf("after reset = %+v, want %+v", got, defaults)
	}
	if !strings.Contains(viewText(t, s.NameModal(room, time.Now())), `"initial_options"`) {
		t.Error("the suffix box is not ticked after a reset")
	}
}

func TestParseNameModal(t *testing.T) {
	view := func(callback, meta string, ticked ...slack.OptionBlockObject) slack.View {
		return slack.View{
			CallbackID:      callback,
			PrivateMetadata: meta,
			State: &slack.ViewState{Values: map[string]map[string]slack.BlockAction{
				"name":   {"name": {Value: "crumb"}},
				"icon":   {"icon": {Value: ":bread:"}},
				"suffix": {"suffix": {SelectedOptions: ticked}},
			}},
		}
	}
	for _, want := range []bool{true, false} {
		var ticked []slack.OptionBlockObject
		if want {
			ticked = []slack.OptionBlockObject{{Value: "on"}}
		}
		channel, name, icon, suffix, err := ParseNameModal(view(NameCallbackID, `{"channel": "C0VEGAN"}`, ticked...))
		if err != nil || channel != room || name != "crumb" || icon != ":bread:" || suffix != want {
			t.Errorf("parsed %q %q %q %v %v, want suffix %v", channel, name, icon, suffix, err, want)
		}
	}
	for _, bad := range []slack.View{
		view("edit_draft", `{"channel": "C0VEGAN"}`),
		view(NameCallbackID, `{}`),
		view(NameCallbackID, `nonsense`),
		{CallbackID: NameCallbackID, PrivateMetadata: `{"channel": "C0VEGAN"}`},
	} {
		if _, _, _, _, err := ParseNameModal(bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestJoinLeaveAndRejoin(t *testing.T) {
	in := inbox.New(inbox.Options{})
	s := newSettings(in)
	const other = "C0OTHER"
	row := "set:" + other

	s.Join(ChannelRef{ID: other})
	text := viewText(t, s.View())
	for _, want := range []string{row, "C0OTHER:explainer", "biscuit"} {
		if !strings.Contains(text, want) {
			t.Errorf("view after a join lacks %q", want)
		}
	}
	if _, ok := in.Channel(other); ok {
		t.Error("a join stored settings")
	}

	s.SetName(other, "crumb", ":bread:", false)
	s.Leave(other)
	if strings.Contains(viewText(t, s.View()), row) {
		t.Error("the row is still shown after leaving")
	}
	if ch, ok := in.Channel(other); !ok || ch.Name != "crumb" {
		t.Errorf("stored entry = %+v (found %v)", ch, ok)
	}

	s.Join(ChannelRef{ID: other})
	text = viewText(t, s.View())
	if !strings.Contains(text, row) || !strings.Contains(text, "posts as *:bread: crumb*") {
		t.Errorf("view after a rejoin = %s", text)
	}
}

func TestChannelsOrderAndKnownNames(t *testing.T) {
	s := newSettings(inbox.New(inbox.Options{}))
	s.Join(ChannelRef{ID: "C0B", Name: "beta"})
	s.Join(ChannelRef{ID: "C0A", Name: "alpha"})
	s.Join(ChannelRef{ID: room}) // keeps the name it has
	var got []string
	for _, c := range s.Channels() {
		got = append(got, c.ID+" "+c.Name)
	}
	want := []string{"C0VEGAN veganizer", "C0PR pr-reviews", "C0A alpha", "C0B beta"}
	if !slices.Equal(got, want) {
		t.Errorf("channels = %v, want %v", got, want)
	}
	s.SetChannels(nil)
	if n := len(s.Channels()); n != 0 {
		t.Errorf("%d channels after replacing the list with none", n)
	}
}

func TestManyChannelsFitTheTab(t *testing.T) {
	s := newSettings(inbox.New(inbox.Options{}))
	for i := range 40 {
		s.Join(ChannelRef{ID: fmt.Sprintf("C%02d", i)})
	}
	view := s.View()
	if got := len(view.Blocks.BlockSet); got > 100 {
		t.Errorf("%d blocks, slack takes 100", got)
	}
	if !strings.Contains(viewText(t, view), "…and 24 more") {
		t.Error("the tab does not say rows were left out")
	}
}

func TestSettingsSurviveAReload(t *testing.T) {
	dir := t.TempDir()
	open := func() (*inbox.Inbox, *Settings) {
		in, err := inbox.Open(dir, inbox.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return in, newSettings(in)
	}
	in, s := open()
	s.SetName(room, "crumb", ":bread:", true)
	if err := s.SetPersonality(room, Butler); err != nil {
		t.Fatal(err)
	}
	want := s.Personas.For(room)
	if err := in.Save(); err != nil {
		t.Fatal(err)
	}
	_, reloaded := open()
	if got := reloaded.Personas.For(room); got != want || got.Name != "crumb (morgan's claude)" || got.Personality != Butler {
		t.Fatalf("after reload = %+v, want %+v", got, want)
	}
}
