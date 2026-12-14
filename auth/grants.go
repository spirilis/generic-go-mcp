package auth

import (
	"context"
	"errors"
	"time"

	"github.com/spirilis/generic-go-mcp/logging"
)

// replayGrace is how long after a refresh token is rotated a second use of it is refused
// without revoking its sign-in. A client that lost the response to its refresh and retries,
// or two processes sharing one credential refreshing at once, presents the old token within
// seconds; revoking for that would sign a legitimate user out. An intentional decision: see
// SECURITY-DESIGN-DECISIONS.md.
const replayGrace = 60 * time.Second

// now is the service's clock; tests set svc.clock.
func (svc *AuthService) now() time.Time {
	if svc.clock != nil {
		return svc.clock()
	}
	return time.Now()
}

// takeAuthCode claims a presented authorization code: it is gone from the store afterwards,
// whoever presents it next. ErrTokenNotFound when there is none to claim.
func (svc *AuthService) takeAuthCode(ctx context.Context, presented string) (*AuthorizationCode, error) {
	if taker, ok := svc.storage.(TokenTaker); ok {
		rec, _, err := lookupByToken(ctx, presented, taker.TakeAuthCode)
		return rec, err
	}
	rec, key, err := lookupByToken(ctx, presented, svc.storage.GetAuthCode)
	if err != nil {
		return nil, err
	}
	if err := svc.storage.DeleteAuthCode(ctx, key); err != nil {
		return nil, err
	}
	return rec, nil
}

// tombstoneKey is where the tombstone of a rotated refresh token is kept: never a key a
// presented token is looked up by, so even a store that drops fields it does not know cannot
// turn a tombstone back into a working token.
func tombstoneKey(presented string) string { return "rotated:" + tokenKey(presented) }

// takeRefreshToken claims a presented refresh token, returning the record and the key it was
// stored under.
func (svc *AuthService) takeRefreshToken(ctx context.Context, presented string) (*RefreshToken, string, error) {
	if taker, ok := svc.storage.(TokenTaker); ok {
		return lookupByToken(ctx, presented, taker.TakeRefreshToken)
	}
	rec, key, err := lookupByToken(ctx, presented, svc.storage.GetRefreshToken)
	if err != nil {
		return nil, "", err
	}
	if err := svc.storage.DeleteRefreshToken(ctx, key); err != nil {
		return nil, "", err
	}
	return rec, key, nil
}

// putBack stores a claimed refresh token again, for a grant that failed for a reason that
// is not the token's fault (the store could not answer, a wrong client presented it).
func (svc *AuthService) putBack(ctx context.Context, rt *RefreshToken) {
	if err := svc.storage.StoreRefreshToken(ctx, rt); err != nil {
		logging.Error("refresh grant: restoring a claimed refresh token failed; its client must sign in again",
			"client_id", rt.ClientID, "error", err)
	}
}

// replayed handles a rotated refresh token presented again, given its tombstone. Within
// replayGrace of the rotation nothing happens; after that, the sign-in it belongs to is
// revoked. Either way the grant fails.
func (svc *AuthService) replayed(ctx context.Context, tomb *RefreshToken) {
	since := svc.now().Sub(tomb.CreatedAt)
	if since < replayGrace {
		logging.Warn("refresh grant: a rotated refresh token was presented again within the grace period; nothing revoked",
			"family", shortID(tomb.FamilyID), "client_id", tomb.ClientID, "since", since.Round(time.Millisecond).String())
		return
	}
	logging.Warn("refresh grant: a rotated refresh token was replayed; revoking its sign-in",
		"family", shortID(tomb.FamilyID), "client_id", tomb.ClientID)
	if err := svc.revokeFrom(ctx, tomb); err != nil {
		logging.Error("refresh grant: revoking a replayed sign-in failed", "family", shortID(tomb.FamilyID), "error", err)
		return
	}
	if err := svc.storage.DeleteRefreshToken(ctx, tomb.Token); err != nil && !errors.Is(err, ErrTokenNotFound) {
		logging.Error("refresh grant: deleting a replayed tombstone failed", "family", shortID(tomb.FamilyID), "error", err)
	}
}

// revokeFrom deletes rt's access token and every refresh token after it in its chain, with
// their access tokens. The caller deletes rt itself only after revokeFrom succeeds, and
// descendants are removed from tail to head so a transient store error leaves the chain
// reachable on retry.
func (svc *AuthService) revokeFrom(ctx context.Context, rt *RefreshToken) error {
	var firstErr error
	keep := func(err error) {
		if err != nil && !errors.Is(err, ErrTokenNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	// Walk the chain first (at most a tombstone and the live token after it; the bound guards
	// a store that hands back a cycle).
	type link struct {
		key string // storage key of rec (empty for the caller-owned head rt)
		rec *RefreshToken
	}
	chain := []link{{rec: rt}}
	cur := rt
	for i := 0; cur != nil && cur.Next != "" && i < 8; i++ {
		next, err := svc.storage.GetRefreshToken(ctx, cur.Next)
		if err != nil {
			keep(err)
			break
		}
		if next == nil {
			break
		}
		chain = append(chain, link{key: cur.Next, rec: next})
		cur = next
	}
	// Delete from the tail back toward rt: each node's access token is removed before its
	// refresh record, and a node's refresh record is only removed once no error occurred on
	// it or any descendant, so a 503 retry can traverse the remaining links.
	for i := len(chain) - 1; i >= 0; i-- {
		if chain[i].rec.AccessKey != "" {
			keep(svc.storage.DeleteAccessToken(ctx, chain[i].rec.AccessKey))
		}
		if chain[i].key != "" && firstErr == nil {
			keep(svc.storage.DeleteRefreshToken(ctx, chain[i].key))
		}
	}
	return firstErr
}

// revokeLive revokes the sign-in a live refresh token belongs to: the access token issued with
// it, the tombstone of the token it replaced with that one's access token, and finally the live
// token itself. Deleting linked records before the entry-point key ensures that if a transient
// store error produces a 503, the client's retry still finds the entry point and finishes the
// revocation instead of answering 200 with live access tokens left behind.
func (svc *AuthService) revokeLive(ctx context.Context, rt *RefreshToken, key string) error {
	var firstErr error
	keep := func(err error) {
		if err != nil && !errors.Is(err, ErrTokenNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	if rt.AccessKey != "" {
		keep(svc.storage.DeleteAccessToken(ctx, rt.AccessKey))
	}
	if rt.Prev != "" {
		prev, err := svc.storage.GetRefreshToken(ctx, rt.Prev)
		if err != nil {
			keep(err)
		} else if prev != nil {
			prevErr := false
			if prev.AccessKey != "" {
				if derr := svc.storage.DeleteAccessToken(ctx, prev.AccessKey); derr != nil && !errors.Is(derr, ErrTokenNotFound) {
					keep(derr)
					prevErr = true
				}
			}
			if !prevErr {
				keep(svc.storage.DeleteRefreshToken(ctx, rt.Prev))
			}
		}
	}
	if firstErr == nil {
		keep(svc.storage.DeleteRefreshToken(ctx, key))
	}
	return firstErr
}

// shortID is the first 8 characters of an identifier that must not be logged whole.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
