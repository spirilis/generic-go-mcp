package mcp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/spirilis/generic-go-mcp/logging"
)

// defaultRequestStateTTL bounds how long a signed requestState blob remains valid unless
// ServerConfig.RequestStateTTL says otherwise. Per the spec's security guidance, servers
// SHOULD include a short expiry inside the integrity-protected payload.
const defaultRequestStateTTL = 5 * time.Minute

// InputRequests is a map of server-assigned identifiers to server-to-client requests
// (elicitation/create, sampling/createMessage, or roots/list), carried in an
// InputRequiredResult. Build entries with NewElicitRequest et al. rather than
// constructing the raw JSON by hand.
type InputRequests map[string]json.RawMessage

// InputResponses is the client's answers to a previous InputRequests, keyed by the same
// identifiers, carried back on the retry of the original request.
type InputResponses map[string]json.RawMessage

// ElicitRequestParams is the params object of an elicitation/create MRTR input request.
type ElicitRequestParams struct {
	Mode            string          `json:"mode,omitempty"`
	Message         string          `json:"message"`
	RequestedSchema json.RawMessage `json:"requestedSchema"`
}

type elicitRequest struct {
	Method string              `json:"method"`
	Params ElicitRequestParams `json:"params"`
}

// NewElicitRequest builds an InputRequests entry asking the client to elicit information
// from the user via mode ("form" is the common case), with schema describing the shape
// of the expected answer.
func NewElicitRequest(mode, message string, schema json.RawMessage) json.RawMessage {
	raw, _ := json.Marshal(elicitRequest{
		Method: "elicitation/create",
		Params: ElicitRequestParams{Mode: mode, Message: message, RequestedSchema: schema},
	})
	return raw
}

// ElicitResult is the client's response to an elicitation/create input request.
type ElicitResult struct {
	Action  string          `json:"action"` // "accept" | "decline" | "cancel"
	Content json.RawMessage `json:"content,omitempty"`
}

// Accepted reports whether the user accepted the elicitation (as opposed to declining or
// cancelling it).
func (e *ElicitResult) Accepted() bool {
	return e != nil && e.Action == "accept"
}

// InputRequiredResult is returned instead of a normal result when the server needs more
// information from the client before it can complete the request (Multi Round-Trip
// Requests, MRTR). The client is expected to fulfill inputRequests and retry the
// identical request (new JSON-RPC id) with inputResponses and requestState attached.
//
// Build one with ToolRequest.NeedInput or NeedInputThen. The router signs RequestState when
// it sends the result, so a result built from a bare ToolRequest literal (a unit test, with no
// Server behind it) is safe to inspect: Continuation and State show what the tool asked to
// resume with.
type InputRequiredResult struct {
	BaseResult
	InputRequests InputRequests `json:"inputRequests,omitempty"`
	RequestState  string        `json:"requestState,omitempty"`

	// Continuation is the hook NeedInputThen named ("" for NeedInput). It travels inside the
	// signed requestState (or the task record), never as a field of its own on the wire.
	Continuation string `json:"-"`
	// State is the JSON state NeedInputThen saved, returned to the hook as ToolRequest.State.
	State json.RawMessage `json:"-"`
}

func newInputRequiredResult(reqs InputRequests) *InputRequiredResult {
	r := &InputRequiredResult{InputRequests: reqs}
	r.BaseResult.ResultType = ResultTypeInputRequired
	return r
}

// requestStatePayload is the signed content of a requestState blob: the caller identity
// it was issued to, an expiry, and a digest binding it to the exact tool call it was
// issued for, so it cannot be replayed against a different call or a different caller.
//
// AllowedKeys ("k") names the inputResponses keys the retry may carry: the keys asked in this
// round and, for a plain NeedInput (which re-runs from the top and needs every answer so far),
// the keys accepted from the request that produced this round. Anything else is stripped
// before the tool sees it, so a client cannot answer a question that was never asked, nor
// carry a later round's answer on an earlier round's blob. A blob without "k" (signed by a
// version before v0.15.0) allows nothing: the tool simply asks again.
//
// A continuation (NeedInputThen) adds the hook to resume with, the state saved for it and a
// nonce. The nonce makes a continuation single-use: a hook usually acts (deletes, spends,
// sends), and a replayed answer must not act twice. Blobs without a hook keep their old shape
// and their old, replayable-within-TTL behaviour.
type requestStatePayload struct {
	Principal    string          `json:"p"`
	Expiry       int64           `json:"exp"`
	Digest       string          `json:"d"`
	Continuation string          `json:"c,omitempty"`
	State        json.RawMessage `json:"s,omitempty"`
	Nonce        string          `json:"n,omitempty"`
	AllowedKeys  []string        `json:"k,omitempty"`
}

// Bounds on the inputResponses of one MRTR retry. They match what a task may hold: an ask
// carries at most MaxInputRequests keys, and a task at most 1 MiB of its caller's data. Only a
// misbehaving client exceeds them, so a retry over either is refused as malformed (-32602).
const (
	maxMRTRInputKeys  = MaxInputRequests
	maxMRTRInputBytes = defaultTaskMaxInput
)

// minRequestStateKey is the shortest configured RequestStateKey NewServer accepts without a
// warning: an HMAC-SHA256 key shorter than its 32-byte output weakens the signature.
const minRequestStateKey = 32

// weakRequestStateKey reports whether a configured key is shorter than minRequestStateKey. An
// empty key is not weak: NewServer generates a random 32-byte one.
func weakRequestStateKey(key []byte) bool {
	return len(key) > 0 && len(key) < minRequestStateKey
}

