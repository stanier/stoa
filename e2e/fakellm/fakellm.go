// Package fakellm is a scripted, OpenAI-compatible chat completions server for
// end-to-end tests. A test queues the replies the "model" should give, points
// a stoa component at the server's URL, and afterwards inspects the requests
// the component sent.
//
// It serves:
//
//	POST /v1/chat/completions  (streaming SSE and non-streaming JSON)
//	GET  /v1/models
//
// Replies are consumed in order. A reply with a Match func is only used for a
// request it matches; the server takes the first pending reply that fits. A
// request with no fitting reply gets HTTP 400 and is counted in Unmatched, so
// a test can fail on unexpected model calls instead of hanging.
package fakellm

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// DefaultModel is the model ID the server lists and echoes back.
const DefaultModel = "fake-model"

// ToolCall is one function call the fake model makes.
type ToolCall struct {
	// ID defaults to "call_<n>" when empty.
	ID string
	// Name is the tool name exactly as the client sent it in "tools".
	Name string
	// Arguments is the JSON arguments string.
	Arguments string
}

// Reply is one scripted model response.
type Reply struct {
	// Match, when set, restricts this reply to requests it returns true for.
	Match func(Request) bool
	// Content is the assistant text. In streaming mode it is sent in a few
	// chunks so clients see real deltas.
	Content string
	// Reasoning is sent as a reasoning_content delta before Content.
	Reasoning string
	// ToolCalls are returned with finish_reason "tool_calls".
	ToolCalls []ToolCall
	// PromptTokens and CompletionTokens are reported as usage. Zero values
	// default to 10 and len(Content)/4+1.
	PromptTokens     int
	CompletionTokens int
	// Status, when non-zero and not 200, returns an error response with
	// ErrorMessage instead of a completion.
	Status       int
	ErrorMessage string
	// Delay is slept before the response starts.
	Delay time.Duration
}

// Message is a simplified chat message from a recorded request. Content
// parts other than text are dropped; tool calls are flattened to names.
type Message struct {
	Role    string
	Content string
	// ToolCalls holds the names of the tools an assistant message called,
	// and ToolCallIDs their call IDs, in the same order.
	ToolCalls   []string
	ToolCallIDs []string
	ToolCallID  string
}

// Request is one recorded chat completions request.
type Request struct {
	Path     string
	Model    string
	Stream   bool
	Messages []Message
	// Tools holds the function names offered to the model.
	Tools []string
	// Header holds the request headers (e.g. Authorization).
	Header http.Header
	Raw    []byte
}

// LastUser returns the content of the last user message, or "".
func (r Request) LastUser() string {
	for i := len(r.Messages) - 1; i >= 0; i-- {
		if r.Messages[i].Role == "user" {
			return r.Messages[i].Content
		}
	}
	return ""
}

// HasTool reports whether the request offered a tool with this name.
func (r Request) HasTool(name string) bool {
	for _, t := range r.Tools {
		if t == name {
			return true
		}
	}
	return false
}

// Contains reports whether any message's content contains s.
func (r Request) Contains(s string) bool {
	for _, m := range r.Messages {
		if strings.Contains(m.Content, s) {
			return true
		}
	}
	return false
}

// ToolResult is one tool result the model was sent.
type ToolResult struct {
	Name    string
	CallID  string
	Content string
}

// ToolResults returns the tool results in the request, in order. It reads
// both encodings agentd has used: native "tool" messages answering an
// assistant's tool_calls, and user messages starting "[Tool result for NAME]: "
// or "[Tool error for NAME]: ".
func (r Request) ToolResults() []ToolResult {
	names := map[string]string{}
	var out []ToolResult
	for _, m := range r.Messages {
		for i, id := range m.ToolCallIDs {
			names[id] = m.ToolCalls[i]
		}
		switch m.Role {
		case "tool":
			out = append(out, ToolResult{Name: names[m.ToolCallID], CallID: m.ToolCallID, Content: m.Content})
		case "user":
			for _, prefix := range []string{"[Tool result for ", "[Tool error for "} {
				rest, ok := strings.CutPrefix(m.Content, prefix)
				if !ok {
					continue
				}
				if name, content, ok := strings.Cut(rest, "]: "); ok {
					out = append(out, ToolResult{Name: name, Content: content})
				}
			}
		}
	}
	return out
}

