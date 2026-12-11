package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/config"
)

const cachedStreamSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_read_input_tokens":900,"cache_creation_input_tokens":90,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`

// fakeAnthropic serves one canned stream and keeps the last request body.
func fakeAnthropic(t *testing.T) (*httptest.Server, *[]byte) {
	t.Helper()
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, cachedStreamSSE)
	}))
	t.Cleanup(srv.Close)
	return srv, &body
}

func streamOnce(t *testing.T, ctx context.Context, pc *config.LLMProviderConfig, msgs []chat.Message, tools []Tool) StreamChunk {
	t.Helper()
	c, err := NewAnthropicClient(pc)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := c.StreamMessage(ctx, msgs, tools)
	if err != nil {
		t.Fatal(err)
	}
	var done StreamChunk
	for chunk := range ch {
		if chunk.Error != nil {
			t.Fatalf("stream: %v", chunk.Error)
		}
		if chunk.Done {
			done = chunk
		}
	}
	return done
}

func testHistory() []chat.Message {
	return []chat.Message{
		chat.NewSystemMessage("you are a test"),
		chat.NewUserMessage("first"),
		chat.NewAssistantMessage("ok"),
		chat.NewUserMessage("second"),
	}
}

func testTools() []Tool {
	return []Tool{
		{Name: "a", Description: "a", InputSchema: map[string]any{"type": "object"}},
		{Name: "b", Description: "b", InputSchema: map[string]any{"type": "object"}},
	}
}

// cacheMarks lists where cache_control appears in a request body, as
// "tools[i]", "system[i]" or "messages[i][j]".
func cacheMarks(t *testing.T, body []byte) []string {
	t.Helper()
	var req struct {
		Tools    []map[string]any `json:"tools"`
		System   []map[string]any `json:"system"`
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("request body: %v\n%s", err, body)
	}
	var marks []string
	has := func(m map[string]any) bool { _, ok := m["cache_control"]; return ok }
	for i, tl := range req.Tools {
		if has(tl) {
			marks = append(marks, "tools["+strconv.Itoa(i)+"]")
		}
	}
	for i, s := range req.System {
		if has(s) {
			marks = append(marks, "system["+strconv.Itoa(i)+"]")
		}
	}
	for i, m := range req.Messages {
		for j, b := range m.Content {
			if has(b) {
				marks = append(marks, "messages["+strconv.Itoa(i)+"]["+strconv.Itoa(j)+"]")
			}
		}
	}
	return marks
}

func TestAnthropicStream_MarksCacheBreakpoints(t *testing.T) {
	srv, body := fakeAnthropic(t)
	pc := &config.LLMProviderConfig{APIURL: srv.URL, APIKey: "k", Model: "claude-test", MaxTokens: 1024}

	done := streamOnce(t, context.Background(), pc, testHistory(), testTools())

	got := strings.Join(cacheMarks(t, *body), ",")
	if want := "tools[1],system[0],messages[2][0]"; got != want {
		t.Fatalf("cache_control at %s, want %s", got, want)
	}
	if done.InputTokens != 1000 || done.CacheReadTokens != 900 || done.CacheCreationTokens != 90 {
		t.Fatalf("usage = input %d, read %d, write %d; want 1000, 900, 90",
			done.InputTokens, done.CacheReadTokens, done.CacheCreationTokens)
	}
}

func TestAnthropicStream_PromptCachingCanBeTurnedOff(t *testing.T) {
	srv, body := fakeAnthropic(t)
	off := false
	pc := &config.LLMProviderConfig{APIURL: srv.URL, APIKey: "k", Model: "claude-test", MaxTokens: 1024, PromptCaching: &off}

	streamOnce(t, context.Background(), pc, testHistory(), testTools())

	if marks := cacheMarks(t, *body); len(marks) != 0 {
		t.Fatalf("cache_control at %v with prompt_caching off", marks)
	}
}

func TestAnthropicStream_RawPassthroughKeepsCallerMarkers(t *testing.T) {
	srv, body := fakeAnthropic(t)
	pc := &config.LLMProviderConfig{APIURL: srv.URL, APIKey: "k", Model: "claude-test", MaxTokens: 1024}
	ctx := WithAnthropicRawMessages(context.Background(), AnthropicRawMessages{
		Messages: []json.RawMessage{json.RawMessage(`{"role":"user","content":[{"type":"text","text":"hi"}]}`)},
	})

	streamOnce(t, ctx, pc, []chat.Message{chat.NewUserMessage("hi")}, nil)

	if marks := cacheMarks(t, *body); len(marks) != 0 {
		t.Fatalf("cache_control added to a passthrough request at %v", marks)
	}
}

func TestApplyPromptCaching_KeepsExistingAndCapsAtFour(t *testing.T) {
	text := func(s string) anthropic.ContentBlockParamUnion {
		return anthropic.ContentBlockParamUnion{OfText: &anthropic.TextBlockParam{Text: s}}
	}
	marked := func(s string) anthropic.ContentBlockParamUnion {
		b := text(s)
		b.OfText.CacheControl = anthropic.NewCacheControlEphemeralParam()
		return b
	}
	params := anthropic.MessageNewParams{
		Tools:  convertToolsToAnthropic(testTools()),
		System: []anthropic.TextBlockParam{{Text: "sys"}},
		Messages: []anthropic.MessageParam{
			{Role: anthropic.MessageParamRoleUser, Content: []anthropic.ContentBlockParamUnion{marked("a"), marked("b"), marked("c")}},
			{Role: anthropic.MessageParamRoleAssistant, Content: []anthropic.ContentBlockParamUnion{text("ok")}},
			{Role: anthropic.MessageParamRoleUser, Content: []anthropic.ContentBlockParamUnion{text("last"), text("")}},
		},
	}
	applyPromptCaching(&params)

	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	// Three markers were already there, so only the first new place (the
	// last tool) gets one.
	got := strings.Join(cacheMarks(t, b), ",")
	if want := "tools[1],messages[0][0],messages[0][1],messages[0][2]"; got != want {
		t.Fatalf("cache_control at %s, want %s", got, want)
	}

	// With room, the last message's marker skips the empty text block.
	params.Messages = params.Messages[1:]
	params.Tools = nil
	params.System = []anthropic.TextBlockParam{{Text: "sys"}}
	applyPromptCaching(&params)
	b, _ = json.Marshal(params)
	if got := strings.Join(cacheMarks(t, b), ","); got != "system[0],messages[1][0]" {
		t.Fatalf("cache_control at %s, want system[0],messages[1][0]", got)
	}
}
