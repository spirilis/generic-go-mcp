package auth

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/spirilis/generic-go-mcp/logging"
)

// Limits on what the unauthenticated OAuth endpoints accept and keep. Without them anyone who
// can reach /register or /authorize can fill memory and the token store.
const (
	maxOAuthBodyBytes    = 64 << 10 // request bodies of /register, /authorize, /token
	maxRedirectURIs      = 16
	maxURILen            = 2048
	maxClientNameLen     = 256
	maxStateLen          = 4096
	maxScopeLen          = 2048
	maxChallengeLen      = 256
	maxDynamicClients    = 2000
	unusedClientMaxAge   = 24 * time.Hour
	sweepInterval        = 10 * time.Minute
	registrationScopeMax = 64

	// At the client cap, registrations never used for pressureClientAge make room: long enough
	// for a client to send its user through sign-in, short enough that filling the cap takes
	// thousands of registrations every quarter hour rather than a trickle over a day.
	pressureClientAge = 15 * time.Minute
	// pressureSweepEvery bounds how often /register at the cap may run that sweep, which reads
	// the whole store.
	pressureSweepEvery = time.Minute

	// /register is rate limited overall, as a token bucket: registerBurst at once, then
	// registerPerMin a minute. Real clients register once per connector. At this rate, at most
	// registerBurst + registerPerMin*15 (1020) registrations can be new within pressureClientAge,
	// so never-used ones cannot fill maxDynamicClients. There is no per-address limit: behind a
	// reverse proxy every request has the proxy's address.
	registerBurst  = 120
	registerPerMin = 60
)

// registrationProblem returns why a registration request is too large, or "".
func registrationProblem(req *ClientRegistrationRequest) string {
	switch {
	case len(req.RedirectURIs) > maxRedirectURIs:
		return "too many redirect_uris"
	case len(req.ClientName) > maxClientNameLen:
		return "client_name is too long"
	case len(req.ClientURI) > maxURILen || len(req.LogoURI) > maxURILen:
		return "client_uri or logo_uri is too long"
	case len(req.Scope) > registrationScopeMax || len(strings.Join(req.Scope, " ")) > maxScopeLen:
		return "scope is too long"
	}
	for _, u := range req.RedirectURIs {
		if len(u) > maxURILen {
			return "a redirect_uri is too long"
		}
	}
	return ""
}

// authorizeProblem returns why an authorization request is too large, or "".
func authorizeProblem(state, scope, resource, challenge, method, redirectURI string) string {
	switch {
	case len(state) > maxStateLen:
		return "state is too long"
	case len(scope) > maxScopeLen:
		return "scope is too long"
	case len(resource) > maxURILen || len(redirectURI) > maxURILen:
		return "resource or redirect_uri is too long"
	case len(challenge) > maxChallengeLen || len(method) > 16:
		return "code_challenge is too long"
	}
	return ""
}

