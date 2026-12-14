package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/mcp"
	"github.com/spirilis/generic-go-mcp/transport"
)

// principalKey carries a test principal; principalOf is the Config.PrincipalFromContext
// these tests install.
type principalKey struct{}

func asPrincipal(ctx context.Context, p string) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

func principalOf(ctx context.Context) string {
	p, _ := ctx.Value(principalKey{}).(string)
	return p
}

// count reports how many sessions the store holds.
func (s *sessionStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byID)
}

// initializeAs runs a legacy HTTP-style initialize as principal p and returns the minted
// session id, or "" with the raw response when none was minted.
func initializeAs(t *testing.T, o *Overlay, p string, params interface{}) (string, []byte) {
	t.Helper()
	bw := transport.NewBufferedResponseWriter()
	o.HandleMessage(asPrincipal(context.Background(), p), mustMarshal(t, json.RawMessage("1"), "initialize", params), bw)
	return bw.ResponseHeaders()[transport.SessionIDHeader], bw.Message()
}

func TestInitializeParamsSizeCapped(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{})
	params := legacyInitParams("2025-11-25", map[string]interface{}{
		"roots": map[string]interface{}{"padding": strings.Repeat("x", 1<<20)},
	})
	sid, resp := initializeAs(t, o, "", params)
	if sid != "" {
		t.Errorf("a 1 MiB initialize minted session %q", sid)
	}
	rerr := decodeError(t, resp)
	if rerr == nil || rerr.Code != transport.InvalidParams {
		t.Fatalf("want -32602, got %s", resp)
	}
	if o.sessions.count() != 0 {
		t.Errorf("store holds %d sessions after a refused initialize", o.sessions.count())
	}

	if sid, resp := initializeAs(t, o, "", legacyInitParams("2025-11-25", map[string]interface{}{})); sid == "" {
		t.Fatalf("a normal initialize was refused: %s", resp)
	}
}

// The session keeps only what the overlay reads: extensions, and a bounded clientInfo.
func TestInitializeStoresOnlyWhatIsUsed(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{})
	params := map[string]interface{}{
		"protocolVersion": "2025-11-25",
		"capabilities": map[string]interface{}{
			"roots":       map[string]interface{}{"listChanged": true, "padding": strings.Repeat("r", 4096)},
			"sampling":    map[string]interface{}{"padding": strings.Repeat("s", 4096)},
			"elicitation": map[string]interface{}{"padding": strings.Repeat("e", 4096)},
			"extensions":  map[string]interface{}{"com.example/custom": map[string]interface{}{}},
		},
		"clientInfo": map[string]string{"name": strings.Repeat("n", 4096), "version": strings.Repeat("v", 4096)},
	}
	sid, resp := initializeAs(t, o, "", params)
	if sid == "" {
		t.Fatalf("initialize refused: %s", resp)
	}
	sess := o.sessions.byID[sid]
	c := sess.capabilities
	if c.Roots != nil || c.Sampling != nil || c.Elicitation != nil {
		t.Errorf("session retains roots/sampling/elicitation (%d/%d/%d keys)", len(c.Roots), len(c.Sampling), len(c.Elicitation))
	}
	if _, ok := c.Extensions["com.example/custom"]; !ok {
		t.Errorf("session lost its extensions: %+v", c.Extensions)
	}
	if len(sess.clientInfo.Name) > maxClientInfoField || len(sess.clientInfo.Version) > maxClientInfoField {
		t.Errorf("clientInfo kept at %d/%d bytes", len(sess.clientInfo.Name), len(sess.clientInfo.Version))
	}
}

