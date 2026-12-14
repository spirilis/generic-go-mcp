package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/config"
)

// twoReplicas opens the same directory twice, as two pods on one volume would.
func twoReplicas(t *testing.T) (a, b *FileStorage, dir string) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "auth")
	var err error
	if a, err = NewFileStorage(dir); err != nil {
		t.Fatal(err)
	}
	if b, err = NewFileStorage(dir); err != nil {
		t.Fatal(err)
	}
	return a, b, dir
}

// storeFiles lists every file under the store, relative to it.
func storeFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, path)
			files = append(files, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestFileStorageSharedBetweenReplicas(t *testing.T) {
	a, b, _ := twoReplicas(t)
	ctx := context.Background()

	if err := a.StoreUser(ctx, &User{ID: "u1", GitHubLogin: "octocat", Provider: "corp", Issuer: "https://idp", Subject: "s1"}); err != nil {
		t.Fatal(err)
	}
	if u, err := b.GetUserByGitHubLogin(ctx, "octocat"); err != nil || u.ID != "u1" {
		t.Errorf("the other replica's GetUserByGitHubLogin: %v, %v", u, err)
	}
	if u, err := b.GetUserByIdentity(ctx, "corp", "https://idp", "s1"); err != nil || u.ID != "u1" {
		t.Errorf("the other replica's GetUserByIdentity: %v, %v", u, err)
	}

	if err := a.StoreSession(ctx, &AuthSession{SessionID: "s1", AccessToken: "at1"}); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteSession(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.GetSessionByAccessToken(ctx, "at1"); err != ErrSessionNotFound {
		t.Errorf("a session the other replica deleted: %v, want ErrSessionNotFound", err)
	}

	if err := a.StoreAccessToken(ctx, &AccessToken{Token: "at1", UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	if err := b.DeleteAccessToken(ctx, "at1"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.GetAccessToken(ctx, "at1"); err != ErrTokenNotFound {
		t.Errorf("a token the other replica revoked: %v, want ErrTokenNotFound", err)
	}
}

// A key is never a path: a bearer token comes straight from a request header.
func TestFileStorageKeysCannotEscapeTheDirectory(t *testing.T) {
	a, _, dir := twoReplicas(t)
	ctx := context.Background()
	parent := filepath.Dir(dir)
	keys := []string{"../escape", "../../escape", "/etc/passwd", "a/b", `..\escape`, "nul\x00byte", ".", "..", "", strings.Repeat("k", 5000)}
	for _, key := range keys {
		if err := a.StoreAccessToken(ctx, &AccessToken{Token: key, UserID: "u"}); err != nil {
			t.Errorf("StoreAccessToken(%q): %v", key, err)
			continue
		}
		if got, err := a.GetAccessToken(ctx, key); err != nil || got.Token != key {
			t.Errorf("GetAccessToken(%q): %v, %v", key, got, err)
		}
	}
	if _, err := a.GetAccessToken(ctx, "../access_tokens/x"); err != ErrTokenNotFound {
		t.Errorf("a path-shaped token that was never stored: %v, want ErrTokenNotFound", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("files were written outside the store: %v", entries)
	}
	for _, f := range storeFiles(t, dir) {
		if filepath.Dir(f) != BucketAccessTokens || len(filepath.Base(f)) != 64+len(fileRecordExt) {
			t.Errorf("unexpected file %s", f)
		}
	}
}

// Whichever replicas race for one pending consent, exactly one gets it.
func TestFileStorageConsentIsClaimedOnceAcrossReplicas(t *testing.T) {
	a, b, dir := twoReplicas(t)
	ctx := context.Background()
	for round := 0; round < 50; round++ {
		id := fmt.Sprintf("pc-%d", round)
		pc := &PendingConsent{ID: id, BindingHash: "h", ExpiresAt: time.Now().Add(time.Hour)}
		if err := a.StorePendingConsent(ctx, pc); err != nil {
			t.Fatal(err)
		}
		const takers = 8
		var wg sync.WaitGroup
		results := make(chan error, takers)
		for i := 0; i < takers; i++ {
			s := a
			if i%2 == 1 {
				s = b
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := s.TakePendingConsent(ctx, id, "h")
				if err == nil && (got == nil || got.ID != id) {
					err = fmt.Errorf("claimed %v", got)
				}
				results <- err
			}()
		}
		wg.Wait()
		close(results)
		won := 0
		for err := range results {
			switch err {
			case nil:
				won++
			case ErrConsentNotFound:
			default:
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if won != 1 {
			t.Fatalf("round %d: %d callers claimed the consent, want 1", round, won)
		}
	}
	if files := storeFiles(t, dir); len(files) != 0 {
		t.Errorf("claims left files behind: %v", files)
	}
}

// Writers of one key on two replicas never show a reader a partial or missing record.
func TestFileStorageConcurrentUpsertsAreNeverTorn(t *testing.T) {
	a, b, _ := twoReplicas(t)
	ctx := context.Background()
	long := strings.Repeat("x", 64<<10)
	if err := a.StoreClient(ctx, &RegisteredClient{ClientID: "c", ClientName: "seed" + long}); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var writers, readers sync.WaitGroup
	fail := make(chan error, 8)
	for w, s := range []*FileStorage{a, b, a, b} {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := 0; i < 200; i++ {
				if err := s.StoreClient(ctx, &RegisteredClient{ClientID: "c", ClientName: fmt.Sprintf("w%d-%d", w, i) + long}); err != nil {
					fail <- err
					return
				}
			}
		}()
	}
	for _, s := range []*FileStorage{a, b} {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				c, err := s.GetClient(ctx, "c")
				if err == nil && !strings.HasSuffix(c.ClientName, long) {
					err = errors.New("read a partial record")
				}
				if err == nil {
					var list []*RegisteredClient
					if list, err = s.ListClients(ctx); err == nil && len(list) != 1 {
						err = fmt.Errorf("ListClients saw %d clients, want 1", len(list))
					}
				}
				if err != nil {
					fail <- err
					return
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	close(fail)
	for err := range fail {
		t.Error(err)
	}
}

// Every replica sweeps on its own timer. Overlapping sweeps must not fail on each other's
// removals, and between them count each removed record once.
func TestFileStorageConcurrentSweeps(t *testing.T) {
	a, b, dir := twoReplicas(t)
	ctx := context.Background()
	now := time.Now()
	const dead = 300
	for i := 0; i < dead; i++ {
		if err := a.StoreAccessToken(ctx, &AccessToken{Token: fmt.Sprintf("dead-%d", i), ExpiresAt: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.StoreAccessToken(ctx, &AccessToken{Token: "live", ExpiresAt: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}

	// A write that crashed long ago left a temporary file; one in flight must be left alone.
	stale := filepath.Join(dir, BucketUsers, ".tmp-crashed")
	fresh := filepath.Join(dir, BucketUsers, ".tmp-inflight")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(stale, now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	counts := make([]int, 4)
	errs := make([]error, 4)
	for i := range counts {
		s := a
		if i%2 == 1 {
			s = b
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			counts[i], errs[i] = s.Sweep(ctx, now, 24*time.Hour)
		}()
	}
	wg.Wait()
	total := 0
	for i := range counts {
		if errs[i] != nil {
			t.Errorf("sweep %d: %v", i, errs[i])
		}
		total += counts[i]
	}
	if total != dead {
		t.Errorf("the sweeps counted %d removals, want %d", total, dead)
	}
	if _, err := a.GetAccessToken(ctx, "live"); err != nil {
		t.Errorf("the live token was swept: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the stale temporary file survived the sweep (%v)", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("a fresh temporary file was removed: %v", err)
	}
	if err := a.ForEachUser(ctx, func(u *User) error { return fmt.Errorf("visited %q", u.ID) }); err != nil {
		t.Errorf("ForEachUser read a temporary file: %v", err)
	}
}

// A record that cannot be read is an outage (503), never "not found" (which signs a user out).
func TestFileStorageUnreadableRecordIsNotNotFound(t *testing.T) {
	a, _, _ := twoReplicas(t)
	ctx := context.Background()
	if err := os.WriteFile(a.path(BucketAccessTokens, "bad"), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := a.GetAccessToken(ctx, "bad")
	if err == nil || got != nil || errors.Is(err, ErrTokenNotFound) {
		t.Errorf("GetAccessToken of a corrupt record: %v, %v; want a nil record and an error that is not ErrTokenNotFound", got, err)
	}
}

func TestNewFileStorage(t *testing.T) {
	if _, err := NewFileStorage(""); err == nil {
		t.Error("an empty directory was accepted")
	}
	file := filepath.Join(t.TempDir(), "plain-file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStorage(file); err == nil {
		t.Error("a path that is a file was accepted")
	}
	if os.Getuid() != 0 {
		ro := filepath.Join(t.TempDir(), "ro")
		if _, err := NewFileStorage(ro); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(ro, BucketAuthRequests), 0500); err != nil {
			t.Fatal(err)
		}
		if _, err := NewFileStorage(ro); err == nil {
			t.Error("a store that cannot be written was opened")
		}
	}
}

func TestStorageTypeFromConfig(t *testing.T) {
	base := t.TempDir()
	cfg := func(s config.StorageConfig) *config.AuthConfig {
		return &config.AuthConfig{Issuer: "https://mcp.example.com", Storage: s}
	}

	t.Run("file", func(t *testing.T) {
		dir := filepath.Join(base, "files")
		svc, err := NewAuthService(cfg(config.StorageConfig{Type: "file", Dir: dir, DBPath: filepath.Join(base, "unused.db")}))
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Close()
		if _, ok := svc.storage.(*FileStorage); !ok {
			t.Errorf("the service uses %T, want *FileStorage", svc.storage)
		}
		if _, err := os.Stat(filepath.Join(base, "unused.db")); err == nil {
			t.Error("the bolt file was created although the type is file")
		}
		if _, err := svc.CompactStore(context.Background()); !errors.Is(err, ErrCompactUnsupported) {
			t.Errorf("CompactStore on the file store: %v, want ErrCompactUnsupported", err)
		}
	})
	for _, typ := range []string{"", "bolt"} {
		t.Run("bolt/"+typ, func(t *testing.T) {
			svc, err := NewAuthService(cfg(config.StorageConfig{Type: typ, DBPath: filepath.Join(t.TempDir(), "auth.db")}))
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			if _, ok := svc.storage.(*BoltStorage); !ok {
				t.Errorf("the service uses %T, want *BoltStorage", svc.storage)
			}
		})
	}
	for name, s := range map[string]config.StorageConfig{
		"file without dir": {Type: "file", DBPath: filepath.Join(base, "x.db")},
		"unknown type":     {Type: "postgres", DBPath: filepath.Join(base, "y.db")},
	} {
		t.Run(name, func(t *testing.T) {
			svc, err := NewAuthService(cfg(s))
			if err == nil {
				svc.Close()
				t.Fatal("NewAuthService accepted the config")
			}
			if !strings.Contains(err.Error(), "auth.storage.") {
				t.Errorf("the error does not name the setting: %v", err)
			}
		})
	}
}

// Two services on one directory behave as one: a client registered, a user signed in and a
// code issued at one replica are honoured at the other, and so are the tokens it mints.
func TestTwoServicesShareAFileStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth")
	replica := func() *AuthService {
		svc, err := NewAuthService(&config.AuthConfig{
			Enabled: true,
			Issuer:  "https://mcp.example.com",
			Storage: config.StorageConfig{Type: "file", Dir: dir},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { svc.Close() })
		return svc
	}
	a, b := replica(), replica()
	ctx := context.Background()

	redirect := "https://app.example.com/cb"
	client := &RegisteredClient{ClientID: "client-1", ClientSecret: hashSecret("s3cret"), RedirectURIs: []string{redirect},
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
		TokenEndpointAuthMethod: "client_secret_post", IsStatic: true, CreatedAt: time.Now()}
	if err := a.storage.StoreClient(ctx, client); err != nil {
		t.Fatal(err)
	}
	testUser(t, a)

	verifier := strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	code, err := a.tokenService.GenerateAuthorizationCode(client.ClientID, redirect, "mcp", challenge, PKCEMethodS256, "", "user-1")
	if err != nil {
		t.Fatal(err)
	}

	// The code from replica a is redeemed at b.
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code.Code}, "redirect_uri": {redirect},
		"client_id": {client.ClientID}, "client_secret": {"s3cret"}, "code_verifier": {verifier}}
	rec := postToken(b, form)
	if rec.Code != http.StatusOK {
		t.Fatalf("redeeming at the other replica: %d %s", rec.Code, rec.Body)
	}
	var tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &tokens); err != nil || tokens.AccessToken == "" || tokens.RefreshToken == "" {
		t.Fatalf("token response: %s (%v)", rec.Body, err)
	}
	// It is spent everywhere.
	if rec := postToken(a, form); rec.Code != http.StatusBadRequest {
		t.Errorf("the code was accepted again at the first replica: %d %s", rec.Code, rec.Body)
	}

	// The access token b minted admits requests at a.
	if rec, who := serveAuthed(t, a, tokens.AccessToken); rec.Code != http.StatusOK || who == nil {
		t.Fatalf("b's access token at a: %d %s", rec.Code, rec.Body)
	}

	// The refresh token b minted is rotated at a, and the old one is then dead at b.
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.RefreshToken},
		"client_id": {client.ClientID}, "client_secret": {"s3cret"}}
	if rec := postToken(a, refresh); rec.Code != http.StatusOK {
		t.Fatalf("refreshing at the other replica: %d %s", rec.Code, rec.Body)
	}
	if rec := postToken(b, refresh); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_grant") {
		t.Errorf("a rotated refresh token at b: %d %s, want 400 invalid_grant", rec.Code, rec.Body)
	}
}

// A refresh token older than fileStaleTemp (1h) keeps its old mtime across POSIX rename(2).
// Sweep must measure a .claim-<unix>-<rand> file's age from the claim timestamp, not ModTime,
// so an in-flight TakeRefreshToken is never unlinked by a concurrent sweep.
func TestFileStorageSweepKeepsFreshClaimWithOldMtime(t *testing.T) {
	a, _, dir := twoReplicas(t)
	ctx := context.Background()
	now := time.Now()

	freshClaim := filepath.Join(dir, BucketRefreshTokens, fmt.Sprintf(".claim-%d-abc123", now.Unix()))
	staleClaim := filepath.Join(dir, BucketRefreshTokens, fmt.Sprintf(".claim-%d-old456", now.Add(-2*time.Hour).Unix()))
	for _, p := range []string{freshClaim, staleClaim} {
		if err := os.WriteFile(p, []byte(`{"token":"x"}`), 0600); err != nil {
			t.Fatal(err)
		}
		// Both inherit an old mtime (e.g. a 2-day-old refresh token renamed into a claim).
		old := now.Add(-48 * time.Hour)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := a.Sweep(ctx, now, 24*time.Hour); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if _, err := os.Stat(freshClaim); err != nil {
		t.Errorf("in-flight claim with old mtime was deleted by Sweep: %v", err)
	}
	if _, err := os.Stat(staleClaim); !os.IsNotExist(err) {
		t.Errorf("stale claim survived Sweep (%v)", err)
	}
}
