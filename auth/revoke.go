package auth

import (
	"context"
	"errors"
	"net/http"

	"github.com/spirilis/generic-go-mcp/logging"
)

// handleRevoke implements RFC 7009 token revocation. A client revokes a token it holds:
//   - a refresh token revokes its sign-in: the token, the access token issued with it, and the
//     tombstone of the token it replaced with that one's access token;
//   - an access token revokes only itself.
//
// token_type_hint only decides which kind is looked up first. A token the server does not know,
// or that has expired, is answered 200 like a revoked one, as §2.2 requires; a token issued to
// another client is refused. A store that cannot answer is a 503, so the client retries.
func (svc *AuthService) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBodyBytes)
	if err := r.ParseForm(); err != nil {
		svc.tokenError(w, "invalid_request", "Invalid or oversized request")
		return
	}
	clientID := r.PostFormValue("client_id")
	if errCode, desc := svc.authenticateClient(r.Context(), clientID, r.PostFormValue("client_secret")); errCode != "" {
		svc.tokenError(w, errCode, desc)
		return
	}
	token := r.PostFormValue("token")
	if token == "" {
		svc.tokenError(w, "invalid_request", "token is required")
		return
	}

	kinds := []func(context.Context, string, string) (bool, error){svc.revokeRefresh, svc.revokeAccess}
	if r.PostFormValue("token_type_hint") == "access_token" {
		kinds[0], kinds[1] = kinds[1], kinds[0]
	}
	for _, revoke := range kinds {
		found, err := revoke(r.Context(), clientID, token)
		if errors.Is(err, errOtherClientsToken) {
			svc.tokenError(w, "unauthorized_client", "The token was not issued to this client")
			return
		}
		if err != nil {
			logging.Error("revocation: the store could not answer", "error", err)
			svc.tokenError(w, "temporarily_unavailable", storeUnavailableMessage)
			return
		}
		if found {
			break
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

var errOtherClientsToken = errors.New("token issued to another client")

// revokeRefresh revokes the sign-in of a refresh token (live or rotated) and reports whether
// there was one.
func (svc *AuthService) revokeRefresh(ctx context.Context, clientID, token string) (bool, error) {
	rt, key, err := lookupByToken(ctx, token, svc.storage.GetRefreshToken)
	if errors.Is(err, ErrTokenNotFound) {
		tomb, terr := svc.storage.GetRefreshToken(ctx, tombstoneKey(token))
		if errors.Is(terr, ErrTokenNotFound) || (terr == nil && tomb == nil) {
			return false, nil
		}
		if terr != nil {
			return false, terr
		}
		if tomb.ClientID != clientID {
			return false, errOtherClientsToken
		}
		if err := svc.revokeFrom(ctx, tomb); err != nil {
			return false, err
		}
		if err := svc.storage.DeleteRefreshToken(ctx, tomb.Token); err != nil && !errors.Is(err, ErrTokenNotFound) {
			return false, err
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if rt.ClientID != clientID {
		return false, errOtherClientsToken
	}
	logging.Info("revocation: a client revoked its sign-in", "family", shortID(rt.FamilyID), "client_id", clientID)
	return true, svc.revokeLive(ctx, rt, key)
}

// revokeAccess deletes an access token and reports whether there was one.
func (svc *AuthService) revokeAccess(ctx context.Context, clientID, token string) (bool, error) {
	at, key, err := lookupByToken(ctx, token, svc.storage.GetAccessToken)
	if errors.Is(err, ErrTokenNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if at.ClientID != clientID {
		return false, errOtherClientsToken
	}
	if err := svc.storage.DeleteAccessToken(ctx, key); err != nil && !errors.Is(err, ErrTokenNotFound) {
		return false, err
	}
	return true, nil
}