// A session belongs to the principal that created it: to anyone else it does not exist,
// and touching it from there changes nothing.
func TestSessionBoundToPrincipal(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{PrincipalFromContext: principalOf})
	sid, resp := initializeAs(t, o, "alice", legacyInitParams("2025-11-25", map[string]interface{}{}))
	if sid == "" {
		t.Fatalf("initialize refused: %s", resp)
	}
	ls := o.sessions
	alice, bob := asPrincipal(context.Background(), "alice"), asPrincipal(context.Background(), "bob")

	o.sessions.mu.Lock()
	seen := o.sessions.byID[sid].lastSeen
	o.sessions.mu.Unlock()
	time.Sleep(5 * time.Millisecond)

	if ls.KnownForCaller(bob, sid) {
		t.Error("bob knows alice's session")
	}
	if _, ok := ls.DoneForCaller(bob, sid); ok {
		t.Error("bob got alice's session Done channel")
	}
	if ls.TerminateForCaller(bob, sid) {
		t.Error("bob terminated alice's session")
	}
	ctx, cancel := context.WithTimeout(bob, 2*time.Second)
	defer cancel()
	if err := ls.StreamNotifications(ctx, sid, transport.NewBufferedResponseWriter()); err == nil {
		t.Error("bob opened a stream on alice's session")
	} else if ctx.Err() != nil {
		t.Error("bob's stream on alice's session ran until its context ended instead of being refused")
	}
	o.HandleMessage(transport.WithRequestInfo(bob, &transport.RequestInfo{SessionID: sid}),
		mustMarshal(t, nil, "notifications/initialized", map[string]interface{}{}), transport.NewBufferedResponseWriter())

	o.sessions.mu.Lock()
	sess, ok := o.sessions.byID[sid]
	o.sessions.mu.Unlock()
	if !ok {
		t.Fatal("alice's session is gone")
	}
	if !sess.lastSeen.Equal(seen) {
		t.Error("bob's requests extended alice's session")
	}
	if !ls.KnownForCaller(alice, sid) {
		t.Fatal("alice lost her session")
	}
	if !ls.TerminateForCaller(alice, sid) {
		t.Error("alice could not terminate her own session")
	}
}

// One principal re-handshaking in a loop churns only its own sessions.
func TestEvictionNeverTakesAnotherPrincipalsSession(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{PrincipalFromContext: principalOf})
	ls := o.sessions
	bob := asPrincipal(context.Background(), "bob")
	init := legacyInitParams("2025-11-25", map[string]interface{}{})

	var bobs []string
	for i := 0; i < 2; i++ {
		sid, _ := initializeAs(t, o, "bob", init)
		bobs = append(bobs, sid)
	}
	var alices []string
	for i := 0; i < maxLegacySessions+50; i++ {
		sid, resp := initializeAs(t, o, "alice", init)
		if sid == "" {
			t.Fatalf("alice's initialize %d refused: %s", i, resp)
		}
		alices = append(alices, sid)
	}
	for _, sid := range bobs {
		if !ls.KnownForCaller(bob, sid) {
			t.Errorf("alice's churn evicted bob's session %s", sid)
		}
	}
	alice := asPrincipal(context.Background(), "alice")
	live := 0
	for _, sid := range alices {
		if ls.KnownForCaller(alice, sid) {
			live++
		}
	}
	if live != maxSessionsPerPrincipal {
		t.Errorf("alice has %d live sessions, want her cap %d", live, maxSessionsPerPrincipal)
	}
	// Her newest survive; the ones evicted were her least recently used.
	for _, sid := range alices[len(alices)-maxSessionsPerPrincipal:] {
		if !ls.KnownForCaller(alice, sid) {
			t.Errorf("alice's recent session %s was evicted", sid)
		}
	}
}

// A full store refuses a principal with nothing of its own to give up, instead of evicting
// someone else.
func TestFullStoreRefusesRatherThanEvictOthers(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{PrincipalFromContext: principalOf})
	init := legacyInitParams("2025-11-25", map[string]interface{}{})
	for p := 0; p < maxLegacySessions/maxSessionsPerPrincipal; p++ {
		for i := 0; i < maxSessionsPerPrincipal; i++ {
			if sid, resp := initializeAs(t, o, fmt.Sprintf("p%d", p), init); sid == "" {
				t.Fatalf("fill p%d/%d refused: %s", p, i, resp)
			}
		}
	}
	sid, resp := initializeAs(t, o, "latecomer", init)
	if sid != "" {
		t.Errorf("full store minted %q for a new principal", sid)
	}
	if rerr := decodeError(t, resp); rerr == nil {
		t.Errorf("want an error for a full store, got %s", resp)
	}
	if n := o.sessions.count(); n != maxLegacySessions {
		t.Errorf("store holds %d sessions, want %d", n, maxLegacySessions)
	}
	// An existing principal still re-handshakes, at the cost of its own oldest session.
	if sid, resp := initializeAs(t, o, "p0", init); sid == "" {
		t.Errorf("p0 refused while it had sessions of its own: %s", resp)
	}
}

