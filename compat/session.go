package compat

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/spirilis/generic-go-mcp/mcp"
	"github.com/spirilis/generic-go-mcp/transport"
)

// stdioSessionKey is the reserved session id for stdio's one implicit session. A byte
// stream has no headers to carry a session id, and it doesn't need one: on stdio the
// connection is the process, so there is exactly one session, keyed by the empty string.
const stdioSessionKey = ""

// defaultSessionTTL is used when Config.SessionTTL is zero.
const defaultSessionTTL = 30 * time.Minute

// maxLegacySessions caps the store so a client re-handshaking in a loop cannot grow it
// without bound. A few hundred is plenty for the compatibility window this overlay exists
// to cover.
const maxLegacySessions = 256

// maxSessionsPerPrincipal is one principal's share of maxLegacySessions when sessions are
// bound to principals (Config.PrincipalFromContext set). A principal at its share gives up
// its own least-recently-used session; nobody's churn ever evicts someone else's. Without
// principals there is only the anonymous one, whose share is the whole store.
const maxSessionsPerPrincipal = 16

// maxClientInfoField bounds the clientInfo name and version a session keeps.
const maxClientInfoField = 256

// idleEvictAfter is how long a session must go unused before a full store may evict it for
// a principal that holds none: a full store then turns away a newcomer only while every
// session is in use, rather than for a whole TTL. One principal cannot use this to evict
// others, since its own share is capped and its own sessions are fresh.
const idleEvictAfter = 5 * time.Minute

// errSessionsFull is create's answer when the store is full and the caller has no session of
// its own to give up.
var errSessionsFull = errors.New("too many legacy sessions")

// errSessionNotFound is StreamNotifications' answer for an id naming no live session of the
// caller's.
var errSessionNotFound = errors.New("session not found")

// legacySession is what a legacy "initialize" handshake establishes and every later
// request on that session recalls — the connection-scoped revisions declare client
// capabilities once, at the handshake, and every later request trusts what was agreed
// then.
//
// Everything below except lastSeen, terminated and the stream fields is set once at creation
// and never mutated afterward, so a reader (a tool, or this session forwarded into a
// translated request) can access it without holding sessionStore.mu. The rest are mutable,
// and only ever under that lock.
type legacySession struct {
	id              string
	principal       string // who ran the initialize; nobody else can use the session
	protocolVersion string
	clientInfo      *mcp.Implementation
	capabilities    *mcp.ClientCapabilities

	createdAt  time.Time
	lastSeen   time.Time
	done       chan struct{} // closed on termination; a standalone GET stream watches it
	terminated bool

	// streamCancel ends the session's one notification stream; streamGen names which
	// stream it belongs to, so a stream that was replaced does not clear its successor's.
	streamCancel context.CancelFunc
	streamGen    uint64
}

// newSessionID mints a cryptographically secure, visible-ASCII session id: hex over 16
// random bytes satisfies both. Following the precedent set by mcp.NewServer's random
// RequestStateKey generation, a crypto/rand.Read error (which does not happen on any
// platform this library supports) is not specially handled.
func newSessionID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// sessionStore holds legacy sessions in memory, per-process — deliberately. A restart
// invalidates every session; the next request against a stale id gets 404 and the client
// re-handshakes, which is the designed recovery path, not a bug. It's also why running a
// single replica matters unless this store is externalized.
//
// There is no background janitor goroutine: a ticker would leak in tests and burn a
// goroutine in every process that enables compatibility but never sees a legacy client.
// Expired sessions are swept opportunistically on create, the only path that grows the
// store.
type sessionStore struct {
	mu           sync.Mutex
	byID         map[string]*legacySession
	ttl          time.Duration
	inner        transport.MessageHandler // used by StreamNotifications, see listen.go
	principalOf  func(context.Context) string
	perPrincipal int
}

func newSessionStore(inner transport.MessageHandler, ttl time.Duration, principalOf func(context.Context) string, perPrincipal int) *sessionStore {
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	if perPrincipal <= 0 {
		perPrincipal = maxSessionsPerPrincipal
	}
	if perPrincipal > maxLegacySessions {
		perPrincipal = maxLegacySessions
	}
	if principalOf == nil {
		principalOf = func(context.Context) string { return "" }
		perPrincipal = maxLegacySessions
	}
	return &sessionStore{
		byID:         make(map[string]*legacySession),
		ttl:          ttl,
		inner:        inner,
		principalOf:  principalOf,
		perPrincipal: perPrincipal,
	}
}

// create stores sess under sess.id, replacing (and terminating) any existing session on
// that id first. Re-handshaking on the same id — stdioSessionKey for stdio, since that's
// the only case a "same key" collision can occur — is a legitimate reset, not an error.
// Also opportunistically sweeps expired sessions.
//
// Making room never touches another principal's session: at its share
// (s.perPrincipal) a principal gives up its own least-recently-used session, and a full
// store does the same, or refuses with errSessionsFull when the caller has none to give up.
func (s *sessionStore) create(sess *legacySession) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.sweepLocked()

	if old, ok := s.byID[sess.id]; ok {
		s.terminateLocked(old)
		delete(s.byID, sess.id)
	}
	if s.countLocked(sess.principal) >= s.perPrincipal {
		s.evictLRULocked(sess.principal)
	}
	if len(s.byID) >= maxLegacySessions && !s.evictLRULocked(sess.principal) && !s.evictIdleLocked() {
		return errSessionsFull
	}

	sess.lastSeen = time.Now()
	s.byID[sess.id] = sess
	return nil
}

