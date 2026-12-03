package auth

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/config"
)

// closeCounter counts the Close calls a store passed with WithStorage receives.
type closeCounter struct {
	Storage
	closes int
}

func (c *closeCounter) Close() error {
	c.closes++
	return c.Storage.Close()
}

func newCloseCounter(t *testing.T) *closeCounter {
	t.Helper()
	s, err := NewBoltStorage(filepath.Join(t.TempDir(), "custom.db"))
	if err != nil {
		t.Fatal(err)
	}
	return &closeCounter{Storage: s}
}

// The service uses the store it is given, never opens the dbPath file, and closes the store
// exactly once: in Close, or on its way out of a failed NewAuthService.
func TestWithStorage(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "auth.db")
	good := &config.AuthConfig{Issuer: "https://mcp.example.com", Storage: config.StorageConfig{DBPath: dbPath}}

	t.Run("used and closed once", func(t *testing.T) {
		store := newCloseCounter(t)
		svc, err := NewAuthService(good, WithStorage(store))
		if err != nil {
			t.Fatal(err)
		}
		if svc.storage != Storage(store) {
			t.Error("the service is not using the store it was given")
		}
		if err := svc.Close(); err != nil {
			t.Fatal(err)
		}
		if store.closes != 1 {
			t.Errorf("Close closed the store %d times, want 1", store.closes)
		}
		if _, err := os.Stat(dbPath); err == nil {
			t.Error("the bolt file at dbPath was created although a store was given")
		}
	})

	bad := map[string]*config.AuthConfig{
		"nil config": nil,
		"bad redirect host": {Storage: good.Storage, Registration: config.RegistrationConfig{
			AllowedRedirectHosts: []string{"https://bad/"}}},
		"unknown role": {Storage: good.Storage, GitHub: config.GitHubConfig{ClientID: "x"},
			Access: &config.AccessConfig{Rules: []config.AccessRule{{Provider: "github", Anyone: true, Roles: []string{"nope"}}}}},
		"static client store fails": {Storage: good.Storage, Clients: []config.StaticClient{{ClientID: "c", ClientSecret: "s"}}},
	}
	for name, cfg := range bad {
		t.Run(name, func(t *testing.T) {
			store := newCloseCounter(t)
			var s Storage = store
			if name == "static client store fails" {
				s = refusingClients{store}
			}
			svc, err := NewAuthService(cfg, WithStorage(s))
			if err == nil {
				svc.Close()
				t.Fatal("NewAuthService succeeded")
			}
			if store.closes != 1 {
				t.Errorf("a failed NewAuthService closed the store %d times, want 1", store.closes)
			}
		})
	}
}

// The issuer check runs on any store that implements UserIterator, and is skipped (with a
// warning) on one that does not. A refusal closes the store.
func TestWithStorageIssuerCheck(t *testing.T) {
	cfg := &config.AuthConfig{Issuer: testIssuer, Access: &config.AccessConfig{},
		Providers: []config.ProviderConfig{{Name: "corp", Type: config.ProviderTypeOIDC,
			IssuerURL: "https://b.example.com", ClientID: "c"}}}
	storeWithFormerIssuer := func(t *testing.T) *closeCounter {
		store := newCloseCounter(t)
		u := &User{ID: "u-corp"}
		setIdentitySnapshot(u, Identity{Provider: "corp", Issuer: "https://a.example.com", Subject: "1"}, time.Now())
		if err := store.StoreUser(context.Background(), u); err != nil {
			t.Fatal(err)
		}
		return store
	}

	store := storeWithFormerIssuer(t)
	if _, err := NewAuthService(cfg, WithStorage(iterating{store})); err == nil || !strings.Contains(err.Error(), "issuer is now") {
		t.Errorf("NewAuthService = %v, want the issuer check to refuse", err)
	}
	if store.closes != 1 {
		t.Errorf("the refused store was closed %d times, want 1", store.closes)
	}

	store = storeWithFormerIssuer(t)
	svc, err := NewAuthService(cfg, WithStorage(store)) // no UserIterator: not checked
	if err != nil {
		t.Fatalf("a store without UserIterator: %v", err)
	}
	svc.Close()
}

// iterating exposes the wrapped bolt store's ForEachUser.
type iterating struct{ *closeCounter }

func (s iterating) ForEachUser(ctx context.Context, fn func(*User) error) error {
	return s.Storage.(*BoltStorage).ForEachUser(ctx, fn)
}

// refusingClients cannot store clients.
type refusingClients struct{ *closeCounter }

func (refusingClients) StoreClient(_ context.Context, _ *RegisteredClient) error {
	return errStoreDown
}
