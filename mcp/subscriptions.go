package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"sync"

	"github.com/spirilis/generic-go-mcp/logging"
	"github.com/spirilis/generic-go-mcp/transport"
)

// NotificationFilter is the set of change-notification types a subscriptions/listen
// caller opts into. All fields are optional; omitting one is equivalent to not
// subscribing to that notification type.
type NotificationFilter struct {
	ToolsListChanged      bool     `json:"toolsListChanged,omitempty"`
	PromptsListChanged    bool     `json:"promptsListChanged,omitempty"`
	ResourcesListChanged  bool     `json:"resourcesListChanged,omitempty"`
	ResourceSubscriptions []string `json:"resourceSubscriptions,omitempty"`
}

type subscriptionsListenParams struct {
	Notifications NotificationFilter `json:"notifications"`
}

type pendingNotification struct {
	method string
	params map[string]interface{}
}

type subscription struct {
	filter    NotificationFilter
	principal string
	ch        chan pendingNotification
	// done is closed when the broker ends this listen itself (a cap made room for a newer
	// one). ch is never closed: broadcast may still hold a reference to send on.
	done chan struct{}
}

// Limits on subscriptions/listen. At each, the server leaves something out rather than
// refusing: extra URIs are left out of the acknowledgment, and a listen over a count closes
// the oldest one, which ends with the graceful-closure response so its client knows to
// re-listen if it still cares.
const (
	// maxListenURIs is the most resourceSubscriptions one listen holds; the first ones asked
	// (after duplicates are dropped) are kept.
	maxListenURIs = 256
	// maxListensPerPrincipal is the default most concurrent listens one principal holds
	// (ServerConfig.MaxListensPerPrincipal). The empty
	// principal (no PrincipalFromContext, or no caller identity) is exempt: on an
	// unauthenticated server every client shares it, and one client must not close another's.
	maxListensPerPrincipal = 16
	// maxListensTotal is the most concurrent listens across all callers.
	maxListensTotal = 1024
)

// Broker fans registry-mutation notifications out to every live subscriptions/listen
// stream that opted into them. A Server owns exactly one Broker.
type Broker struct {
	mu   sync.Mutex
	subs map[*subscription]struct{}
	// byURI indexes resourceSubscriptions, so an update costs the listens that named its URI
	// rather than a scan of every listen. An entry goes away with its last listener.
	byURI map[string]map[*subscription]struct{}
	// order holds every live listen, oldest first, for the caps.
	order        []*subscription
	perPrincipal map[string]int
	// perPrincipalCap is ServerConfig.MaxListensPerPrincipal, or maxListensPerPrincipal.
	perPrincipalCap int
}

func newBroker() *Broker {
	return &Broker{
		subs:         make(map[*subscription]struct{}),
		byURI:        make(map[string]map[*subscription]struct{}),
		perPrincipal: make(map[string]int),

		perPrincipalCap: maxListensPerPrincipal,
	}
}

// subscribe registers a listen for principal. filter's URIs must already be deduplicated and
// capped (Server.listenFilter): they are indexed as given. Over a cap, the oldest listen (of
// this principal, then overall) is closed to make room.
func (b *Broker) subscribe(principal string, filter NotificationFilter) *subscription {
	sub := &subscription{filter: filter, principal: principal, ch: make(chan pendingNotification, 16), done: make(chan struct{})}
	b.mu.Lock()
	defer b.mu.Unlock()
	if principal != "" && b.perPrincipal[principal] >= b.perPrincipalCap {
		// order is oldest first, so the first of this principal's is its oldest. One is
		// enough: the count only ever grows by one at a time.
		if i := slices.IndexFunc(b.order, func(o *subscription) bool { return o.principal == principal }); i >= 0 {
			b.evictLocked(b.order[i], "per-principal")
		}
	}
	for len(b.subs) >= maxListensTotal && len(b.order) > 0 {
		b.evictLocked(b.order[0], "total")
	}
	b.subs[sub] = struct{}{}
	b.order = append(b.order, sub)
	b.perPrincipal[principal]++
	for _, uri := range filter.ResourceSubscriptions {
		set := b.byURI[uri]
		if set == nil {
			set = make(map[*subscription]struct{})
			b.byURI[uri] = set
		}
		set[sub] = struct{}{}
	}
	return sub
}

// evictLocked ends a listen to make room under a cap: its handler sees done and answers the
// listen request with the graceful-closure result.
func (b *Broker) evictLocked(sub *subscription, limit string) {
	if b.removeLocked(sub) {
		close(sub.done)
		logging.Info("subscriptions/listen closed to make room for a newer one", "limit", limit, "principal", sub.principal)
	}
}

// removeLocked drops sub from every index, reporting whether it was still there.
func (b *Broker) removeLocked(sub *subscription) bool {
	if _, ok := b.subs[sub]; !ok {
		return false
	}
	delete(b.subs, sub)
	if i := slices.Index(b.order, sub); i >= 0 {
		b.order = slices.Delete(b.order, i, i+1)
	}
	if b.perPrincipal[sub.principal]--; b.perPrincipal[sub.principal] <= 0 {
		delete(b.perPrincipal, sub.principal)
	}
	for _, uri := range sub.filter.ResourceSubscriptions {
		if set := b.byURI[uri]; set != nil {
			delete(set, sub)
			if len(set) == 0 {
				delete(b.byURI, uri)
			}
		}
	}
	return true
}

// unsubscribe removes a listen. It is safe to call for one already evicted.
func (b *Broker) unsubscribe(sub *subscription) {
	b.mu.Lock()
	b.removeLocked(sub)
	b.mu.Unlock()
}

func deliver(sub *subscription, method string, params map[string]interface{}) {
	select {
	case sub.ch <- pendingNotification{method: method, params: params}:
	default:
		// Slow subscriber: drop rather than block the registry mutation that
		// triggered this notification.
	}
}

