package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/spirilis/generic-go-mcp/config"
	"github.com/spirilis/generic-go-mcp/logging"
)

// AuthService is the main entry point for all auth operations
type AuthService struct {
	config       *config.AuthConfig
	storage      Storage
	tokenService *TokenService

	// providers are the identity providers users sign in with, in config order (the order the
	// chooser lists them); providerByName indexes them.
	providers      []Provider
	providerByName map[string]Provider

	// logos are the images on the chooser's buttons (WithProviderLogos), as data: URIs by
	// provider name. Empty means none.
	logos map[string]template.URL

	// bg runs the providers' background fetches; Close stops them.
	bg *background

	// access is the compiled rule set every login and every request is checked against.
	access *accessPolicy

	// roles are the roles the application declared (WithRoles).
	roles []Role

	// adminRole is the role the admin API requires (WithAdminRole). adminForAll serves it to
	// every admitted user instead, as before v0.12.0; only the pure legacy form, with no admin
	// role named, gets that. With neither the admin API is not served.
	adminRole   string
	adminForAll bool

	// identityMaxAge is config.AccessConfig.IdentityMaxAge (0: the refresh token lifetime).
	identityMaxAge time.Duration

	// trustedClients are the client IDs pre-registered in config. The operator vetted their
	// redirect URIs, so they skip the consent screen. Membership is deliberately not
	// RegisteredClient.IsStatic: /admin/clients sets that too, for clients no operator reviewed.
	trustedClients map[string]bool

	// allowedRedirectHosts is config.RegistrationConfig.AllowedRedirectHosts, normalized. Empty
	// means /register accepts any redirect host.
	allowedRedirectHosts map[string]bool

	// stopSweep ends the background sweep of expired records; sweepDone closes when it has.
	stopSweep, sweepDone chan struct{}

	// pressure throttles the sweep /register runs at the client cap.
	pressure pressureSweep

	// registrations rate-limits /register.
	registrations registrationLimiter

	// allowedClients, when non-nil, are the only clients whose tokens are accepted.
	allowedClients map[string]bool

	// clock, when set by a test, stands in for time.Now where a grant compares times.
	clock func() time.Time
}

// openConfiguredStorage opens the store auth.storage names.
func openConfiguredStorage(cfg config.StorageConfig) (Storage, error) {
	switch cfg.Type {
	case "", "bolt":
		return NewBoltStorage(cfg.DBPath)
	case "file":
		if cfg.Dir == "" {
			return nil, fmt.Errorf(`auth.storage.type "file" needs auth.storage.dir`)
		}
		return NewFileStorage(cfg.Dir)
	default:
		return nil, fmt.Errorf(`unknown auth.storage.type %q (want "bolt" or "file")`, cfg.Type)
	}
}

