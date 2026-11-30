package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/transport"
)

// principalKey carries the caller's identity in tests, standing in for an auth middleware.
type principalKey struct{}

func asPrincipal(p string) context.Context {
	return context.WithValue(context.Background(), principalKey{}, p)
}

func principalFromTestContext(ctx context.Context) string {
	p, _ := ctx.Value(principalKey{}).(string)
	return p
}

// deleteState is what the hooked test tool saves at its ask: what the user was shown.
type deleteState struct {
	Item    string   `json:"item"`
	Removed []string `json:"removed"`
}

// newHookServer registers "delete": its first phase counts its runs and asks for a
// confirmation through NeedInputThen; its "confirm" hook reports what it received.
func newHookServer(t *testing.T, cfg *ServerConfig) (*Server, *ToolRegistry, *int32) {
	t.Helper()
	var firstPhase int32
	registry := NewToolRegistry()
	first := func(ctx context.Context, req *ToolRequest) (Result, error) {
		atomic.AddInt32(&firstPhase, 1)
		var args struct {
			Item string `json:"item"`
		}
		_ = req.BindArguments(&args)
		return req.NeedInputThen("confirm", deleteState{Item: args.Item, Removed: []string{"a", "b"}},
			InputRequests{"ok": NewElicitRequest("form", "Delete "+args.Item+"?", json.RawMessage(`{"type":"object"}`))})
	}
	confirm := func(ctx context.Context, req *ToolRequest) (Result, error) {
		var st deleteState
		if err := req.BindState(&st); err != nil {
			return nil, err
		}
		var args struct {
			Item string `json:"item"`
		}
		_ = req.BindArguments(&args)
		ans, ok := req.ElicitResponse("ok")
		if !ok || !ans.Accepted() {
			return ErrorResultf("not deleted"), nil
		}
		return &ToolCallResult{Content: []Content{Text("deleted " + st.Item + " with " + strings.Join(st.Removed, ",") + " (args " + args.Item + ")")}}, nil
	}
	registry.Register(Tool{Name: "delete", InputSchema: json.RawMessage(`{"type":"object"}`)},
		WithHooks(first, Hooks{"confirm": confirm}))
	if cfg == nil {
		cfg = &ServerConfig{}
	}
	cfg.Name, cfg.Version = "test-server", "0.0.0"
	srv := NewServer(registry, NewResourceRegistry(), cfg)
	return srv, registry, &firstPhase
}

func elicitCaps() map[string]interface{} {
	return metaObject(ProtocolVersion, map[string]interface{}{"elicitation": map[string]interface{}{}})
}

func acceptOK() map[string]interface{} {
	return map[string]interface{}{"ok": map[string]interface{}{"action": "accept", "content": map[string]interface{}{}}}
}

func decodeEnv(t *testing.T, msg []byte) rpcResponseEnvelope {
	t.Helper()
	var env rpcResponseEnvelope
	if err := json.Unmarshal(msg, &env); err != nil {
		t.Fatalf("unmarshal response: %v (body: %s)", err, msg)
	}
	return env
}

func askState(t *testing.T, env rpcResponseEnvelope) string {
	t.Helper()
	if env.Error != nil {
		t.Fatalf("unexpected error: %+v", env.Error)
	}
	var ir struct {
		ResultType   string `json:"resultType"`
		RequestState string `json:"requestState"`
	}
	if err := json.Unmarshal(env.Result, &ir); err != nil {
		t.Fatal(err)
	}
	if ir.ResultType != ResultTypeInputRequired || ir.RequestState == "" {
		t.Fatalf("want input_required with a requestState, got %s", env.Result)
	}
	return ir.RequestState
}

func resultText(t *testing.T, env rpcResponseEnvelope) string {
	t.Helper()
	if env.Error != nil {
		t.Fatalf("unexpected error: %+v", env.Error)
	}
	var r ToolCallResult
	if err := json.Unmarshal(env.Result, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Content) != 1 {
		t.Fatalf("content = %+v", r.Content)
	}
	return r.Content[0].Text
}

