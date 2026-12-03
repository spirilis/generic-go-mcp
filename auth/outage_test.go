package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

var errStoreDown = errors.New("connection refused")

// outageStore fails the reads named in down, as a database that is restarting would.
type outageStore struct {
	Storage
	down map[string]bool
}

func (s *outageStore) fail(method string) error {
	if s.down[method] {
		return errStoreDown
	}
	return nil
}

func (s *outageStore) GetAccessToken(ctx context.Context, token string) (*AccessToken, error) {
	if err := s.fail("GetAccessToken"); err != nil {
		return nil, err
	}
	return s.Storage.GetAccessToken(ctx, token)
}

func (s *outageStore) GetRefreshToken(ctx context.Context, token string) (*RefreshToken, error) {
	if err := s.fail("GetRefreshToken"); err != nil {
		return nil, err
	}
	return s.Storage.GetRefreshToken(ctx, token)
}

func (s *outageStore) GetAuthCode(ctx context.Context, code string) (*AuthorizationCode, error) {
	if err := s.fail("GetAuthCode"); err != nil {
		return nil, err
	}
	return s.Storage.GetAuthCode(ctx, code)
}

func (s *outageStore) GetClient(ctx context.Context, clientID string) (*RegisteredClient, error) {
	if err := s.fail("GetClient"); err != nil {
		return nil, err
	}
	return s.Storage.GetClient(ctx, clientID)
}

func (s *outageStore) GetUser(ctx context.Context, userID string) (*User, error) {
	if err := s.fail("GetUser"); err != nil {
		return nil, err
	}
	return s.Storage.GetUser(ctx, userID)
}

// withOutage puts an outageStore in front of the service's store, where both the handlers and
// the token service read it.
func withOutage(svc *AuthService) *outageStore {
	o := &outageStore{Storage: svc.storage, down: map[string]bool{}}
	svc.storage = o
	svc.tokenService = NewTokenService(svc.config.Issuer, o)
	return o
}

func postToken(svc *AuthService, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	svc.handleToken(rec, req)
	return rec
}

func wantUnavailable(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "temporarily_unavailable") {
		t.Errorf("%s: got %d %s, want 503 temporarily_unavailable", what, rec.Code, rec.Body)
	}
	if rec.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("%s: a 503 must not ask the client to sign in: WWW-Authenticate %q", what, rec.Header().Get("WWW-Authenticate"))
	}
}

// A store that cannot answer is a 503 at /mcp, not a 401: a 401 would send the client off to
// refresh or sign in again over a database restart.
func TestMiddlewareStoreOutage(t *testing.T) {
	svc, _ := newTestAuthService(t)
	testUser(t, svc)
	token := tokenFor(t, svc, "user-1")
	o := withOutage(svc)

	for _, method := range []string{"GetAccessToken", "GetUser"} {
		o.down = map[string]bool{method: true}
		rec, seen := serveAuthed(t, svc, token)
		wantUnavailable(t, method+" down", rec)
		if seen != nil {
			t.Errorf("%s down: the request reached the handler", method)
		}
	}

	o.down = map[string]bool{}
	if rec, _ := serveAuthed(t, svc, token); rec.Code != http.StatusOK {
		t.Fatalf("after recovery: %d %s", rec.Code, rec.Body)
	}
	if rec, _ := serveAuthed(t, svc, "no-such-token"); rec.Code != http.StatusUnauthorized {
		t.Errorf("unknown token: %d, want 401", rec.Code)
	}
	expired := &AccessToken{Token: "expired", UserID: "user-1", ClientID: "client-1", ExpiresAt: time.Now().Add(-time.Minute)}
	if err := svc.storage.StoreAccessToken(context.Background(), expired); err != nil {
		t.Fatal(err)
	}
	if rec, _ := serveAuthed(t, svc, "expired"); rec.Code != http.StatusUnauthorized {
		t.Errorf("expired token: %d, want 401", rec.Code)
	}
}

// A refresh during an outage is temporarily_unavailable (503), whichever read fails, and the
// refresh token still works once the store is back.
func TestRefreshGrantStoreOutage(t *testing.T) {
	svc, client := newTestAuthService(t)
	testUser(t, svc)
	rt, err := svc.tokenService.GenerateRefreshToken("user-1", client.ClientID, "mcp", "")
	if err != nil {
		t.Fatal(err)
	}
	o := withOutage(svc)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt.Token},
		"client_id": {client.ClientID}, "client_secret": {"s3cret"}}

	for _, method := range []string{"GetClient", "GetRefreshToken", "GetUser"} {
		o.down = map[string]bool{method: true}
		wantUnavailable(t, method+" down", postToken(svc, form))
	}

	o.down = map[string]bool{}
	if rec := postToken(svc, form); rec.Code != http.StatusOK {
		t.Fatalf("the refresh token did not survive the outage: %d %s", rec.Code, rec.Body)
	}
	// Gone is still gone: the token was rotated away by the refresh above.
	if rec := postToken(svc, form); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_grant") {
		t.Errorf("a used refresh token: %d %s, want 400 invalid_grant", rec.Code, rec.Body)
	}
}

// An authorization code is not consumed by an exchange the store could not serve.
func TestAuthCodeGrantStoreOutage(t *testing.T) {
	svc, client := newTestAuthService(t)
	testUser(t, svc)
	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	redirect := client.RedirectURIs[0]
	code, err := svc.tokenService.GenerateAuthorizationCode(client.ClientID, redirect, "mcp", challenge, PKCEMethodS256, "", "user-1")
	if err != nil {
		t.Fatal(err)
	}
	o := withOutage(svc)
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code.Code}, "redirect_uri": {redirect},
		"client_id": {client.ClientID}, "client_secret": {"s3cret"}, "code_verifier": {verifier}}

	for _, method := range []string{"GetClient", "GetAuthCode"} {
		o.down = map[string]bool{method: true}
		wantUnavailable(t, method+" down", postToken(svc, form))
	}

	o.down = map[string]bool{}
	if rec := postToken(svc, form); rec.Code != http.StatusOK {
		t.Fatalf("the code did not survive the outage: %d %s", rec.Code, rec.Body)
	}
	if rec := postToken(svc, form); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_grant") {
		t.Errorf("a used code: %d %s, want 400 invalid_grant", rec.Code, rec.Body)
	}
}