// NewAuthService creates a new authentication service. It refuses to start on any
// configuration error: an unknown provider or role in a rule, an unreadable secret file, and
// the rest that config.AuthConfig.Resolve and the role checks reject.
func NewAuthService(cfg *config.AuthConfig, opts ...Option) (_ *AuthService, err error) {
	var o serviceOptions
	for _, opt := range opts {
		opt(&o)
	}
	// The store (one passed with WithStorage, or the bolt file once opened) is closed on any
	// failure.
	storage := o.storage
	defer func() {
		if err != nil && storage != nil {
			storage.Close()
		}
	}()
	if cfg == nil {
		return nil, fmt.Errorf("auth config is required")
	}

	// Validate before opening storage, so a bad entry fails startup without leaving the database
	// open.
	allowedHosts, err := normalizeRedirectHosts(cfg.Registration.AllowedRedirectHosts)
	if err != nil {
		return nil, err
	}
	resolved, err := cfg.Resolve()
	if err != nil {
		return nil, err
	}
	access, err := compileAccess(resolved, o.roles, o.adminRole)
	if err != nil {
		return nil, err
	}

	logos, err := resolveLogos(o.providerLogos, resolved.Providers)
	if err != nil {
		return nil, err
	}

	// Providers do no network I/O here: an unreachable IdP must not stop the server starting.
	bg := newBackground()
	providers := make([]Provider, 0, len(resolved.Providers))
	byName := make(map[string]Provider, len(resolved.Providers))
	for _, p := range resolved.Providers {
		prov, err := newProvider(p, bg)
		if err != nil {
			bg.Close()
			return nil, err
		}
		providers = append(providers, prov)
		byName[p.Name] = prov
	}

	if storage == nil {
		opened, err := openConfiguredStorage(cfg.Storage)
		if err != nil {
			bg.Close()
			return nil, fmt.Errorf("failed to create storage: %w", err)
		}
		storage = opened
	}
	if err := checkStoredIssuers(storage, resolved.Providers); err != nil {
		bg.Close()
		return nil, err
	}

	svc := &AuthService{
		config:               cfg,
		storage:              storage,
		providers:            providers,
		providerByName:       byName,
		logos:                logos,
		bg:                   bg,
		tokenService:         NewTokenService(cfg.Issuer, storage),
		access:               access,
		roles:                slices.Clone(o.roles),
		adminRole:            o.adminRole,
		adminForAll:          o.adminRole == "" && resolved.LegacyForm,
		identityMaxAge:       resolved.IdentityMaxAge,
		trustedClients:       make(map[string]bool, len(cfg.Clients)),
		allowedRedirectHosts: allowedHosts,
	}
	var allowed []string
	if cfg.Access != nil {
		allowed = append(allowed, cfg.Access.AllowedClients...)
	}
	allowed = append(allowed, o.allowedClients...)
	if len(allowed) > 0 {
		svc.allowedClients = make(map[string]bool, len(allowed))
		for _, id := range allowed {
			if strings.TrimSpace(id) == "" || id != strings.TrimSpace(id) {
				svc.bg.Close()
				return nil, fmt.Errorf("allowedClients: invalid empty or whitespace-padded client ID %q", id)
			}
			svc.allowedClients[id] = true
		}
	}

	// Rules that admit everyone (including the legacy empty allowlist) and providers no rule
	// admits from are legitimate, but dangerous or surprising to hit by accident on a deployed
	// server, so make them loud rather than silent.
	access.warn(resolved)

	// Initialize static clients from config, after removing the ones config no longer lists.
	if err := svc.removeUnlistedConfigClients(context.Background(), cfg.Clients); err != nil {
		svc.bg.Close()
		return nil, err
	}
	for _, client := range cfg.Clients {
		svc.trustedClients[client.ClientID] = true
		err := svc.storage.StoreClient(context.Background(), &RegisteredClient{
			ClientID:                client.ClientID,
			ClientSecret:            hashSecret(client.ClientSecret),
			ClientName:              client.Name,
			RedirectURIs:            client.RedirectURIs,
			Scopes:                  client.Scopes,
			GrantTypes:              []string{"authorization_code", "refresh_token"},
			ResponseTypes:           []string{"code"},
			TokenEndpointAuthMethod: "client_secret_post",
			IsStatic:                true,
			Source:                  ClientSourceConfig,
			CreatedAt:               time.Now(),
		})
		if err != nil {
			svc.bg.Close()
			return nil, fmt.Errorf("failed to store static client %s: %w", client.ClientID, err)
		}
	}

	svc.startSweeper()
	return svc, nil
}

// Close closes the auth service and releases resources. Background work (the sweep, OIDC
// discovery and key refresh) has stopped by the time it returns.
func (svc *AuthService) Close() error {
	svc.bg.Close()
	svc.stopSweeper()
	if svc.storage != nil {
		return svc.storage.Close()
	}
	return nil
}

// User represents an authenticated user
type User struct {
	ID            string   `json:"id"`
	GitHubLogin   string   `json:"github_login"`
	GitHubID      int64    `json:"github_id"`
	Email         string   `json:"email,omitempty"`
	Name          string   `json:"name,omitempty"`
	AvatarURL     string   `json:"avatar_url,omitempty"`
	Organizations []string `json:"organizations,omitempty"`
	Teams         []string `json:"teams,omitempty"` // Format: "org/team"

	// The identity snapshot, rewritten at each browser login and evaluated against the access
	// rules on every request. A record from before v0.12.0 has none of these: it is a GitHub
	// user (Provider "" reads as "github") whose groups were never recorded, which
	// LastLoginAt.IsZero() identifies.
	//
	// (Provider, Issuer, Subject) is the record's identity key: an OIDC user is found by it at
	// login, never by email or username. Issuer is the OIDC issuer, or the GitHub web URL.
	Provider      string    `json:"provider,omitempty"`
	Issuer        string    `json:"issuer,omitempty"`
	Subject       string    `json:"subject,omitempty"`
	Username      string    `json:"username,omitempty"`
	EmailVerified bool      `json:"email_verified,omitempty"`
	Groups        []string  `json:"groups,omitempty"`
	LastLoginAt   time.Time `json:"last_login_at,omitzero"`
}

// AuthorizationCode represents a pending authorization code
type AuthorizationCode struct {
	Code                string    `json:"code"`
	ClientID            string    `json:"client_id"`
	RedirectURI         string    `json:"redirect_uri"`
	Scope               string    `json:"scope"`
	CodeChallenge       string    `json:"code_challenge"`
	CodeChallengeMethod string    `json:"code_challenge_method"`
	Resource            string    `json:"resource,omitempty"` // RFC 8707
	UserID              string    `json:"user_id"`
	ExpiresAt           time.Time `json:"expires_at"`
	CreatedAt           time.Time `json:"created_at"`
}

