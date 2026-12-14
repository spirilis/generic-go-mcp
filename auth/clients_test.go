package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/spirilis/generic-go-mcp/config"
)

// With registration switched off, /register is not served and the metadata names no
// registration endpoint; a configured client still signs in.
func TestRegistrationCanBeSwitchedOff(t *testing.T) {
	off := false
	svc := newConsentTestService(t, func(c *config.AuthConfig) { c.Registration.Enabled = &off })
	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(`{"redirect_uris":["https://a.example/cb"]}`)))
	if rec.Code != http.StatusNotFound {
		t.Errorf("/register with registration off: %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	var md map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &md); err != nil {
		t.Fatal(err)
	}
	if _, ok := md["registration_endpoint"]; ok {
		t.Errorf("the metadata names a registration_endpoint with registration off")
	}

	// Unset means on.
	on := newConsentTestService(t, nil)
	rec = httptest.NewRecorder()
	on.handleAuthServerMetadata(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if !strings.Contains(rec.Body.String(), `"registration_endpoint"`) {
		t.Errorf("registration is off by default: %s", rec.Body)
	}
}

// With allowed clients set, any other client is refused at /authorize and /token, and its
// tokens at the protected endpoints; an allowed client's tokens carry its ID on the principal.
func TestAllowedClients(t *testing.T) {
	for _, how := range []string{"config", "option"} {
		t.Run(how, func(t *testing.T) {
			svc, client := newTestAuthService(t)
			testUser(t, svc)
			_, otherAccess, otherRefresh := codeGrant(t, svc, client) // issued before the restriction

			if how == "config" {
				svc.config.Access = &config.AccessConfig{AllowedClients: []string{"ui"}}
				svc.allowedClients = map[string]bool{"ui": true}
			} else {
				svc.allowedClients = map[string]bool{"ui": true}
			}

			if rec, _ := serveAuthed(t, svc, otherAccess); rec.Code != http.StatusForbidden {
				t.Errorf("another client's access token: %d, want 403", rec.Code)
			}
			if rec := postToken(svc, refreshForm(client, otherRefresh)); rec.Code != http.StatusBadRequest ||
				!strings.Contains(rec.Body.String(), "unauthorized_client") {
				t.Errorf("another client's refresh: %d %s, want 400 unauthorized_client", rec.Code, rec.Body)
			}
			rec := authorizeGET(t, svc, url.Values{"client_id": {client.ClientID}, "redirect_uri": {client.RedirectURIs[0]},
				"response_type": {"code"}, "code_challenge": {strings.Repeat("a", 43)}, "code_challenge_method": {"S256"}})
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unauthorized_client") {
				t.Errorf("/authorize for another client: %d %s", rec.Code, rec.Body)
			}

			ui := *client
			ui.ClientID = "ui"
			if err := svc.storage.StoreClient(t.Context(), &ui); err != nil {
				t.Fatal(err)
			}
			_, access, _ := codeGrant(t, svc, &ui)
			rec, p := serveAuthed(t, svc, access)
			if rec.Code != http.StatusOK || p == nil || p.ClientID != "ui" {
				t.Errorf("the allowed client's token: %d, principal %+v", rec.Code, p)
			}
		})
	}
}

// NewAuthService reads both sources.
func TestAllowedClientsFromConfigAndOption(t *testing.T) {
	svc, err := NewAuthService(&config.AuthConfig{
		Enabled: true, Issuer: "https://mcp.example.com",
		Storage: config.StorageConfig{DBPath: t.TempDir() + "/auth.db"},
		Access:  &config.AccessConfig{Rules: []config.AccessRule{{Provider: "github", Anyone: true}}, AllowedClients: []string{"a"}},
		GitHub:  config.GitHubConfig{ClientID: "id", ClientSecret: "secret"},
	}, WithAllowedClients("b"))
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	for id, want := range map[string]bool{"a": true, "b": true, "c": false} {
		if got := svc.clientAllowed(id); got != want {
			t.Errorf("clientAllowed(%q) = %v, want %v", id, got, want)
		}
	}
}

// A plain-http redirect URI is accepted only for this machine: a code sent over http to any
// other host crosses a network in the clear.
func TestRegistrationRefusesHTTPExceptLoopback(t *testing.T) {
	svc := newConsentTestService(t, nil)
	for _, uri := range []string{"http://192.168.1.5/cb", "http://app.example.com/cb", "http://localhost.evil.example/cb", "http://10.0.0.1:8080/cb"} {
		if rec := registerRaw(t, svc, "c", uri); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", uri, rec.Code)
		}
	}
	for _, uri := range []string{"http://localhost:33418/callback", "http://127.0.0.1/cb", "http://127.1.2.3:9/cb", "http://[::1]:8080/cb", "https://app.example.com/cb"} {
		rec := registerRaw(t, svc, "c", uri)
		if rec.Code != http.StatusCreated {
			t.Errorf("%s: %d %s, want 201", uri, rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("%s: Cache-Control = %q, want no-store", uri, cc)
		}
	}
	for _, uri := range []string{"https://:8080/cb", "https://user:pass@app.example.com/cb"} {
		if rec := registerRaw(t, svc, "c", uri); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", uri, rec.Code)
		}
	}
}

func TestAllowedClientsRejectsEmptyEntries(t *testing.T) {
	for _, bad := range []string{"", "  ", " ui "} {
		svc, err := NewAuthService(&config.AuthConfig{
			Enabled: true, Issuer: "https://mcp.example.com",
			Storage: config.StorageConfig{DBPath: t.TempDir() + "/auth.db"},
			Access:  &config.AccessConfig{Rules: []config.AccessRule{{Provider: "github", Anyone: true}}, AllowedClients: []string{bad}},
			GitHub:  config.GitHubConfig{ClientID: "id", ClientSecret: "secret"},
		})
		if err == nil {
			svc.Close()
			t.Errorf("allowedClients entry %q: expected startup error", bad)
		}
	}
}