func TestContinuationHookOverMRTR(t *testing.T) {
	srv, _, firstPhase := newHookServer(t, nil)
	args := map[string]interface{}{"item": "groceries"}

	state := askState(t, call(t, srv, 1, "tools/call", map[string]interface{}{
		"_meta": elicitCaps(), "name": "delete", "arguments": args,
	}))
	// The state travels signed inside requestState; the wire carries no field of its own for it.
	env := call(t, srv, 2, "tools/call", map[string]interface{}{
		"_meta": elicitCaps(), "name": "delete", "arguments": args,
		"inputResponses": acceptOK(), "requestState": state,
	})
	if got, want := resultText(t, env), "deleted groceries with a,b (args groceries)"; got != want {
		t.Errorf("hook result = %q, want %q", got, want)
	}
	if n := atomic.LoadInt32(firstPhase); n != 1 {
		t.Errorf("first phase ran %d times, want 1: the hook must resume, not re-run", n)
	}

	// Single use: the same requestState again is refused before the hook runs.
	env = call(t, srv, 3, "tools/call", map[string]interface{}{
		"_meta": elicitCaps(), "name": "delete", "arguments": args,
		"inputResponses": acceptOK(), "requestState": state,
	})
	if env.Error == nil || env.Error.Code != transport.InvalidParams || !strings.Contains(env.Error.Message, "already used") {
		t.Fatalf("replayed continuation: want -32602 already used, got error=%+v result=%s", env.Error, env.Result)
	}
}

func TestContinuationDeclineReachesHook(t *testing.T) {
	srv, _, _ := newHookServer(t, nil)
	args := map[string]interface{}{"item": "x"}
	state := askState(t, call(t, srv, 1, "tools/call", map[string]interface{}{"_meta": elicitCaps(), "name": "delete", "arguments": args}))
	env := call(t, srv, 2, "tools/call", map[string]interface{}{
		"_meta": elicitCaps(), "name": "delete", "arguments": args, "requestState": state,
		"inputResponses": map[string]interface{}{"ok": map[string]interface{}{"action": "decline"}},
	})
	if got := resultText(t, env); got != "not deleted" {
		t.Errorf("declined: got %q", got)
	}
}

func TestContinuationRequestStateBindings(t *testing.T) {
	srv, _, _ := newHookServer(t, &ServerConfig{PrincipalFromContext: principalFromTestContext})
	args := map[string]interface{}{"item": "x"}
	ask := func() string {
		return askState(t, decodeEnv(t, callCtx(t, asPrincipal("alice"), srv, 1, "tools/call",
			map[string]interface{}{"_meta": elicitCaps(), "name": "delete", "arguments": args})))
	}
	retry := func(ctx context.Context, state string, a map[string]interface{}) rpcResponseEnvelope {
		return decodeEnv(t, callCtx(t, ctx, srv, 2, "tools/call", map[string]interface{}{
			"_meta": elicitCaps(), "name": "delete", "arguments": a, "inputResponses": acceptOK(), "requestState": state,
		}))
	}
	cases := []struct {
		name string
		env  func() rpcResponseEnvelope
	}{
		{"other principal", func() rpcResponseEnvelope { return retry(asPrincipal("mallory"), ask(), args) }},
		{"other arguments", func() rpcResponseEnvelope {
			return retry(asPrincipal("alice"), ask(), map[string]interface{}{"item": "y"})
		}},
		{"tampered", func() rpcResponseEnvelope { return retry(asPrincipal("alice"), ask()+"x", args) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := tc.env()
			if env.Error == nil || env.Error.Code != transport.InvalidParams {
				t.Fatalf("want -32602, got error=%+v result=%s", env.Error, env.Result)
			}
		})
	}
	// A refused attempt must not burn the nonce: the rightful caller can still resume.
	state := ask()
	_ = retry(asPrincipal("mallory"), state, args)
	if got := resultText(t, retry(asPrincipal("alice"), state, args)); !strings.HasPrefix(got, "deleted") {
		t.Errorf("rightful retry after a refused one: %q", got)
	}
}

func TestPlainNeedInputStaysReplayable(t *testing.T) {
	// A requestState without a continuation keeps its pre-v0.13 behaviour: valid until it
	// expires, not single-use. Only continuations, which act, are consumed.
	srv, _, _ := newTestServer(t)
	caps := elicitCaps()
	state := askState(t, call(t, srv, 1, "tools/call", map[string]interface{}{"_meta": caps, "name": "needs_input", "arguments": map[string]interface{}{}}))
	for i := 0; i < 2; i++ {
		env := call(t, srv, 2+i, "tools/call", map[string]interface{}{
			"_meta": caps, "name": "needs_input", "arguments": map[string]interface{}{},
			"inputResponses": map[string]interface{}{"x": map[string]interface{}{"action": "accept"}}, "requestState": state,
		})
		if got := resultText(t, env); got != "done" {
			t.Fatalf("retry %d: %q", i, got)
		}
	}
}

