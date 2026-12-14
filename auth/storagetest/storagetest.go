// Package storagetest checks an auth.Storage implementation against the contract package auth
// relies on. Run it from the implementation's own tests:
//
//	func TestConformance(t *testing.T) {
//		storagetest.Run(t, func(t *testing.T) auth.Storage {
//			return newEmptyStore(t) // a fresh, empty store for every subtest
//		})
//	}
//
// The suite stores times truncated to the microsecond and compares them with time.Equal, so a
// store may return them in another location but must keep microseconds. It treats a nil and an
// empty slice as equal. The Sweep, ForEachUser and TokenTaker subtests run only when the store
// implements auth.Sweeper, auth.UserIterator and auth.TokenTaker.
//
// Records are stored in isolation: tokens, codes, sessions and consents name clients and users
// that were never stored, as package auth may (a token outlives its deleted client until the
// sweep). A store must not enforce foreign keys between them.
package storagetest

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/auth"
)

// Run runs the conformance suite. newStore is called once per subtest and must return an
// empty store; Run closes it when the subtest ends.
func Run(t *testing.T, newStore func(t *testing.T) auth.Storage) {
	tests := []struct {
		name string
		fn   func(*testing.T, auth.Storage)
	}{
		{"AuthCodes", testAuthCodes},
		{"AccessTokens", testAccessTokens},
		{"RefreshTokens", testRefreshTokens},
		{"Clients", testClients},
		{"ListClients", testListClients},
		{"AuthRequests", testAuthRequests},
		{"Users", testUsers},
		{"UserIndexes", testUserIndexes},
		{"Sessions", testSessions},
		{"Consent", testConsent},
		{"PendingConsent", testPendingConsent},
		{"Sweep", testSweep},
		{"ForEachUser", testForEachUser},
		{"TokenTaker", testTokenTaker},
		{"Concurrency", testConcurrency},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newStore(t)
			t.Cleanup(func() {
				if err := s.Close(); err != nil {
					t.Errorf("Close: %v", err)
				}
			})
			tt.fn(t, s)
		})
	}
}

// now is a fixture time, at the precision the suite requires of a store.
func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// record checks the lifecycle every keyed record type shares: a miss returns (nil, notFound)
// with notFound unwrapped (any error when notFound is nil), Store is an upsert, a Get returns
// an expired record as it is, and Delete removes the record and is nil for a missing key.
type record[T any] struct {
	notFound error
	// make builds a record for key; variant tells two versions of one key apart. expiresAt is
	// ignored by types without an expiry (expires false).
	make    func(key, variant string, expiresAt time.Time) *T
	expires bool
	store   func(context.Context, *T) error
	get     func(context.Context, string) (*T, error)
	del     func(context.Context, string) error
}

