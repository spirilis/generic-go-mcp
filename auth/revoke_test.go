package auth

import (
	"context"
	"encoding/json"
	"errors"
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

type failingDeleteAccessStore struct {
	Storage
	failDeleteAccess bool
	failGetPrev      bool
}

func (f *failingDeleteAccessStore) DeleteAccessToken(ctx context.Context, token string) error {
	if f.failDeleteAccess {
		return errors.New("transient access delete error")
	}
	return f.Storage.DeleteAccessToken(ctx, token)
}

func (f *failingDeleteAccessStore) GetRefreshToken(ctx context.Context, token string) (*RefreshToken, error) {
	if f.failGetPrev && strings.HasPrefix(token, "rotated:") {
		return nil, errors.New("transient prev lookup error")
	}
	return f.Storage.GetRefreshToken(ctx, token)
}

func rotateRefresh(t *testing.T, svc *AuthService, client *RegisteredClient, refresh string) (string, string) {
	t.Helper()
	rec := postToken(svc, refreshForm(client, refresh))
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh: %d %s", rec.Code, rec.Body)
	}
	next := decodeTokens(t, rec.Body.Bytes())
	return next.AccessToken, next.RefreshToken
}

// If a store outage interrupts revocation mid-way, /revoke answers 503 and keeps the entry
// point intact so the client's retry finishes revoking the linked access/refresh tokens.
func TestRevokeRetryAfterTransientStoreError(t *testing.T) {
	t.Run("live_refresh_delete_access_fails", func(t *testing.T) {
		svc, client := newTestAuthService(t)
		testUser(t, svc)
		_, access1, refresh1 := codeGrant(t, svc, client)
		access2, refresh2 := rotateRefresh(t, svc, client, refresh1)

		flaky := &failingDeleteAccessStore{Storage: svc.storage, failDeleteAccess: true}
		svc.storage = flaky

		if rec := postRevoke(svc, revokeForm(client, refresh2, "refresh_token")); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("first revoke during outage: %d %s, want 503", rec.Code, rec.Body)
		}

		// Store recovers; retry must revoke both access tokens and the refresh token.
		flaky.failDeleteAccess = false
		if rec := postRevoke(svc, revokeForm(client, refresh2, "refresh_token")); rec.Code != http.StatusOK {
			t.Fatalf("retry revoke after recovery: %d %s, want 200", rec.Code, rec.Body)
		}
		for name, tok := range map[string]string{"access1": access1, "access2": access2} {
			if rec, _ := serveAuthed(t, svc, tok); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s survived retry revocation: %d", name, rec.Code)
			}
		}
	})

	t.Run("live_refresh_prev_lookup_fails", func(t *testing.T) {
		svc, client := newTestAuthService(t)
		testUser(t, svc)
		_, access1, refresh1 := codeGrant(t, svc, client)
		_, refresh2 := rotateRefresh(t, svc, client, refresh1)

		flaky := &failingDeleteAccessStore{Storage: svc.storage, failGetPrev: true}
		svc.storage = flaky

		if rec := postRevoke(svc, revokeForm(client, refresh2, "refresh_token")); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("revoke with prev lookup outage: %d %s, want 503", rec.Code, rec.Body)
		}
		flaky.failGetPrev = false
		if rec := postRevoke(svc, revokeForm(client, refresh2, "refresh_token")); rec.Code != http.StatusOK {
			t.Fatalf("retry revoke after prev lookup recovery: %d %s, want 200", rec.Code, rec.Body)
		}
		if rec, _ := serveAuthed(t, svc, access1); rec.Code != http.StatusUnauthorized {
			t.Errorf("prev access token survived retry revocation: %d", rec.Code)
		}
	})

	t.Run("tombstone_revoke_fails_mid_chain", func(t *testing.T) {
		svc, client := newTestAuthService(t)
		testUser(t, svc)
		_, _, refresh1 := codeGrant(t, svc, client)
		access2, refresh2 := rotateRefresh(t, svc, client, refresh1)

		flaky := &failingDeleteAccessStore{Storage: svc.storage, failDeleteAccess: true}
		svc.storage = flaky

		if rec := postRevoke(svc, revokeForm(client, refresh1, "refresh_token")); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("tombstone revoke during outage: %d %s, want 503", rec.Code, rec.Body)
		}
		flaky.failDeleteAccess = false
		if rec := postRevoke(svc, revokeForm(client, refresh1, "refresh_token")); rec.Code != http.StatusOK {
			t.Fatalf("tombstone retry revoke: %d %s, want 200", rec.Code, rec.Body)
		}
		if rec, _ := serveAuthed(t, svc, access2); rec.Code != http.StatusUnauthorized {
			t.Errorf("successor access token survived tombstone retry revocation: %d", rec.Code)
		}
		if rec := postToken(svc, refreshForm(client, refresh2)); rec.Code != http.StatusBadRequest {
			t.Errorf("successor refresh token survived tombstone retry revocation: %d", rec.Code)
		}
	})
}
