package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/transport"
)

// listenHandle is one open subscriptions/listen request driven straight through HandleMessage.
type listenHandle struct {
	w      *transport.BufferedResponseWriter
	cancel context.CancelFunc
	done   chan struct{}
}

func (h *listenHandle) stop() {
	h.cancel()
	<-h.done
}

func (h *listenHandle) ended() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}

// openListen starts a listen with filter as principal ("" for none) and waits for its
// acknowledgment, returning the acknowledged notifications filter.
func openListen(t *testing.T, srv *Server, principal string, id int, filter map[string]interface{}) (*listenHandle, map[string]interface{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(asPrincipal(principal))
	h := &listenHandle{w: transport.NewBufferedResponseWriter(), cancel: cancel, done: make(chan struct{})}
	req := buildRequest(t, id, "subscriptions/listen", map[string]interface{}{"_meta": validMeta(), "notifications": filter})
	go func() {
		defer close(h.done)
		srv.HandleMessage(ctx, req, h.w)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for len(h.w.Notifications()) == 0 {
		if time.Now().After(deadline) || h.ended() {
			h.stop()
			t.Fatalf("listen %d: no acknowledgment (message %s)", id, h.w.Message())
		}
		time.Sleep(time.Millisecond)
	}
	ack := h.w.Notifications()[0]
	if ack.Method != "notifications/subscriptions/acknowledged" {
		t.Fatalf("first notification %s", ack.Method)
	}
	raw, _ := json.Marshal(ack.Params)
	var p struct {
		Notifications map[string]interface{} `json:"notifications"`
	}
	_ = json.Unmarshal(raw, &p)
	return h, p.Notifications
}

func newSubsServer(t *testing.T, canSubscribe func(context.Context, string) bool) (*Server, *ResourceRegistry) {
	t.Helper()
	resources := NewResourceRegistry()
	if err := resources.RegisterTemplate(ResourceTemplate{URITemplate: "test:///r/{n}", Name: "r"},
		func(ctx context.Context, req *ResourceReadRequest) (ResourceContentResult, error) {
			return ResourceContentResult{Text: "x"}, nil
		}); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(NewToolRegistry(), resources, &ServerConfig{
		Name: "t", Version: "0", PrincipalFromContext: principalFromTestContext, CanSubscribe: canSubscribe,
	})
	return srv, resources
}

func uris(n int) []interface{} {
	out := make([]interface{}, n)
	for i := range out {
		out[i] = fmt.Sprintf("test:///r/%d", i)
	}
	return out
}

// updatesFor counts the notifications/resources/updated a listen received for uri.
func updatesFor(h *listenHandle, uri string) int {
	n := 0
	for _, note := range h.w.Notifications() {
		if note.Method != "notifications/resources/updated" {
			continue
		}
		if p, ok := note.Params.(map[string]interface{}); ok && p["uri"] == uri {
			n++
		}
	}
	return n
}

func waitUpdates(h *listenHandle, uri string, want int) int {
	deadline := time.Now().Add(time.Second)
	for updatesFor(h, uri) < want && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	return updatesFor(h, uri)
}

// gracefulClosure checks that an ended listen answered its request with the empty
// "complete" result carrying its subscription id.
func gracefulClosure(t *testing.T, h *listenHandle, id int) {
	t.Helper()
	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		t.Fatalf("listen %d was not closed", id)
	}
	var env struct {
		ID     json.RawMessage `json:"id"`
		Result struct {
			ResultType string                     `json:"resultType"`
			Meta       map[string]json.RawMessage `json:"_meta"`
		} `json:"result"`
		Error *rpcErrorBody `json:"error"`
	}
	if err := json.Unmarshal(h.w.Message(), &env); err != nil {
		t.Fatalf("listen %d: final message %q: %v", id, h.w.Message(), err)
	}
	if string(env.ID) != fmt.Sprint(id) || env.Error != nil || env.Result.ResultType != ResultTypeComplete ||
		string(env.Result.Meta[metaKeySubscriptionID]) != fmt.Sprint(id) {
		t.Fatalf("listen %d: final message %s, want a complete result with subscriptionId %d", id, h.w.Message(), id)
	}
}

func TestListenMalformedParamsIsInvalidParams(t *testing.T) {
	srv, _, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	w := transport.NewBufferedResponseWriter()
	srv.HandleMessage(ctx, buildRequest(t, 1, "subscriptions/listen", map[string]interface{}{
		"_meta": validMeta(), "notifications": map[string]interface{}{"resourceSubscriptions": "test:///hello"},
	}), w)
	if len(w.Notifications()) != 0 {
		t.Errorf("malformed listen was acknowledged: %+v", w.Notifications())
	}
	var env rpcResponseEnvelope
	if err := json.Unmarshal(w.Message(), &env); err != nil || env.Error == nil || env.Error.Code != transport.InvalidParams {
		t.Fatalf("want -32602, got %s", w.Message())
	}
}

func TestListenURIsAreCappedAndDeduplicated(t *testing.T) {
	srv, resources := newSubsServer(t, nil)
	asked := append(uris(maxListenURIs+44), "test:///r/0", "test:///r/1")
	h, ack := openListen(t, srv, "alice", 1, map[string]interface{}{"resourceSubscriptions": asked})
	defer h.stop()
	got, _ := ack["resourceSubscriptions"].([]interface{})
	if len(got) != maxListenURIs {
		t.Fatalf("acknowledged %d URIs, want %d", len(got), maxListenURIs)
	}
	seen := map[interface{}]bool{}
	for i, u := range got {
		if seen[u] {
			t.Fatalf("acknowledged %v twice", u)
		}
		seen[u] = true
		if u != fmt.Sprintf("test:///r/%d", i) {
			t.Fatalf("acknowledged[%d] = %v, want the first URIs asked, in order", i, u)
		}
	}
	resources.NotifyUpdated("test:///r/0")
	resources.NotifyUpdated(fmt.Sprintf("test:///r/%d", maxListenURIs+10))
	if waitUpdates(h, "test:///r/0", 1) != 1 {
		t.Error("no update for an acknowledged URI")
	}
	if n := updatesFor(h, fmt.Sprintf("test:///r/%d", maxListenURIs+10)); n != 0 {
		t.Errorf("an update for a URI left out of the acknowledgment arrived %d times", n)
	}
}

func TestListenPerPrincipalCapClosesOldest(t *testing.T) {
	srv, _ := newSubsServer(t, nil)
	var alice []*listenHandle
	for i := 0; i < maxListensPerPrincipal; i++ {
		h, _ := openListen(t, srv, "alice", 100+i, map[string]interface{}{"toolsListChanged": true})
		alice = append(alice, h)
	}
	bob, _ := openListen(t, srv, "bob", 1, map[string]interface{}{"toolsListChanged": true})
	extra, _ := openListen(t, srv, "alice", 999, map[string]interface{}{"toolsListChanged": true})

	gracefulClosure(t, alice[0], 100)
	time.Sleep(20 * time.Millisecond)
	for i, h := range alice[1:] {
		if h.ended() {
			t.Errorf("alice's listen %d closed; only the oldest should", 101+i)
		}
	}
	if bob.ended() || extra.ended() {
		t.Error("another principal's listen, or the new one, was closed")
	}
	for _, h := range append(alice[1:], bob, extra) {
		h.stop()
	}
}

// With no principal (an unauthenticated server) every client shares "", so the per-principal
// cap would let one client close another's listens. Only the global cap applies.
func TestListenEmptyPrincipalIsNotCappedPerPrincipal(t *testing.T) {
	srv, _ := newSubsServer(t, nil)
	var hs []*listenHandle
	for i := 0; i <= maxListensPerPrincipal; i++ {
		h, _ := openListen(t, srv, "", i+1, map[string]interface{}{"toolsListChanged": true})
		hs = append(hs, h)
	}
	time.Sleep(20 * time.Millisecond)
	for i, h := range hs {
		if h.ended() {
			t.Errorf("unauthenticated listen %d was closed", i+1)
		}
		h.stop()
	}
}

func TestListenGlobalCapClosesOldest(t *testing.T) {
	srv, _ := newSubsServer(t, nil)
	var hs []*listenHandle
	for i := 0; i < maxListensTotal; i++ {
		h, _ := openListen(t, srv, fmt.Sprintf("p%d", i), i+1, map[string]interface{}{"toolsListChanged": true})
		hs = append(hs, h)
	}
	extra, _ := openListen(t, srv, "late", 5000, map[string]interface{}{"toolsListChanged": true})
	gracefulClosure(t, hs[0], 1)
	for i, h := range hs[1:] {
		if h.ended() {
			t.Errorf("listen %d closed; only the oldest should", i+2)
		}
		h.stop()
	}
	extra.stop()
}

func TestCanSubscribeFiltersAcknowledgment(t *testing.T) {
	var mu sync.Mutex
	var callers []string
	srv, resources := newSubsServer(t, func(ctx context.Context, uri string) bool {
		mu.Lock()
		callers = append(callers, principalFromTestContext(ctx))
		mu.Unlock()
		return uri != "test:///r/1"
	})
	h, ack := openListen(t, srv, "alice", 1, map[string]interface{}{"resourceSubscriptions": uris(3)})
	defer h.stop()
	got, _ := ack["resourceSubscriptions"].([]interface{})
	if fmt.Sprint(got) != "[test:///r/0 test:///r/2]" {
		t.Fatalf("acknowledged %v, want r/0 and r/2", got)
	}
	resources.NotifyUpdated("test:///r/1")
	resources.NotifyUpdated("test:///r/2")
	if waitUpdates(h, "test:///r/2", 1) != 1 {
		t.Error("no update for an allowed URI")
	}
	if updatesFor(h, "test:///r/1") != 0 {
		t.Error("an update for a refused URI was delivered")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(callers) != 3 || callers[0] != "alice" {
		t.Errorf("CanSubscribe saw callers %v, want alice for each of 3 URIs", callers)
	}

	// Every URI refused: resourceSubscriptions is left out of the acknowledgment.
	srv2, _ := newSubsServer(t, func(context.Context, string) bool { return false })
	h2, ack2 := openListen(t, srv2, "alice", 2, map[string]interface{}{"toolsListChanged": true, "resourceSubscriptions": uris(2)})
	defer h2.stop()
	if _, present := ack2["resourceSubscriptions"]; present || ack2["toolsListChanged"] != true {
		t.Errorf("acknowledgment %v, want toolsListChanged only", ack2)
	}
}

// The reverse index: an update reaches exactly the listens that named the URI, and an index
// entry goes away with its last listener.
func TestBrokerResourceIndex(t *testing.T) {
	b := newBroker()
	a := b.subscribe("", NotificationFilter{ResourceSubscriptions: []string{"u1", "u2"}})
	c := b.subscribe("", NotificationFilter{ResourceSubscriptions: []string{"u2"}})
	b.notifyResourceUpdated("u2")
	b.notifyResourceUpdated("u1")
	b.notifyResourceUpdated("u3")
	if len(a.ch) != 2 || len(c.ch) != 1 {
		t.Fatalf("a got %d, c got %d; want 2 and 1", len(a.ch), len(c.ch))
	}
	b.unsubscribe(a)
	b.unsubscribe(a) // idempotent
	b.notifyResourceUpdated("u1")
	if len(a.ch) != 2 {
		t.Error("an unsubscribed listen received an update")
	}
	b.unsubscribe(c)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.byURI) != 0 || len(b.subs) != 0 {
		t.Errorf("broker still holds %d URIs and %d subs after every unsubscribe", len(b.byURI), len(b.subs))
	}
}

// Listens open and close while updates and list changes fire: run under -race.
func TestListenConcurrentWithNotify(t *testing.T) {
	srv, resources := newSubsServer(t, nil)
	tools := srv.registry
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			resources.NotifyUpdated(fmt.Sprintf("test:///r/%d", i%5))
			tools.Register(Tool{Name: fmt.Sprintf("t%d", i%3), InputSchema: keysObj},
				func(ctx context.Context, req *ToolRequest) (Result, error) { return textResult("x"), nil })
		}
	}()
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				ctx, cancel := context.WithCancel(asPrincipal(fmt.Sprintf("p%d", g%3)))
				w := transport.NewBufferedResponseWriter()
				done := make(chan struct{})
				go func() {
					defer close(done)
					srv.HandleMessage(ctx, buildRequest(t, i, "subscriptions/listen", map[string]interface{}{
						"_meta": validMeta(), "notifications": map[string]interface{}{"toolsListChanged": true, "resourceSubscriptions": uris(5)},
					}), w)
				}()
				time.Sleep(time.Millisecond)
				cancel()
				<-done
			}
		}(g)
	}
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
	b := srv.broker
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.subs) != 0 || len(b.byURI) != 0 {
		t.Errorf("broker holds %d subs and %d URIs after every listen ended", len(b.subs), len(b.byURI))
	}
}

