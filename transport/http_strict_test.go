package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A mirrored header sent twice is ambiguous: an intermediary may read the other copy than this
// server does. Every one of them is refused, whatever the copies say.
func TestDuplicateMirroredHeadersRejected(t *testing.T) {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"t","arguments":{"region":"a"},%s}}`, validMetaJSON)
	base := func() *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set(ProtocolVersionHeader, "2026-07-28")
		req.Header.Set(MethodHeader, "tools/call")
		req.Header.Set(NameHeader, "t")
		req.Header.Set("Mcp-Param-Region", "a")
		return req
	}
	for _, dup := range []struct{ name, value string }{
		{NameHeader, "other"},
		{"mcp-param-region", "b"},
		{MethodHeader, "tools/call"},
		{ProtocolVersionHeader, "2026-07-28"},
	} {
		t.Run(dup.name, func(t *testing.T) {
			called := false
			tr := newTestTransport(&fakeHandler{fn: func(ctx context.Context, data []byte, w ResponseWriter) {
				called = true
				w.WriteMessage(NewSuccessResponse(json.RawMessage(`1`), map[string]string{"ok": "true"}))
			}})
			req := base()
			req.Header.Add(dup.name, dup.value)
			resp := doRequest(tr, req)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", resp.StatusCode)
			}
			if rerr := decodeError(t, resp); rerr == nil || rerr.Code != HeaderMismatch {
				t.Fatalf("error = %+v, want code %d", rerr, HeaderMismatch)
			}
			if called {
				t.Error("handler invoked for a request with a duplicated header")
			}
		})
	}
}