// lookupLocked returns the live session named id if it belongs to the caller in ctx. A
// session past its TTL is removed on the way out. A session of another principal's reads as
// absent and is left exactly as it was. Callers must hold s.mu.
func (s *sessionStore) lookupLocked(ctx context.Context, id string) (*legacySession, bool) {
	sess, ok := s.byID[id]
	if !ok {
		return nil, false
	}
	if time.Since(sess.lastSeen) > s.ttl {
		s.terminateLocked(sess)
		delete(s.byID, id)
		return nil, false
	}
	if sess.principal != s.principalOf(ctx) {
		return nil, false
	}
	return sess, true
}

// get returns the caller's session named id, touching its lastSeen (extending its idle
// TTL) if found. ok is false for an id naming no live session of the caller's — including
// one that has aged past ttl, which get itself removes on the way out.
func (s *sessionStore) get(ctx context.Context, id string) (*legacySession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.lookupLocked(ctx, id)
	if ok {
		sess.lastSeen = time.Now()
	}
	return sess, ok
}

// touch extends id's idle TTL without returning the session, for callers (e.g. a swallowed
// notifications/initialized) that only need the side effect.
func (s *sessionStore) touch(ctx context.Context, id string) {
	s.get(ctx, id)
}

// terminateLocked closes sess.done exactly once. Callers must hold s.mu.
func (s *sessionStore) terminateLocked(sess *legacySession) {
	if sess.terminated {
		return
	}
	sess.terminated = true
	close(sess.done)
}

// sweepLocked removes every session past its idle TTL. Callers must hold s.mu.
func (s *sessionStore) sweepLocked() {
	now := time.Now()
	for id, sess := range s.byID {
		if now.Sub(sess.lastSeen) > s.ttl {
			s.terminateLocked(sess)
			delete(s.byID, id)
		}
	}
}

// countLocked reports how many sessions principal holds. Callers must hold s.mu.
func (s *sessionStore) countLocked(principal string) int {
	n := 0
	for _, sess := range s.byID {
		if sess.principal == principal {
			n++
		}
	}
	return n
}

// evictLRULocked terminates and removes principal's least-recently-used session, reporting
// whether it had one. Callers must hold s.mu.
func (s *sessionStore) evictLRULocked(principal string) bool {
	var oldestID string
	var oldest time.Time
	found := false
	for id, sess := range s.byID {
		if sess.principal != principal {
			continue
		}
		if !found || sess.lastSeen.Before(oldest) {
			oldestID, oldest, found = id, sess.lastSeen, true
		}
	}
	if found {
		s.terminateLocked(s.byID[oldestID])
		delete(s.byID, oldestID)
	}
	return found
}

// evictIdleLocked terminates and removes the least-recently-used session of any principal if
// it has been unused for idleEvictAfter, reporting whether it did. Callers must hold s.mu.
func (s *sessionStore) evictIdleLocked() bool {
	var oldest *legacySession
	for _, sess := range s.byID {
		if oldest == nil || sess.lastSeen.Before(oldest.lastSeen) {
			oldest = sess
		}
	}
	if oldest == nil || time.Since(oldest.lastSeen) < idleEvictAfter {
		return false
	}
	s.terminateLocked(oldest)
	delete(s.byID, oldest.id)
	return true
}

// Known implements transport.LegacySessions. It has no caller to check, so it answers as for
// a caller with no principal: a session bound to a principal reads as unknown. The HTTP
// transport calls KnownForCaller instead.
func (s *sessionStore) Known(id string) bool { return s.KnownForCaller(context.Background(), id) }

// Terminate implements transport.LegacySessions, as Known does.
func (s *sessionStore) Terminate(id string) bool {
	return s.TerminateForCaller(context.Background(), id)
}

// Done implements transport.LegacySessions, as Known does.
func (s *sessionStore) Done(id string) (<-chan struct{}, bool) {
	return s.DoneForCaller(context.Background(), id)
}

// KnownForCaller implements transport.LegacySessionsForCaller.
func (s *sessionStore) KnownForCaller(ctx context.Context, id string) bool {
	_, ok := s.get(ctx, id)
	return ok
}

// TerminateForCaller implements transport.LegacySessionsForCaller. Idempotent: terminating an id that is
// already gone (expired, or already terminated) reports false without error, as does one
// naming another principal's session.
func (s *sessionStore) TerminateForCaller(ctx context.Context, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.lookupLocked(ctx, id)
	if !ok {
		return false
	}
	s.terminateLocked(sess)
	delete(s.byID, id)
	return true
}

// DoneForCaller implements transport.LegacySessionsForCaller.
func (s *sessionStore) DoneForCaller(ctx context.Context, id string) (<-chan struct{}, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, ok := s.lookupLocked(ctx, id)
	if !ok {
		return nil, false
	}
	return sess.done, true
}

// StreamNotifications is defined in listen.go, alongside the compile-time
// transport.LegacySessions assertion — it needs the subscription-bridging machinery
// defined there.
