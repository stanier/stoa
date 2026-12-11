package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// sentMeta runs one Execute through a mock transport and returns the _meta the
// server would have received.
func sentMeta(t *testing.T, passUserID bool, ctx context.Context) map[string]interface{} {
	t.Helper()
	tr := newMockTransport()
	client := NewClient(tr)
	client.connected = true
	go client.handleResponses()

	got := make(chan map[string]interface{}, 1)
	go func() {
		var req struct {
			ID     interface{} `json:"id"`
			Params struct {
				Meta map[string]interface{} `json:"_meta"`
			} `json:"params"`
		}
		_ = json.Unmarshal(<-tr.writeChan, &req) // a bad request leaves Meta nil, which the test reports
		got <- req.Params.Meta
		resp, _ := json.Marshal(JSONRPCResponse{JSONRPC: "2.0", ID: req.ID,
			Result: json.RawMessage(`{"content":[{"type":"text","text":"ok"}]}`)})
		tr.readChan <- resp
	}()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	a := NewMCPToolAdapter(client, "agent-memory", ToolDescription{Name: "memory_get"}).WithUserID(passUserID)
	if _, err := a.Execute(ctx, json.RawMessage(`{"key":"k"}`)); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return <-got
}

func TestMCPToolAdapter_SendsUserIDOnlyWhenEnabled(t *testing.T) {
	alice := WithCallerUser(context.Background(), "alice")

	if meta := sentMeta(t, true, alice); meta[MetaUserID] != "alice" {
		t.Errorf("enabled: _meta = %v, want %s=alice", meta, MetaUserID)
	}
	if meta := sentMeta(t, false, alice); meta != nil {
		t.Errorf("disabled: _meta = %v, want none", meta)
	}
	if meta := sentMeta(t, true, context.Background()); meta != nil {
		t.Errorf("enabled with no user: _meta = %v, want none", meta)
	}
}