// HasToolResult reports whether the request holds a result (or error) for
// the named tool.
func (r Request) HasToolResult(name string) bool {
	for _, tr := range r.ToolResults() {
		if tr.Name == name {
			return true
		}
	}
	return false
}

// Roles returns the role of each message in order.
func (r Request) Roles() []string {
	out := make([]string, len(r.Messages))
	for i, m := range r.Messages {
		out[i] = m.Role
	}
	return out
}

// LastUserContains matches requests whose last user message contains s.
func LastUserContains(s string) func(Request) bool {
	return func(r Request) bool { return strings.Contains(r.LastUser(), s) }
}

// NonStreaming matches non-streaming requests (e.g. compaction summaries).
func NonStreaming(r Request) bool { return !r.Stream }

// Streaming matches streaming requests (agent turns).
func Streaming(r Request) bool { return r.Stream }

// Server is the fake model server.
type Server struct {
	srv *httptest.Server

	mu        sync.Mutex
	queue     []Reply
	requests  []Request
	unmatched []Request
	callSeq   int
}

// New starts a fake model server on a loopback port.
func New() *Server {
	s := &Server{}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// URL is the base URL including the /v1 prefix, suitable for an OpenAI
// client's base URL / stoa's api_url.
func (s *Server) URL() string { return s.srv.URL + "/v1" }

// Close stops the server.
func (s *Server) Close() { s.srv.Close() }

// Script appends replies to the queue.
func (s *Server) Script(replies ...Reply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, replies...)
}

// Pending returns the number of scripted replies not yet used.
func (s *Server) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

// Requests returns a copy of all chat completion requests received.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Unmatched returns requests that no scripted reply fit.
func (s *Server) Unmatched() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.unmatched...)
}

