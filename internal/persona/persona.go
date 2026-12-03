// Package persona picks the name, icon and personality the seat's claude uses
// in each channel.
package persona

import "veganizer/internal/inbox"

// Persona is how the seat's claude appears and writes in one channel.
type Persona struct {
	Name        string
	Icon        string // shown in the app home: a glyph, or the shortcode if unknown
	IconEmoji   string // slack shortcode, used when posting
	Personality string // preset key
	Instruction string
}

// ToInbox returns the form stored on an inbox item.
func (p Persona) ToInbox() inbox.Persona {
	return inbox.Persona{Name: p.Name, Icon: p.Icon, IconEmoji: p.IconEmoji, Personality: p.Personality}
}

// FromInbox returns the persona stored on an item, with its preset's
// instruction filled in.
func FromInbox(p inbox.Persona) Persona {
	out := Persona{Name: p.Name, Icon: p.Icon, IconEmoji: p.IconEmoji, Personality: p.Personality}
	if preset, ok := Lookup(p.Personality); ok {
		out.Instruction = preset.Instruction()
	}
	return out
}

// Store holds per-channel settings; *inbox.Inbox is one.
type Store interface {
	Channel(id string) (inbox.Channel, bool)
}

// ChannelDefaults are the personas used when a channel has no stored settings.
// Every channel other than the review channel uses Room.
type ChannelDefaults struct {
	ReviewChannelID string
	Room, Review    Persona
}

// Defaults returns the config defaults for the room and review channels.
func Defaults(roomID, reviewID string) ChannelDefaults {
	d := ChannelDefaults{
		ReviewChannelID: reviewID,
		Room:            builtin("biscuit", ":owl:", Explainer),
		Review:          builtin("nitpick", ":face_with_monocle:", Terse),
	}
	if reviewID == roomID {
		// One channel for both: the room persona wins.
		d.ReviewChannelID = ""
	}
	return d
}

func builtin(name, emoji, key string) Persona {
	return FromInbox(inbox.Persona{Name: name, Icon: glyph(emoji), IconEmoji: emoji, Personality: key})
}

var glyphs = map[string]string{
	":owl:":               "🦉",
	":face_with_monocle:": "🧐",
}

// glyph is the character for a shortcode. Slack renders shortcodes too, so an
// unknown one is returned unchanged.
func glyph(emoji string) string {
	if g, ok := glyphs[emoji]; ok {
		return g
	}
	return emoji
}

// Personas resolves the persona of a channel.
type Personas struct {
	store    Store
	defaults ChannelDefaults
}

// New returns a resolver reading store, falling back to defaults.
func New(store Store, defaults ChannelDefaults) *Personas {
	return &Personas{store: store, defaults: defaults}
}

// For returns the channel's persona: the stored settings layered over the
// defaults, with a stored suffix after the name.
func (p *Personas) For(channelID string) Persona {
	ch, _ := p.store.Channel(channelID)
	out := p.layer(channelID, ch)
	if ch.Suffix != "" {
		out.Name += " " + ch.Suffix
	}
	return out
}

// unsuffixed is For without the suffix: the name as the owner edits it.
func (p *Personas) unsuffixed(channelID string) Persona {
	ch, _ := p.store.Channel(channelID)
	return p.layer(channelID, ch)
}

// layer puts the set fields of ch, bar the suffix, over the channel's defaults.
func (p *Personas) layer(channelID string, ch inbox.Channel) Persona {
	out := p.defaults.Room
	if p.defaults.ReviewChannelID != "" && channelID == p.defaults.ReviewChannelID {
		out = p.defaults.Review
	}
	if ch.Name != "" {
		out.Name = ch.Name
	}
	if ch.Icon != "" {
		out.IconEmoji = ch.Icon
		out.Icon = glyph(ch.Icon)
	}
	if preset, ok := Lookup(ch.Personality); ok {
		out.Personality = preset.Key
		out.Instruction = preset.Instruction()
	}
	return out
}

// Wrap prepends the channel personality's instruction to text.
func (p *Personas) Wrap(channelID, text string) string {
	return p.For(channelID).Instruction + "\n\n" + text
}
