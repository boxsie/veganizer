package persona

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/slack-go/slack"

	"veganizer/internal/inbox"
)

// NameCallbackID marks the name and icon modal.
const NameCallbackID = "edit_name"

// The name modal's block ids, each also its input's action id.
const (
	fieldName   = "name"
	fieldIcon   = "icon"
	fieldSuffix = "suffix"

	suffixOn = "on"
)

// The inputs' length limits, as in the mock.
const (
	maxName = 80
	maxIcon = 64
)

// nameMeta is the name modal's private_metadata.
type nameMeta struct {
	Channel string `json:"channel"`
}

// NameModal is the popup that changes a channel's name and icon. now only stamps
// the preview. The suffix box starts ticked for a channel with a stored suffix
// or with no stored settings at all.
func (s *Settings) NameModal(id string, now time.Time) slack.ModalViewRequest {
	owner, _ := s.names()
	p := s.Personas.unsuffixed(id)
	preset, _ := Lookup(p.Personality)
	stored, ok := s.Store.Channel(id)
	ticked := !ok || stored == (inbox.Channel{}) || stored.Suffix != ""

	name := slack.NewPlainTextInputBlockElement(nil, fieldName).WithInitialValue(p.Name)
	name.MaxLength = maxName
	icon := slack.NewPlainTextInputBlockElement(nil, fieldIcon).WithInitialValue(p.IconEmoji)
	icon.MaxLength = maxIcon

	option := slack.NewOptionBlockObject(suffixOn,
		plain(`add "`+suffixFor(owner)+`" after the name`), nil)
	box := slack.NewCheckboxGroupsBlockElement(fieldSuffix, option)
	preview := p.Name
	if ticked {
		box.InitialOptions = []*slack.OptionBlockObject{option}
		preview += " " + suffixFor(owner)
	}

	return slack.ModalViewRequest{
		Type:       slack.VTModal,
		CallbackID: NameCallbackID,
		// Spelled out because the mock has a space after the separator.
		PrivateMetadata: fmt.Sprintf(`{"channel": %s}`, jsonString(id)),
		Title:           plain("name & icon"),
		Submit:          plain("save"),
		Close:           plain("cancel"),
		Blocks: slack.Blocks{BlockSet: []slack.Block{
			contextBlock(owner + "'s claude in " + s.channel(id).link() +
				" · personality: *" + preset.Label + "*"),
			slack.NewInputBlock(fieldName, plain("display name"),
				plain("shown as the poster on every message in this channel"), name),
			slack.NewInputBlock(fieldIcon, plain("icon emoji"),
				plain("a slack emoji code, custom ones too"), icon),
			slack.NewInputBlock(fieldSuffix, plain("whose claude"), nil, box).WithOptional(true),
			contextBlock("preview · " + p.Icon + " *" + preview + "* `APP` " + now.Format("15:04")),
		}},
	}
}

func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil { // a string always marshals
		return `""`
	}
	return string(b)
}

// ParseNameModal reads a submitted name modal: the channel it was opened for and
// what was entered.
func ParseNameModal(view slack.View) (channel, name, icon string, suffix bool, err error) {
	if view.CallbackID != NameCallbackID {
		return "", "", "", false, fmt.Errorf("persona: not a name modal: %q", view.CallbackID)
	}
	var meta nameMeta
	if err := json.Unmarshal([]byte(view.PrivateMetadata), &meta); err != nil {
		return "", "", "", false, fmt.Errorf("persona: name modal metadata: %w", err)
	}
	if meta.Channel == "" {
		return "", "", "", false, fmt.Errorf("persona: name modal metadata %q", view.PrivateMetadata)
	}
	if view.State == nil {
		return "", "", "", false, errors.New("persona: name modal has no state")
	}
	values := view.State.Values
	for _, o := range values[fieldSuffix][fieldSuffix].SelectedOptions {
		if o.Value == suffixOn {
			suffix = true
		}
	}
	return meta.Channel, values[fieldName][fieldName].Value, values[fieldIcon][fieldIcon].Value, suffix, nil
}
