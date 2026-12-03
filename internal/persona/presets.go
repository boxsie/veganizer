package persona

import "slices"

// Preset is one of the built-in personalities.
type Preset struct {
	Key, Label, Description string
}

// Instruction is the text prepended to a prompt for this personality.
func (p Preset) Instruction() string { return p.Label + ": " + p.Description + "." }

// The preset keys.
const (
	Explainer = "explainer"
	Terse     = "terse"
	Pair      = "pair"
	Captain   = "captain"
	Butler    = "butler"
	Goblin    = "goblin"
)

// Labels and descriptions are the settings mock's, verbatim
// (internal/home/testdata/6-settings.json).
var presets = []Preset{
	{Explainer, "patient explainer", "walks through the why, cites file:line"},
	{Terse, "terse reviewer", "blocking issues first, no praise, no filler"},
	{Pair, "pair partner", "thinks aloud, asks one clarifying question"},
	{Captain, "release captain", "risk, rollback and who's hit, then the fix"},
	{Butler, "dry butler", "formal, understated, faintly disappointed"},
	{Goblin, "chaos goblin", "correct answers, unhinged delivery"},
}

// Presets returns the built-in personalities in the mock's order.
func Presets() []Preset { return slices.Clone(presets) }

// Lookup returns the preset with the given key.
func Lookup(key string) (Preset, bool) {
	for _, p := range presets {
		if p.Key == key {
			return p, true
		}
	}
	return Preset{}, false
}
