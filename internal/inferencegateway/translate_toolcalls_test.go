package inferencegateway

import (
	"encoding/json"
	"testing"

	"github.com/stanier/stoa/internal/chat"
)

func TestParseAnthropicMessages_ParallelToolCalls(t *testing.T) {
	var msgs []AnthropicMessage
	if err := json.Unmarshal([]byte(`[
		{"role":"user","content":"look at both"},
		{"role":"assistant","content":[
			{"type":"text","text":"Checking both."},
			{"type":"tool_use","id":"call_a","name":"read_file","input":{"path":"a"}},
			{"type":"tool_use","id":"call_b","name":"list_dir","input":{"path":"b"}}
		]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"call_a","content":"contents"},
			{"type":"tool_result","tool_use_id":"call_b","is_error":true,"content":[{"type":"text","text":"no such dir"}]},
			{"type":"text","text":"and now?"}
		]}
	]`), &msgs); err != nil {
		t.Fatal(err)
	}
	got, err := ParseAnthropicMessages(msgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("got %d messages, want 5: %+v", len(got), got)
	}
	asst := got[1]
	if asst.Role != chat.RoleAssistant || asst.Content != "Checking both." || len(asst.ToolCalls) != 2 ||
		asst.ToolCalls[1].ID != "call_b" || string(asst.ToolCalls[1].Input) != `{"path":"b"}` {
		t.Fatalf("assistant = %+v", asst)
	}
	a, b := got[2], got[3]
	if a.Role != chat.RoleTool || a.ToolUseID != "call_a" || a.ToolName != "read_file" || !a.ToolSuccess || a.Content != "contents" {
		t.Fatalf("first result = %+v", a)
	}
	if b.Role != chat.RoleTool || b.ToolUseID != "call_b" || b.ToolName != "list_dir" || b.ToolSuccess || b.Content != "no such dir" {
		t.Fatalf("second result = %+v", b)
	}
	if got[4].Role != chat.RoleUser || got[4].Content != "and now?" {
		t.Fatalf("follow-up = %+v", got[4])
	}
	if n := chat.NormalizeToolHistory(got); len(n) != len(got) {
		t.Fatalf("parsed history needed repair")
	}
}

func TestParseOpenAIMessages_ParallelToolCalls(t *testing.T) {
	var msgs []OpenAIMessage
	if err := json.Unmarshal([]byte(`[
		{"role":"user","content":"look at both"},
		{"role":"assistant","content":null,"tool_calls":[
			{"id":"call_a","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a\"}"}},
			{"id":"call_b","type":"function","function":{"name":"list_dir","arguments":""}}
		]},
		{"role":"tool","tool_call_id":"call_a","content":"contents"},
		{"role":"tool","tool_call_id":"call_b","content":"empty"}
	]`), &msgs); err != nil {
		t.Fatal(err)
	}
	got, err := ParseOpenAIMessages(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d messages, want 4: %+v", len(got), got)
	}
	calls := got[1].ToolCalls
	if len(calls) != 2 || calls[0].Name != "read_file" || string(calls[0].Input) != `{"path":"a"}` || calls[1].Input != nil {
		t.Fatalf("tool calls = %+v", calls)
	}
	if got[2].ToolName != "read_file" || got[3].ToolName != "list_dir" || got[3].ToolUseID != "call_b" {
		t.Fatalf("results = %+v, %+v", got[2], got[3])
	}
}