// AccessToken represents an issued access token
type AccessToken struct {
	Token     string    `json:"token"`
	TokenType string    `json:"token_type"` // "Bearer"
	ClientID  string    `json:"client_id"`
	UserID    string    `json:"user_id"`
	Scope     string    `json:"scope"`
	Resource  string    `json:"resource,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// RefreshToken represents a refresh token
type RefreshToken struct {
	Token     string    `json:"token"`
	ClientID  string    `json:"client_id"`
	UserID    string    `json:"user_id"`
	Scope     string    `json:"scope"`
	Resource  string    `json:"resource,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`

	// LegacyAgeFrom is when the refresh chain of a user with no recorded login (a record from
	// before v0.12.0) first refreshed after the upgrade. It is carried across rotations and
	// stands in for User.LastLoginAt in the identityMaxAge check, so such a user too must sign
	// in again within identityMaxAge of the upgrade. It lives on the token, not the user, so
	// the refresh grant never rewrites a user record a concurrent login may be updating.
	LegacyAgeFrom time.Time `json:"legacy_age_from,omitzero"`

	// FamilyID names the sign-in this token descends from: set when a code is redeemed and
	// carried through every rotation. Empty for a token issued before v0.15.0.
	FamilyID string `json:"family_id,omitempty"`
	// AccessKey is the storage key of the access token issued together with this one, revoked
	// with the family.
	AccessKey string `json:"access_key,omitempty"`
	// Prev is the key of the tombstone left by the token this one replaced, deleted when this
	// one is rotated in turn, so a family holds at most one tombstone.
	Prev string `json:"prev,omitempty"`
	// Next is set on a tombstone: the key of the token it was exchanged for. A tombstone is
	// stored under tombstoneKey, never under a key a presented token is looked up by, and its
	// CreatedAt is when it was rotated. Presenting a rotated token is a replay (see
	// SECURITY-DESIGN-DECISIONS.md).
	Next string `json:"next,omitempty"`
}

// RegisteredClient represents an OAuth client (dynamic or static)
type RegisteredClient struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"` // Hashed
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri,omitempty"`
	LogoURI                 string   `json:"logo_uri,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	Scopes                  []string `json:"scope,omitempty"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	IsStatic                bool     `json:"is_static"` // True if from config or admin endpoint
	// Source says where a static client came from: ClientSourceConfig or ClientSourceAdmin.
	// Empty for self-registered clients, and for static clients stored before v0.14.1.
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// NeverUsed is set on a self-registered client until its first authorization code is
	// issued. At the client cap, such clients older than a quarter hour are evicted whatever
	// pending authorizations name them. Unset on clients stored before v0.15.0, which that
	// eviction therefore never touches.
	NeverUsed bool `json:"never_used,omitempty"`
}

// Values of RegisteredClient.Source.
const (
	// ClientSourceConfig marks a client from auth.clients. At startup, one no longer listed
	// there is deleted.
	ClientSourceConfig = "config"
	// ClientSourceAdmin marks a client made through POST /admin/clients.
	ClientSourceAdmin = "admin"
)

// AuthSession ties MCP sessions to authenticated users
type AuthSession struct {
	SessionID   string    `json:"session_id"`
	UserID      string    `json:"user_id"`
	ClientID    string    `json:"client_id"`
	AccessToken string    `json:"access_token"`
	CreatedAt   time.Time `json:"created_at"`
	LastUsedAt  time.Time `json:"last_used_at"`
}

