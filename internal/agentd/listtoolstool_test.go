package agentd

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

func testTools() []llm.Tool {
	return []llm.Tool{
		{Name: "read_file", Description: "Read a file from the workspace."},
		{Name: "write_file", Description: "Write a file to the workspace."},
		{Name: "web_search", Description: "Search the web for current information."},
		{Name: "send_email", Description: "Send an email message."},
	}
}

func names(tools []llm.Tool) string {
	var out []string
	for _, tool := range tools {
		out = append(out, tool.Name)
	}
	return strings.Join(out, ",")
}

func TestMatchTools(t *testing.T) {
	for _, tc := range []struct {
		name        string
		p           listToolsParams
		want        string
		wantUnknown string
	}{
		{"by name", listToolsParams{Names: []string{"write_file", "read_file", "write_file"}}, "write_file,read_file", ""},
		{"unknown name", listToolsParams{Names: []string{"read_file", "delete_everything"}}, "read_file", "delete_everything"},
		{"query ranks name matches first", listToolsParams{Query: "file workspace"}, "read_file,write_file", ""},
		{"query matches description", listToolsParams{Query: "email"}, "send_email", ""},
		{"query with no match", listToolsParams{Query: "calendar"}, "", ""},
		{"names then query, no repeats", listToolsParams{Names: []string{"web_search"}, Query: "search file"}, "web_search,read_file,write_file", ""},
		{"one-letter words are ignored", listToolsParams{Query: "a"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, unknown := matchTools(testTools(), tc.p)
			if names(got) != tc.want {
				t.Fatalf("matched %q, want %q", names(got), tc.want)
			}
			if strings.Join(unknown, ",") != tc.wantUnknown {
				t.Fatalf("unknown %q, want %q", unknown, tc.wantUnknown)
			}
		})
	}
}

func TestMatchTools_CapsSearchMatches(t *testing.T) {
	var tools []llm.Tool
	for i := 0; i < maxSearchMatches+5; i++ {
		tools = append(tools, llm.Tool{Name: "tool_" + string(rune('a'+i)), Description: "Does a thing."})
	}
	got, _ := matchTools(tools, listToolsParams{Query: "thing"})
	if len(got) != maxSearchMatches {
		t.Fatalf("search loaded %d tools, want %d", len(got), maxSearchMatches)
	}
}

func TestListTools_ResultHasNoSchemas(t *testing.T) {
	s, _, _ := newAllowlistServer(t)
	sess := restrictedSession(s, nil)
	lt := sess.perSessionTools["list_tools"]

	res, err := lt.Execute(context.Background(), json.RawMessage(`{"names":["read_file","nope"]}`))
	if err != nil || !res.Success {
		t.Fatalf("list_tools: %v %+v", err, res)
	}
	var out struct {
		Loaded   []map[string]any `json:"loaded"`
		NotFound []string         `json:"not_found"`
	}
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, res.Content)
	}
	if len(out.Loaded) != 1 || out.Loaded[0]["name"] != "read_file" {
		t.Fatalf("loaded = %+v", out.Loaded)
	}
	if _, ok := out.Loaded[0]["schema"]; ok {
		t.Fatal("list_tools result repeats the tool schema")
	}
	if len(out.NotFound) != 1 || out.NotFound[0] != "nope" {
		t.Fatalf("not_found = %v", out.NotFound)
	}
}

// toolRecordingLLM replays one scripted response per call and records the
// tools each call was given.
type toolRecordingLLM struct {
	mu    sync.Mutex
	turns [][]llm.StreamChunk
	tools [][]string
}

func (c *toolRecordingLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "", nil
}

func (c *toolRecordingLLM) StreamMessage(_ context.Context, _ []chat.Message, tools []llm.Tool) (<-chan llm.StreamChunk, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var got []string
	for _, tool := range tools {
		got = append(got, tool.Name)
	}
	call := len(c.tools)
	c.tools = append(c.tools, got)
	chunks := []llm.StreamChunk{{Content: "done", Done: true}}
	if call < len(c.turns) {
		chunks = c.turns[call]
	}
	ch := make(chan llm.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		ch <- chunk
	}
	close(ch)
	return ch, nil
}

func (c *toolRecordingLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *toolRecordingLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

func listToolsCall(id, params string) []llm.StreamChunk {
	return []llm.StreamChunk{
		{ToolUse: &llm.ToolUse{ID: id, Name: "list_tools", Parameters: json.RawMessage(params)}},
		{Done: true},
	}
}

func TestRunAgenticLoop_SendsOnlyLoadedTools(t *testing.T) {
	s, _, _ := newAllowlistServer(t)
	// The task_list tool, always sent when on, isn't what this test checks.
	s.cfg.Agentd.DisableTaskList = true
	sess := restrictedSession(s, nil)
	sess.messages = append(sess.messages, chat.NewUserMessage("read a file"))

	client := &toolRecordingLLM{turns: [][]llm.StreamChunk{
		listToolsCall("c1", `{"names":["read_file"]}`),
		listToolsCall("c2", `{"query":"shell"}`),
		listToolsCall("c3", `{}`),
		{{Content: "ok", Done: true}},
	}}
	s.llmClient = client

	if _, _, _, _, err := runAgenticLoop(context.Background(), s, sess, func(agentproto.Event) {}); err != nil {
		t.Fatalf("loop: %v", err)
	}
	// Loaded tools follow list_tools in the session's own tool order.
	inOrder := func(want ...string) string {
		keep := map[string]bool{}
		for _, w := range want {
			keep[w] = true
		}
		out := []string{"list_tools"}
		for _, tool := range sess.llmCtx.Tools {
			if keep[tool.Name] {
				out = append(out, tool.Name)
			}
		}
		return strings.Join(out, ",")
	}
	want := []string{
		"list_tools",                       // nothing loaded yet
		inOrder("read_file"),               // loaded by name
		inOrder("read_file", "shell_exec"), // added by search
		names(sess.llmCtx.Tools),           // everything, after a call with no arguments
	}
	if len(client.tools) != len(want) {
		t.Fatalf("model called %d times, want %d", len(client.tools), len(want))
	}
	for i, w := range want {
		if got := strings.Join(client.tools[i], ","); got != w {
			t.Fatalf("call %d tools = %q, want %q", i+1, got, w)
		}
	}
}

func TestLoadListedTools_SubAgentSessionWithoutMap(t *testing.T) {
	sess := &Session{toolsRevealed: true}
	loadListedTools(sess, json.RawMessage(`{"names":["read_file"]}`))
	sess = &Session{}
	sess.llmCtx.Tools = testTools()
	loadListedTools(sess, json.RawMessage(`{"names":["read_file"]}`))
	if !sess.loadedTools["read_file"] {
		t.Fatal("read_file was not loaded")
	}
}
