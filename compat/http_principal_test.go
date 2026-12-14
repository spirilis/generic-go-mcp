package compat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/transport"
)

// bearerAuth stands in for auth.AuthService: its middleware admits any bearer token and puts it
// on the context as the principal, as the real middleware puts the signed-in user.
type bearerAuth struct{}

func (bearerAuth) RegisterRoutes(*http.ServeMux)      {}
func (bearerAuth) RegisterAdminRoutes(*http.ServeMux) {}
func (bearerAuth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if tok == "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(asPrincipal(r.Context(), tok)))
	})
}
func (bearerAuth) UserFromContext(ctx context.Context) (string, string, bool) {
	p := principalOf(ctx)
	return p, p, p != ""
}

// Through the real HTTP transport and an auth middleware: the principal recorded at
// initialize is the one every later request on the session presents, so the owner keeps full
// use of its session and anyone else gets 404.
func TestSessionPrincipalThroughHTTPTransport(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{PrincipalFromContext: principalOf})
	tr := transport.NewHTTPTransport(transport.HTTPTransportConfig{
		AuthService:    bearerAuth{},
		LegacySessions: o.LegacySessions(),
	})
	h := tr.Handler(o)

	send := func(ctx context.Context, method, user, session string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		var rd *strings.Reader
		if body != nil {
			rd = strings.NewReader(string(body))
		} else {
			rd = strings.NewReader("")
		}
		req := httptest.NewRequest(method, "/mcp", rd).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+user)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			req.Header.Set(transport.SessionIDHeader, session)
			req.Header.Set(transport.ProtocolVersionHeader, "2025-11-25")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	bg := context.Background()

	rec := send(bg, http.MethodPost, "alice", "", mustMarshal(t, json.RawMessage("1"), "initialize",
		legacyInitParams("2025-11-25", map[string]interface{}{})))
	sid := rec.Header().Get(transport.SessionIDHeader)
	if rec.Code != http.StatusOK || sid == "" {
		t.Fatalf("initialize: status %d, session %q, body %s", rec.Code, sid, rec.Body)
	}

	list := mustMarshal(t, json.RawMessage("2"), "tools/list", map[string]interface{}{})
	if rec := send(bg, http.MethodPost, "alice", sid, list); rec.Code != http.StatusOK {
		t.Errorf("owner POST: status %d %s, want 200", rec.Code, rec.Body)
	}
	if rec := send(bg, http.MethodPost, "bob", sid, list); rec.Code != http.StatusNotFound {
		t.Errorf("other user POST: status %d, want 404", rec.Code)
	}
	// Bounded, so a regression that lets bob stream fails here instead of hanging the suite.
	bobCtx, bobCancel := context.WithTimeout(bg, 200*time.Millisecond)
	rec = send(bobCtx, http.MethodGet, "bob", sid, nil)
	bobCancel()
	if rec.Code != http.StatusNotFound {
		t.Errorf("other user GET: status %d, want 404", rec.Code)
	}

	// The owner's GET stream opens; end it by cancelling the request.
	ctx, cancel := context.WithTimeout(bg, 200*time.Millisecond)
	rec = send(ctx, http.MethodGet, "alice", sid, nil)
	cancel()
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Errorf("owner GET: status %d, Content-Type %q, want an SSE stream", rec.Code, rec.Header().Get("Content-Type"))
	}

	if rec := send(bg, http.MethodDelete, "bob", sid, nil); rec.Code != http.StatusNotFound {
		t.Errorf("other user DELETE: status %d, want 404", rec.Code)
	}
	if rec := send(bg, http.MethodDelete, "alice", sid, nil); rec.Code != http.StatusNoContent {
		t.Errorf("owner DELETE: status %d, want 204", rec.Code)
	}
}