// allowedInputKeys is the sorted "k" of a requestState about to be signed for ir: the keys ir
// asks, plus, for a plain NeedInput, the keys of accepted, the answers the producing request's
// tool was given.
func allowedInputKeys(ir *InputRequiredResult, accepted InputResponses) []string {
	set := make(map[string]struct{}, len(ir.InputRequests)+len(accepted))
	for k := range ir.InputRequests {
		set[k] = struct{}{}
	}
	if ir.Continuation == "" {
		for k := range accepted {
			set[k] = struct{}{}
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// filterInputResponses returns the answers of responses whose keys the verified payload
// allows, in a new map. With no payload (no requestState) there is nothing to filter: the
// caller has already refused answers without one.
func filterInputResponses(p *requestStatePayload, responses InputResponses, tool string) InputResponses {
	if p == nil || len(responses) == 0 {
		return responses
	}
	out := make(InputResponses, len(responses))
	for _, k := range p.AllowedKeys {
		if v, ok := responses[k]; ok {
			out[k] = v
		}
	}
	if dropped := len(responses) - len(out); dropped > 0 {
		// Keys only, and only a count of them: answers are the user's data.
		logging.Debug("MRTR retry carried answers to questions not asked; dropped", "tool", tool, "dropped", dropped)
	}
	return out
}

func digestMethodArgs(name string, arguments json.RawMessage) string {
	h := sha256.New()
	h.Write([]byte(name))
	h.Write([]byte{0})
	h.Write(arguments)
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// signRequestState signs an opaque requestState blob for a call to tool name with
// arguments, bound to principal and expiring after the server's requestState TTL. A non-empty
// continuation (with its state) is carried inside the signed payload with a fresh nonce.
// allowed is the payload's "k": the inputResponses keys the retry may carry.
func (s *Server) signRequestState(principal, name string, arguments json.RawMessage, continuation string, state json.RawMessage, allowed []string) string {
	payload := requestStatePayload{
		Principal:   principal,
		Expiry:      time.Now().Add(s.requestStateTTL()).Unix(),
		Digest:      digestMethodArgs(name, arguments),
		AllowedKeys: allowed,
	}
	if continuation != "" {
		payload.Continuation = continuation
		payload.State = state
		payload.Nonce = newNonce()
	}
	body, _ := json.Marshal(payload)
	mac := hmac.New(sha256.New, s.config.RequestStateKey)
	mac.Write(body)
	sig := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// verifyRequestState checks a requestState blob echoed back on a retry: signature,
// expiry, calling principal, and that it was issued for this exact tool call.
// requestState is attacker-controlled (it passes through the client), so every check
// here matters — a tampered, expired, cross-principal, or cross-request blob is
// rejected rather than trusted. A blob carrying a continuation is also single-use; its nonce
// is spent by consumeContinuation, once the call is sure to run.
func (s *Server) verifyRequestState(state, principal, name string, arguments json.RawMessage) (*requestStatePayload, error) {
	parts := strings.SplitN(state, ".", 2)
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed requestState")
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, fmt.Errorf("malformed requestState")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("malformed requestState")
	}
	mac := hmac.New(sha256.New, s.config.RequestStateKey)
	mac.Write(body)
	expected := mac.Sum(nil)
	if !hmac.Equal(sig, expected) {
		return nil, fmt.Errorf("requestState signature invalid")
	}
	var payload requestStatePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("malformed requestState")
	}
	if time.Now().Unix() > payload.Expiry {
		return nil, fmt.Errorf("requestState expired")
	}
	if payload.Principal != principal {
		return nil, fmt.Errorf("requestState principal mismatch")
	}
	if payload.Digest != digestMethodArgs(name, arguments) {
		return nil, fmt.Errorf("requestState does not match the originating request")
	}
	if payload.Continuation != "" && payload.Nonce == "" {
		return nil, fmt.Errorf("malformed requestState")
	}
	return &payload, nil
}

// consumeContinuation spends a verified continuation's nonce, refusing one already used. It
// runs only when the call is about to run: a call refused for another reason first must leave
// the caller's requestState good for a retry.
func (s *Server) consumeContinuation(p *requestStatePayload) error {
	if p == nil || p.Continuation == "" {
		return nil
	}
	fresh, err := s.nonces.consume(p.Nonce, time.Unix(p.Expiry, 0))
	if err != nil {
		return fmt.Errorf("requestState could not be checked")
	}
	if !fresh {
		return fmt.Errorf("requestState already used")
	}
	return nil
}

// requestStateTTL is how long a requestState stays valid: ServerConfig.RequestStateTTL, or
// five minutes.
func (s *Server) requestStateTTL() time.Duration {
	if s.config.RequestStateTTL > 0 {
		return s.config.RequestStateTTL
	}
	return defaultRequestStateTTL
}

// newNonce returns 16 random bytes, base64url: a continuation's single-use marker.
func newNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// missingCapabilities scans reqs for any server-to-client method the caller's declared
// ClientCapabilities does not cover, returning the missing capability names (sorted, for
// deterministic error output). A server MUST NOT send an inputRequests entry the client
// hasn't declared support for.
func missingCapabilitiesFor(reqs InputRequests, caps *ClientCapabilities) []string {
	needed := map[string]bool{}
	for _, raw := range reqs {
		var probe struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			continue
		}
		switch probe.Method {
		case "elicitation/create":
			if !caps.HasElicitation() {
				needed["elicitation"] = true
			}
		case "sampling/createMessage":
			if !caps.HasSampling() {
				needed["sampling"] = true
			}
		case "roots/list":
			if !caps.HasRoots() {
				needed["roots"] = true
			}
		}
	}
	if len(needed) == 0 {
		return nil
	}
	out := make([]string, 0, len(needed))
	for k := range needed {
		out = append(out, k)
	}
	// Small, fixed universe of capability names — sort without importing "sort" for one
	// three-element case.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}
