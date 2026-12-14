package compat

import (
	"context"
	"encoding/json"

	"github.com/spirilis/generic-go-mcp/mcp"
	"github.com/spirilis/generic-go-mcp/transport"
)

// legacyListenFilter is the subscriptions/listen filter this overlay always asks the inner
// server for on behalf of a legacy stream: both list_changed notification types.
// notifications/resources/updated has no legacy equivalent to opt into — the legacy
// protocol has no per-resource subscription concept this overlay implements
// (resources/subscribe and resources/unsubscribe are both -32601 here) — so it is never
// requested.
var legacyListenFilter = map[string]interface{}{
	"toolsListChanged":     true,
	"resourcesListChanged": true,
}

// legacyNotificationWriter adapts a subscriptions/listen stream from the inner modern
// handler into the shape a legacy client expects: it drops the
// notifications/subscriptions/acknowledged ack (a modern-only concept a legacy client
// never asked for and wouldn't recognize), and strips the
// io.modelcontextprotocol/subscriptionId _meta tag from every notification it relays — that
// tag exists to demultiplex several concurrent listen requests sharing one stdio/UNIX
// connection, a distinction the legacy protocol, and this overlay's one-stream-per-session
// model, has no use for.
type legacyNotificationWriter struct {
	out transport.ResponseWriter
}

func (w *legacyNotificationWriter) WriteNotification(method string, params interface{}) error {
	if method == "notifications/subscriptions/acknowledged" {
		return nil
	}
	return w.out.WriteNotification(method, stripSubscriptionMeta(params))
}

func (w *legacyNotificationWriter) WriteMessage(data []byte) error {
	// The only message the inner listen writes is its closing response, sent when the server
	// closes the listen itself (to make room under its listen caps). It answers the synthetic
	// request id this overlay made up, which the legacy client never sent: forwarded, it would
	// read as a result for the client's own request with that id. A legacy stream has no
	// response to send, so it is dropped; the stream simply ends and the client reopens it.
	return nil
}

// stripSubscriptionMeta removes the io.modelcontextprotocol/subscriptionId tag the inner
// server's Broker attaches to every relayed notification (mcp/subscriptions.go's
// withSubscriptionMeta), dropping _meta entirely if that leaves it empty. params is always
// a map[string]interface{} in practice — that's what withSubscriptionMeta builds — but any
// other shape is passed through unchanged rather than guessed at.
func stripSubscriptionMeta(params interface{}) interface{} {
	m, ok := params.(map[string]interface{})
	if !ok {
		return params
	}
	metaRaw, ok := m["_meta"]
	if !ok {
		return params
	}
	meta, ok := metaRaw.(map[string]interface{})
	if !ok {
		return params
	}

	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = v
	}
	strippedMeta := make(map[string]interface{}, len(meta))
	for k, v := range meta {
		if k == "io.modelcontextprotocol/subscriptionId" {
			continue
		}
		strippedMeta[k] = v
	}
	if len(strippedMeta) == 0 {
		delete(out, "_meta")
	} else {
		out["_meta"] = strippedMeta
	}
	return out
}

// listenParams marshals a subscriptions/listen request's params, opting into
// legacyListenFilter.
func listenParams() json.RawMessage {
	out, _ := json.Marshal(struct {
		Notifications map[string]interface{} `json:"notifications"`
	}{Notifications: legacyListenFilter})
	return out
}

// StreamNotifications implements transport.LegacySessions. It synthesizes a
// subscriptions/listen request against the inner modern handler on behalf of the legacy
// session named id, relaying tools/resources list_changed notifications to w — in the
// legacy shape, via legacyNotificationWriter — until ctx is done. It blocks for the
// stream's entire lifetime, mirroring how the inner subscriptions/listen handler itself
// blocks; the caller (the Streamable HTTP binding's GET handler, or a stdio listener
// goroutine started after a successful handshake) is responsible for deriving ctx from
// both the underlying connection and this session's own Done channel, so that either one
// ending the stream is honored.
//
// It answers errSessionNotFound at once for an id naming no live session of the caller's.
// A session has one stream at a time: a newer one ends the older (2025-11-25 lets a server
// close a stream), so a client cannot hold the inner server's subscriptions open without
// bound by opening GET after GET.
func (s *sessionStore) StreamNotifications(ctx context.Context, id string, w transport.ResponseWriter) error {
	sess, ok := s.get(ctx, id)
	if !ok {
		return errSessionNotFound
	}
	return s.streamSession(ctx, sess, w)
}

// streamSession is StreamNotifications for a session already in hand, without the
// principal check: stdio's implicit listener runs on a context of its own, not the
// request's, so it has no principal to present.
func (s *sessionStore) streamSession(ctx context.Context, sess *legacySession, w transport.ResponseWriter) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	s.mu.Lock()
	if sess.streamCancel != nil {
		sess.streamCancel()
	}
	sess.streamGen++
	gen := sess.streamGen
	sess.streamCancel = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if sess.streamGen == gen {
			sess.streamCancel = nil
		}
		s.mu.Unlock()
	}()

	caps := &mcp.ClientCapabilities{}
	body := buildModernRequest(syntheticRequestID, "subscriptions/listen", listenParams(), caps, nil)
	s.inner.HandleMessage(ctx, body, &legacyNotificationWriter{out: w})
	return nil
}

var (
	_ transport.LegacySessions          = (*sessionStore)(nil)
	_ transport.LegacySessionsForCaller = (*sessionStore)(nil)
)
