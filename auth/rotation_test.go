package auth

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// hiddenTaker wraps a store so the service cannot see that it implements TokenTaker, which
// leaves it the read-then-delete fallback.
type hiddenTaker struct{ Storage }

// slowReads wraps a store so every read of a code or refresh token lingers before it returns,
// which makes the window between a read and a delete wide: concurrent read-then-delete
// redemptions then all read the record, and only an atomic take keeps one winner. It forwards
// TokenTaker.
type slowReads struct {
	Storage
	taker TokenTaker
}

func (s slowReads) GetAuthCode(ctx context.Context, code string) (*AuthorizationCode, error) {
	rec, err := s.Storage.GetAuthCode(ctx, code)
	time.Sleep(30 * time.Millisecond)
	return rec, err
}

func (s slowReads) GetRefreshToken(ctx context.Context, token string) (*RefreshToken, error) {
	rec, err := s.Storage.GetRefreshToken(ctx, token)
	time.Sleep(30 * time.Millisecond)
	return rec, err
}

func (s slowReads) TakeAuthCode(ctx context.Context, code string) (*AuthorizationCode, error) {
	return s.taker.TakeAuthCode(ctx, code)
}

func (s slowReads) TakeRefreshToken(ctx context.Context, token string) (*RefreshToken, error) {
	return s.taker.TakeRefreshToken(ctx, token)
}

// storeKinds runs fn against a service on BoltStorage and one on FileStorage.
func storeKinds(t *testing.T, fn func(t *testing.T, svc *AuthService, client *RegisteredClient)) {
	t.Run("bolt", func(t *testing.T) {
		svc, client := newTestAuthService(t)
		testUser(t, svc)
		fn(t, svc, client)
	})
	t.Run("file", func(t *testing.T) {
		svc, client, _ := fileStoreService(t)
		fn(t, svc, client)
	})
}

// slowStore puts slowReads in front of svc's store.
func slowStore(svc *AuthService) {
	svc.storage = slowReads{Storage: svc.storage, taker: svc.storage.(TokenTaker)}
	svc.tokenService.storage = svc.storage
}

func refreshForm(client *RegisteredClient, refresh string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"client_id": {client.ClientID}, "client_secret": {"s3cret"}}
}

// Of several concurrent refreshes with one token, exactly one gets new tokens, whether they
// run in one process or at replicas sharing the store.
func TestConcurrentRefreshRotatesOnce(t *testing.T) {
	storeKinds(t, func(t *testing.T, svc *AuthService, client *RegisteredClient) {
		_, _, refresh := codeGrant(t, svc, client)
		slowStore(svc)
		var ok atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if rec := postToken(svc, refreshForm(client, refresh)); rec.Code == http.StatusOK {
					ok.Add(1)
				}
			}()
		}
		wg.Wait()
		if n := ok.Load(); n != 1 {
			t.Errorf("%d concurrent refreshes with one token succeeded, want exactly 1", n)
		}
	})
}

// Of several concurrent redemptions of one code, exactly one gets tokens.
func TestConcurrentCodeRedemptionOnce(t *testing.T) {
	storeKinds(t, func(t *testing.T, svc *AuthService, client *RegisteredClient) {
		verifier, challenge := pkcePair()
		c, err := svc.tokenService.GenerateAuthorizationCode(client.ClientID, client.RedirectURIs[0], "mcp", challenge, PKCEMethodS256, "", "user-1")
		if err != nil {
			t.Fatal(err)
		}
		form := url.Values{"grant_type": {"authorization_code"}, "code": {c.Code}, "redirect_uri": {client.RedirectURIs[0]},
			"client_id": {client.ClientID}, "client_secret": {"s3cret"}, "code_verifier": {verifier}}
		slowStore(svc)
		var ok atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if rec := postToken(svc, form); rec.Code == http.StatusOK {
					ok.Add(1)
				}
			}()
		}
		wg.Wait()
		if n := ok.Load(); n != 1 {
			t.Errorf("%d concurrent redemptions of one code succeeded, want exactly 1", n)
		}
	})
}

// Without TokenTaker the service falls back to read-then-delete, and a token still rotates.
func TestRefreshWithoutTokenTaker(t *testing.T) {
	svc, client := newTestAuthService(t)
	testUser(t, svc)
	svc.storage = hiddenTaker{svc.storage}
	svc.tokenService.storage = svc.storage
	_, _, refresh := codeGrant(t, svc, client)
	rec := postToken(svc, refreshForm(client, refresh))
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh: %d %s", rec.Code, rec.Body)
	}
	if rec := postToken(svc, refreshForm(client, refresh)); rec.Code != http.StatusBadRequest {
		t.Errorf("the rotated token worked again: %d", rec.Code)
	}
}