func (b *Broker) broadcast(want func(NotificationFilter) bool, method string, params map[string]interface{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.subs {
		if want(sub.filter) {
			deliver(sub, method, params)
		}
	}
}

func (b *Broker) notifyToolsListChanged() {
	b.broadcast(func(f NotificationFilter) bool { return f.ToolsListChanged }, "notifications/tools/list_changed", nil)
}

func (b *Broker) notifyResourcesListChanged() {
	b.broadcast(func(f NotificationFilter) bool { return f.ResourcesListChanged }, "notifications/resources/list_changed", nil)
}

// notifyResourceUpdated announces a content change on uri to every listener that named that
// exact URI in its resourceSubscriptions. Matching is exact: the spec permits a server to
// announce a sub-resource of a subscribed URI, but this registry has no URI hierarchy to
// derive one from.
//
// Unlike the two list_changed broadcasts, this carries params. The map is shared across every
// matching subscriber, which is safe because withSubscriptionMeta copies into a fresh map per
// delivery rather than mutating what it is handed.
func (b *Broker) notifyResourceUpdated(uri string) {
	params := map[string]interface{}{"uri": uri}
	b.mu.Lock()
	defer b.mu.Unlock()
	for sub := range b.byURI[uri] {
		deliver(sub, "notifications/resources/updated", params)
	}
}

// metaWithSubscriptionID builds the _meta object every message on a subscriptions/listen
// stream must carry, tagging it with the JSON-RPC id of the originating listen request so
// a client juggling several concurrent subscriptions on one shared channel (stdio/UNIX)
// can demultiplex them.
func metaWithSubscriptionID(id json.RawMessage) map[string]interface{} {
	return map[string]interface{}{metaKeySubscriptionID: id}
}

func withSubscriptionMeta(params map[string]interface{}, id json.RawMessage) map[string]interface{} {
	out := map[string]interface{}{"_meta": metaWithSubscriptionID(id)}
	for k, v := range params {
		out[k] = v
	}
	return out
}

// handleSubscriptionsListen implements subscriptions/listen: it acknowledges the
// subscription, then blocks relaying matching notifications until ctx is cancelled
// (the client closed its stream on HTTP, or sent notifications/cancelled on stdio/UNIX)
// or the stdio/UNIX input reaches EOF (transport.InputClosed).
//
// This is a long-lived request handled outside the uniform Result-returning dispatch in
// HandleMessage, since it needs to write directly through the ResponseWriter rather than
// return a single result.
//
// Simplification: on ctx cancellation this returns without writing a final JSON-RPC
// response, treating every termination as the "abrupt disconnect" case. The spec's
// "graceful closure" (an empty result response before closing, for server-initiated
// teardown) is a SHOULD, not a MUST, and is not implemented in this round.
func (s *Server) handleSubscriptionsListen(ctx context.Context, id json.RawMessage, params json.RawMessage, w transport.ResponseWriter) {
	var p subscriptionsListenParams
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			w.WriteMessage(transport.NewErrorResponse(id, invalidParamsErr("invalid subscriptions/listen params: %v", err)))
			return
		}
	}

	filter := s.listenFilter(ctx, p.Notifications)
	sub := s.broker.subscribe(s.config.PrincipalFromContext(ctx), filter)
	defer s.broker.unsubscribe(sub)

	// The acknowledgment names what this listen actually holds: URIs left out by a cap or by
	// CanSubscribe are absent, as the spec has the server acknowledge the subset it honors.
	ackParams := withSubscriptionMeta(map[string]interface{}{"notifications": filter}, id)
	if err := w.WriteNotification("notifications/subscriptions/acknowledged", ackParams); err != nil {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-transport.InputClosed(ctx):
			// A stdio/UNIX client that closed its input cannot cancel this any more, and
			// the transport waits for every request before it reports Done.
			return
		case <-sub.done:
			// Closed by the server to make room under a cap: end it gracefully, answering the
			// listen request, so a client on a shared stdio channel is not left waiting.
			closing := &BaseResult{ResultType: ResultTypeComplete, Meta: metaWithSubscriptionID(id)}
			closing.setServerInfo(s.serverInfo())
			w.WriteMessage(transport.NewSuccessResponse(id, closing))
			return
		case n := <-sub.ch:
			if err := w.WriteNotification(n.method, withSubscriptionMeta(n.params, id)); err != nil {
				return
			}
		}
	}
}

// listenFilter is the filter a listen is given: the request's, with its resourceSubscriptions
// deduplicated, cut to the first maxListenURIs, and passed through ServerConfig.CanSubscribe.
// It is a new slice: nothing the request decoded is kept.
func (s *Server) listenFilter(ctx context.Context, asked NotificationFilter) NotificationFilter {
	filter := asked
	filter.ResourceSubscriptions = nil
	seen := make(map[string]struct{}, min(len(asked.ResourceSubscriptions), maxListenURIs))
	var candidates []string
	for _, uri := range asked.ResourceSubscriptions {
		if len(candidates) == maxListenURIs {
			break
		}
		if _, dup := seen[uri]; dup {
			continue
		}
		seen[uri] = struct{}{}
		candidates = append(candidates, uri)
	}
	if dropped := len(asked.ResourceSubscriptions) - len(candidates); dropped > 0 {
		logging.Debug("subscriptions/listen: URIs left out (duplicates or over the cap)", "dropped", dropped, "cap", maxListenURIs)
	}
	for _, uri := range candidates {
		if s.config.CanSubscribe == nil || s.config.CanSubscribe(ctx, uri) {
			filter.ResourceSubscriptions = append(filter.ResourceSubscriptions, uri)
		}
	}
	return filter
}