// MaxListensPerPrincipal raises the per-principal cap, for an identity many clients share.
func TestMaxListensPerPrincipalIsConfigurable(t *testing.T) {
	srv := NewServer(NewToolRegistry(), NewResourceRegistry(), &ServerConfig{
		Name: "t", Version: "0", PrincipalFromContext: principalFromTestContext, MaxListensPerPrincipal: 20,
	})
	var hs []*listenHandle
	for i := 0; i < 20; i++ {
		h, _ := openListen(t, srv, "svc", 100+i, map[string]interface{}{"toolsListChanged": true})
		hs = append(hs, h)
	}
	time.Sleep(20 * time.Millisecond)
	for i, h := range hs {
		if h.ended() {
			t.Errorf("listen %d of 20 closed under a cap of 20", i+1)
		}
	}
	extra, _ := openListen(t, srv, "svc", 999, map[string]interface{}{"toolsListChanged": true})
	gracefulClosure(t, hs[0], 100)
	for _, h := range append(hs[1:], extra) {
		h.stop()
	}
}

// MaxListensPerPrincipal above maxListensTotal is clamped so one principal cannot configure
// its way around the global ceiling.
func TestMaxListensPerPrincipalClampedToTotal(t *testing.T) {
	srv := NewServer(NewToolRegistry(), NewResourceRegistry(), &ServerConfig{
		Name: "t", Version: "0", PrincipalFromContext: principalFromTestContext, MaxListensPerPrincipal: maxListensTotal + 50,
	})
	if srv.broker.perPrincipalCap != maxListensTotal {
		t.Fatalf("perPrincipalCap = %d, want clamped to %d", srv.broker.perPrincipalCap, maxListensTotal)
	}
}

