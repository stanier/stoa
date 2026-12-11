package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

// callerRecorder is a Server that records which user each tool call was for.
type callerRecorder struct {
	BaseServer
	got []string
}

func (r *callerRecorder) ListTools(ctx context.Context) ([]Tool, error) { return nil, nil }

func (r *callerRecorder) Shutdown(ctx context.Context) error { return nil }

func (r *callerRecorder) CallTool(ctx context.Context, name string, arguments map[string]interface{}) (*CallToolResult, error) {
	r.got = append(r.got, CallerUser(ctx))
	return TextResult("ok"), nil
}

func TestStdioServer_ToolsCallPassesCallerUser(t *testing.T) {
	rec := &callerRecorder{}
	var out bytes.Buffer
	s := &StdioServer{server: rec, writer: bufio.NewWriter(&out)}

	for _, params := range []string{
		`{"name":"t","arguments":{},"_meta":{"stoa/user_id":"alice"}}`,
		`{"name":"t","arguments":{}}`,
		`{"name":"t","arguments":{},"_meta":{"stoa/user_id":42}}`,
	} {
		s.handleToolsCall(context.Background(), &JSONRPCRequest{JSONRPC: "2.0", ID: 1, Method: "tools/call", Params: json.RawMessage(params)})
	}

	want := []string{"alice", "", ""}
	if len(rec.got) != len(want) {
		t.Fatalf("got %d calls, want %d", len(rec.got), len(want))
	}
	for i := range want {
		if rec.got[i] != want[i] {
			t.Errorf("call %d: caller user = %q, want %q", i, rec.got[i], want[i])
		}
	}
}
