package compat

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/spirilis/generic-go-mcp/mcp"
	"github.com/spirilis/generic-go-mcp/transport"
)

// A legacy client never sees the 2026-07-28 tasks extension: not in the handshake, not
// forwarded from what it declares, and a task-capable tool answers it blocking.
func TestLegacyClientsNeverGetTasks(t *testing.T) {
	registry := mcp.NewToolRegistry()
	registry.Register(mcp.Tool{
		Name: "report", InputSchema: json.RawMessage(`{"type":"object"}`),
		Task: &mcp.TaskOptions{}, // promote at once, for any client that declares the extension
	}, func(ctx context.Context, req *mcp.ToolRequest) (mcp.Result, error) {
		return &mcp.ToolCallResult{Content: []mcp.Content{mcp.Text("report ready")}}, nil
	})
	server := mcp.NewServer(registry, mcp.NewResourceRegistry(), &mcp.ServerConfig{
		Name: "test-server", Version: "0.0.1", Tasks: &mcp.TaskConfig{},
		AdvertisedVersions: append([]string{mcp.ProtocolVersion}, LegacyVersions...),
	})
	defer server.Close(context.Background())
	o := New(server, Config{})

	// The client even declares the modern extension id at initialize.
	caps := map[string]interface{}{"extensions": map[string]interface{}{mcp.TasksExtensionID: map[string]interface{}{}}}
	bw := transport.NewBufferedResponseWriter()
	o.HandleMessage(context.Background(), mustMarshal(t, json.RawMessage("1"), "initialize", legacyInitParams("2025-11-25", caps)), bw)
	var initResult legacyInitializeResult
	decodeResult(t, bw.Message(), &initResult)
	if _, offered := initResult.Capabilities.Extensions[mcp.TasksExtensionID]; offered {
		t.Fatalf("legacy initialize offers the tasks extension: %+v", initResult.Capabilities.Extensions)
	}
	ctx := transport.WithRequestInfo(context.Background(),
		&transport.RequestInfo{SessionID: bw.ResponseHeaders()[transport.SessionIDHeader]})

	bw = transport.NewBufferedResponseWriter()
	o.HandleMessage(ctx, mustMarshal(t, json.RawMessage("2"), "tools/call", map[string]interface{}{"name": "report", "arguments": map[string]interface{}{}}), bw)
	var result struct {
		Content []mcp.Content `json:"content"`
		TaskID  string        `json:"taskId"`
	}
	decodeResult(t, bw.Message(), &result)
	if result.TaskID != "" || len(result.Content) != 1 || result.Content[0].Text != "report ready" {
		t.Fatalf("legacy call to a task tool: want a blocking result, got %s", bw.Message())
	}
	assertDowngraded(t, bw.Message())

	bw = transport.NewBufferedResponseWriter()
	o.HandleMessage(ctx, mustMarshal(t, json.RawMessage("3"), "tasks/get", map[string]interface{}{"taskId": "x"}), bw)
	if rerr := decodeError(t, bw.Message()); rerr == nil || rerr.Code != transport.MethodNotFound {
		t.Fatalf("legacy tasks/get: want -32601, got %+v", rerr)
	}
}
