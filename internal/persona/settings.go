package persona

import (
	"cmp"
	"fmt"
	"slices"
	"sync"

	"github.com/slack-go/slack"

	"veganizer/internal/inbox"
)

// The settings tab's action ids, as in the mock.
const (
	ActionHome            = "home"
	ActionRefreshChannels = "refresh_channels"
	ActionPersonality     = "personality"
	ActionEditName        = "edit_name"
	ActionReset           = "reset_persona"
)

// maxRows keeps the tab inside slack's 100 blocks: 4 above the rows, 2 below, 1
// to say rows were left out and at most 5 a row.
const maxRows = 18

// ChannelRef is a channel the bot is in. Name and URL may be empty.
type ChannelRef struct{ ID, Name, URL string }

func (c ChannelRef) link() string {
	if c.URL != "" && c.Name != "" {
		return "<" + c.URL + "|#" + c.Name + ">"
	}
	return "<#" + c.ID + ">"
}

// SettingsStore is a Store the settings can write; *inbox.Inbox is one.
type SettingsStore interface {
	Store
	SetChannel(id string, ch inbox.Channel)
}

// Settings is the tab and the modal that change each channel's persona. Set the
// exported fields before the first call; later, change Owner and BotHandle with
// SetNames.
type Settings struct {
	Store    SettingsStore
	Personas *Personas // reads Store
	// Room and Review are the channel ids listed first.
	Room, Review string
	// Owner and Other are the two people's names; BotHandle is the name the bot
	// is mentioned by.
	Owner, Other, BotHandle string
	About                   func(id string) string // optional; describes a channel

	mu     sync.Mutex
	joined map[string]ChannelRef
}

// SetNames replaces Owner and BotHandle.
func (s *Settings) SetNames(owner, botHandle string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Owner, s.BotHandle = owner, botHandle
}

func (s *Settings) names() (owner, botHandle string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Owner, s.BotHandle
}

// SetChannels replaces the list of channels the bot is in.
func (s *Settings) SetChannels(refs []ChannelRef) {
	joined := make(map[string]ChannelRef, len(refs))
	for _, r := range refs {
		joined[r.ID] = r
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.joined = joined
}

// Join adds a channel to the list. A channel already listed by name keeps it.
func (s *Settings) Join(ref ChannelRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.joined[ref.ID].Name != "" {
		return
	}
	if s.joined == nil {
		s.joined = map[string]ChannelRef{}
	}
	s.joined[ref.ID] = ref
}

// Leave drops a channel from the list. Its stored settings stay, in case the bot
// comes back.
func (s *Settings) Leave(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.joined, id)
}

func (s *Settings) channel(id string) ChannelRef {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.joined[id]; ok {
		return r
	}
	return ChannelRef{ID: id}
}

