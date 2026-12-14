package auth

import (
	"strings"
	"testing"
)

// PKCE is S256 only: plain would put the verifier itself in the /authorize URL, where browser
// history, proxies and logs see it, and the metadata never offered it.
func TestPKCEIsS256Only(t *testing.T) {
	verifier, challenge := pkcePair()
	if err := ValidateCodeChallenge(verifier, PKCEMethodPlain); err == nil {
		t.Error("ValidateCodeChallenge accepted plain")
	}
	if err := ValidatePKCE(verifier, verifier, PKCEMethodPlain); err == nil {
		t.Error("ValidatePKCE accepted plain")
	}
	if err := ValidateCodeChallenge(challenge, "S512"); err == nil {
		t.Error("ValidateCodeChallenge accepted an unknown method")
	}
	for _, m := range []string{PKCEMethodS256, ""} {
		if err := ValidateCodeChallenge(challenge, m); err != nil {
			t.Errorf("ValidateCodeChallenge(S256 challenge, %q): %v", m, err)
		}
		if err := ValidatePKCE(verifier, challenge, m); err != nil {
			t.Errorf("ValidatePKCE(%q): %v", m, err)
		}
	}
}

// An S256 challenge is 43 base64url characters, nothing else.
func TestPKCEChallengeFormat(t *testing.T) {
	for _, c := range []string{
		strings.Repeat("a", 42) + "!",
		strings.Repeat("a", 42) + "=",
		strings.Repeat("a", 42) + "+",
		strings.Repeat("a", 44),
		strings.Repeat("a", 42),
	} {
		if err := ValidateCodeChallenge(c, PKCEMethodS256); err == nil {
			t.Errorf("ValidateCodeChallenge accepted %q", c)
		}
	}
}
