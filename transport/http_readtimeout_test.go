package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestLongBlockingCallOutlivesReadTimeout: a blocking tools/call that runs longer than the
// server's ReadTimeout keeps its request context. Clients without the tasks extension only
// have the blocking call, so this matters for every long tool under Start (ReadTimeout 30s).
// It holds because handlePost reads the whole body before dispatching, and net/http clears
// the read deadline when its background read starts at the end of the body; were the body
// read lazily, an expired deadline would cancel the context. This test guards that ordering.
func TestLongBlockingCallOutlivesReadTimeout(t *testing.T) {
	const readTimeout = 200 * time.Millisecond
	ctxErr := make(chan error, 1)
	tr := NewHTTPTransport(HTTPTransportConfig{})
	tr.handler = &fakeHandler{fn: func(ctx context.Context, data []byte, w ResponseWriter) {
		select {
		case <-ctx.Done():
			ctxErr <- ctx.Err()
			return
		case <-time.After(4 * readTimeout):
			ctxErr <- nil
		}
		w.WriteMessage(NewSuccessResponse(json.RawMessage(`1`), map[string]string{"resultType": "complete"}))
	}}
	srv := httptest.NewUnstartedServer(tr.buildMux())
	srv.Config.ReadHeaderTimeout = readTimeout
	srv.Config.ReadTimeout = readTimeout // as Start sets it, shortened
	srv.Start()
	defer srv.Close()

	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{%s}}`, validMetaJSON)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(ProtocolVersionHeader, "2026-07-28")
	req.Header.Set(MethodHeader, "tools/list")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	resp.Body.Close()
	if err := <-ctxErr; err != nil {
		t.Fatalf("request context ended after the read deadline: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}