func TestContinuationNeedsElicitation(t *testing.T) {
	srv, _, _ := newHookServer(t, nil)
	env := call(t, srv, 1, "tools/call", map[string]interface{}{"_meta": validMeta(), "name": "delete", "arguments": map[string]interface{}{"item": "x"}})
	if env.Error == nil || env.Error.Code != transport.MissingRequiredClientCapability {
		t.Fatalf("want -32021 without elicitation, got error=%+v result=%s", env.Error, env.Result)
	}
}

func TestNeedInputOnBareToolRequest(t *testing.T) {
	// A tool unit-tested with a bare literal (no Server behind it) must not panic, and must
	// show what it asked for.
	caps := &ClientCapabilities{Elicitation: map[string]interface{}{}}
	req := &ToolRequest{Name: "delete", Arguments: json.RawMessage(`{}`), ClientCapabilities: caps}
	res, err := req.NeedInputThen("confirm", map[string]string{"k": "v"}, InputRequests{"ok": NewElicitRequest("form", "?", json.RawMessage(`{}`))})
	if err != nil {
		t.Fatal(err)
	}
	ir, ok := res.(*InputRequiredResult)
	if !ok || ir.Continuation != "confirm" || string(ir.State) != `{"k":"v"}` || ir.RequestState != "" {
		t.Fatalf("got %+v", res)
	}
	if _, err := req.NeedInput(InputRequests{"ok": NewElicitRequest("form", "?", json.RawMessage(`{}`))}); err != nil {
		t.Fatal(err)
	}
	// The hook side is just as testable: set Continuation, State and InputResponses.
	hookReq := &ToolRequest{Continuation: "confirm", State: json.RawMessage(`{"k":"v"}`)}
	var st map[string]string
	if err := hookReq.BindState(&st); err != nil || st["k"] != "v" {
		t.Fatalf("BindState: %v %v", st, err)
	}
}

func TestAskLimits(t *testing.T) {
	caps := &ClientCapabilities{Elicitation: map[string]interface{}{}}
	req := &ToolRequest{Name: "t", ClientCapabilities: caps}
	q := NewElicitRequest("form", "?", json.RawMessage(`{}`))
	big := strings.Repeat("x", MaxContinuationState)
	if _, err := req.NeedInputThen("h", big, InputRequests{"a": q}); err == nil {
		t.Error("state over MaxContinuationState accepted")
	}
	many := InputRequests{}
	for i := 0; i <= MaxInputRequests; i++ {
		many[string(rune('a'+i))] = q
	}
	if _, err := req.NeedInputThen("h", nil, many); err == nil {
		t.Error("more than MaxInputRequests accepted by NeedInputThen")
	}
	if _, err := req.NeedInput(many); err == nil {
		t.Error("more than MaxInputRequests accepted by NeedInput")
	}
	if _, err := req.NeedInputThen("", nil, InputRequests{"a": q}); err == nil {
		t.Error("empty hook name accepted")
	}
	if _, err := req.NeedInput(InputRequests{}); err == nil {
		t.Error("an empty ask accepted")
	}
}

func TestWithHooksUnknownHookIsInternalError(t *testing.T) {
	fn := WithHooks(func(ctx context.Context, req *ToolRequest) (Result, error) {
		return &ToolCallResult{}, nil
	}, Hooks{"a": func(ctx context.Context, req *ToolRequest) (Result, error) { return &ToolCallResult{}, nil }})
	if _, err := fn(context.Background(), &ToolRequest{Name: "t", Continuation: "b"}); err == nil {
		t.Error("unknown hook: want an error")
	}
	if _, err := fn(context.Background(), &ToolRequest{Name: "t", Continuation: "a"}); err != nil {
		t.Errorf("known hook: %v", err)
	}
}

func TestRequestStateTTLConfigured(t *testing.T) {
	srv := NewServer(NewToolRegistry(), NewResourceRegistry(), &ServerConfig{RequestStateTTL: 30 * time.Minute})
	if got := srv.requestStateTTL(); got != 30*time.Minute {
		t.Errorf("requestStateTTL = %v, want 30m (NewServer must copy the field)", got)
	}
	if got := NewServer(NewToolRegistry(), NewResourceRegistry(), nil).requestStateTTL(); got != defaultRequestStateTTL {
		t.Errorf("default requestStateTTL = %v", got)
	}
}