// dynamicClientCount counts self-registered clients.
func (svc *AuthService) dynamicClientCount(ctx context.Context) (int, error) {
	clients, err := svc.storage.ListClients(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range clients {
		if !c.IsStatic {
			n++
		}
	}
	return n, nil
}

// pressureSweep is the state of the sweep /register runs at the client cap.
type pressureSweep struct {
	mu   sync.Mutex
	last time.Time
}

// relieveClientPressure runs, at most once every pressureSweepEvery, a sweep that drops
// self-registered clients unused for pressureClientAge instead of unusedClientMaxAge. It reports
// whether it ran. It also evicts never-used registrations (evictNeverUsedClients), which works
// for a store without Sweeper too.
func (svc *AuthService) relieveClientPressure(ctx context.Context) bool {
	sw, ok := svc.storage.(Sweeper)
	svc.pressure.mu.Lock()
	defer svc.pressure.mu.Unlock()
	now := time.Now()
	if now.Sub(svc.pressure.last) < pressureSweepEvery {
		return false
	}
	svc.pressure.last = now
	n := 0
	if ok {
		swept, err := sw.Sweep(ctx, now, pressureClientAge)
		if err != nil {
			logging.Warn("sweep at the client registration cap failed", "error", err)
		}
		n += swept
	}
	n += svc.evictNeverUsedClients(ctx, now)
	logging.Warn("client registration cap reached: removed registrations unused for a quarter hour",
		"removed", n, "cap", maxDynamicClients)
	return true
}

// evictNeverUsedClients deletes the NeverUsed clients created more than pressureClientAge
// before now, and returns how many. Unlike the Sweeper, it ignores pending authorizations that
// name them: anyone can create those, so they must not keep a client alive at the cap. A user
// mid sign-in with such a client gets "unknown client" and its client registers again.
func (svc *AuthService) evictNeverUsedClients(ctx context.Context, now time.Time) int {
	clients, err := svc.storage.ListClients(ctx)
	if err != nil {
		logging.Warn("evicting never-used clients: listing clients failed", "error", err)
		return 0
	}
	n := 0
	for _, c := range clients {
		if c.IsStatic || !c.NeverUsed || now.Sub(c.CreatedAt) < pressureClientAge {
			continue
		}
		if err := svc.storage.DeleteClient(ctx, c.ClientID); err != nil && !errors.Is(err, ErrClientNotFound) {
			logging.Warn("evicting a never-used client failed", "error", err)
			continue
		}
		n++
	}
	return n
}

// tokenBucket is one rate limit: burst tokens, refilled at perMin a minute.
type tokenBucket struct {
	tokens float64
	last   time.Time
}

// take spends a token if there is one; otherwise it reports how long until there is.
func (b *tokenBucket) take(now time.Time, burst, perMin float64) (bool, time.Duration) {
	if b.last.IsZero() {
		b.tokens = burst
	} else if now.After(b.last) {
		b.tokens = min(burst, b.tokens+now.Sub(b.last).Minutes()*perMin)
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / perMin * float64(time.Minute))
}

// registrationLimiter limits /register overall.
type registrationLimiter struct {
	mu     sync.Mutex
	bucket tokenBucket
}

// allow spends a registration, or reports how long to wait.
func (l *registrationLimiter) allow(now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bucket.take(now, registerBurst, registerPerMin)
}

// startSweeper removes expired records now and then every sweepInterval, until stop is closed.
func (svc *AuthService) startSweeper() {
	sw, ok := svc.storage.(Sweeper)
	if !ok {
		return
	}
	svc.stopSweep = make(chan struct{})
	svc.sweepDone = make(chan struct{})
	go func() {
		defer close(svc.sweepDone)
		t := time.NewTicker(sweepInterval)
		defer t.Stop()
		for {
			if n, err := sw.Sweep(context.Background(), time.Now(), unusedClientMaxAge); err != nil {
				logging.Warn("auth store sweep failed", "error", err)
			} else if n > 0 {
				logging.Debug("auth store sweep removed expired records", "count", n)
			}
			select {
			case <-svc.stopSweep:
				return
			case <-t.C:
			}
		}
	}()
}

// stopSweeper ends the background sweep and waits for it.
func (svc *AuthService) stopSweeper() {
	if svc.stopSweep != nil {
		close(svc.stopSweep)
		<-svc.sweepDone
		svc.stopSweep = nil
	}
}

// Sweep deletes expired authorization requests, pending consents, codes and tokens, and
// self-registered clients older than unusedClientAge that hold no consent, token, code or
// pending request. It returns how many records it removed.
//
// bbolt reuses the freed pages, so the file stops growing; it does not shrink. Compact
// rewrites the file to give the space back.
func (s *BoltStorage) Sweep(ctx context.Context, now time.Time, unusedClientAge time.Duration) (int, error) {
	removed := 0
	err := s.update(func(tx *bolt.Tx) error {
		inUse := map[string]bool{}
		for _, name := range []string{BucketAuthRequests, BucketPendingConsents, BucketAuthCodes, BucketAccessTokens, BucketRefreshTokens} {
			b := tx.Bucket([]byte(name))
			var dead [][]byte
			err := b.ForEach(func(k, v []byte) error {
				var rec struct {
					ExpiresAt time.Time `json:"expires_at"`
					ClientID  string    `json:"client_id"`
					Request   struct {
						ClientID string `json:"client_id"`
					} `json:"request"`
				}
				if json.Unmarshal(v, &rec) != nil {
					return nil // not ours to judge
				}
				if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
					dead = append(dead, append([]byte(nil), k...))
					return nil
				}
				inUse[rec.ClientID] = true
				inUse[rec.Request.ClientID] = true
				return nil
			})
			if err != nil {
				return err
			}
			for _, k := range dead {
				if err := b.Delete(k); err != nil {
					return err
				}
			}
			removed += len(dead)
		}
		// A remembered consent keeps its client: the key is userID NUL clientID.
		if err := tx.Bucket([]byte(BucketConsents)).ForEach(func(k, _ []byte) error {
			if i := strings.IndexByte(string(k), 0); i >= 0 {
				inUse[string(k[i+1:])] = true
			}
			return nil
		}); err != nil {
			return err
		}
		clients := tx.Bucket([]byte(BucketClients))
		var dead [][]byte
		if err := clients.ForEach(func(k, v []byte) error {
			var c RegisteredClient
			if json.Unmarshal(v, &c) != nil || c.IsStatic || inUse[c.ClientID] {
				return nil
			}
			if now.Sub(c.CreatedAt) > unusedClientAge {
				dead = append(dead, append([]byte(nil), k...))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range dead {
			if err := clients.Delete(k); err != nil {
				return err
			}
		}
		removed += len(dead)
		return nil
	})
	return removed, err
}
