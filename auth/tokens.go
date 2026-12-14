package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"time"
)

const (
	AccessTokenLength  = 32 // 256 bits
	RefreshTokenLength = 32
	AuthCodeLength     = 32
	ClientIDLength     = 16
	ClientSecretLength = 32

	AccessTokenTTL  = 1 * time.Hour
	RefreshTokenTTL = 24 * time.Hour * 30 // 30 days
	AuthCodeTTL     = 10 * time.Minute
)

// tokenKeyPrefix marks a storage key that is a hash of a code or token rather than the value
// itself. A value this server issues is base64url and so never contains ':'.
const tokenKeyPrefix = "sha256:"

// tokenKey is the key a code, access token or refresh token is stored under, and the value of
// the record's Code or Token field: a hash, so a copy of the store (a backup, a volume
// snapshot) holds no working credential. Stores see it as an opaque string.
func tokenKey(t string) string {
	sum := sha256.Sum256([]byte(t))
	return tokenKeyPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

// plaintextLookupAllowed reports whether a presented value may also be looked up under its own
// value, as codes and tokens were stored before v0.15.0. Never for a value with ':' in it: a
// storage key (tokenKey) copied out of the store must not work as a credential.
//
// TODO(v0.16.0): remove. A plaintext record outlives the upgrade by at most RefreshTokenTTL
// (30 days), so every release after 2027-01-31 can drop the fallback.
func plaintextLookupAllowed(t string) bool {
	return t != "" && !strings.Contains(t, ":")
}

// lookupByToken finds the record for a presented code or token, under its hash and then, for a
// record from before v0.15.0, under the value itself. It returns the record, the key it was
// found under, and ErrTokenNotFound when there is none; any other error is the store's own.
func lookupByToken[T any](ctx context.Context, presented string, get func(context.Context, string) (*T, error)) (*T, string, error) {
	key := tokenKey(presented)
	rec, err := get(ctx, key)
	if errors.Is(err, ErrTokenNotFound) && plaintextLookupAllowed(presented) {
		key = presented
		rec, err = get(ctx, key)
	}
	if err != nil {
		return nil, "", err
	}
	if rec == nil {
		return nil, "", ErrTokenNotFound
	}
	return rec, key, nil
}

// TokenTaker is implemented by stores that can claim a code or refresh token atomically: the
// record is read and deleted as one step, so of two concurrent callers exactly one gets it and
// the other gets ErrTokenNotFound. The token endpoint uses it to redeem a code, and to rotate a
// refresh token, exactly once even when several replicas share the store. A store without it
// gets a read followed by a delete, where two concurrent redemptions can both succeed.
// auth/storagetest checks a store that implements it.
type TokenTaker interface {
	TakeAuthCode(ctx context.Context, code string) (*AuthorizationCode, error)
	TakeRefreshToken(ctx context.Context, token string) (*RefreshToken, error)
}

// TokenService handles token generation and validation
type TokenService struct {
	issuer  string
	storage Storage
}

// NewTokenService creates a new token service
func NewTokenService(issuer string, storage Storage) *TokenService {
	return &TokenService{
		issuer:  issuer,
		storage: storage,
	}
}

// GenerateAccessToken creates a new access token. The record is stored under the token's hash;
// the one returned carries the token itself, for the response.
func (ts *TokenService) GenerateAccessToken(userID, clientID, scope, resource string) (*AccessToken, error) {
	token := generateSecureToken(AccessTokenLength)
	now := time.Now()
	accessToken := &AccessToken{
		Token:     tokenKey(token),
		TokenType: "Bearer",
		ClientID:  clientID,
		UserID:    userID,
		Scope:     scope,
		Resource:  resource,
		ExpiresAt: now.Add(AccessTokenTTL),
		CreatedAt: now,
	}
	if err := ts.storage.StoreAccessToken(context.Background(), accessToken); err != nil {
		return nil, err
	}
	issued := *accessToken
	issued.Token = token
	return &issued, nil
}

// GenerateRefreshToken creates a new refresh token, the first of a new sign-in. The record is
// stored under the token's hash; the one returned carries the token itself.
func (ts *TokenService) GenerateRefreshToken(userID, clientID, scope, resource string) (*RefreshToken, error) {
	return ts.storeRefreshToken(&RefreshToken{
		ClientID: clientID, UserID: userID, Scope: scope, Resource: resource,
		FamilyID: generateSecureToken(16),
	})
}

// storeRefreshToken gives rt a fresh token value and lifetime, stores it under the value's hash
// and returns a copy carrying the value. The caller sets the rest: owner, scope, family, chain.
func (ts *TokenService) storeRefreshToken(rt *RefreshToken) (*RefreshToken, error) {
	token := generateSecureToken(RefreshTokenLength)
	now := time.Now()
	rt.Token = tokenKey(token)
	rt.CreatedAt = now
	rt.ExpiresAt = now.Add(RefreshTokenTTL)
	if err := ts.storage.StoreRefreshToken(context.Background(), rt); err != nil {
		return nil, err
	}
	issued := *rt
	issued.Token = token
	return &issued, nil
}

// GenerateAuthorizationCode creates a new authorization code. The record is stored under the
// code's hash; the one returned carries the code itself, for the redirect.
func (ts *TokenService) GenerateAuthorizationCode(
	clientID, redirectURI, scope, codeChallenge, codeChallengeMethod, resource, userID string,
) (*AuthorizationCode, error) {
	code := generateSecureToken(AuthCodeLength)
	now := time.Now()
	authCode := &AuthorizationCode{
		Code:                tokenKey(code),
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		Scope:               scope,
		CodeChallenge:       codeChallenge,
		CodeChallengeMethod: codeChallengeMethod,
		Resource:            resource,
		UserID:              userID,
		ExpiresAt:           now.Add(AuthCodeTTL),
		CreatedAt:           now,
	}
	if err := ts.storage.StoreAuthCode(context.Background(), authCode); err != nil {
		return nil, err
	}
	issued := *authCode
	issued.Code = code
	return &issued, nil
}

// ValidateAccessToken checks if an access token is valid. It returns ErrTokenNotFound for a
// token the store does not have and ErrTokenExpired for one past its expiry; any other error is
// the store's own, returned as is, meaning the store could not answer (check with errors.Is).
// The record returned carries the presented token in Token, not its storage key.
func (ts *TokenService) ValidateAccessToken(token string) (*AccessToken, error) {
	accessToken, _, err := lookupByToken(context.Background(), token, ts.storage.GetAccessToken)
	if err != nil {
		return nil, err
	}
	if time.Now().After(accessToken.ExpiresAt) {
		return nil, ErrTokenExpired
	}
	found := *accessToken
	found.Token = token
	return &found, nil
}

// generateSecureToken generates a cryptographically secure random token
func generateSecureToken(length int) string {
	b := make([]byte, length)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// GenerateClientCredentials generates client_id and client_secret
func GenerateClientCredentials() (clientID, clientSecret string) {
	clientID = generateSecureToken(ClientIDLength)
	clientSecret = generateSecureToken(ClientSecretLength)
	return
}
