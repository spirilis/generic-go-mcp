package auth

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func postRevoke(svc *AuthService, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/revoke", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	svc.handleRevoke(rec, req)
	return rec
}

func revokeForm(client *RegisteredClient, token, hint string) url.Values {
	f := url.Values{"token": {token}, "client_id": {client.ClientID}, "client_secret": {"s3cret"}}
	if hint != "" {
		f.Set("token_type_hint", hint)
	}
	return f
}

// Revoking a refresh token signs the client out: neither it nor the access token issued with
// it works afterwards.
func TestRevokeRefreshTokenEndsTheSignIn(t *testing.T) {
	storeKinds(t, func(t *testing.T, svc *AuthService, client *RegisteredClient) {
		_, access, refresh := codeGrant(t, svc, client)
		if rec := postRevoke(svc, revokeForm(client, refresh, "refresh_token")); rec.Code != http.StatusOK {
			t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
		}
		if rec, _ := serveAuthed(t, svc, access); rec.Code != http.StatusUnauthorized {
			t.Errorf("the access token works after its refresh token was revoked: %d", rec.Code)
		}
		if rec := postToken(svc, refreshForm(client, refresh)); rec.Code != http.StatusBadRequest {
			t.Errorf("a revoked refresh token was accepted: %d", rec.Code)
		}
	})
}

// After a rotation, revoking the current refresh token also ends the access token issued with
// the previous one.
func TestRevokeAfterRotation(t *testing.T) {
	svc, client := newTestAuthService(t)
	testUser(t, svc)
	_, firstAccess, first := codeGrant(t, svc, client)
	rec := postToken(svc, refreshForm(client, first))
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	next := decodeTokens(t, rec.Body.Bytes())
	if rec := postRevoke(svc, revokeForm(client, next.RefreshToken, "")); rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body)
	}
	for name, tok := range map[string]string{"first access token": firstAccess, "current access token": next.AccessToken} {
		if rec, _ := serveAuthed(t, svc, tok); rec.Code != http.StatusUnauthorized {
			t.Errorf("the %s works after revocation: %d", name, rec.Code)
		}
	}
}

// Revoking an access token ends only that token.
func TestRevokeAccessToken(t *testing.T) {
	svc, client := newTestAuthService(t)
	testUser(t, svc)
	_, access, refresh := codeGrant(t, svc, client)
	for _, hint := range []string{"access_token", ""} {
		if rec := postRevoke(svc, revokeForm(client, access, hint)); rec.Code != http.StatusOK {
			t.Fatalf("revoke (hint %q): %d %s", hint, rec.Code, rec.Body)
		}
	}
	if rec, _ := serveAuthed(t, svc, access); rec.Code != http.StatusUnauthorized {
		t.Errorf("a revoked access token works: %d", rec.Code)
	}
	if rec := postToken(svc, refreshForm(client, refresh)); rec.Code != http.StatusOK {
		t.Errorf("revoking the access token also ended the refresh token: %d %s", rec.Code, rec.Body)
	}
}

// An unknown token is answered 200 (RFC 7009 §2.2); a token of another client is refused and
// survives; an unauthenticated client is refused.
func TestRevokeRefusals(t *testing.T) {
	svc, client := newTestAuthService(t)
	testUser(t, svc)
	_, access, _ := codeGrant(t, svc, client)

	if rec := postRevoke(svc, revokeForm(client, "never-issued", "")); rec.Code != http.StatusOK {
		t.Errorf("an unknown token: %d %s, want 200", rec.Code, rec.Body)
	}

	other := *client
	other.ClientID = "client-2"
	if err := svc.storage.StoreClient(t.Context(), &other); err != nil {
		t.Fatal(err)
	}
	rec := postRevoke(svc, revokeForm(&other, access, ""))
	var oe OAuthError
	_ = json.Unmarshal(rec.Body.Bytes(), &oe)
	if rec.Code != http.StatusBadRequest || oe.Error != "unauthorized_client" {
		t.Errorf("another client's token: %d %s, want 400 unauthorized_client", rec.Code, rec.Body)
	}
	if rec, _ := serveAuthed(t, svc, access); rec.Code != http.StatusOK {
		t.Errorf("another client revoked this client's token: %d", rec.Code)
	}

	bad := revokeForm(client, access, "")
	bad.Set("client_secret", "wrong")
	if rec := postRevoke(svc, bad); rec.Code == http.StatusOK {
		t.Errorf("a wrong client secret was accepted")
	}
}

// The metadata advertises the endpoint.
func TestMetadataAdvertisesRevocation(t *testing.T) {
	svc, _ := newTestAuthService(t)
	rec := httptest.NewRecorder()
	svc.handleAuthServerMetadata(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	var md AuthorizationServerMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &md); err != nil {
		t.Fatal(err)
	}
	if md.RevocationEndpoint != "https://mcp.example.com/revoke" {
		t.Errorf("revocation_endpoint = %q", md.RevocationEndpoint)
	}
}
