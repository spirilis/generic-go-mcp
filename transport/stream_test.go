package transport

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"
)

// streamTestHandler simulates a stateless MCP server for exercising the shared
// stream binding: subscriptions/listen acknowledges immediately and then blocks until
// its context is cancelled (by notifications/cancelled or the connection closing);
// every other method responds immediately, echoing its own method name.
type streamTestHandler struct{}

func (streamTestHandler) HandleMessage(ctx context.Context, data []byte, w ResponseWriter) {
	var req JSONRPCRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return
	}
	switch req.Method {
	case "subscriptions/listen":
		w.WriteNotification("notifications/subscriptions/acknowledged", map[string]interface{}{})
		<-ctx.Done()
		// No final message on an abrupt cancel — matches mcp.handleSubscriptionsListen.
	default:
		w.WriteMessage(NewSuccessResponse(req.ID, map[string]string{"echo": req.Method}))
	}
}

func readLineWithTimeout(t *testing.T, lines <-chan string, d time.Duration) string {
	t.Helper()
	select {
	case l, ok := <-lines:
		if !ok {
			t.Fatal("output stream closed unexpectedly while waiting for a line")
		}
		return l
	case <-time.After(d):
		t.Fatal("timed out waiting for a line of output")
		return ""
	}
}

func expectNoLineWithin(t *testing.T, lines <-chan string, d time.Duration) {
	t.Helper()
	select {
	case l, ok := <-lines:
		if ok {
			t.Fatalf("expected no further output, got: %s", l)
		}
	case <-time.After(d):
	}
}

// TestStreamConcurrentDispatchAndCancellation exercises the property that makes the
// shared stream binding mandatory in a stateless protocol: a long-lived
// subscriptions/listen request must not block any other concurrent request on the same
// connection, and notifications/cancelled must stop further output for the request it
// names without disturbing anything else.
func TestStreamConcurrentDispatchAndCancellation(t *testing.T) {
	st := newStreamTransport("test")
	st.handler = streamTestHandler{}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		st.serve(ctx, inR, outW)
	}()

	lines := make(chan string, 16)
	go func() {
		scanner := bufio.NewScanner(outR)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()

	writeLine := func(s string) {
		if _, err := inW.Write([]byte(s + "\n")); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	// Open a long-lived subscription first.
	writeLine(`{"jsonrpc":"2.0","id":"sub","method":"subscriptions/listen","params":{}}`)
	ack := readLineWithTimeout(t, lines, 2*time.Second)
	if !strings.Contains(ack, "acknowledged") {
		t.Fatalf("expected an acknowledgment first, got: %s", ack)
	}

	// While the subscription is still open, an unrelated request must complete without
	// waiting for it — this is the concurrency guarantee the stream binding exists for.
	writeLine(`{"jsonrpc":"2.0","id":"call","method":"tools/call","params":{}}`)
	resp := readLineWithTimeout(t, lines, 2*time.Second)
	if !strings.Contains(resp, `"echo":"tools/call"`) {
		t.Fatalf("expected the concurrent tools/call to complete, got: %s", resp)
	}

	// Cancelling the subscription by id must stop its output without any further
	// message for it (in particular, no response to the still-open subscriptions/listen
	// request — an abrupt/cancelled subscription gets no final message).
	writeLine(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"sub"}}`)
	expectNoLineWithin(t, lines, 300*time.Millisecond)

	inW.Close()
	outW.Close()
	cancel()

	select {
	case <-serveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not return after input closed and context was cancelled")
	}
}

// panickyHandler panics where a tool with a bug would: before answering ("boom"), or after
// ("boom-after"). Every other method answers with an echo.
type panickyHandler struct{}

func (panickyHandler) HandleMessage(ctx context.Context, data []byte, w ResponseWriter) {
	var req JSONRPCRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return
	}
	switch req.Method {
	case "boom":
		panic("kaboom")
	case "boom-after":
		w.WriteMessage(NewSuccessResponse(req.ID, map[string]string{"echo": req.Method}))
		panic("kaboom, after answering")
	default:
		w.WriteMessage(NewSuccessResponse(req.ID, map[string]string{"echo": req.Method}))
	}
}

// TestStreamHandlerPanicIsContained: a panic in a handler (a tool, most likely) must not
// exit a stdio or UNIX-socket server. Each request runs in a goroutine of this transport's
// own, with nothing above it to recover, where the HTTP transport has net/http. And since a
// client on a byte stream sees no connection drop, the request must still be answered.
func TestStreamHandlerPanicIsContained(t *testing.T) {
	st := newStreamTransport("test")
	st.handler = panickyHandler{}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	serveDone := make(chan error, 1)
	go func() { serveDone <- st.serve(context.Background(), inR, outW) }()

	lines := make(chan string, 16)
	go func() {
		scanner := bufio.NewScanner(outR)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()
	send := func(s string) {
		t.Helper()
		if _, err := inW.Write([]byte(s + "\n")); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	type reply struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	next := func() reply {
		t.Helper()
		var r reply
		line := readLineWithTimeout(t, lines, 2*time.Second)
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("not JSON: %s", line)
		}
		return r
	}

	// A request whose handler panics is answered with an internal error under its own id.
	send(`{"jsonrpc":"2.0","id":1,"method":"boom","params":{"secret":"hunter2"}}`)
	if r := next(); string(r.ID) != "1" || r.Error == nil || r.Error.Code != InternalError {
		t.Fatalf("after a panic, want -32603 for id 1, got id %s error %+v result %s", r.ID, r.Error, r.Result)
	} else if strings.Contains(r.Error.Message, "kaboom") {
		t.Errorf("the panic value reached the client: %q", r.Error.Message)
	}
	// The server is still serving the same stream.
	send(`{"jsonrpc":"2.0","id":2,"method":"echo","params":{}}`)
	if r := next(); string(r.ID) != "2" || r.Error != nil {
		t.Fatalf("the request after a panic: id %s error %+v", r.ID, r.Error)
	}
	// A panicking notification has no id to answer: nothing is written for it.
	send(`{"jsonrpc":"2.0","method":"boom","params":{}}`)
	send(`{"jsonrpc":"2.0","id":3,"method":"echo","params":{}}`)
	if r := next(); string(r.ID) != "3" {
		t.Fatalf("a panicking notification was answered: id %s error %+v", r.ID, r.Error)
	}
	// A handler that answered and then panicked gets no second response.
	send(`{"jsonrpc":"2.0","id":4,"method":"boom-after","params":{}}`)
	if r := next(); string(r.ID) != "4" || r.Error != nil {
		t.Fatalf("the answer given before the panic: id %s error %+v", r.ID, r.Error)
	}
	send(`{"jsonrpc":"2.0","id":5,"method":"echo","params":{}}`)
	if r := next(); string(r.ID) != "5" {
		t.Fatalf("a second response followed the one already given: id %s error %+v", r.ID, r.Error)
	}

	// The stream still ends cleanly, with nothing left in flight.
	inW.Close()
	select {
	case err := <-serveDone:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve did not return at EOF")
	}
	st.inflightMu.Lock()
	left := len(st.inflight)
	st.inflightMu.Unlock()
	if left != 0 {
		t.Errorf("%d requests still marked in flight", left)
	}
}
