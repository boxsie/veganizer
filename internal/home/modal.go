package home

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/slack-go/slack"
)

// The edit modal's callback, block and action ids.
const (
	editCallbackID = "edit_draft"

	blockDraft = "draft"
	blockMode  = "mode"
	blockNote  = "note"
	inputText  = "text"
	inputMode  = "mode"
	inputNote  = "note"

	modePost    = "post"
	modeRedraft = "redraft"
)

// maxChunks keeps a very long draft inside the modal's 100 blocks.
const maxChunks = 90

// editMeta is the edit modal's private_metadata.
type editMeta struct {
	Item string `json:"item"`
	Hash string `json:"hash"`
}

// EditModal is the popup that edits a row's draft. Only a question can be sent
// back for a redraft, so other rows get no such option. A draft longer than an
// input can hold is shown in full above an empty box.
func EditModal(row Row) slack.ModalViewRequest {
	draft := row.draft()
	long := utf8.RuneCountInString(draft) > maxText

	top := headline(row)
	if m := row.meter(); m != "" {
		top += " · " + m
	}
	blocks := []slack.Block{contextBlock(top)}
	if q := row.quote(); q != "" && q != draft {
		blocks = append(blocks, section(quoted(q), nil))
	}
	blocks = append(blocks, slack.NewDividerBlock())

	input := slack.NewPlainTextInputBlockElement(nil, inputText)
	input.Multiline = true
	input.MaxLength = maxText
	if long {
		rest := []rune(draft)
		for i := 0; len(rest) > 0 && i < maxChunks; i++ {
			n := min(len(rest), maxText)
			blocks = append(blocks, slack.NewSectionBlock(plain(string(rest[:n])), nil, nil))
			rest = rest[n:]
		}
		input.Placeholder = plain("leave empty to post the full draft above")
	} else {
		input.InitialValue = draft
	}
	draftBlock := slack.NewInputBlock(blockDraft, plain("draft answer"), nil, input)
	draftBlock.Optional = long

	name := posterName(row.Item.Persona)
	post := option(modePost, "post this text as "+name)
	options := []*slack.OptionBlockObject{post}
	if row.isQuestion() {
		redraft := option(modeRedraft, "send back to my claude to redraft")
		redraft.Description = plain("uses the note below; nothing posts")
		options = append(options, redraft)
	}
	mode := slack.NewRadioButtonsBlockElement(inputMode, options...)
	mode.InitialOption = post
	blocks = append(blocks, draftBlock, slack.NewInputBlock(blockMode, plain("on submit"), nil, mode))

	if row.isQuestion() {
		note := slack.NewPlainTextInputBlockElement(plain("e.g. don't mention the prod override"), inputNote)
		blocks = append(blocks, slack.NewInputBlock(blockNote, plain("note to my claude"), nil, note).WithOptional(true))
	}

	foot := "posts " + destination(row) + " as " + postsAs(row.Item.Persona)
	if len(row.Sources) > 0 {
		foot += " · read: `" + strings.Join(row.Sources, "`, `") + "`"
	}
	notes := []string{foot}
	if !row.isQuestion() {
		notes = append(notes, "redraft isn't available here")
	}
	if long {
		notes = append(notes, "too long to edit in place: leave the box empty to post it as is, or type a replacement")
	}
	blocks = append(blocks, contextBlock(notes...))

	return slack.ModalViewRequest{
		Type:       slack.VTModal,
		CallbackID: editCallbackID,
		// Spelled out because the mock has a space after each separator.
		PrivateMetadata: fmt.Sprintf(`{"item": %s, "hash": %s}`,
			jsonString(row.ID()), jsonString("v"+strconv.Itoa(row.Version()))),
		Title:  plain("edit draft"),
		Submit: plain("approve & post"),
		Close:  plain("cancel"),
		Blocks: slack.Blocks{BlockSet: blocks},
	}
}

// destination says where the row's post goes.
func destination(r Row) string {
	switch {
	case r.isQuestion():
		thread := "the thread"
		if r.From != "" {
			thread = r.From + "'s thread"
		}
		return "to " + r.Channel.link() + " in " + thread
	case r.isReview():
		return "to " + r.Channel.link() + " as a thread reply under the pr post"
	}
	return "to " + r.Channel.link()
}

func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil { // a string always marshals
		return `""`
	}
	return string(b)
}

// ParseEdit reads a submitted edit modal: the row id and version it was opened
// at, the chosen mode, and what was typed.
func ParseEdit(view slack.View) (item string, version int, mode, text, note string, err error) {
	if view.CallbackID != editCallbackID {
		return "", 0, "", "", "", fmt.Errorf("home: not an edit modal: %q", view.CallbackID)
	}
	var meta editMeta
	if err := json.Unmarshal([]byte(view.PrivateMetadata), &meta); err != nil {
		return "", 0, "", "", "", fmt.Errorf("home: edit modal metadata: %w", err)
	}
	num, ok := strings.CutPrefix(meta.Hash, "v")
	version, err = strconv.Atoi(num)
	if !ok || err != nil || meta.Item == "" {
		return "", 0, "", "", "", fmt.Errorf("home: edit modal metadata %q", view.PrivateMetadata)
	}
	if view.State == nil {
		return "", 0, "", "", "", errors.New("home: edit modal has no state")
	}
	values := view.State.Values
	mode = values[blockMode][inputMode].SelectedOption.Value
	if mode != modePost && mode != modeRedraft {
		return "", 0, "", "", "", fmt.Errorf("home: edit modal mode %q", mode)
	}
	return meta.Item, version, mode, values[blockDraft][inputText].Value, values[blockNote][inputNote].Value, nil
}
