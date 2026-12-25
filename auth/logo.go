package auth

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"net/http"

	"github.com/spirilis/generic-go-mcp/config"
)

// MaxLogoBytes bounds one provider logo. Logos are embedded in every sign-in page served.
const MaxLogoBytes = 64 << 10

// Logo is an image shown on a provider's button on the sign-in page.
type Logo struct {
	// Data is the image file itself, at most MaxLogoBytes. It is shown 24 CSS pixels high and
	// wide, scaled to fit, so a square SVG or a square bitmap of 48 pixels or more looks best.
	Data []byte

	// ContentType is image/svg+xml, image/png, image/jpeg, image/gif or image/webp. It may be
	// left empty for the bitmap types, which are recognized from Data; SVG must be named.
	ContentType string
}

// ProviderLogoFunc returns the logo for one configured provider, or nil for none. Choose by
// p.Name, p.Type or p.IssuerURL; p's defaults are applied, and its client secret is blanked.
type ProviderLogoFunc func(p config.ProviderConfig) (*Logo, error)

// WithProviderLogos puts an image on the providers' buttons on the sign-in page. Where the images
// come from (go:embed, a mounted file, a download) is up to the application.
//
// f is called once per provider, in NewAuthService, and the result is kept for the life of the
// service. An error from f, or a Logo that is not a usable image, fails NewAuthService; an f that
// would rather start without a logo returns nil, nil.
//
// The page is shown only when more than one provider is configured. It embeds the images, so the
// browser fetches nothing further, from this server or any other.
func WithProviderLogos(f ProviderLogoFunc) Option {
	return func(o *serviceOptions) { o.providerLogos = f }
}

// resolveLogos asks f for each provider's logo and returns them as data: URIs by provider name.
func resolveLogos(f ProviderLogoFunc, providers []config.ProviderConfig) (map[string]template.URL, error) {
	if f == nil {
		return nil, nil
	}
	logos := make(map[string]template.URL)
	for _, p := range providers {
		p.ClientSecret = "" // read from its file by now; a logo function has no use for it
		logo, err := f(p)
		if err != nil {
			return nil, fmt.Errorf("logo for auth provider %q: %w", p.Name, err)
		}
		if logo == nil {
			continue
		}
		uri, err := logo.dataURI()
		if err != nil {
			return nil, fmt.Errorf("logo for auth provider %q: %w", p.Name, err)
		}
		logos[p.Name] = uri
	}
	return logos, nil
}

// dataURI checks the logo and encodes it for an <img> src. The result is safe as a template.URL:
// it holds only a content type from the list below and base64. An SVG in an <img> runs no
// scripts and loads nothing.
func (l *Logo) dataURI() (template.URL, error) {
	if len(l.Data) == 0 {
		return "", errors.New("the image is empty")
	}
	if len(l.Data) > MaxLogoBytes {
		return "", fmt.Errorf("the image is %d bytes; at most %d are allowed", len(l.Data), MaxLogoBytes)
	}
	detected := http.DetectContentType(l.Data)
	contentType := l.ContentType
	if contentType == "" {
		contentType = detected
	}
	switch contentType {
	case "image/svg+xml":
		if !bytes.Contains(l.Data, []byte("<svg")) {
			return "", errors.New("the data is not an SVG image")
		}
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		if detected != contentType {
			return "", fmt.Errorf("the data is not %s (it looks like %s)", contentType, detected)
		}
	default:
		return "", fmt.Errorf("unsupported content type %q (want image/svg+xml, which must be set explicitly, or image/png, image/jpeg, image/gif or image/webp)", contentType)
	}
	return template.URL("data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(l.Data)), nil
}
