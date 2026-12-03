package claude

import (
	"encoding/json"
	"strings"
)

// Event is one thing claude said on stdout: an Init, TextDelta, AssistantText,
// ToolUse, ToolResult, UsageLimit, Compacted or Result.
type Event interface{ event() }

// Init says claude is ready, in the session it names.
type Init struct {
	SessionID string
	Model     string
}

// TextDelta is more of the text claude is writing.
type TextDelta struct {
	Text string
}

// AssistantText is a finished block of text; it replaces what was streamed.
type AssistantText struct {
	Text string
}

// ToolUse is a tool claude started.
type ToolUse struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult is a tool that finished.
type ToolResult struct {
	ToolUseID string
	IsError   bool
	Lines     int // how many lines its content has; none when it is empty
}

// UsageLimit is a message claude marked as a usage limit or an API error.
type UsageLimit struct {
	Text string
}

// Compacted says claude compacted the conversation's context.
type Compacted struct{}

// Result ends a turn.
type Result struct {
	Subtype string
	IsError bool
	Text    string
	Errors  []string
}

// Failed reports whether the turn went wrong.
func (r Result) Failed() bool { return r.IsError || r.Subtype != "success" }

func (Init) event() {}

func (TextDelta) event() {}

func (AssistantText) event() {}

func (ToolUse) event() {}

func (ToolResult) event() {}

func (UsageLimit) event() {}

func (Compacted) event() {}

func (Result) event() {}

// wireLine is what the seat reads of a stdout line.
type wireLine struct {
	Type              string            `json:"type"`
	Subtype           string            `json:"subtype"`
	SessionID         string            `json:"session_id"`
	Model             string            `json:"model"`
	Event             wireEvent         `json:"event"`
	Message           json.RawMessage   `json:"message"`
	Error             json.RawMessage   `json:"error"`
	IsAPIErrorMessage bool              `json:"isApiErrorMessage"`
	IsError           bool              `json:"is_error"`
	Result            string            `json:"result"`
	Errors            []json.RawMessage `json:"errors"`
}

// wireEvent is the event of a stream_event line.
type wireEvent struct {
	Type  string    `json:"type"`
	Delta wireBlock `json:"delta"`
}

// wireBlock is a content block of a message, or the delta of one.
type wireBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"` // a tool_result's
}

// Decode is the events of one stdout line, in the order of its content. A line
// that isn't json, or says nothing the seat reads, has none.
func Decode(line []byte) []Event {
	var l wireLine
	if json.Unmarshal(line, &l) != nil {
		return nil
	}
	switch l.Type {
	case "system":
		switch l.Subtype {
		case "init":
			return []Event{Init{SessionID: l.SessionID, Model: l.Model}}
		case "compact_boundary":
			return []Event{Compacted{}}
		}
	case "stream_event":
		if l.Event.Type == "content_block_delta" && l.Event.Delta.Type == "text_delta" {
			return []Event{TextDelta{Text: l.Event.Delta.Text}}
		}
	case "assistant":
		return assistantEvents(l)
	case "user":
		var events []Event
		for _, b := range contentBlocks(l.Message) {
			if b.Type == "tool_result" {
				events = append(events, ToolResult{ToolUseID: b.ToolUseID, IsError: b.IsError, Lines: contentLines(b.Content)})
			}
		}
		return events
	case "result":
		return []Event{Result{Subtype: l.Subtype, IsError: l.IsError, Text: l.Result, Errors: asStrings(l.Errors)}}
	}
	return nil
}

// assistantEvents are the events of an assistant line.
func assistantEvents(l wireLine) []Event {
	blocks := contentBlocks(l.Message)
	if string(l.Error) == `"rate_limit"` || l.IsAPIErrorMessage {
		var text []string
		for _, b := range blocks {
			if b.Type == "text" {
				text = append(text, b.Text)
			}
		}
		return []Event{UsageLimit{Text: strings.Join(text, "\n")}}
	}
	var events []Event
	for _, b := range blocks {
		switch b.Type {
		case "text":
			events = append(events, AssistantText{Text: b.Text})
		case "tool_use":
			events = append(events, ToolUse{ID: b.ID, Name: b.Name, Input: b.Input})
		}
	}
	return events
}

// contentBlocks are the content blocks of message; none when its content is a
// plain string.
func contentBlocks(message json.RawMessage) []wireBlock {
	var m struct {
		Content []wireBlock `json:"content"`
	}
	if json.Unmarshal(message, &m) != nil {
		return nil
	}
	return m.Content
}

// contentLines is how many lines a tool_result's content has: that of a string,
// or of the text blocks of an array together.
func contentLines(content json.RawMessage) int {
	var text string
	if json.Unmarshal(content, &text) == nil {
		return lineCount(text)
	}
	var blocks []textBlock
	if json.Unmarshal(content, &blocks) != nil {
		return 0
	}
	n := 0
	for _, b := range blocks {
		if b.Type == "text" {
			n += lineCount(b.Text)
		}
	}
	return n
}

// lineCount is how many lines text has. A newline at its end starts no other.
func lineCount(text string) int {
	if text == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(text, "\n"), "\n") + 1
}

// asStrings is each value as text: a string as it reads, anything else as its
// json. What claude code 2.1.332 puts in a result's errors was not recorded.
func asStrings(values []json.RawMessage) []string {
	var out []string
	for _, v := range values {
		var s string
		if json.Unmarshal(v, &s) != nil {
			s = string(v)
		}
		out = append(out, s)
	}
	return out
}