// offsetClock lets a test move the service's clock forward.
func offsetClock(svc *AuthService) *atomic.Int64 {
	var off atomic.Int64
	svc.clock = func() time.Time { return time.Now().Add(time.Duration(off.Load())) }
	return &off
}

// A rotated refresh token presented again within the grace period is refused, and the sign-in
// it belongs to keeps working: a client retrying after a lost response, or two processes
// sharing one credential, must not sign the user out.
func TestReplayWithinGraceRevokesNothing(t *testing.T) {
	storeKinds(t, func(t *testing.T, svc *AuthService, client *RegisteredClient) {
		off := offsetClock(svc)
		_, _, old := codeGrant(t, svc, client)
		rec := postToken(svc, refreshForm(client, old))
		if rec.Code != http.StatusOK {
			t.Fatalf("refresh: %d %s", rec.Code, rec.Body)
		}
		next := decodeTokens(t, rec.Body.Bytes())

		off.Store(int64(30 * time.Second))
		if rec := postToken(svc, refreshForm(client, old)); rec.Code != http.StatusBadRequest {
			t.Fatalf("a replay within the grace period: %d %s, want 400", rec.Code, rec.Body)
		}
		if rec, _ := serveAuthed(t, svc, next.AccessToken); rec.Code != http.StatusOK {
			t.Errorf("the current access token stopped working after a replay within the grace period: %d", rec.Code)
		}
		if rec := postToken(svc, refreshForm(client, next.RefreshToken)); rec.Code != http.StatusOK {
			t.Errorf("the current refresh token stopped working after a replay within the grace period: %d %s", rec.Code, rec.Body)
		}
	})
}

// A rotated refresh token presented again after the grace period revokes its sign-in: the
// tokens issued from it stop working.
func TestReplayAfterGraceRevokesTheSignIn(t *testing.T) {
	storeKinds(t, func(t *testing.T, svc *AuthService, client *RegisteredClient) {
		off := offsetClock(svc)
		_, _, old := codeGrant(t, svc, client)
		rec := postToken(svc, refreshForm(client, old))
		if rec.Code != http.StatusOK {
			t.Fatalf("refresh: %d %s", rec.Code, rec.Body)
		}
		next := decodeTokens(t, rec.Body.Bytes())

		off.Store(int64(61 * time.Second))
		if rec := postToken(svc, refreshForm(client, old)); rec.Code != http.StatusBadRequest {
			t.Fatalf("a replay: %d %s, want 400", rec.Code, rec.Body)
		}
		if rec, _ := serveAuthed(t, svc, next.AccessToken); rec.Code != http.StatusUnauthorized {
			t.Errorf("the access token issued after the replayed one still works: %d", rec.Code)
		}
		if rec := postToken(svc, refreshForm(client, next.RefreshToken)); rec.Code != http.StatusBadRequest {
			t.Errorf("the refresh token issued after the replayed one still works: %d %s", rec.Code, rec.Body)
		}
	})
}

// A family keeps one tombstone: rotating twice leaves only the latest.
func TestAFamilyKeepsOneTombstone(t *testing.T) {
	svc, client := newTestAuthService(t)
	testUser(t, svc)
	_, _, first := codeGrant(t, svc, client)
	rec := postToken(svc, refreshForm(client, first))
	if rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	second := decodeTokens(t, rec.Body.Bytes()).RefreshToken
	if rec := postToken(svc, refreshForm(client, second)); rec.Code != http.StatusOK {
		t.Fatal(rec.Body)
	}
	ctx := context.Background()
	if _, err := svc.storage.GetRefreshToken(ctx, tombstoneKey(first)); !errors.Is(err, ErrTokenNotFound) {
		t.Errorf("the first tombstone survived the second rotation: %v", err)
	}
	if _, err := svc.storage.GetRefreshToken(ctx, tombstoneKey(second)); err != nil {
		t.Errorf("the latest tombstone is missing: %v", err)
	}
}

// A refresh refused because the sign-in is too old spends the token: it is not left in the
// store to be tried again.
func TestRefusedRefreshDeletesTheToken(t *testing.T) {
	svc, client := newTestAuthService(t)
	u := testUser(t, svc)
	_, _, refresh := codeGrant(t, svc, client)
	ctx := context.Background()
	setIdentitySnapshot(u, Identity{Provider: "github", Issuer: "https://github.com", Username: "octocat"},
		time.Now().Add(-365*24*time.Hour))
	if err := svc.storage.StoreUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	if rec := postToken(svc, refreshForm(client, refresh)); rec.Code != http.StatusBadRequest {
		t.Fatalf("refresh for a deleted user: %d", rec.Code)
	}
	if _, err := svc.storage.GetRefreshToken(ctx, tokenKey(refresh)); !errors.Is(err, ErrTokenNotFound) {
		t.Errorf("a refused refresh left its token in the store: %v", err)
	}
}
