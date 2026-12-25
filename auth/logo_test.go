package auth

import (
	"bytes"
	"encoding/base64"
	"errors"
	"html"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spirilis/generic-go-mcp/config"
)

const testSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><path d="M0 0h1v1H0z"/></svg>`

// testPNG is only a signature: enough for content sniffing, which is all the library does.
var testPNG = []byte("\x89PNG\r\n\x1a\n\xfb\xff\xfe")

func logoTestConfig(t *testing.T) *config.AuthConfig {
	t.Helper()
	oidc := func(name string) config.ProviderConfig {
		return config.ProviderConfig{Name: name, Type: config.ProviderTypeOIDC, DisplayName: strings.ToUpper(name),
			IssuerURL: "https://" + name + ".example.com", ClientID: "id", ClientSecret: "secret"}
	}
	return &config.AuthConfig{
		Enabled: true,
		Issuer:  testIssuer,
		Storage: config.StorageConfig{DBPath: filepath.Join(t.TempDir(), "auth.db")},
		// The legacy block: a provider with no entry in Providers, which the hook must see too.
		GitHub:    config.GitHubConfig{ClientID: "gh-id", ClientSecret: "gh-secret"},
		Providers: []config.ProviderConfig{oidc("corp"), oidc("plain")},
		Access:    &config.AccessConfig{Rules: []config.AccessRule{{Provider: "corp", Groups: []string{"staff"}}}},
	}
}

func chooserPage(t *testing.T, opts ...Option) (http.Header, string) {
	t.Helper()
	svc, err := NewAuthService(logoTestConfig(t), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	rec := startAuthorize(t, svc, storeTestClient(t, svc))
	if rec.Code != http.StatusOK {
		t.Fatalf("chooser: %d %s", rec.Code, rec.Body)
	}
	return rec.Header(), rec.Body.String()
}

func TestChooserLogos(t *testing.T) {
	seen := map[string]config.ProviderConfig{}
	header, body := chooserPage(t, WithProviderLogos(func(p config.ProviderConfig) (*Logo, error) {
		seen[p.Name] = p
		switch {
		case p.Type == config.ProviderTypeGitHub:
			return &Logo{Data: []byte(testSVG), ContentType: "image/svg+xml"}, nil
		case p.IssuerURL == "https://corp.example.com":
			return &Logo{Data: testPNG}, nil
		}
		return nil, nil
	}))

	if len(seen) != 3 {
		t.Errorf("asked for %d providers, want 3", len(seen))
	}
	for name, p := range seen {
		if p.ClientSecret != "" {
			t.Errorf("provider %q: the logo function was given the client secret", name)
		}
	}
	if csp := header.Get("Content-Security-Policy"); csp != pageCSP+"; img-src data:" {
		t.Errorf("CSP = %q", csp)
	}

	// Each image is in its own provider's button, unescaped it is the bytes supplied, and the
	// provider without one has an empty slot.
	button := func(name string) string {
		m := regexp.MustCompile(`(?s)<button[^>]*value="` + name + `">(.*?)</button>`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("no button for %q:\n%s", name, body)
		}
		return html.UnescapeString(m[1])
	}
	for name, want := range map[string]string{
		"github": `src="data:image/svg+xml;base64,` + base64.StdEncoding.EncodeToString([]byte(testSVG)) + `"`,
		"corp":   `src="data:image/png;base64,` + base64.StdEncoding.EncodeToString(testPNG) + `"`,
		"plain":  `<span class="logo"></span>Continue with PLAIN`,
	} {
		if got := button(name); !strings.Contains(got, want) {
			t.Errorf("button %q = %s\nwant it to contain %s", name, got, want)
		}
	}
	if strings.Contains(button("plain"), "<img") {
		t.Error("the provider without a logo has an image")
	}
}

// Without logos the page and its policy are as they were before there were any.
func TestChooserWithoutLogos(t *testing.T) {
	none := func(config.ProviderConfig) (*Logo, error) { return nil, nil }
	for name, opts := range map[string][]Option{"no option": nil, "nil function": {WithProviderLogos(nil)}, "no logos": {WithProviderLogos(none)}} {
		t.Run(name, func(t *testing.T) {
			header, body := chooserPage(t, opts...)
			if csp := header.Get("Content-Security-Policy"); csp != pageCSP {
				t.Errorf("CSP = %q", csp)
			}
			if strings.Contains(body, "logo") || strings.Contains(body, "<img") {
				t.Errorf("the page mentions logos:\n%s", body)
			}
		})
	}
}

func TestProviderLogoRefusals(t *testing.T) {
	boom := errors.New("boom")
	png := func(n int) []byte { return append(bytes.Clone(testPNG), make([]byte, n-len(testPNG))...) }
	tests := []struct {
		name string
		logo *Logo
		err  error
		want string // "" means accepted
	}{
		{"function error", nil, boom, "boom"},
		{"empty", &Logo{ContentType: "image/png"}, nil, "empty"},
		{"largest", &Logo{Data: png(MaxLogoBytes)}, nil, ""},
		{"too large", &Logo{Data: png(MaxLogoBytes + 1)}, nil, "at most 65536"},
		{"svg without its type", &Logo{Data: []byte(testSVG)}, nil, "image/svg+xml"},
		{"svg that is not", &Logo{Data: []byte("<html></html>"), ContentType: "image/svg+xml"}, nil, "not an SVG"},
		{"bitmap that is not", &Logo{Data: []byte("404 page not found"), ContentType: "image/png"}, nil, "not image/png"},
		{"unsupported type", &Logo{Data: []byte("x"), ContentType: "text/html"}, nil, "unsupported content type"},
		{"type with parameters", &Logo{Data: []byte(testSVG), ContentType: `image/svg+xml,"><script>`}, nil, "unsupported content type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, err := NewAuthService(logoTestConfig(t), WithProviderLogos(func(p config.ProviderConfig) (*Logo, error) {
				if p.Name != "corp" {
					return nil, nil
				}
				return tt.logo, tt.err
			}))
			if err == nil {
				svc.Close()
			}
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), `"corp"`) {
				t.Fatalf("error = %v, want %q naming the provider", err, tt.want)
			}
			if tt.err != nil && !errors.Is(err, tt.err) {
				t.Error("the function's error is not wrapped")
			}
		})
	}
}
