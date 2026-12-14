package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/spirilis/generic-go-mcp/logging"
	"github.com/spirilis/generic-go-mcp/transport"
)

// Compile-time assertion that AuthService satisfies transport.AuthProvider, the
// interface HTTPTransport uses to stay independent of this package.
var _ transport.AuthProvider = (*AuthService)(nil)

// Context keys
type contextKey string

const (
	ContextKeyUser        contextKey = "auth_user"
	ContextKeyAccessToken contextKey = "auth_access_token"
	ContextKeySession     contextKey = "auth_session"
	ContextKeyPrincipal   contextKey = "auth_principal"
)

// Middleware creates an HTTP middleware for token validation
func (svc *AuthService) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Extract Bearer token from Authorization header
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			logging.Debug("Auth failed: missing Authorization header", "remote_addr", r.RemoteAddr)
			svc.unauthorized(w, "Missing Authorization header")
			return
		}

		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || strings.ToLower(parts[0]) != "bearer" {
			logging.Debug("Auth failed: invalid Authorization header format", "remote_addr", r.RemoteAddr)
			svc.unauthorized(w, "Invalid Authorization header format")
			return
		}

		tokenStr := parts[1]

		// Validate token
		// Only a token the store does not have, or one that has expired, is a 401: that makes
		// the client refresh or sign in again. A store that cannot answer is a 503, so the
		// client retries with the token it has.
		accessToken, err := svc.tokenService.ValidateAccessToken(tokenStr)
		if err != nil {
			switch {
			case errors.Is(err, ErrTokenExpired):
				logging.Debug("Auth failed: token expired", "remote_addr", r.RemoteAddr)
				svc.unauthorized(w, "Access token expired")
			case errors.Is(err, ErrTokenNotFound):
				logging.Debug("Auth failed: invalid token", "remote_addr", r.RemoteAddr, "error", err)
				svc.unauthorized(w, "Invalid access token")
			default:
				logging.Error("Auth failed: reading the access token failed", "remote_addr", r.RemoteAddr, "error", err)
				svc.unavailable(w)
			}
			return
		}

		// A token issued to a client this server does not accept (allowedClients).
		if !svc.clientAllowed(accessToken.ClientID) {
			logging.Debug("Auth failed: the token's client is not allowed", "client_id", accessToken.ClientID,
				"remote_addr", r.RemoteAddr)
			svc.forbidden(w, "Tokens issued to this client are not accepted")
			return
		}

		// Get user
		user, err := svc.storage.GetUser(r.Context(), accessToken.UserID)
		if err != nil && !errors.Is(err, ErrUserNotFound) {
			logging.Error("Auth failed: reading the user failed", "user_id", accessToken.UserID,
				"remote_addr", r.RemoteAddr, "error", err)
			svc.unavailable(w)
			return
		}
		if err != nil || user == nil {
			logging.Debug("Auth failed: user not found", "user_id", accessToken.UserID, "remote_addr", r.RemoteAddr)
			svc.unauthorized(w, "User not found")
			return
		}

		// Admission and roles come from the current rules, evaluated against the identity
		// snapshot from the user's last login, so a config change applies to tokens already
		// issued.
		principal, admitted := svc.authorizeUser(user)
		if !admitted {
			if svc.reloginMayAdmit(user) {
				// Stored before v0.12.0 (which did not record orgs and teams) while a group
				// rule may well match, or under the provider's former issuer. A 401 makes the
				// client sign in again, which takes a fresh snapshot; a 403 would strand it.
				logging.Debug("Auth failed: no access rule matches the stored record, but a new sign-in may",
					"user_id", user.ID, "remote_addr", r.RemoteAddr)
				svc.unauthorized(w, "Sign in again")
				return
			}
			logging.Debug("Auth failed: no access rule matches the user",
				"user_id", user.ID, "provider", user.Provider, "remote_addr", r.RemoteAddr)
			svc.forbidden(w, "User is not authorized")
			return
		}

		principal.ClientID = accessToken.ClientID

		logging.Debug("Auth successful",
			"user_id", user.ID,
			"principal", principal.ID,
			"roles", principal.Roles,
			"client_id", accessToken.ClientID,
			"remote_addr", r.RemoteAddr)

		// Add to context
		ctx := r.Context()
		ctx = context.WithValue(ctx, ContextKeyUser, user)
		ctx = context.WithValue(ctx, ContextKeyAccessToken, accessToken)
		ctx = context.WithValue(ctx, ContextKeyPrincipal, principal)

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// unauthorized sends a 401 response with WWW-Authenticate header per RFC 9728
func (svc *AuthService) unauthorized(w http.ResponseWriter, message string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="MCP Server", `+
		`resource_metadata="`+svc.config.Issuer+`/.well-known/oauth-protected-resource"`)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	json.NewEncoder(w).Encode(map[string]string{
		"error":             "invalid_token",
		"error_description": message,
	})
}

// unavailable sends a 503 response for a request the auth store could not serve. It carries no
// WWW-Authenticate: the token may be perfectly good, and a client must not start a new sign-in.
func (svc *AuthService) unavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	json.NewEncoder(w).Encode(map[string]string{
		"error":             "temporarily_unavailable",
		"error_description": storeUnavailableMessage,
	})
}

// forbidden sends a 403 response for insufficient scope
func (svc *AuthService) forbidden(w http.ResponseWriter, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	json.NewEncoder(w).Encode(map[string]string{
		"error":             "insufficient_scope",
		"error_description": message,
	})
}

// GetUserFromContext retrieves the authenticated user from the request context
func GetUserFromContext(ctx context.Context) *User {
	user, ok := ctx.Value(ContextKeyUser).(*User)
	if !ok {
		return nil
	}
	return user
}

// UserFromContext implements transport.AuthProvider, adapting GetUserFromContext to
// the (id, login, ok) shape the transport package uses so it need not import auth.
func (svc *AuthService) UserFromContext(ctx context.Context) (id, login string, ok bool) {
	user := GetUserFromContext(ctx)
	if user == nil {
		return "", "", false
	}
	return user.ID, identityFromUser(user).Username, true
}

// GetAccessTokenFromContext retrieves the access token from the request context
func GetAccessTokenFromContext(ctx context.Context) *AccessToken {
	token, ok := ctx.Value(ContextKeyAccessToken).(*AccessToken)
	if !ok {
		return nil
	}
	return token
}
