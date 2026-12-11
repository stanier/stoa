package llm

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stanier/stoa/internal/chat"
)

// parallelToolHistory is one turn where the model called two tools at once,
// one of which failed, followed by a user follow-up.
func parallelToolHistory() []chat.Message {
	return []chat.Message{
		chat.NewSystemMessage("be brief"),
		chat.NewUserMessage("look at both"),
		chat.NewAssistantToolCallMessage("Checking both.", []chat.ToolCall{
			{ID: "call_a", Name: "read_file", Input: json.RawMessage(`{"path":"a"}`)},
			{ID: "call_b", Name: "list_dir", Input: json.RawMessage(`{"path":"b"}`)},
		}),
		chat.NewToolResultMessage("read_file", "call_a", "contents", true),
		chat.NewToolResultMessage("list_dir", "call_b", "no such dir", false),
		chat.NewUserMessage("and now?"),
	}
}

// toJSON round-trips v through JSON into generic maps, so tests can check the
// wire shape without depending on SDK union types.
func toJSON(t *testing.T, v any) []map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out []map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", b, err)
	}
	return out
}

func blockTypes(m map[string]any) []string {
	var types []string
	for _, b := range m["content"].([]any) {
		types = append(types, b.(map[string]any)["type"].(string))
	}
	return types
}

func TestAnthropicMessagesFromChat_ParallelToolCalls(t *testing.T) {
	system, msgs := anthropicMessagesFromChat(parallelToolHistory())
	if len(system) != 1 || system[0].Text != "be brief" {
		t.Fatalf("system = %+v", system)
	}
	got := toJSON(t, msgs)
	if len(got) != 3 {
		t.Fatalf("got %d turns, want user, assistant, user: %+v", len(got), got)
	}
	if got[1]["role"] != "assistant" || strings.Join(blockTypes(got[1]), ",") != "text,tool_use,tool_use" {
		t.Fatalf("assistant turn = %+v", got[1])
	}
	use := got[1]["content"].([]any)[2].(map[string]any)
	if use["id"] != "call_b" || use["name"] != "list_dir" || use["input"].(map[string]any)["path"] != "b" {
		t.Fatalf("second tool_use = %+v", use)
	}
	// Both results share one user turn, ahead of the follow-up text.
	if got[2]["role"] != "user" || strings.Join(blockTypes(got[2]), ",") != "tool_result,tool_result,text" {
		t.Fatalf("user turn = %+v", got[2])
	}
	blocks := got[2]["content"].([]any)
	first, second := blocks[0].(map[string]any), blocks[1].(map[string]any)
	if first["tool_use_id"] != "call_a" || first["is_error"] == true {
		t.Fatalf("first result = %+v", first)
	}
	if second["tool_use_id"] != "call_b" || second["is_error"] != true {
		t.Fatalf("second result = %+v", second)
	}
}

func TestAnthropicMessagesFromChat_OrphanResultBecomesText(t *testing.T) {
	_, msgs := anthropicMessagesFromChat([]chat.Message{
		chat.NewUserMessage("hi"),
		chat.NewToolResultMessage("read_file", "gone", "contents", true),
	})
	got := toJSON(t, msgs)
	if len(got) != 1 || strings.Join(blockTypes(got[0]), ",") != "text,text" {
		t.Fatalf("got %+v, want one user turn with two text blocks", got)
	}
}

func TestOpenAIMessagesFromChat_ParallelToolCalls(t *testing.T) {
	got := toJSON(t, openAIMessagesFromChat(parallelToolHistory()))
	roles := make([]string, len(got))
	for i, m := range got {
		roles[i], _ = m["role"].(string)
	}
	if strings.Join(roles, ",") != "system,user,assistant,tool,tool,user" {
		t.Fatalf("roles = %v", roles)
	}
	calls := got[2]["tool_calls"].([]any)
	if len(calls) != 2 {
		t.Fatalf("tool_calls = %+v", calls)
	}
	fn := calls[0].(map[string]any)["function"].(map[string]any)
	if calls[0].(map[string]any)["id"] != "call_a" || fn["name"] != "read_file" || fn["arguments"] != `{"path":"a"}` {
		t.Fatalf("first call = %+v", calls[0])
	}
	if got[3]["tool_call_id"] != "call_a" || got[4]["tool_call_id"] != "call_b" {
		t.Fatalf("tool results = %+v, %+v", got[3], got[4])
	}
}

func TestOpenAIMessagesFromChat_EmptyArgumentsDefaultToObject(t *testing.T) {
	got := toJSON(t, openAIMessagesFromChat([]chat.Message{
		chat.NewUserMessage("go"),
		chat.NewAssistantToolCallMessage("", []chat.ToolCall{{ID: "c1", Name: "list_tools"}}),
		chat.NewToolResultMessage("list_tools", "c1", "[]", true),
	}))
	fn := got[1]["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if fn["arguments"] != "{}" {
		t.Fatalf("arguments = %q, want {}", fn["arguments"])
	}
}

func TestGeminiBuildRequest_ParallelToolCalls(t *testing.T) {
	c := &GeminiClient{}
	req := c.buildRequest(context.Background(), parallelToolHistory(), nil)
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var wire struct {
		Contents []struct {
			Role  string           `json:"role"`
			Parts []map[string]any `json:"parts"`
		} `json:"contents"`
	}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var shape []string
	for _, c := range wire.Contents {
		var kinds []string
		for _, p := range c.Parts {
			for k := range p {
				if k == "text" || k == "functionCall" || k == "functionResponse" {
					kinds = append(kinds, k)
				}
			}
		}
		shape = append(shape, c.Role+":"+strings.Join(kinds, "+"))
	}
	want := "user:text,model:text+functionCall+functionCall,user:functionResponse+functionResponse+text"
	if strings.Join(shape, ",") != want {
		t.Fatalf("contents = %v, want %s", shape, want)
	}
}
