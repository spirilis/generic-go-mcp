package mcp

import (
	"bufio"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/transport"
)

// TestStdioListenEndsAtInputEOF: a stdio client that closes its input while a
// subscriptions/listen is open is gone, and so is anyone to cancel the listen. The server
// must still wind down, or `<-trans.Done(); trans.Stop()` never returns.
func TestStdioListenEndsAtInputEOF(t *testing.T) {
	srv, _, _ := newTestServer(t)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	trans := transport.NewStdioTransportWithStreams(inR, outW)
	if err := trans.Start(srv); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		trans.Stop()
		inW.Close()
		outW.Close()
	})
	lines := make(chan string, 16)
	go func() {
		scanner := bufio.NewScanner(outR)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()

	req := buildRequest(t, 1, "subscriptions/listen", map[string]interface{}{
		"_meta":         validMeta(),
		"notifications": map[string]interface{}{"toolsListChanged": true},
	})
	if _, err := inW.Write(append(req, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}
	select {
	case l := <-lines:
		if !strings.Contains(l, "notifications/subscriptions/acknowledged") {
			t.Fatalf("first line = %s, want the acknowledgment", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no acknowledgment")
	}

	inW.Close()
	select {
	case <-trans.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done() did not close after input EOF with a subscriptions/listen open")
	}
}