func (r record[T]) run(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	wantMiss := func(key, when string) {
		t.Helper()
		got, err := r.get(ctx, key)
		if got != nil {
			t.Errorf("Get(%q) %s: got a record %+v, want nil", key, when, got)
		}
		switch {
		case r.notFound == nil && err == nil:
			t.Errorf("Get(%q) %s: nil error, want one", key, when)
		case r.notFound != nil && err != r.notFound: // == on purpose: the contract is the unwrapped sentinel
			t.Errorf("Get(%q) %s: err = %v (%T), want the unwrapped sentinel %q", key, when, err, err, r.notFound)
		}
	}
	wantGet := func(key string, want *T) {
		t.Helper()
		got, err := r.get(ctx, key)
		if err != nil || got == nil {
			t.Fatalf("Get(%q): %v, %v", key, got, err)
		}
		if d := diff(want, got); d != "" {
			t.Errorf("Get(%q) returned a different record: %s", key, d)
		}
	}
	mustStore := func(v *T) {
		t.Helper()
		if err := r.store(ctx, v); err != nil {
			t.Fatalf("Store: %v", err)
		}
	}

	wantMiss("missing", "on an empty store")

	live := now().Add(time.Hour)
	first := r.make("k1", "first", live)
	mustStore(first)
	wantGet("k1", first)

	second := r.make("k1", "second", live.Add(time.Minute))
	mustStore(second)
	wantGet("k1", second)

	if r.expires {
		expired := r.make("k-expired", "expired", now().Add(-time.Hour))
		mustStore(expired)
		wantGet("k-expired", expired) // expiry is the caller's business
	}

	if err := r.del(ctx, "k1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	wantMiss("k1", "after Delete")
	if err := r.del(ctx, "k1"); err != nil {
		t.Errorf("Delete of a missing key: %v, want nil", err)
	}
}

func testAuthCodes(t *testing.T, s auth.Storage) {
	record[auth.AuthorizationCode]{
		notFound: auth.ErrTokenNotFound,
		expires:  true,
		make: func(key, v string, exp time.Time) *auth.AuthorizationCode {
			return &auth.AuthorizationCode{Code: key, ClientID: "client-" + v, RedirectURI: "https://app/" + v,
				Scope: "mcp " + v, CodeChallenge: "challenge-" + v, CodeChallengeMethod: "S256",
				Resource: "https://mcp/" + v, UserID: "user-" + v, ExpiresAt: exp, CreatedAt: now()}
		},
		store: s.StoreAuthCode, get: s.GetAuthCode, del: s.DeleteAuthCode,
	}.run(t)
}

func testAccessTokens(t *testing.T, s auth.Storage) {
	record[auth.AccessToken]{
		notFound: auth.ErrTokenNotFound,
		expires:  true,
		make: func(key, v string, exp time.Time) *auth.AccessToken {
			return &auth.AccessToken{Token: key, TokenType: "Bearer", ClientID: "client-" + v, UserID: "user-" + v,
				Scope: "mcp " + v, Resource: "https://mcp/" + v, ExpiresAt: exp, CreatedAt: now()}
		},
		store: s.StoreAccessToken, get: s.GetAccessToken, del: s.DeleteAccessToken,
	}.run(t)

	// A zero ExpiresAt comes back zero.
	ctx := context.Background()
	if err := s.StoreAccessToken(ctx, &auth.AccessToken{Token: "zero", CreatedAt: now()}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAccessToken(ctx, "zero")
	if err != nil || got == nil {
		t.Fatalf("Get: %v %v", got, err)
	}
	if !got.ExpiresAt.IsZero() {
		t.Errorf("a zero ExpiresAt came back as %v", got.ExpiresAt)
	}
}

func testRefreshTokens(t *testing.T, s auth.Storage) {
	legacy := now().Add(-24 * time.Hour)
	record[auth.RefreshToken]{
		notFound: auth.ErrTokenNotFound,
		expires:  true,
		make: func(key, v string, exp time.Time) *auth.RefreshToken {
			return &auth.RefreshToken{Token: key, ClientID: "client-" + v, UserID: "user-" + v, Scope: "mcp " + v,
				Resource: "https://mcp/" + v, ExpiresAt: exp, CreatedAt: now(), LegacyAgeFrom: legacy,
				FamilyID: "family-" + v, AccessKey: "access-" + v, Prev: "prev-" + v, Next: "next-" + v}
		},
		store: s.StoreRefreshToken, get: s.GetRefreshToken, del: s.DeleteRefreshToken,
	}.run(t)

	// Zero ExpiresAt and LegacyAgeFrom come back zero.
	ctx := context.Background()
	if err := s.StoreRefreshToken(ctx, &auth.RefreshToken{Token: "zero", CreatedAt: now()}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRefreshToken(ctx, "zero")
	if err != nil || got == nil {
		t.Fatalf("Get: %v %v", got, err)
	}
	if !got.ExpiresAt.IsZero() || !got.LegacyAgeFrom.IsZero() {
		t.Errorf("zero times came back as ExpiresAt %v, LegacyAgeFrom %v", got.ExpiresAt, got.LegacyAgeFrom)
	}
}

func newClient(id, v string, static bool, created time.Time) *auth.RegisteredClient {
	return &auth.RegisteredClient{ClientID: id, ClientSecret: "hash-" + v, ClientName: "Client " + v,
		ClientURI: "https://app/" + v, LogoURI: "https://app/logo-" + v, RedirectURIs: []string{"https://app/cb", "https://app/" + v},
		Scopes: []string{"mcp", v}, GrantTypes: []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: "client_secret_post", IsStatic: static, CreatedAt: created}
}

func testClients(t *testing.T, s auth.Storage) {
	record[auth.RegisteredClient]{
		notFound: auth.ErrClientNotFound,
		make: func(key, v string, _ time.Time) *auth.RegisteredClient {
			return newClient(key, v, v == "second", now())
		},
		store: s.StoreClient, get: s.GetClient, del: s.DeleteClient,
	}.run(t)
}

func testListClients(t *testing.T, s auth.Storage) {
	ctx := context.Background()
	got, err := s.ListClients(ctx)
	if err != nil || len(got) != 0 {
		t.Fatalf("ListClients on an empty store: %v, %v; want none and nil", got, err)
	}
	want := map[string]*auth.RegisteredClient{
		"static":  newClient("static", "a", true, now()),
		"dynamic": newClient("dynamic", "b", false, now()),
	}
	for _, c := range want {
		if err := s.StoreClient(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	got, err = s.ListClients(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("ListClients returned %d clients, want %d", len(got), len(want))
	}
	for _, c := range got {
		if d := diff(want[c.ClientID], c); d != "" {
			t.Errorf("ListClients: client %q: %s", c.ClientID, d)
		}
	}
}

func testAuthRequests(t *testing.T, s auth.Storage) {
	record[auth.PendingAuthRequest]{
		notFound: nil, // any error
		expires:  true,
		make: func(key, v string, exp time.Time) *auth.PendingAuthRequest {
			return &auth.PendingAuthRequest{ID: key, ClientID: "client-" + v, RedirectURI: "https://app/" + v,
				Scope: "mcp", State: "state-" + v, CodeChallenge: "challenge-" + v, CodeChallengeMethod: "S256",
				Resource: "https://mcp/" + v, CreatedAt: now(), ExpiresAt: exp, Provider: "corp",
				Nonce: "nonce-" + v, UpstreamVerifier: "verifier-" + v}
		},
		store: s.StoreAuthRequest, get: s.GetAuthRequest, del: s.DeleteAuthRequest,
	}.run(t)
}

func wantSentinel(t *testing.T, what string, err, sentinel error) {
	t.Helper()
	if err != sentinel { // == on purpose: the contract is the unwrapped sentinel
		t.Errorf("%s: err = %v (%T), want the unwrapped sentinel %q", what, err, err, sentinel)
	}
}

func wantUser(t *testing.T, what string, got *auth.User, err error, want *auth.User) {
	t.Helper()
	if err != nil || got == nil {
		t.Errorf("%s: %v, %v; want user %q", what, got, err, want.ID)
		return
	}
	if d := diff(want, got); d != "" {
		t.Errorf("%s: %s", what, d)
	}
}

func testUsers(t *testing.T, s auth.Storage) {
	ctx := context.Background()
	u, err := s.GetUser(ctx, "missing")
	if u != nil {
		t.Errorf("GetUser miss returned %+v", u)
	}
	wantSentinel(t, "GetUser miss", err, auth.ErrUserNotFound)
	u, err = s.GetUserByGitHubLogin(ctx, "missing")
	if u != nil {
		t.Errorf("GetUserByGitHubLogin miss returned %+v", u)
	}
	wantSentinel(t, "GetUserByGitHubLogin miss", err, auth.ErrUserNotFound)
	u, err = s.GetUserByIdentity(ctx, "corp", "https://idp", "missing")
	if u != nil {
		t.Errorf("GetUserByIdentity miss returned %+v", u)
	}
	wantSentinel(t, "GetUserByIdentity miss", err, auth.ErrUserNotFound)

	full := &auth.User{ID: "u1", GitHubLogin: "octocat", GitHubID: 583231, Email: "o@example.com", Name: "Octo Cat",
		AvatarURL: "https://avatars/1", Organizations: []string{"acme"}, Teams: []string{"acme/devs"},
		Provider: "github", Issuer: "https://github.com", Subject: "583231", Username: "octocat",
		EmailVerified: true, Groups: []string{"acme", "acme/devs"}, LastLoginAt: now()}
	if err := s.StoreUser(ctx, full); err != nil {
		t.Fatal(err)
	}
	u, err = s.GetUser(ctx, "u1")
	wantUser(t, "GetUser", u, err, full)
	u, err = s.GetUserByGitHubLogin(ctx, "octocat")
	wantUser(t, "GetUserByGitHubLogin", u, err, full)
	u, err = s.GetUserByIdentity(ctx, "github", "https://github.com", "583231")
	wantUser(t, "GetUserByIdentity", u, err, full)

	// Upsert, and a zero LastLoginAt (a record from before v0.12.0) comes back zero.
	changed := *full
	changed.Name, changed.Groups, changed.LastLoginAt = "Renamed", []string{"other"}, time.Time{}
	if err := s.StoreUser(ctx, &changed); err != nil {
		t.Fatal(err)
	}
	u, err = s.GetUser(ctx, "u1")
	wantUser(t, "GetUser after a second StoreUser", u, err, &changed)
	if u != nil && !u.LastLoginAt.IsZero() {
		t.Errorf("a zero LastLoginAt came back as %v", u.LastLoginAt)
	}
}

func testUserIndexes(t *testing.T, s auth.Storage) {
	ctx := context.Background()
	store := func(u *auth.User) {
		t.Helper()
		if err := s.StoreUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	// The identity index needs all of provider, issuer and subject.
	store(&auth.User{ID: "no-subject", Provider: "corp", Issuer: "https://idp"})
	_, err := s.GetUserByIdentity(ctx, "corp", "https://idp", "")
	wantSentinel(t, "GetUserByIdentity of a user stored without a subject", err, auth.ErrUserNotFound)
	store(&auth.User{ID: "no-issuer", Provider: "corp", Subject: "s1"})
	_, err = s.GetUserByIdentity(ctx, "corp", "", "s1")
	wantSentinel(t, "GetUserByIdentity of a user stored without an issuer", err, auth.ErrUserNotFound)
	store(&auth.User{ID: "no-provider", Issuer: "https://idp", Subject: "s1"})
	_, err = s.GetUserByIdentity(ctx, "", "https://idp", "s1")
	wantSentinel(t, "GetUserByIdentity of a user stored without a provider", err, auth.ErrUserNotFound)

	// The login index needs a login.
	store(&auth.User{ID: "no-login", Provider: "corp", Issuer: "https://idp", Subject: "s2"})
	_, err = s.GetUserByGitHubLogin(ctx, "")
	wantSentinel(t, "GetUserByGitHubLogin of an empty login", err, auth.ErrUserNotFound)
	u, err := s.GetUserByIdentity(ctx, "corp", "https://idp", "s2")
	if err != nil || u == nil || u.ID != "no-login" {
		t.Errorf("GetUserByIdentity: %v, %v; want no-login", u, err)
	}

	// Logins are not unique: a renamed login can be claimed by another account. The index
	// follows the last write, and the earlier user stays.
	earlier := &auth.User{ID: "earlier", GitHubLogin: "shared", GitHubID: 1}
	later := &auth.User{ID: "later", GitHubLogin: "shared", GitHubID: 2}
	store(earlier)
	store(later)
	u, err = s.GetUserByGitHubLogin(ctx, "shared")
	wantUser(t, "GetUserByGitHubLogin of a shared login", u, err, later)
	u, err = s.GetUser(ctx, "earlier")
	wantUser(t, "GetUser of the login's earlier owner", u, err, earlier)
}

func testSessions(t *testing.T, s auth.Storage) {
	ctx := context.Background()
	sess, err := s.GetSession(ctx, "missing")
	if sess != nil {
		t.Errorf("GetSession miss returned %+v", sess)
	}
	wantSentinel(t, "GetSession miss", err, auth.ErrSessionNotFound)
	sess, err = s.GetSessionByAccessToken(ctx, "missing")
	if sess != nil {
		t.Errorf("GetSessionByAccessToken miss returned %+v", sess)
	}
	wantSentinel(t, "GetSessionByAccessToken miss", err, auth.ErrSessionNotFound)
	wantSentinel(t, "UpdateSessionLastUsed of a missing session",
		s.UpdateSessionLastUsed(ctx, "missing", now()), auth.ErrSessionNotFound)

	check := func(what string, got *auth.AuthSession, err error, want *auth.AuthSession) {
		t.Helper()
		if err != nil || got == nil {
			t.Fatalf("%s: %v, %v", what, got, err)
		}
		if d := diff(want, got); d != "" {
			t.Errorf("%s: %s", what, d)
		}
	}
	created := now().Add(-time.Hour)
	want := &auth.AuthSession{SessionID: "s1", UserID: "u1", ClientID: "c1", AccessToken: "at1",
		CreatedAt: created, LastUsedAt: created}
	if err := s.StoreSession(ctx, want); err != nil {
		t.Fatal(err)
	}
	sess, err = s.GetSession(ctx, "s1")
	check("GetSession", sess, err, want)
	sess, err = s.GetSessionByAccessToken(ctx, "at1")
	check("GetSessionByAccessToken", sess, err, want)

	// Upsert.
	want = &auth.AuthSession{SessionID: "s1", UserID: "u2", ClientID: "c2", AccessToken: "at1",
		CreatedAt: created, LastUsedAt: created}
	if err := s.StoreSession(ctx, want); err != nil {
		t.Fatal(err)
	}
	sess, err = s.GetSession(ctx, "s1")
	check("GetSession after a second StoreSession", sess, err, want)

	// UpdateSessionLastUsed changes LastUsedAt and nothing else.
	used := now()
	if err := s.UpdateSessionLastUsed(ctx, "s1", used); err != nil {
		t.Fatal(err)
	}
	want.LastUsedAt = used
	sess, err = s.GetSession(ctx, "s1")
	check("GetSession after UpdateSessionLastUsed", sess, err, want)
	sess, err = s.GetSessionByAccessToken(ctx, "at1")
	check("GetSessionByAccessToken after UpdateSessionLastUsed", sess, err, want)

	// DeleteSession removes the token index with the session.
	if err := s.DeleteSession(ctx, "s1"); err != nil {
		t.Fatal(err)
	}
	_, err = s.GetSession(ctx, "s1")
	wantSentinel(t, "GetSession after DeleteSession", err, auth.ErrSessionNotFound)
	_, err = s.GetSessionByAccessToken(ctx, "at1")
	wantSentinel(t, "GetSessionByAccessToken after DeleteSession", err, auth.ErrSessionNotFound)
	if err := s.DeleteSession(ctx, "s1"); err != nil {
		t.Errorf("DeleteSession of a missing session: %v, want nil", err)
	}
}

func testConsent(t *testing.T, s auth.Storage) {
	ctx := context.Background()
	if ok, err := s.HasConsent(ctx, "u1", "c1"); ok || err != nil {
		t.Errorf("HasConsent on an empty store: %v, %v; want false, nil", ok, err)
	}
	for i := 0; i < 2; i++ { // storing it twice is fine
		if err := s.StoreConsent(ctx, "u1", "c1"); err != nil {
			t.Fatalf("StoreConsent #%d: %v", i+1, err)
		}
	}
	if ok, err := s.HasConsent(ctx, "u1", "c1"); !ok || err != nil {
		t.Errorf("HasConsent after StoreConsent: %v, %v; want true, nil", ok, err)
	}
	for _, pair := range [][2]string{{"u1", "c2"}, {"u2", "c1"}} {
		if ok, err := s.HasConsent(ctx, pair[0], pair[1]); ok || err != nil {
			t.Errorf("HasConsent(%s, %s): %v, %v; want false, nil", pair[0], pair[1], ok, err)
		}
	}
}

func pendingConsent(id, hash string, exp time.Time) *auth.PendingConsent {
	return &auth.PendingConsent{ID: id, BindingHash: hash, UserID: "u1", ExpiresAt: exp,
		Request: auth.PendingAuthRequest{ID: "req-" + id, ClientID: "c1", RedirectURI: "https://app/cb",
			Scope: "mcp", State: "st", CodeChallenge: "ch", CodeChallengeMethod: "S256", Resource: "https://mcp",
			CreatedAt: now(), ExpiresAt: exp, Provider: "corp", Nonce: "n", UpstreamVerifier: "v"}}
}

func testPendingConsent(t *testing.T, s auth.Storage) {
	ctx := context.Background()
	take := func(id, hash string) (*auth.PendingConsent, error) {
		t.Helper()
		pc, err := s.TakePendingConsent(ctx, id, hash)
		if err != nil && pc != nil {
			t.Errorf("TakePendingConsent(%q) returned a record with error %v", id, err)
		}
		return pc, err
	}
	store := func(pc *auth.PendingConsent) {
		t.Helper()
		if err := s.StorePendingConsent(ctx, pc); err != nil {
			t.Fatal(err)
		}
	}

	_, err := take("", "h")
	wantSentinel(t, "TakePendingConsent with an empty id", err, auth.ErrConsentNotFound)
	_, err = take("missing", "h")
	wantSentinel(t, "TakePendingConsent of a missing id", err, auth.ErrConsentNotFound)

	// Expired: refused, and deleted, since nothing can ever claim it.
	store(pendingConsent("expired", "h", now().Add(-time.Hour)))
	_, err = take("expired", "h")
	wantSentinel(t, "TakePendingConsent of an expired record", err, auth.ErrConsentExpired)
	_, err = take("expired", "h")
	wantSentinel(t, "TakePendingConsent of an expired record, again", err, auth.ErrConsentNotFound)

	// Expiry is checked before the binding.
	store(pendingConsent("expired2", "h", now().Add(-time.Hour)))
	_, err = take("expired2", "wrong")
	wantSentinel(t, "TakePendingConsent of an expired record with the wrong binding", err, auth.ErrConsentExpired)

	// The wrong binding is refused and the record kept, so whoever learned the id cannot burn
	// it; the right binding then claims it, once.
	want := pendingConsent("live", "h", now().Add(time.Hour))
	store(pendingConsent("live", "older", now().Add(time.Hour))) // upsert: the second store wins
	store(want)
	_, err = take("live", "wrong")
	wantSentinel(t, "TakePendingConsent with the wrong binding", err, auth.ErrConsentBindingMismatch)
	pc, err := take("live", "h")
	if err != nil || pc == nil {
		t.Fatalf("TakePendingConsent with the right binding: %v, %v", pc, err)
	}
	if d := diff(want, pc); d != "" {
		t.Errorf("TakePendingConsent returned a different record: %s", d)
	}
	_, err = take("live", "h")
	wantSentinel(t, "TakePendingConsent of a claimed record", err, auth.ErrConsentNotFound)
}

func testSweep(t *testing.T, s auth.Storage) {
	sw, ok := s.(auth.Sweeper)
	if !ok {
		t.Skip("the store does not implement auth.Sweeper")
	}
	ctx := context.Background()
	at := now()
	old := at.Add(-48 * time.Hour)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		id     string
		static bool
		at     time.Time
	}{
		{"unused-old", false, old},    // removed
		{"unused-new", false, at},     // too young
		{"static-old", true, old},     // static clients stay
		{"consented-old", false, old}, // a user consented to it
		{"refresh-old", false, old},   // a live refresh token
		{"access-old", false, old},    // a live access token
		{"code-old", false, old},      // a live authorization code
		{"request-old", false, old},   // a live auth request
		{"pending-old", false, old},   // a live pending consent's request
		{"forever-old", false, old},   // a token with no expiry
	} {
		must(s.StoreClient(ctx, newClient(c.id, c.id, c.static, c.at)))
	}
	live, dead := at.Add(time.Hour), at.Add(-time.Hour)
	must(s.StoreConsent(ctx, "u1", "consented-old"))
	must(s.StoreRefreshToken(ctx, &auth.RefreshToken{Token: "rt-live", ClientID: "refresh-old", ExpiresAt: live}))
	must(s.StoreRefreshToken(ctx, &auth.RefreshToken{Token: "rt-dead", ClientID: "unused-old", ExpiresAt: dead}))
	must(s.StoreAccessToken(ctx, &auth.AccessToken{Token: "at-live", ClientID: "access-old", ExpiresAt: live}))
	must(s.StoreAccessToken(ctx, &auth.AccessToken{Token: "at-dead", ClientID: "unused-old", ExpiresAt: dead}))
	must(s.StoreAccessToken(ctx, &auth.AccessToken{Token: "at-forever", ClientID: "forever-old"}))
	must(s.StoreAuthCode(ctx, &auth.AuthorizationCode{Code: "code-live", ClientID: "code-old", ExpiresAt: live}))
	must(s.StoreAuthCode(ctx, &auth.AuthorizationCode{Code: "code-dead", ExpiresAt: dead}))
	must(s.StoreAuthRequest(ctx, &auth.PendingAuthRequest{ID: "req-live", ClientID: "request-old", ExpiresAt: live}))
	must(s.StoreAuthRequest(ctx, &auth.PendingAuthRequest{ID: "req-dead", ExpiresAt: dead}))
	pcLive := pendingConsent("pc-live", "h", live)
	pcLive.Request.ClientID = "pending-old"
	must(s.StorePendingConsent(ctx, pcLive))
	must(s.StorePendingConsent(ctx, pendingConsent("pc-dead", "h", dead)))

	n, err := sw.Sweep(ctx, at, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if n != 6 { // rt-dead, at-dead, code-dead, req-dead, pc-dead, unused-old
		t.Errorf("Sweep removed %d records, want 6", n)
	}

	for _, id := range []string{"unused-new", "static-old", "consented-old", "refresh-old", "access-old",
		"code-old", "request-old", "pending-old", "forever-old"} {
		if c, err := s.GetClient(ctx, id); c == nil {
			t.Errorf("client %s was removed (%v)", id, err)
		}
	}
	if c, _ := s.GetClient(ctx, "unused-old"); c != nil {
		t.Error("client unused-old survived; its only token had expired")
	}
	present := func(kind, key string, got any, err error, want bool) {
		t.Helper()
		if has := err == nil && !reflect.ValueOf(got).IsNil(); has != want {
			t.Errorf("%s %s present=%v, want %v", kind, key, has, want)
		}
	}
	for key, want := range map[string]bool{"rt-live": true, "rt-dead": false} {
		got, err := s.GetRefreshToken(ctx, key)
		present("refresh token", key, got, err, want)
	}
	for key, want := range map[string]bool{"at-live": true, "at-dead": false, "at-forever": true} {
		got, err := s.GetAccessToken(ctx, key)
		present("access token", key, got, err, want)
	}
	for key, want := range map[string]bool{"code-live": true, "code-dead": false} {
		got, err := s.GetAuthCode(ctx, key)
		present("authorization code", key, got, err, want)
	}
	for key, want := range map[string]bool{"req-live": true, "req-dead": false} {
		got, err := s.GetAuthRequest(ctx, key)
		present("auth request", key, got, err, want)
	}
	_, err = s.TakePendingConsent(ctx, "pc-dead", "h")
	wantSentinel(t, "TakePendingConsent of a swept record", err, auth.ErrConsentNotFound)
	if pc, err := s.TakePendingConsent(ctx, "pc-live", "h"); pc == nil {
		t.Errorf("the live pending consent was removed (%v)", err)
	}
}

// testTokenTaker checks that a take returns the record and removes it, that a missing key is
// ErrTokenNotFound, and that of concurrent takes of one record exactly one succeeds.
func testTokenTaker(t *testing.T, s auth.Storage) {
	taker, ok := s.(auth.TokenTaker)
	if !ok {
		t.Skip("the store does not implement auth.TokenTaker")
	}
	ctx := context.Background()
	exp := now().Add(time.Hour)

	code := &auth.AuthorizationCode{Code: "code-1", ClientID: "client-1", UserID: "user-1", ExpiresAt: exp, CreatedAt: now()}
	if err := s.StoreAuthCode(ctx, code); err != nil {
		t.Fatal(err)
	}
	got, err := taker.TakeAuthCode(ctx, "code-1")
	if err != nil {
		t.Fatalf("TakeAuthCode: %v", err)
	}
	if d := diff(code, got); d != "" {
		t.Errorf("TakeAuthCode returned %s", d)
	}
	_, err = s.GetAuthCode(ctx, "code-1")
	wantSentinel(t, "GetAuthCode after a take", err, auth.ErrTokenNotFound)
	_, err = taker.TakeAuthCode(ctx, "code-1")
	wantSentinel(t, "a second TakeAuthCode", err, auth.ErrTokenNotFound)

	rt := &auth.RefreshToken{Token: "rt-1", ClientID: "client-1", UserID: "user-1", FamilyID: "f", ExpiresAt: exp, CreatedAt: now()}
	if err := s.StoreRefreshToken(ctx, rt); err != nil {
		t.Fatal(err)
	}
	gotRT, err := taker.TakeRefreshToken(ctx, "rt-1")
	if err != nil {
		t.Fatalf("TakeRefreshToken: %v", err)
	}
	if d := diff(rt, gotRT); d != "" {
		t.Errorf("TakeRefreshToken returned %s", d)
	}
	_, err = s.GetRefreshToken(ctx, "rt-1")
	wantSentinel(t, "GetRefreshToken after a take", err, auth.ErrTokenNotFound)

	// Concurrent takes of one token: exactly one wins, the rest find nothing.
	for round := 0; round < 5; round++ {
		key := fmt.Sprintf("race-%d", round)
		if err := s.StoreRefreshToken(ctx, &auth.RefreshToken{Token: key, ExpiresAt: exp, CreatedAt: now()}); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		wins := 0
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := taker.TakeRefreshToken(ctx, key)
				switch {
				case err == nil && r != nil:
					mu.Lock()
					wins++
					mu.Unlock()
				case !errors.Is(err, auth.ErrTokenNotFound):
					t.Errorf("a losing TakeRefreshToken: %v, want ErrTokenNotFound", err)
				}
			}()
		}
		wg.Wait()
		if wins != 1 {
			t.Errorf("round %d: %d concurrent takes of one token succeeded, want 1", round, wins)
		}
	}
}

func testForEachUser(t *testing.T, s auth.Storage) {
	it, ok := s.(auth.UserIterator)
	if !ok {
		t.Skip("the store does not implement auth.UserIterator")
	}
	ctx := context.Background()
	if err := it.ForEachUser(ctx, func(u *auth.User) error {
		t.Errorf("ForEachUser on an empty store visited %q", u.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"u1", "u2", "u3"}
	for _, id := range want {
		if err := s.StoreUser(ctx, &auth.User{ID: id, Provider: "corp", Issuer: "https://idp", Subject: "sub-" + id}); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	if err := it.ForEachUser(ctx, func(u *auth.User) error {
		if u.Subject != "sub-"+u.ID {
			t.Errorf("ForEachUser: user %q has subject %q", u.ID, u.Subject)
		}
		got = append(got, u.ID)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ForEachUser visited %v, want %v", got, want)
	}

	stop := errors.New("stop")
	visits := 0
	err := it.ForEachUser(ctx, func(*auth.User) error {
		visits++
		return stop
	})
	if !errors.Is(err, stop) {
		t.Errorf("ForEachUser returned %v, want fn's error", err)
	}
	if visits != 1 {
		t.Errorf("ForEachUser called fn %d times after it failed, want 1", visits)
	}
}

// testConcurrency overlaps writes and reads of different keys; run it under -race.
func testConcurrency(t *testing.T, s auth.Storage) {
	ctx := context.Background()
	const workers, rounds = 8, 25
	errs := make(chan error, workers*rounds)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				key := fmt.Sprintf("w%d-%d", w, i)
				exp := now().Add(time.Hour)
				err := s.StoreAccessToken(ctx, &auth.AccessToken{Token: key, UserID: key, ExpiresAt: exp})
				if err == nil {
					err = s.StoreClient(ctx, newClient(key, key, false, now()))
				}
				if err == nil {
					err = s.StoreUser(ctx, &auth.User{ID: key, GitHubLogin: key})
				}
				if err == nil {
					var at *auth.AccessToken
					if at, err = s.GetAccessToken(ctx, key); err == nil && at.UserID != key {
						err = fmt.Errorf("access token %s has user %q", key, at.UserID)
					}
				}
				if err == nil {
					_, err = s.GetClient(ctx, key)
				}
				if err == nil {
					var u *auth.User
					if u, err = s.GetUserByGitHubLogin(ctx, key); err == nil && u.ID != key {
						err = fmt.Errorf("login %s found user %q", key, u.ID)
					}
				}
				if err == nil {
					_, err = s.HasConsent(ctx, key, key)
				}
				if err != nil {
					errs <- fmt.Errorf("%s: %w", key, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	clients, err := s.ListClients(ctx)
	if err != nil || len(clients) != workers*rounds {
		t.Errorf("ListClients after the concurrent writes: %d clients, %v; want %d", len(clients), err, workers*rounds)
	}
}

// diff describes the first difference between two records, or returns "". Times compare with
// time.Equal, and a nil slice equals an empty one.
func diff(want, got any) string {
	return diffValue("", reflect.ValueOf(want), reflect.ValueOf(got))
}

var timeType = reflect.TypeOf(time.Time{})

func diffValue(path string, a, b reflect.Value) string {
	if a.Type() == timeType {
		ta, tb := a.Interface().(time.Time), b.Interface().(time.Time)
		if !ta.Equal(tb) {
			return fmt.Sprintf("%s: got %v, want %v", path, tb, ta)
		}
		return ""
	}
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			if a.IsNil() != b.IsNil() {
				return fmt.Sprintf("%s: got %v, want %v", path, b, a)
			}
			return ""
		}
		return diffValue(path, a.Elem(), b.Elem())
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			if d := diffValue(path+"."+a.Type().Field(i).Name, a.Field(i), b.Field(i)); d != "" {
				return d
			}
		}
		return ""
	case reflect.Slice:
		if a.Len() != b.Len() {
			return fmt.Sprintf("%s: got %v, want %v", path, b, a)
		}
		for i := 0; i < a.Len(); i++ {
			if d := diffValue(fmt.Sprintf("%s[%d]", path, i), a.Index(i), b.Index(i)); d != "" {
				return d
			}
		}
		return ""
	default:
		if a.Interface() != b.Interface() {
			return fmt.Sprintf("%s: got %v, want %v", path, b, a)
		}
		return ""
	}
}
