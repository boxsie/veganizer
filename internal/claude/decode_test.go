package claude

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The lines are built from the stream-json line shapes claude code 2.1.332 prints,
// with filler values; they were not captured from a real claude.
func TestDecode(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		want       []Event
	}{
		{
			"system init",
			`{"type":"system","subtype":"init","session_id":"sess-1","model":"some-model"}`,
			[]Event{Init{SessionID: "sess-1", Model: "some-model"}},
		},
		{
			"text_delta",
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Refunds "}}}`,
			[]Event{TextDelta{Text: "Refunds "}},
		},
		{
			"another delta",
			`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{"}}}`,
			nil,
		},
		{
			"assistant text and tool_use",
			`{"type":"assistant","message":{"id":"msg_1","model":"some-model","content":[{"type":"text","text":"let me look"},{"type":"tool_use","id":"toolu_1","name":"Grep","input":{"pattern":"refund"}}],"usage":{"input_tokens":1}}}`,
			[]Event{
				AssistantText{Text: "let me look"},
				ToolUse{ID: "toolu_1", Name: "Grep", Input: json.RawMessage(`{"pattern":"refund"}`)},
			},
		},
		{
			"tool_result with is_error",
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"no such file","is_error":true}]}}`,
			[]Event{ToolResult{ToolUseID: "toolu_1", IsError: true, Lines: 1}},
		},
		{
			"tool_result with string content",
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"one\ntwo\n\nfour\n"}]}}`,
			[]Event{ToolResult{ToolUseID: "toolu_1", Lines: 4}},
		},
		{
			"tool_result with block content",
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"one\ntwo"},{"type":"image","source":{}},{"type":"text","text":"three\n"}]}]}}`,
			[]Event{ToolResult{ToolUseID: "toolu_1", Lines: 3}},
		},
		{
			"tool_results with nothing in them",
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":""},{"type":"tool_result","tool_use_id":"toolu_2","content":[]},{"type":"tool_result","tool_use_id":"toolu_3"},{"type":"tool_result","tool_use_id":"toolu_4","content":null}]}}`,
			[]Event{
				ToolResult{ToolUseID: "toolu_1"}, ToolResult{ToolUseID: "toolu_2"},
				ToolResult{ToolUseID: "toolu_3"}, ToolResult{ToolUseID: "toolu_4"},
			},
		},
		{
			"user text",
			`{"type":"user","message":{"content":"hello"}}`,
			nil,
		},
		{
			"result success",
			`{"type":"result","subtype":"success","is_error":false,"result":"done"}`,
			[]Event{Result{Subtype: "success", Text: "done"}},
		},
		{
			"result error",
			`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["API Error: 503"]}`,
			[]Event{Result{Subtype: "error_during_execution", IsError: true, Errors: []string{"API Error: 503"}}},
		},
		{
			"result errors that aren't strings",
			`{"type":"result","subtype":"error_during_execution","is_error":true,"errors":[{"message":"Overloaded"}]}`,
			[]Event{Result{Subtype: "error_during_execution", IsError: true, Errors: []string{`{"message":"Overloaded"}`}}},
		},
		{
			"rate_limit",
			`{"type":"assistant","message":{"id":"msg_2","model":"some-model","content":[{"type":"text","text":"You've hit your limit"}]},"error":"rate_limit"}`,
			[]Event{UsageLimit{Text: "You've hit your limit"}},
		},
		{
			"api error message",
			`{"type":"assistant","message":{"id":"msg_3","content":[{"type":"text","text":"API Error: 529"}]},"isApiErrorMessage":true}`,
			[]Event{UsageLimit{Text: "API Error: 529"}},
		},
		{
			"compact_boundary",
			`{"type":"system","subtype":"compact_boundary","compact_metadata":{}}`,
			[]Event{Compacted{}},
		},
		{"not json", `Warning: something went to stdout`, nil},
		{"unknown type", `{"type":"keep_alive"}`, nil},
		{"empty", ``, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Decode([]byte(tc.line + "\n")); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Decode = %#v\nwant %#v", got, tc.want)
			}
		})
	}
}

func TestResultFailed(t *testing.T) {
	for _, tc := range []struct {
		r    Result
		want bool
	}{
		{Result{Subtype: "success"}, false},
		{Result{Subtype: "success", IsError: true}, true},
		{Result{Subtype: "error_max_turns"}, true},
	} {
		if got := tc.r.Failed(); got != tc.want {
			t.Errorf("%+v Failed = %v, want %v", tc.r, got, tc.want)
		}
	}
}
