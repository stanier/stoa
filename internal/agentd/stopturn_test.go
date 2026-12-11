package agentd

import (
	"context"
	"testing"
	"time"

	"github.com/stanier/stoa/internal/agentproto"
	"github.com/stanier/stoa/internal/chat"
	"github.com/stanier/stoa/internal/llm"
)

// hangingLLM streams one chunk, then blocks until the request is cancelled,
// the way a real streaming client does.
type hangingLLM struct {
	started chan struct{}
}

func (c *hangingLLM) SendMessage(context.Context, []chat.Message, []llm.Tool) (string, error) {
	return "", nil
}
func (c *hangingLLM) StreamMessage(ctx context.Context, _ []chat.Message, _ []llm.Tool) (<-chan llm.StreamChunk, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ch := make(chan llm.StreamChunk, 2)
	go func() {
		defer close(ch)
		ch <- llm.StreamChunk{Content: "partial"}
		select {
		case c.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		ch <- llm.StreamChunk{Error: ctx.Err()}
	}()
	return ch, nil
}
func (c *hangingLLM) ListModels(context.Context) ([]string, error)           { return nil, nil }
func (c *hangingLLM) ListModelInfo(context.Context) ([]llm.ModelInfo, error) { return nil, nil }

func TestStopTurn_EndsRunningTurnWithoutError(t *testing.T) {
	s := newTestServer(t)
	client := &hangingLLM{started: make(chan struct{}, 1)}
	s.llmClient = client
	sess := restrictedSession(s, nil)

	if sess.stopTurn() {
		t.Fatal("stopTurn reported a turn when none was running")
	}

	done := make(chan error, 1)
	go func() {
		_, _, _, _, err := handleMessage(s, sess, "write a long essay", nil, func(agentproto.Event) {})
		done <- err
	}()

	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("turn never reached the model")
	}
	if !sess.stopTurn() {
		t.Fatal("stopTurn found no running turn")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("stopped turn returned error %v, want none", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("turn kept running after stopTurn")
	}
	if sess.stopTurn() {
		t.Error("stopTurn still sees a turn after it ended")
	}
}

func TestStopTurn_RealErrorsStillReported(t *testing.T) {
	s := newTestServer(t)
	s.llmClient = &hangingLLM{started: make(chan struct{}, 1)}
	sess := restrictedSession(s, nil)

	// A turn that times out on its own, not stopped by the user, keeps its error.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx, endTurn := sess.startTurn(ctx)
	defer endTurn()
	if _, _, _, _, err := runAgenticLoop(ctx, s, sess, func(agentproto.Event) {}); err == nil {
		t.Fatal("expected an error from a cancelled context")
	}
	if stoppedByUser(ctx) {
		t.Error("a context cancelled elsewhere counted as stopped by the user")
	}
}