// Reset clears the queue and the recorded requests.
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue, s.requests, s.unmatched = nil, nil, nil
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data": []map[string]any{{
				"id": DefaultModel, "object": "model", "owned_by": "fakellm",
			}},
		})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
		s.handleChat(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req, err := parseRequest(raw)
	if err != nil {
		http.Error(w, "fakellm: bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.Path = r.URL.Path
	req.Header = r.Header.Clone()

	s.mu.Lock()
	s.requests = append(s.requests, req)
	idx := -1
	for i, rep := range s.queue {
		if rep.Match == nil || rep.Match(req) {
			idx = i
			break
		}
	}
	var reply Reply
	if idx >= 0 {
		reply = s.queue[idx]
		s.queue = append(s.queue[:idx], s.queue[idx+1:]...)
	} else {
		s.unmatched = append(s.unmatched, req)
	}
	base := s.callSeq
	s.callSeq += len(reply.ToolCalls)
	s.mu.Unlock()

	if idx < 0 {
		// 400, not 5xx: OpenAI clients retry 5xx, which would record the
		// same unexpected request several times.
		writeJSON(w, http.StatusBadRequest, errorBody(fmt.Sprintf(
			"fakellm: no scripted reply for request (stream=%v, last user %q)", req.Stream, truncate(req.LastUser(), 80))))
		return
	}
	if reply.Delay > 0 {
		select {
		case <-time.After(reply.Delay):
		case <-r.Context().Done():
			return
		}
	}
	if reply.Status != 0 && reply.Status != http.StatusOK {
		msg := reply.ErrorMessage
		if msg == "" {
			msg = http.StatusText(reply.Status)
		}
		writeJSON(w, reply.Status, errorBody(msg))
		return
	}
	for i := range reply.ToolCalls {
		if reply.ToolCalls[i].ID == "" {
			reply.ToolCalls[i].ID = fmt.Sprintf("call_%d", base+i+1)
		}
		if reply.ToolCalls[i].Arguments == "" {
			reply.ToolCalls[i].Arguments = "{}"
		}
	}
	if reply.PromptTokens == 0 {
		reply.PromptTokens = 10
	}
	if reply.CompletionTokens == 0 {
		reply.CompletionTokens = len(reply.Content)/4 + 1
	}
	if req.Stream {
		writeStream(w, reply)
		return
	}
	writeJSON(w, http.StatusOK, completion(reply))
}

func finishReason(rep Reply) string {
	if len(rep.ToolCalls) > 0 {
		return "tool_calls"
	}
	return "stop"
}

func usage(rep Reply) map[string]any {
	return map[string]any{
		"prompt_tokens":     rep.PromptTokens,
		"completion_tokens": rep.CompletionTokens,
		"total_tokens":      rep.PromptTokens + rep.CompletionTokens,
	}
}

func completion(rep Reply) map[string]any {
	msg := map[string]any{"role": "assistant", "content": rep.Content}
	if rep.Reasoning != "" {
		msg["reasoning_content"] = rep.Reasoning
	}
	if len(rep.ToolCalls) > 0 {
		var calls []map[string]any
		for _, tc := range rep.ToolCalls {
			calls = append(calls, map[string]any{
				"id": tc.ID, "type": "function",
				"function": map[string]any{"name": tc.Name, "arguments": tc.Arguments},
			})
		}
		msg["tool_calls"] = calls
	}
	return map[string]any{
		"id":      "chatcmpl-fake",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   DefaultModel,
		"choices": []map[string]any{{
			"index": 0, "message": msg, "finish_reason": finishReason(rep),
		}},
		"usage": usage(rep),
	}
}

func writeStream(w http.ResponseWriter, rep Reply) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	created := time.Now().Unix()
	send := func(choices []map[string]any, extra map[string]any) {
		chunk := map[string]any{
			"id": "chatcmpl-fake", "object": "chat.completion.chunk",
			"created": created, "model": DefaultModel, "choices": choices,
		}
		for k, v := range extra {
			chunk[k] = v
		}
		b, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	delta := func(d map[string]any) []map[string]any {
		return []map[string]any{{"index": 0, "delta": d, "finish_reason": nil}}
	}

	send(delta(map[string]any{"role": "assistant", "content": ""}), nil)
	if rep.Reasoning != "" {
		send(delta(map[string]any{"reasoning_content": rep.Reasoning}), nil)
	}
	for _, part := range splitN(rep.Content, 3) {
		send(delta(map[string]any{"content": part}), nil)
	}
	for i, tc := range rep.ToolCalls {
		send(delta(map[string]any{"tool_calls": []map[string]any{{
			"index": i, "id": tc.ID, "type": "function",
			"function": map[string]any{"name": tc.Name, "arguments": ""},
		}}}), nil)
		for _, part := range splitN(tc.Arguments, 2) {
			send(delta(map[string]any{"tool_calls": []map[string]any{{
				"index": i, "function": map[string]any{"arguments": part},
			}}}), nil)
		}
	}
	send([]map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": finishReason(rep)}}, nil)
	send([]map[string]any{}, map[string]any{"usage": usage(rep)})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// splitN splits s into at most n non-empty pieces on rune boundaries.
func splitN(s string, n int) []string {
	r := []rune(s)
	if len(r) == 0 {
		return nil
	}
	if n > len(r) {
		n = len(r)
	}
	size := (len(r) + n - 1) / n
	var out []string
	for i := 0; i < len(r); i += size {
		end := i + size
		if end > len(r) {
			end = len(r)
		}
		out = append(out, string(r[i:end]))
	}
	return out
}

func parseRequest(raw []byte) (Request, error) {
	var body struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
		Tools []struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return Request{}, err
	}
	req := Request{Model: body.Model, Stream: body.Stream, Raw: raw}
	for _, m := range body.Messages {
		msg := Message{Role: m.Role, Content: contentText(m.Content), ToolCallID: m.ToolCallID}
		for _, tc := range m.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, tc.Function.Name)
			msg.ToolCallIDs = append(msg.ToolCallIDs, tc.ID)
		}
		req.Messages = append(req.Messages, msg)
	}
	for _, t := range body.Tools {
		req.Tools = append(req.Tools, t.Function.Name)
	}
	return req, nil
}

// contentText flattens a message content that is either a string or an
// array of parts into its text.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	return string(raw)
}

func errorBody(msg string) map[string]any {
	return map[string]any{"error": map[string]any{"message": msg, "type": "fakellm_error"}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
