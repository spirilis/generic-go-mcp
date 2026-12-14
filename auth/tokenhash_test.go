package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/config"
)

// fileStoreService is a service on a FileStorage in a fresh directory, with a confidential
// client and a user, and the directory it stores in.
func fileStoreService(t *testing.T) (*AuthService, *RegisteredClient, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "auth")
	svc, err := NewAuthService(&config.AuthConfig{
		Enabled: true,
		Issuer:  "https://mcp.example.com",
		Storage: config.StorageConfig{Type: "file", Dir: dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	client := &RegisteredClient{ClientID: "client-1", ClientSecret: hashSecret("s3cret"),
		RedirectURIs: []string{"https://app.example.com/cb"},
		GrantTypes:   []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
		TokenEndpointAuthMethod: "client_secret_post", IsStatic: true, CreatedAt: time.Now()}
	if err := svc.storage.StoreClient(context.Background(), client); err != nil {
		t.Fatal(err)
	}
	testUser(t, svc)
	return svc, client, dir
}

// pkcePair is a verifier and its S256 challenge.
func pkcePair() (verifier, challenge string) {
	verifier = strings.Repeat("v", 43)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// codeGrant issues a code and redeems it, returning the token response's access and refresh
// tokens and the code itself.
func codeGrant(t *testing.T, svc *AuthService, client *RegisteredClient) (code, access, refresh string) {
	t.Helper()
	verifier, challenge := pkcePair()
	redirect := client.RedirectURIs[0]
	c, err := svc.tokenService.GenerateAuthorizationCode(client.ClientID, redirect, "mcp", challenge, PKCEMethodS256, "", "user-1")
	if err != nil {
		t.Fatal(err)
	}
	rec := postToken(svc, url.Values{"grant_type": {"authorization_code"}, "code": {c.Code},
		"redirect_uri": {redirect}, "client_id": {client.ClientID}, "client_secret": {"s3cret"},
		"code_verifier": {verifier}})
	if rec.Code != http.StatusOK {
		t.Fatalf("code grant: %d %s", rec.Code, rec.Body)
	}
	tok := decodeTokens(t, rec.Body.Bytes())
	return c.Code, tok.AccessToken, tok.RefreshToken
}

// Codes, access tokens and refresh tokens are stored under a hash of their value, and no
// record holds the value itself: a copy of the store is not a set of working credentials.
func TestTokensAreStoredHashed(t *testing.T) {
	svc, client, dir := fileStoreService(t)
	code, access, refresh := codeGrant(t, svc, client)

	// A second code that stays unredeemed, so a code record is on disk.
	_, challenge := pkcePair()
	pending, err := svc.tokenService.GenerateAuthorizationCode(client.ClientID, client.RedirectURIs[0], "mcp", challenge, PKCEMethodS256, "", "user-1")
	if err != nil {
		t.Fatal(err)
	}

	secrets := []string{code, access, refresh, pending.Code}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, s := range secrets {
			if strings.Contains(string(data), s) {
				t.Errorf("%s holds a token value in the clear", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, err := svc.storage.GetAccessToken(ctx, tokenKey(access)); err != nil {
		t.Errorf("access token not stored under its hash: %v", err)
	}
	if _, err := svc.storage.GetRefreshToken(ctx, tokenKey(refresh)); err != nil {
		t.Errorf("refresh token not stored under its hash: %v", err)
	}
	if _, err := svc.storage.GetAuthCode(ctx, tokenKey(pending.Code)); err != nil {
		t.Errorf("code not stored under its hash: %v", err)
	}

	// And they still work.
	if rec, who := serveAuthed(t, svc, access); rec.Code != http.StatusOK || who == nil {
		t.Errorf("hashed access token refused: %d %s", rec.Code, rec.Body)
	}
	at, err := svc.tokenService.ValidateAccessToken(access)
	if err != nil || at.Token != access {
		t.Errorf("ValidateAccessToken returns Token %q (%v); want the presented token", at.Token, err)
	}
}

// Tokens issued before hashing (stored under their own value) keep working until they expire,
// so the upgrade signs nobody out.
func TestPlaintextTokensFromBeforeHashingStillWork(t *testing.T) {
	svc, client, _ := fileStoreService(t)
	ctx := context.Background()
	now := time.Now()
	if err := svc.storage.StoreAccessToken(ctx, &AccessToken{Token: "legacyAccessToken0123456789abcdefghijklmnopq",
		TokenType: "Bearer", ClientID: client.ClientID, UserID: "user-1", ExpiresAt: now.Add(time.Hour), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if rec, who := serveAuthed(t, svc, "legacyAccessToken0123456789abcdefghijklmnopq"); rec.Code != http.StatusOK || who == nil {
		t.Errorf("a plaintext-stored access token is refused: %d %s", rec.Code, rec.Body)
	}

	if err := svc.storage.StoreRefreshToken(ctx, &RefreshToken{Token: "legacyRefreshToken0123456789abcdefghijklmnop",
		ClientID: client.ClientID, UserID: "user-1", ExpiresAt: now.Add(time.Hour), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	rec := postToken(svc, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"legacyRefreshToken0123456789abcdefghijklmnop"},
		"client_id": {client.ClientID}, "client_secret": {"s3cret"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("a plaintext-stored refresh token is refused: %d %s", rec.Code, rec.Body)
	}
	if _, err := svc.storage.GetRefreshToken(ctx, "legacyRefreshToken0123456789abcdefghijklmnop"); !errors.Is(err, ErrTokenNotFound) {
		t.Errorf("the plaintext refresh token survived its rotation: %v", err)
	}
	// Its successor is stored hashed.
	if _, err := svc.storage.GetRefreshToken(ctx, tokenKey(decodeTokens(t, rec.Body.Bytes()).RefreshToken)); err != nil {
		t.Errorf("the rotated refresh token is not stored under its hash: %v", err)
	}
}

// The storage key of a token is not itself a token: someone holding a copy of the store
// cannot present a key, as it is, to get in.
func TestAStorageKeyIsNotACredential(t *testing.T) {
	svc, client, _ := fileStoreService(t)
	code, access, refresh := codeGrant(t, svc, client)
	_ = code

	if rec, _ := serveAuthed(t, svc, tokenKey(access)); rec.Code != http.StatusUnauthorized {
		t.Errorf("an access token's storage key was accepted as a bearer token: %d", rec.Code)
	}
	rec := postToken(svc, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokenKey(refresh)},
		"client_id": {client.ClientID}, "client_secret": {"s3cret"}})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a refresh token's storage key was accepted: %d %s", rec.Code, rec.Body)
	}

	_, challenge := pkcePair()
	verifier, _ := pkcePair()
	c, err := svc.tokenService.GenerateAuthorizationCode(client.ClientID, client.RedirectURIs[0], "mcp", challenge, PKCEMethodS256, "", "user-1")
	if err != nil {
		t.Fatal(err)
	}
	rec = postToken(svc, url.Values{"grant_type": {"authorization_code"}, "code": {tokenKey(c.Code)},
		"redirect_uri": {client.RedirectURIs[0]}, "client_id": {client.ClientID}, "client_secret": {"s3cret"},
		"code_verifier": {verifier}})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("a code's storage key was redeemed: %d %s", rec.Code, rec.Body)
	}
}

type tokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func decodeTokens(t *testing.T, body []byte) tokenPair {
	t.Helper()
	var tok tokenPair
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" || tok.RefreshToken == "" {
		t.Fatalf("token response %s: %v", body, err)
	}
	return tok
}
