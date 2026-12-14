package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"regexp"
)

// PKCE validation constants
const (
	PKCEMethodS256 = "S256"
	// PKCEMethodPlain is refused: the challenge would be the verifier itself, in the
	// /authorize URL. OAuth 2.1 and the MCP authorization spec require S256, and the server
	// metadata offers only S256.
	PKCEMethodPlain = "plain"

	// code_verifier must be 43-128 characters, unreserved chars only
	PKCEVerifierMinLength = 43
	PKCEVerifierMaxLength = 128
)

var (
	pkceVerifierPattern = regexp.MustCompile(`^[A-Za-z0-9\-._~]{43,128}$`)
	// An S256 challenge is the unpadded base64url of a SHA-256 digest: 43 characters.
	pkceS256ChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// checkPKCEMethod accepts S256, and an absent method, which this server reads as S256.
func checkPKCEMethod(method string) error {
	if method != PKCEMethodS256 && method != "" {
		return fmt.Errorf("unsupported code_challenge_method %q: only S256 is supported", method)
	}
	return nil
}

// ValidatePKCE validates the code_verifier against the stored code_challenge
func ValidatePKCE(codeVerifier, codeChallenge, method string) error {
	if codeVerifier == "" {
		return fmt.Errorf("code_verifier is required (PKCE is mandatory)")
	}
	if !pkceVerifierPattern.MatchString(codeVerifier) {
		return fmt.Errorf("invalid code_verifier format")
	}
	if err := checkPKCEMethod(method); err != nil {
		return err
	}
	hash := sha256.Sum256([]byte(codeVerifier))
	computed := base64.RawURLEncoding.EncodeToString(hash[:])
	if subtle.ConstantTimeCompare([]byte(computed), []byte(codeChallenge)) != 1 {
		return fmt.Errorf("code_verifier does not match code_challenge")
	}
	return nil
}

// ValidateCodeChallenge validates a code_challenge during authorization
func ValidateCodeChallenge(codeChallenge, method string) error {
	if codeChallenge == "" {
		return fmt.Errorf("code_challenge is required (PKCE is mandatory)")
	}
	if err := checkPKCEMethod(method); err != nil {
		return err
	}
	if !pkceS256ChallengePattern.MatchString(codeChallenge) {
		return fmt.Errorf("invalid code_challenge: an S256 challenge is 43 base64url characters")
	}
	return nil
}