// PendingAuthRequest represents a pending OAuth authorization request
type PendingAuthRequest struct {
	ID                  string    `json:"id"`
	ClientID            string    `json:"client_id"`
	RedirectURI         string    `json:"redirect_uri"`
	Scope               string    `json:"scope"`
	State               string    `json:"state"`
	CodeChallenge       string    `json:"code_challenge"`
	CodeChallengeMethod string    `json:"code_challenge_method"`
	Resource            string    `json:"resource,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	ExpiresAt           time.Time `json:"expires_at"`

	// The sign-in at the identity provider. Provider is empty while the user is on the
	// chooser page (and on requests stored before v0.12.0, which all went to GitHub). Nonce
	// and UpstreamVerifier (PKCE toward the IdP) are fresh for each redirect to a provider.
	Provider         string `json:"provider,omitempty"`
	Nonce            string `json:"nonce,omitempty"`
	UpstreamVerifier string `json:"upstream_verifier,omitempty"`
}

// PendingConsent is an authorization that has passed the provider login and the access rules, parked
// until the user approves or denies the requesting client on the consent screen.
type PendingConsent struct {
	ID string `json:"id"`

	// BindingHash is the SHA-256 of the consent cookie set on the browser that was shown the
	// consent screen. The approval must come back from that same browser.
	BindingHash string `json:"binding_hash"`

	UserID    string             `json:"user_id"`
	Request   PendingAuthRequest `json:"request"`
	ExpiresAt time.Time          `json:"expires_at"`
}

// normalizeRedirectHosts validates config.RegistrationConfig.AllowedRedirectHosts and returns it
// as a lowercase set. Entries must be bare hostnames. A URL, a host:port or a path is rejected
// rather than silently never matching: an allowlist that matches nothing would lock out every
// client, and one that was meant to be narrower than it is would pass review unnoticed.
func normalizeRedirectHosts(hosts []string) (map[string]bool, error) {
	set := make(map[string]bool, len(hosts))
	for _, h := range hosts {
		host := strings.ToLower(strings.TrimSpace(h))
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]") // "[::1]" -> "::1"
		switch {
		case host == "":
			return nil, fmt.Errorf("auth.registration.allowedRedirectHosts: empty entry")
		case strings.ContainsAny(host, "/?#@"),
			strings.Contains(host, ":") && net.ParseIP(host) == nil:
			return nil, fmt.Errorf("auth.registration.allowedRedirectHosts: %q must be a bare hostname "+
				"(e.g. \"claude.ai\" or \"localhost\"), with no scheme, port or path", h)
		}
		set[host] = true
	}
	return set, nil
}

// hashSecret hashes a secret using SHA-256
func hashSecret(secret string) string {
	hash := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(hash[:])
}

// verifySecret checks if a secret matches a hashed value, comparing in constant time so a
// timing side channel can't be used to probe the stored hash.
func verifySecret(secret, hashedSecret string) bool {
	return subtle.ConstantTimeCompare([]byte(hashSecret(secret)), []byte(hashedSecret)) == 1
}

// authenticateClient authenticates the client presenting itself at the token endpoint.
// It returns empty strings on success, and otherwise the OAuth error code for the token
// endpoint to answer with ("invalid_client", or "temporarily_unavailable" when the store
// could not be read) and a human-readable error_description.
//
// A client registered with a stored secret is confidential (client_secret_post) and MUST
// present the matching secret. A client with no stored secret is public and authenticates
// by PKCE alone (verified separately, per grant), so an empty stored secret is not a
// bypass — it is the marker of a public client.
func (svc *AuthService) authenticateClient(ctx context.Context, clientID, clientSecret string) (errCode, description string) {
	client, err := svc.storage.GetClient(ctx, clientID)
	if err != nil && !errors.Is(err, ErrClientNotFound) {
		logging.Error("token endpoint: reading the client failed", "error", err)
		return "temporarily_unavailable", storeUnavailableMessage
	}
	if client == nil || err != nil {
		return "invalid_client", "Unknown client"
	}
	if !svc.clientAllowed(clientID) {
		return "unauthorized_client", "This server does not accept this client"
	}
	if client.ClientSecret != "" && !verifySecret(clientSecret, client.ClientSecret) {
		return "invalid_client", "Invalid client credentials"
	}
	return "", ""
}

// clientAllowed reports whether tokens issued to clientID are accepted (allowedClients).
func (svc *AuthService) clientAllowed(clientID string) bool {
	return svc.allowedClients == nil || svc.allowedClients[clientID]
}

// validateRedirectURI checks if a redirect URI matches one of the registered URIs
func (svc *AuthService) validateRedirectURI(client *RegisteredClient, redirectURI string) bool {
	for _, uri := range client.RedirectURIs {
		if uri == redirectURI {
			return true
		}
	}
	return false
}

// removeUnlistedConfigClients deletes the clients an earlier start stored from auth.clients that
// the configuration no longer lists: removing a client from the file must revoke it, or its
// secret keeps working. A static client stored before Source existed cannot be told apart from
// one made through /admin/clients, so it is kept, and named in a warning.
func (svc *AuthService) removeUnlistedConfigClients(ctx context.Context, listed []config.StaticClient) error {
	want := make(map[string]bool, len(listed))
	for _, c := range listed {
		want[c.ClientID] = true
	}
	clients, err := svc.storage.ListClients(ctx)
	if err != nil {
		return fmt.Errorf("failed to list stored clients: %w", err)
	}
	for _, c := range clients {
		if !c.IsStatic || want[c.ClientID] {
			continue
		}
		switch c.Source {
		case ClientSourceConfig:
			if err := svc.storage.DeleteClient(ctx, c.ClientID); err != nil && !errors.Is(err, ErrClientNotFound) {
				return fmt.Errorf("failed to remove client %s, no longer in auth.clients: %w", c.ClientID, err)
			}
			logging.Info("removed a client no longer listed in auth.clients", "client_id", c.ClientID)
		case "":
			logging.Warn("a static client predates source tracking and is not in auth.clients; "+
				"if config made it, delete it with DELETE /admin/clients/{id}", "client_id", c.ClientID)
		}
	}
	return nil
}
