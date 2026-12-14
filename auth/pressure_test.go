package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/config"
)

// registerFrom drives /register from a given remote address.
func registerFrom(t *testing.T, svc *AuthService, remote string, uri string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(ClientRegistrationRequest{ClientName: "c", RedirectURIs: []string{uri}})
	req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(body))
	req.RemoteAddr = remote
	rec := httptest.NewRecorder()
	svc.handleClientRegistration(rec, req)
	return rec
}

// A pending /authorize names its client, and the sweep keeps clients that pending requests
// name: anyone could keep a client alive that way. At the cap, a registration nobody ever got a
// code for is evicted after pressureClientAge whatever pending requests name it.
func TestPendingAuthorizeDoesNotPinANeverUsedClientAtTheCap(t *testing.T) {
	for name, mutate := range map[string]func(*config.AuthConfig){
		"bolt": nil,
		"file": func(c *config.AuthConfig) { c.Storage = config.StorageConfig{Type: "file", Dir: t.TempDir()} },
	} {
		t.Run(name, func(t *testing.T) {
			svc := newConsentTestService(t, mutate)
			ctx := context.Background()
			old := time.Now().Add(-time.Hour)
			for i := 0; i < maxDynamicClients; i++ {
				id := "filler-" + strconv.Itoa(i)
				if err := svc.storage.StoreClient(ctx, &RegisteredClient{ClientID: id, NeverUsed: true,
					RedirectURIs: []string{"https://filler.example/cb"}, CreatedAt: old}); err != nil {
					t.Fatal(err)
				}
				// A live pending authorization for every one of them.
				if err := svc.storage.StoreAuthRequest(ctx, &PendingAuthRequest{ID: "req-" + id, ClientID: id,
					RedirectURI: "https://filler.example/cb", CreatedAt: time.Now(), ExpiresAt: time.Now().Add(10 * time.Minute)}); err != nil {
					t.Fatal(err)
				}
			}
			if rec := registerFrom(t, svc, "198.51.100.7:1", "https://claude.example/cb"); rec.Code != http.StatusCreated {
				t.Fatalf("register at a cap of never-used clients pinned by pending requests: %d %s", rec.Code, rec.Body)
			}
		})
	}
}

// A client that has had a code issued is not NeverUsed, and a client stored before v0.15.0
// (NeverUsed unset) is never evicted by this path either.
func TestUsedAndOlderClientsAreNotEvicted(t *testing.T) {
	svc := newConsentTestService(t, nil)
	id := register(t, svc, "Claude", "https://claude.example/cb")
	c, err := svc.storage.GetClient(context.Background(), id)
	if err != nil || !c.NeverUsed {
		t.Fatalf("a new registration is not marked NeverUsed: %+v %v", c, err)
	}
	user := testUser(t, svc)
	consentID, cookie := consentScreen(t, completeCallback(svc, pendingAuthorization(t, svc, id, "https://claude.example/cb"), user))
	if rec := postConsent(svc, consentID, "approve", cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	c, err = svc.storage.GetClient(context.Background(), id)
	if err != nil || c.NeverUsed {
		t.Fatalf("a client that was issued a code is still NeverUsed: %+v %v", c, err)
	}

	ctx := context.Background()
	if err := svc.storage.StoreClient(ctx, &RegisteredClient{ClientID: "pre-0.15", RedirectURIs: []string{"https://x.example/cb"},
		CreatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	svc.evictNeverUsedClients(ctx, time.Now())
	for _, keep := range []string{id, "pre-0.15"} {
		if _, err := svc.storage.GetClient(ctx, keep); errors.Is(err, ErrClientNotFound) {
			t.Errorf("client %s was evicted", keep)
		}
	}
}

// /register is rate limited overall, whatever address a request comes from; over the limit it
// answers 429 with a Retry-After, and the limit refills.
func TestRegistrationIsRateLimited(t *testing.T) {
	svc := newConsentTestService(t, nil)
	off := offsetClock(svc)
	n := 0
	for ; n < 1000; n++ {
		addr := "203.0.113." + strconv.Itoa(n%250) + ":1"
		if rec := registerFrom(t, svc, addr, "https://a.example/cb"); rec.Code != http.StatusCreated {
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("over the limit: %d %v, want 429 with Retry-After", rec.Code, rec.Header())
			}
			break
		}
	}
	if n != registerBurst {
		t.Errorf("%d registrations before the limit, want %d", n, registerBurst)
	}

	// Time refills it.
	off.Store(int64(time.Minute))
	if rec := registerFrom(t, svc, "198.51.100.1:1", "https://a.example/cb"); rec.Code != http.StatusCreated {
		t.Errorf("after a minute: %d %s", rec.Code, rec.Body)
	}
}
