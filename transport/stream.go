package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"github.com/spirilis/generic-go-mcp/logging"
)

// streamTransport implements the newline-delimited JSON-RPC framing shared by every
// reliable-byte-stream binding (stdio, UNIX domain sockets, or any similar channel). Per
// the 2026-07-28 stdio transport spec, custom transports over such a stream SHOULD reuse
// this framing rather than defining a new one — only process/connection lifecycle is
// binding-specific, which is why stdio.go and unix.go are thin wrappers around this type.
//
// Because the protocol is stateless and subscriptions/listen never returns on its own,
// messages MUST be dispatched concurrently: a single serial read-dispatch-write loop
// would deadlock the moment one request opens a long-lived subscription. Each incoming
// line is therefore handled in its own goroutine; the single shared writer is
// serialized with a mutex so concurrent notifications/responses don't interleave
// mid-line.
type streamTransport struct {
	name string // for logging, e.g. "stdio" or "unix"

	handler MessageHandler

	writeMu sync.Mutex
	out     io.Writer

	inflightMu sync.Mutex
	inflight   map[string]context.CancelFunc // JSON-RPC id (as string) -> cancel

	wg sync.WaitGroup
}

func newStreamTransport(name string) *streamTransport {
	return &streamTransport{
		name:     name,
		inflight: make(map[string]context.CancelFunc),
	}
}

// serve runs the read loop against r, writing responses/notifications to w, until r
// returns EOF/error or ctx is cancelled. It blocks until all in-flight handlers have
// returned. Safe to call once per connection.
//
// It returns nil when the read loop ended for an ordinary reason — a clean EOF on r, or ctx
// being cancelled — and the read error otherwise. A deliberate shutdown is not a failure, so
// callers can treat a non-nil return as a genuine fault (see StdioTransport.Err).
func (s *streamTransport) serve(ctx context.Context, r io.Reader, w io.Writer) error {
	s.out = w

	scanner := bufio.NewScanner(r)
	// Allow generously large single-line messages (default bufio max is 64KiB, which is
	// easy to exceed with embedded resources/images).
	buf := make([]byte, 0, 64*1024)
	scanner.Buffer(buf, 16*1024*1024)

	// Closed when the read loop ends, so a long-lived request can tell its client is gone.
	// Ordinary requests are not cancelled at EOF: `printf '{...}' | server` closes its
	// input before the answer is written, and still wants the answer.
	inputClosed := make(chan struct{})
	ctx = context.WithValue(ctx, inputClosedKey{}, inputClosed)

read:
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		msg := make([]byte, len(line))
		copy(msg, line)

		select {
		case <-ctx.Done():
			break read
		default:
		}

		var req JSONRPCRequest
		if err := json.Unmarshal(msg, &req); err != nil {
			logging.Debug("JSON-RPC parse error", "transport", s.name, "error", err)
			s.writeLine(NewErrorResponse(nil, &RPCError{Code: ParseError, Message: "Parse error"}))
			continue
		}

		if req.Method == "notifications/cancelled" {
			s.handleCancelled(req.Params)
			continue
		}

		reqCtx := ctx
		var cancel context.CancelFunc
		idKey := string(req.ID)
		if !req.IsNotification() {
			reqCtx, cancel = context.WithCancel(ctx)
			s.inflightMu.Lock()
			s.inflight[idKey] = cancel
			s.inflightMu.Unlock()
		}

		rw := &streamResponseWriter{t: s}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if cancel != nil {
				defer func() {
					cancel()
					s.inflightMu.Lock()
					delete(s.inflight, idKey)
					s.inflightMu.Unlock()
				}()
			}
			// Deferred last, so it runs first: the answer to a panicked request is on the
			// stream before the request stops counting as in flight.
			defer s.recoverHandler(req.ID, req.Method, rw)
			s.handler.HandleMessage(reqCtx, msg, rw)
		}()
	}

	err := scanner.Err()
	if err != nil {
		logging.Debug("stream scanner error", "transport", s.name, "error", err)
	}
	close(inputClosed)
	s.wg.Wait()

	// A read that failed because we were being shut down is not a fault to report: on a
	// UNIX socket, Stop force-closes the connection precisely to break the blocked read.
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// inputClosedKey is the context key under which a stream binding stores its connection's
// input-closed channel.
type inputClosedKey struct{}

// InputClosed returns a channel closed once the connection a request arrived on can send
// no more input: on stdio or a UNIX socket, when the read loop reaches EOF or fails. A
// request that waits on its client and nothing else, such as subscriptions/listen, should
// return when it closes, since no cancellation can arrive any more. Other requests should
// ignore it and finish: their answer is still delivered.
//
// It returns nil when the transport gives no such signal (Streamable HTTP, where the
// request's context ends with the connection instead). Receiving from nil blocks for
// ever, so it is safe to select on unconditionally.
func InputClosed(ctx context.Context) <-chan struct{} {
	ch, _ := ctx.Value(inputClosedKey{}).(chan struct{})
	return ch
}

// handleCancelled cancels the in-flight request named by the notification's params.requestId.
func (s *streamTransport) handleCancelled(params json.RawMessage) {
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	key := string(p.RequestID)
	s.inflightMu.Lock()
	cancel, ok := s.inflight[key]
	s.inflightMu.Unlock()
	if ok {
		cancel()
	}
}

// recoverHandler keeps a panic in a handler (a tool with a bug, most likely) from exiting the
// process. Each request runs in a goroutine of this transport's own, so nothing above it
// would recover: the HTTP transport has net/http for that, a byte stream has only this.
//
// An HTTP client sees its connection drop. A client on a byte stream sees nothing and would
// wait for ever, so a request that has not been answered yet is answered here, with -32603.
// The panic value and stack are logged and never sent: they name paths and internals.
func (s *streamTransport) recoverHandler(id json.RawMessage, method string, rw *streamResponseWriter) {
	p := recover()
	if p == nil {
		return
	}
	logging.Error("request handler panicked", "transport", s.name, "method", method, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
	if len(id) == 0 || rw.answered.Load() {
		return // a notification has no answer, and an answered request must not get a second
	}
	_ = rw.WriteMessage(NewErrorResponse(id, &RPCError{Code: InternalError, Message: "Internal error"}))
}

func (s *streamTransport) writeLine(data []byte) error {
	if data == nil {
		return nil
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.out.Write(data); err != nil {
		return err
	}
	_, err := s.out.Write([]byte("\n"))
	return err
}

// streamResponseWriter implements ResponseWriter by writing each message as its own line
// on the shared stream, serialized against every other concurrent request's output.
type streamResponseWriter struct {
	t *streamTransport
	// answered is set once the request's final response has been handed to the stream, so a
	// handler that panics afterwards is not answered a second time.
	answered atomic.Bool
}

func (w *streamResponseWriter) WriteNotification(method string, params interface{}) error {
	data, err := json.Marshal(struct {
		JSONRPC string      `json:"jsonrpc"`
		Method  string      `json:"method"`
		Params  interface{} `json:"params,omitempty"`
	}{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	return w.t.writeLine(data)
}

func (w *streamResponseWriter) WriteMessage(data []byte) error {
	if data == nil {
		return nil // nothing to send, so the request is not answered
	}
	w.answered.Store(true)
	return w.t.writeLine(data)
}
