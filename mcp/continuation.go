package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/spirilis/generic-go-mcp/logging"
)

// Limits on what one ask may carry. They hold in every mode (an MRTR round trip and a task
// waiting in input_required alike), so a tool never works with one timing and fails with
// another.
const (
	// MaxContinuationState is the largest state NeedInputThen accepts, in bytes of JSON. State
	// is a few identifiers and a digest, not a payload: the continuation also receives the
	// call's original Arguments.
	MaxContinuationState = 8 << 10
	// MaxInputRequests is the most entries one ask may hold, and the most keys a task may ask
	// over its whole life. Claude Code ignores keys beyond 16 per task, and a form with more
	// questions than that is a design problem anyway.
	MaxInputRequests = 16
)

// NeedInputThen asks the client for input, like NeedInput, and names the hook to resume with
// once the answers arrive. The library calls the tool's registered function back (the same
// one, so any wrapper around it applies) with req.Continuation set to hook, req.State holding
// state as JSON, req.InputResponses holding the answers to *this* ask, and the call's original
// Arguments. The first phase of the tool never runs again.
//
// It works with and without the Tasks extension:
//   - Without Tasks (any client that declares elicitation), the hook and state travel inside
//     the signed MRTR requestState; the client's retry dispatches to the hook. Such a
//     requestState is single-use: a replay is refused.
//   - In a task, they are kept in the task record, and tasks/update dispatches to the hook.
//
// state is marshalled to JSON (a json.RawMessage is used as is) and must fit in
// MaxContinuationState bytes. It is signed, not encrypted, and the client can read it: never
// put a secret in it. reqs may hold at most MaxInputRequests entries.
//
// Returns a *MissingCapabilityError when reqs needs a capability the client did not declare
// on this request — check req.ClientCapabilities.HasElicitation() before any expensive work,
// and fall back (a model-mediated confirmation, or an actionable ErrorResultf) when it is
// missing. Any other error is a programming mistake in the tool and is logged at warn.
func (r *ToolRequest) NeedInputThen(hook string, state interface{}, reqs InputRequests) (Result, error) {
	if hook == "" {
		return nil, askErr(r, "NeedInputThen needs a hook name")
	}
	var raw json.RawMessage
	switch v := state.(type) {
	case nil:
	case json.RawMessage:
		raw = v
	default:
		b, err := json.Marshal(state)
		if err != nil {
			return nil, askErr(r, fmt.Sprintf("NeedInputThen state does not marshal: %v", err))
		}
		raw = b
	}
	if len(raw) > MaxContinuationState {
		return nil, askErr(r, fmt.Sprintf("NeedInputThen state is %d bytes; the limit is %d", len(raw), MaxContinuationState))
	}
	res, err := r.ask(reqs)
	if err != nil {
		return nil, err
	}
	res.Continuation = hook
	res.State = raw
	return res, nil
}

// ask is the validation NeedInput and NeedInputThen share.
func (r *ToolRequest) ask(reqs InputRequests) (*InputRequiredResult, error) {
	if len(reqs) == 0 {
		return nil, askErr(r, "an ask needs at least one input request")
	}
	if len(reqs) > MaxInputRequests {
		return nil, askErr(r, fmt.Sprintf("an ask holds %d input requests; the limit is %d", len(reqs), MaxInputRequests))
	}
	if missing := missingCapabilitiesFor(reqs, r.ClientCapabilities); len(missing) > 0 {
		return nil, &MissingCapabilityError{Capabilities: missing}
	}
	return newInputRequiredResult(reqs), nil
}

func askErr(r *ToolRequest, msg string) error {
	logging.Warn("tool asked for input incorrectly", "tool", r.Name, "problem", msg)
	return errors.New(msg)
}

// BindState unmarshals the state NeedInputThen saved into v. It does nothing on a first call,
// where req.State is empty.
func (r *ToolRequest) BindState(v interface{}) error {
	if len(r.State) == 0 {
		return nil
	}
	return json.Unmarshal(r.State, v)
}

// Hooks maps a continuation name (the hook given to NeedInputThen) to the function that
// handles it.
type Hooks map[string]ToolFunction

// WithHooks folds a tool's first phase and its continuation hooks into one ToolFunction: a
// call with no req.Continuation runs fn, and a continuation runs hooks[req.Continuation].
// Register the result like any other tool function; a wrapper the application puts around it
// (logging, quotas, deadlines) then covers the hooks too.
//
// A continuation naming a hook that is not in hooks fails as an internal error: it can only
// mean the tool was re-registered without a hook an earlier version asked for.
func WithHooks(fn ToolFunction, hooks Hooks) ToolFunction {
	return func(ctx context.Context, req *ToolRequest) (Result, error) {
		if req.Continuation == "" {
			return fn(ctx, req)
		}
		h, ok := hooks[req.Continuation]
		if !ok {
			return nil, fmt.Errorf("tool %q has no hook %q", req.Name, req.Continuation)
		}
		return h(ctx, req)
	}
}

// nonceStore remembers the nonces of continuations already resumed, so each resumes once.
type nonceStore interface {
	// consume marks nonce used until expiry, reporting whether it was still unused.
	consume(nonce string, expiry time.Time) (bool, error)
}

// memoryNonces is the in-process nonceStore. Entries are dropped once their requestState has
// expired (an expired blob is refused before its nonce is looked at), so it holds at most the
// continuations issued within one TTL.
type memoryNonces struct {
	mu        sync.Mutex
	used      map[string]time.Time
	lastSweep time.Time
}

func newMemoryNonces() *memoryNonces {
	return &memoryNonces{used: make(map[string]time.Time)}
}

func (m *memoryNonces) consume(nonce string, expiry time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if now.Sub(m.lastSweep) > time.Minute {
		for n, exp := range m.used {
			if now.After(exp) {
				delete(m.used, n)
			}
		}
		m.lastSweep = now
	}
	if _, seen := m.used[nonce]; seen {
		return false, nil
	}
	// Keep the entry one second past the blob's expiry: expiry is checked in whole seconds.
	m.used[nonce] = expiry.Add(time.Second)
	return true, nil
}
