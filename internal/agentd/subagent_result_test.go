package agentd

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

// reportLLM answers every call with one fixed report and records the last
// user message it was sent.
type reportLLM struct {
	report string
	mu     sync.Mutex
	brief  string
}

func (c *reportLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "", nil
}
func (c *reportLLM) StreamMessage(_ context.Context, msgs []chat.Message, _ []llm.Tool) (<-chan llm.StreamChunk, error) {
	c.mu.Lock()
	for _, m := range msgs {
		if m.Role == "user" {
			c.brief = m.Content
		}
	}
	c.mu.Unlock()
	ch := make(chan llm.StreamChunk, 1)
	ch <- llm.StreamChunk{Content: c.report, Done: true}
	close(ch)
	return ch, nil
}
func (c *reportLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *reportLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

// waitForResult waits until the sub-agent's goroutine has recorded its result.
func waitForResult(t *testing.T, sess *Session, agentID string) *SubAgent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sess.mu.Lock()
		sa := sess.subAgents[agentID]
		done := sa.result != "" && sa.status != SubAgentStatusRunning
		sess.mu.Unlock()
		if done {
			return sa
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("sub-agent did not finish")
	return nil
}

func listAgents(t *testing.T, sess *Session) []map[string]string {
	t.Helper()
	res, _ := (&ListAgentsTool{sess: sess}).Execute(context.Background(), nil)
	var out []map[string]string
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
		t.Fatalf("list_agents: %v (%s)", err, res.Content)
	}
	return out
}

func TestSubAgent_ResultIsQueuedAndBriefAsksForReport(t *testing.T) {
	s := newTestServer(t)
	client := &reportLLM{report: "found three files"}
	s.llmClient = client
	sess := restrictedSession(s, nil)

	id := spawnSubAgentInSession(s, sess, "default", "find the config files")
	select {
	case r := <-sess.resultQueue:
		if r.agentID != id || r.content != "found three files" || r.isError {
			t.Fatalf("queued result = %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result queued")
	}
	waitForResult(t, sess, id)
	if got := listAgents(t, sess); len(got) != 1 || got[0]["result"] != "" {
		t.Errorf("list_agents repeats a delivered result: %v", got)
	}
	client.mu.Lock()
	brief := client.brief
	client.mu.Unlock()
	if !strings.Contains(brief, "find the config files") || !strings.Contains(brief, "concise report") {
		t.Errorf("child brief = %q", brief)
	}
}

func TestSubAgent_ResultIsKeptWhenQueueIsFull(t *testing.T) {
	s := newTestServer(t)
	s.llmClient = &reportLLM{report: "the answer is 42"}
	sess := restrictedSession(s, nil)
	sess.resultQueue = make(chan subAgentResult) // nobody reading: always full

	id := spawnSubAgentInSession(s, sess, "default", "work it out")
	waitForResult(t, sess, id)

	got := listAgents(t, sess)
	if len(got) != 1 || got[0]["result"] != "the answer is 42" || got[0]["status"] != string(SubAgentStatusCompleted) {
		t.Fatalf("list_agents = %v, want the completed agent with its result", got)
	}
}

func TestSubAgent_LongResultIsPaged(t *testing.T) {
	s := newTestServer(t)
	long := strings.Repeat("x", maxToolResultBytes*2+10)
	s.llmClient = &reportLLM{report: long}
	sess := restrictedSession(s, nil)

	spawnSubAgentInSession(s, sess, "default", "write a lot")
	select {
	case r := <-sess.resultQueue:
		if len(r.content) >= len(long) || !strings.Contains(r.content, "read_tool_result") {
			t.Fatalf("result not paged: %d bytes", len(r.content))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result queued")
	}
	sess.mu.Lock()
	_, ok := sess.perSessionTools["read_tool_result"]
	sess.mu.Unlock()
	if !ok {
		t.Error("read_tool_result was not added for the paged result")
	}
}

func TestSpawnAgent_DoesNotTellModelToPoll(t *testing.T) {
	s := newTestServer(t)
	s.llmClient = &reportLLM{report: "done"}
	sess := restrictedSession(s, nil)
	tool := &SpawnAgentTool{s: s, sess: sess, sendEvent: noopSendEvent}

	res, _ := tool.Execute(context.Background(), json.RawMessage(`{"task":"t"}`))
	if !res.Success || strings.Contains(res.Content, "MUST") || !strings.Contains(res.Content, "added to this conversation") {
		t.Errorf("spawn_agent result = %q", res.Content)
	}
	<-sess.resultQueue
}
