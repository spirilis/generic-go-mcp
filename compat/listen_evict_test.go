package compat

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/mcp"
	"github.com/spirilis/generic-go-mcp/transport"
)

// A legacy stream closed to make room under the listen caps must not be sent the modern
// closing response: it would reach the client as a result for its own request id 1.
func TestEvictedLegacyStreamGetsNoModernResponse(t *testing.T) {
	server := mcp.NewServer(mcp.NewToolRegistry(), mcp.NewResourceRegistry(), &mcp.ServerConfig{
		AdvertisedVersions: append([]string{mcp.ProtocolVersion}, LegacyVersions...),
	})
	o := New(server, Config{})
	info := transport.RequestInfoFromContext(legacySessionContext(t, o))
	w := transport.NewBufferedResponseWriter()
	go func() { _ = o.LegacySessions().StreamNotifications(context.Background(), info.SessionID, w) }()
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := 0; i < 1024; i++ {
		body, _ := json.Marshal(map[string]interface{}{"jsonrpc": "2.0", "id": i + 10, "method": "subscriptions/listen",
			"params": map[string]interface{}{"_meta": map[string]interface{}{"io.modelcontextprotocol/protocolVersion": mcp.ProtocolVersion, "io.modelcontextprotocol/clientCapabilities": map[string]interface{}{}},
				"notifications": map[string]interface{}{"toolsListChanged": true}}})
		go server.HandleMessage(ctx, body, transport.NewBufferedResponseWriter())
	}
	deadline := time.Now().Add(3 * time.Second)
	for w.Message() == nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if w.Message() != nil {
		t.Errorf("legacy stream was sent a modern response: %s", w.Message())
	}
}
