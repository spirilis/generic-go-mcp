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

// The tasks extension: tasks/get, tasks/update and tasks/cancel carry Mcp-Name equal to
// params.taskId.
func TestTasksMcpNameIsTheTaskID(t *testing.T) {
	for _, method := range []string{"tasks/get", "tasks/update", "tasks/cancel"} {
		for _, tc := range []struct {
			name   string
			header string // "" = omit
			want   int
		}{
			{"matching", "task-123", http.StatusOK},
			{"missing", "", http.StatusBadRequest},
			{"other id", "task-999", http.StatusBadRequest},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				called := false
				tr := newTestTransport(&fakeHandler{fn: func(ctx context.Context, data []byte, w ResponseWriter) {
					called = true
					w.WriteMessage(NewSuccessResponse(json.RawMessage(`1`), map[string]string{"resultType": "complete"}))
				}})
				body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{"taskId":"task-123",%s}}`, method, validMetaJSON)
				req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
				req.Header.Set(ProtocolVersionHeader, "2026-07-28")
				req.Header.Set(MethodHeader, method)
				if tc.header != "" {
					req.Header.Set(NameHeader, tc.header)
				}
				resp := doRequest(tr, req)
				if resp.StatusCode != tc.want {
					t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
				}
				if tc.want != http.StatusOK {
					rerr := decodeError(t, resp)
					if rerr == nil || rerr.Code != HeaderMismatch {
						t.Fatalf("error = %+v, want %d", rerr, HeaderMismatch)
					}
					// A task id is a bearer token, and this message is logged.
					if strings.Contains(rerr.Message, "task-") {
						t.Errorf("the error names a task id: %q", rerr.Message)
					}
					if called {
						t.Error("handler ran despite a bad Mcp-Name")
					}
				}
			})
		}
	}
}