type failingAfterAckWriter struct {
	acked atomic.Bool
}

func (w *failingAfterAckWriter) WriteNotification(method string, params interface{}) error {
	if method == "notifications/subscriptions/acknowledged" {
		w.acked.Store(true)
		return nil
	}
	return errors.New("broken pipe")
}

func (w *failingAfterAckWriter) WriteMessage([]byte) error { return nil }

// A permanent WriteNotification failure in the relay loop exits handleSubscriptionsListen
// immediately instead of holding a broker slot and goroutine until ctx cancellation.
func TestSubscriptionExitsOnNotificationWriteError(t *testing.T) {
	tools := NewToolRegistry()
	srv := NewServer(tools, NewResourceRegistry(), &ServerConfig{Name: "t", Version: "0"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := &failingAfterAckWriter{}
	done := make(chan struct{})
	req := buildRequest(t, 1, "subscriptions/listen", map[string]interface{}{"_meta": validMeta(), "notifications": map[string]interface{}{"toolsListChanged": true}})
	go func() {
		defer close(done)
		srv.HandleMessage(ctx, req, w)
	}()
	deadline := time.Now().Add(time.Second)
	for !w.acked.Load() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !w.acked.Load() {
		t.Fatal("listen did not acknowledge")
	}
	tools.Register(Tool{Name: "ping", InputSchema: json.RawMessage(`{"type":"object"}`)}, func(context.Context, *ToolRequest) (Result, error) {
		return &ToolCallResult{}, nil
	})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("handleSubscriptionsListen did not exit after WriteNotification failed")
	}
}
