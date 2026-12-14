package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The Origin check, CORS headers and the preflight answer run in front of the auth
// middleware: a browser preflight carries no Authorization, and a foreign Origin is a 403
// whether or not the request carries a token.
func TestOriginAndPreflightRunBeforeAuth(t *testing.T) {
	ok := &fakeHandler{fn: func(ctx context.Context, data []byte, w ResponseWriter) {
		w.WriteMessage(NewSuccessResponse(json.RawMessage(`1`), map[string]string{"ok": "true"}))
	}}
	for _, mode := range []string{"Start", "Handler"} {
		t.Run(mode, func(t *testing.T) {
			tr := NewHTTPTransport(HTTPTransportConfig{AuthService: &fakeAuthProvider{}})
			var h http.Handler
			if mode == "Handler" {
				h = tr.Handler(ok)
			} else {
				tr.handler = ok
				h = tr.buildMux()
			}
			srv := httptest.NewServer(h)
			defer srv.Close()

			pre, _ := http.NewRequest(http.MethodOptions, srv.URL+"/mcp", nil)
			pre.Header.Set("Origin", "http://localhost:5173")
			pre.Header.Set("Access-Control-Request-Method", "POST")
			pre.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
			resp, err := http.DefaultClient.Do(pre)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode/100 != 2 {
				t.Fatalf("preflight = %d, want 2xx", resp.StatusCode)
			}
			if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://localhost:5173" {
				t.Errorf("preflight Access-Control-Allow-Origin = %q", got)
			}
			if resp.Header.Get("Access-Control-Allow-Methods") == "" || resp.Header.Get("Access-Control-Allow-Headers") == "" {
				t.Errorf("preflight lacks allow headers: %v", resp.Header)
			}

			for _, token := range []string{"", "Bearer good"} {
				req := modernToolsList(t, srv.URL+"/mcp")
				req.Header.Set("Origin", "https://evil.example")
				if token != "" {
					req.Header.Set("Authorization", token)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusForbidden {
					t.Errorf("foreign Origin (token %q) = %d, want 403", token, resp.StatusCode)
				}
			}

			// An allowed Origin without a token is still the middleware's 401, with the CORS
			// headers a browser needs to read it.
			req := modernToolsList(t, srv.URL+"/mcp")
			req.Header.Set("Origin", "http://localhost:5173")
			resp, err = http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Access-Control-Allow-Origin") != "http://localhost:5173" {
				t.Errorf("allowed Origin, no token = %d (ACAO %q), want 401 with CORS headers", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
			}
			if expose := resp.Header.Get("Access-Control-Expose-Headers"); !strings.Contains(expose, "WWW-Authenticate") {
				t.Errorf("Access-Control-Expose-Headers = %q, want WWW-Authenticate exposed for browser OAuth discovery", expose)
			}
		})
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1": true, "127.0.0.2": true, "::1": true, "[::1]": true, "localhost": true, "LocalHost": true,
		"0.0.0.0": false, "::": false, "": false, "192.168.1.5": false, "example.com": false, "localhost.example.com": false,
	} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestIsDefaultLocalOriginRejectsNonHTTPAndUserinfo(t *testing.T) {
	for _, bad := range []string{
		"javascript://localhost",
		"file://localhost",
		"//localhost",
		"http://evil@localhost:8080",
		"http://localhost:8080/path",
		"http://localhost:8080?q=1",
		"http://localhost:8080#frag",
	} {
		if isDefaultLocalOrigin(bad) {
			t.Errorf("isDefaultLocalOrigin(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{"http://localhost", "http://localhost:5173", "https://127.0.0.1:8443", "http://[::1]:3000"} {
		if !isDefaultLocalOrigin(good) {
			t.Errorf("isDefaultLocalOrigin(%q) = false, want true", good)
		}
	}
}