// Channels lists the channels the bot is in: the room, the review channel, then
// the rest by name.
func (s *Settings) Channels() []ChannelRef {
	s.mu.Lock()
	out := make([]ChannelRef, 0, len(s.joined))
	for _, r := range s.joined {
		out = append(out, r)
	}
	s.mu.Unlock()
	rank := func(id string) int {
		switch id {
		case s.Room:
			return 0
		case s.Review:
			return 1
		}
		return 2
	}
	slices.SortFunc(out, func(a, b ChannelRef) int {
		return cmp.Or(cmp.Compare(rank(a.ID), rank(b.ID)),
			cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return out
}

// SetPersonality stores the preset with the given key for a channel.
func (s *Settings) SetPersonality(id, key string) error {
	if _, ok := Lookup(key); !ok {
		return fmt.Errorf("persona: unknown personality %q", key)
	}
	ch, _ := s.Store.Channel(id)
	ch.Personality = key
	s.Store.SetChannel(id, ch)
	return nil
}

// SetName stores a channel's name and icon as typed. suffix adds whose claude it
// is after the name.
func (s *Settings) SetName(id, name, icon string, suffix bool) {
	ch, _ := s.Store.Channel(id)
	ch.Name, ch.Icon, ch.Suffix = name, icon, ""
	if suffix {
		owner, _ := s.names()
		ch.Suffix = suffixFor(owner)
	}
	s.Store.SetChannel(id, ch)
}

func suffixFor(owner string) string { return "(" + owner + "'s claude)" }

// Reset puts a channel back on the defaults.
func (s *Settings) Reset(id string) { s.Store.SetChannel(id, inbox.Channel{}) }

// View is the settings tab.
func (s *Settings) View() slack.HomeTabViewRequest {
	owner, handle := s.names()
	blocks := []slack.Block{
		slack.NewHeaderBlock(plain("⚙️ " + owner + "'s claude · per channel")),
		contextBlock("🟢 seat online · one name and personality per channel · " + s.Other +
			" sees the name on every post"),
		slack.NewActionBlock("",
			button(ActionHome, "home", "← waiting area"),
			button(ActionRefreshChannels, "refresh", "🔄 refresh channels")),
		slack.NewDividerBlock(),
	}
	channels := s.Channels()
	shown := min(len(channels), maxRows)
	for _, c := range channels[:shown] {
		blocks = append(blocks, s.row(c)...)
	}
	if left := len(channels) - shown; left > 0 {
		blocks = append(blocks, contextBlock(fmt.Sprintf("…and %d more", left)))
	}
	blocks = append(blocks,
		contextBlock("a channel shows here once the bot is invited · `/invite @"+handle+"`"),
		contextBlock("🏷️ names are display only: mention the bot as *@"+handle+
			"*; slack keeps the APP badge on every post"))
	return slack.HomeTabViewRequest{Type: slack.VTHomeTab, Blocks: slack.Blocks{BlockSet: blocks}}
}

// row is one channel's blocks, with its trailing divider.
func (s *Settings) row(c ChannelRef) []slack.Block {
	p := s.Personas.For(c.ID)
	current, _ := Lookup(p.Personality)

	head := "*" + c.link() + "*"
	if s.About != nil {
		if about := s.About(c.ID); about != "" {
			head += " · " + about
		}
	}
	head += "\nposts as *" + p.Icon + " " + p.Name + "* `" + p.IconEmoji + "`"

	var initial *slack.OptionBlockObject
	options := make([]*slack.OptionBlockObject, 0, len(presets))
	for _, preset := range presets {
		o := slack.NewOptionBlockObject(c.ID+":"+preset.Key,
			plain(preset.Label+" · "+preset.Description), nil)
		if preset.Key == current.Key {
			initial = o
		}
		options = append(options, o)
	}
	choose := slack.NewOptionsSelectBlockElement(slack.OptTypeStatic, plain("personality"),
		ActionPersonality, options...)
	choose.InitialOption = initial

	blocks := []slack.Block{
		slack.NewSectionBlock(mrkdwn(head), nil, nil),
		contextBlock("personality: *"+current.Label+"* · "+current.Description,
			"applies from the next draft"),
		slack.NewActionBlock("set:"+c.ID, choose,
			button(ActionEditName, c.ID, "✏️ name & icon"),
			button(ActionReset, c.ID, "↺ default")),
	}
	if sample := Sample(current.Key); sample != "" {
		blocks = append(blocks, contextBlock("sample · _"+sample+"_"))
	}
	return append(blocks, slack.NewDividerBlock())
}

func plain(s string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.PlainTextType, s, true, false)
}

func mrkdwn(s string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.MarkdownType, s, false, false)
}

func contextBlock(texts ...string) slack.Block {
	els := make([]slack.MixedElement, 0, len(texts))
	for _, t := range texts {
		els = append(els, mrkdwn(t))
	}
	return slack.NewContextBlock("", els...)
}

func button(actionID, value, label string) *slack.ButtonBlockElement {
	return slack.NewButtonBlockElement(actionID, value, plain(label))
}