// A full store is not a lock-out: a session idle for idleEvictAfter, whoever owns it, gives
// way to a newcomer. Legacy clients answer the resulting 404 by handshaking again.
func TestFullStoreEvictsAnIdleSessionForANewcomer(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{PrincipalFromContext: principalOf})
	init := legacyInitParams("2025-11-25", map[string]interface{}{})
	var idle string
	for p := 0; p < maxLegacySessions/maxSessionsPerPrincipal; p++ {
		for i := 0; i < maxSessionsPerPrincipal; i++ {
			sid, resp := initializeAs(t, o, fmt.Sprintf("p%d", p), init)
			if sid == "" {
				t.Fatalf("fill p%d/%d refused: %s", p, i, resp)
			}
			if p == 3 && i == 5 {
				idle = sid
			}
		}
	}
	o.sessions.mu.Lock()
	o.sessions.byID[idle].lastSeen = time.Now().Add(-2 * idleEvictAfter)
	o.sessions.mu.Unlock()

	if sid, resp := initializeAs(t, o, "latecomer", init); sid == "" {
		t.Fatalf("full store with an idle session refused a newcomer: %s", resp)
	}
	if o.sessions.KnownForCaller(asPrincipal(context.Background(), "p3"), idle) {
		t.Error("the idle session survived; it should have made room")
	}
}

// Without PrincipalFromContext everyone is one anonymous principal, and the store behaves
// as it always has: the global cap and least-recently-used eviction, no smaller share.
func TestAnonymousPrincipalKeepsGlobalCap(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{})
	init := legacyInitParams("2025-11-25", map[string]interface{}{})
	for i := 0; i < maxLegacySessions+10; i++ {
		if sid, resp := initializeAs(t, o, "", init); sid == "" {
			t.Fatalf("initialize %d refused: %s", i, resp)
		}
	}
	if n := o.sessions.count(); n != maxLegacySessions {
		t.Errorf("store holds %d sessions, want %d", n, maxLegacySessions)
	}
}

// A newer stream on a session ends the older one.
func TestOneStreamPerSession(t *testing.T) {
	o, registry := newGatedOverlay(t, false)
	sessCtx := legacySessionContext(t, o)
	id := transport.RequestInfoFromContext(sessCtx).SessionID
	ls := o.sessions

	// waitLive registers tools until w sees a list_changed, proving its stream is live.
	n := 0
	waitLive := func(w *transport.BufferedResponseWriter) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for len(w.Notifications()) == 0 {
			if time.Now().After(deadline) {
				t.Fatal("stream never delivered a notification")
			}
			n++
			registry.Register(mcp.Tool{Name: fmt.Sprintf("t%d", n), InputSchema: json.RawMessage(`{"type":"object"}`)},
				func(context.Context, *mcp.ToolRequest) (mcp.Result, error) { return nil, nil })
			time.Sleep(10 * time.Millisecond)
		}
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	w1, done1 := transport.NewBufferedResponseWriter(), make(chan struct{})
	go func() { defer close(done1); _ = ls.StreamNotifications(ctx1, id, w1) }()
	waitLive(w1)

	ctx2, cancel2 := context.WithCancel(context.Background())
	w2, done2 := transport.NewBufferedResponseWriter(), make(chan struct{})
	go func() { defer close(done2); _ = ls.StreamNotifications(ctx2, id, w2) }()

	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("the older stream is still open after a newer one started")
	}
	waitLive(w2)
	cancel2()
	<-done2
}

// Many legacy clients behind one identity (agents sharing a static token) keep their sessions
// when the operator raises the per-principal share.
func TestMaxSessionsPerPrincipalIsConfigurable(t *testing.T) {
	o, _, _ := newTestOverlay(t, Config{PrincipalFromContext: principalOf, MaxSessionsPerPrincipal: 64})
	init := legacyInitParams("2025-11-25", map[string]interface{}{})
	var first string
	for i := 0; i < 64; i++ {
		sid, resp := initializeAs(t, o, "agents", init)
		if sid == "" {
			t.Fatalf("session %d refused: %s", i, resp)
		}
		if i == 0 {
			first = sid
		}
	}
	if !o.sessions.KnownForCaller(asPrincipal(context.Background(), "agents"), first) {
		t.Error("the first of 64 sessions was evicted under a share of 64")
	}
}
