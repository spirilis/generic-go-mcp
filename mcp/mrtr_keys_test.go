package mcp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/transport"
)

// keySpy records the inputResponses keys every run of a tool saw.
type keySpy struct {
	mu   sync.Mutex
	runs [][]string
}

func (k *keySpy) see(r InputResponses) {
	keys := make([]string, 0, len(r))
	for key := range r {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	k.mu.Lock()
	k.runs = append(k.runs, keys)
	k.mu.Unlock()
}

func (k *keySpy) sawKey(key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, run := range k.runs {
		for _, got := range run {
			if got == key {
				return true
			}
		}
	}
	return false
}

func (k *keySpy) last() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(k.runs) == 0 {
		return nil
	}
	return k.runs[len(k.runs)-1]
}

var keysObj = json.RawMessage(`{"type":"object"}`)

func keysAsk(msg string) json.RawMessage { return NewElicitRequest("form", msg, keysObj) }

// twoRoundTool asks "a", then "b", with plain NeedInput: each retry re-runs it from the top
// and must carry every answer so far.
func twoRoundTool(spy *keySpy) ToolFunction {
	return func(ctx context.Context, req *ToolRequest) (Result, error) {
		spy.see(req.InputResponses)
		a, okA := req.ElicitResponse("a")
		if !okA {
			return req.NeedInput(InputRequests{"a": keysAsk("a?")})
		}
		b, okB := req.ElicitResponse("b")
		if !okB {
			return req.NeedInput(InputRequests{"b": keysAsk("b?")})
		}
		return &ToolCallResult{Content: []Content{Text(a.Action + "+" + b.Action)}}, nil
	}
}

func newKeysServer(t *testing.T, cfg *ServerConfig) (*Server, *keySpy, *keySpy) {
	t.Helper()
	plain, hooked := &keySpy{}, &keySpy{}
	reg := NewToolRegistry()
	reg.Register(Tool{Name: "two", InputSchema: keysObj}, twoRoundTool(plain))
	reg.Register(Tool{Name: "hooked", InputSchema: keysObj}, WithHooks(
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			hooked.see(req.InputResponses)
			return req.NeedInputThen("h", "st", InputRequests{"ok": keysAsk("ok?")})
		},
		Hooks{"h": func(ctx context.Context, req *ToolRequest) (Result, error) {
			hooked.see(req.InputResponses)
			return &ToolCallResult{Content: []Content{Text("hooked done")}}, nil
		}}))
	if cfg == nil {
		cfg = &ServerConfig{}
	}
	cfg.Name, cfg.Version = "test-server", "0.0.0"
	return NewServer(reg, NewResourceRegistry(), cfg), plain, hooked
}

func accepted(keys ...string) map[string]interface{} {
	out := map[string]interface{}{}
	for _, k := range keys {
		out[k] = map[string]interface{}{"action": "accept", "content": map[string]interface{}{}}
	}
	return out
}

func retryCall(t *testing.T, srv *Server, name, state string, responses map[string]interface{}) rpcResponseEnvelope {
	t.Helper()
	return call(t, srv, 2, "tools/call", map[string]interface{}{
		"_meta": elicitCaps(), "name": name, "arguments": map[string]interface{}{},
		"inputResponses": responses, "requestState": state,
	})
}

func firstCall(t *testing.T, srv *Server, name string) string {
	t.Helper()
	return askState(t, call(t, srv, 1, "tools/call", map[string]interface{}{
		"_meta": elicitCaps(), "name": name, "arguments": map[string]interface{}{},
	}))
}

// An answer to a question the server never asked must not reach the tool.
func TestMRTRUnaskedKeyNeverReachesTool(t *testing.T) {
	srv, plain, hooked := newKeysServer(t, nil)

	state := firstCall(t, srv, "two")
	_ = askState(t, retryCall(t, srv, "two", state, accepted("a", "evil")))
	if plain.sawKey("evil") {
		t.Errorf("plain NeedInput: the tool saw an unasked key: runs %v", plain.runs)
	}
	if got := plain.last(); len(got) != 1 || got[0] != "a" {
		t.Errorf("plain NeedInput: tool saw %v, want [a]", got)
	}

	state = firstCall(t, srv, "hooked")
	if got := resultText(t, retryCall(t, srv, "hooked", state, accepted("ok", "evil"))); got != "hooked done" {
		t.Fatalf("hook result %q", got)
	}
	if hooked.sawKey("evil") {
		t.Errorf("NeedInputThen: the hook saw an unasked key: runs %v", hooked.runs)
	}
}

// A round-1 requestState cannot carry a round-2 answer: round 2 must still be asked.
func TestMRTRRound1BlobCannotSkipRound2(t *testing.T) {
	srv, _, _ := newKeysServer(t, nil)
	round1 := firstCall(t, srv, "two")
	_ = askState(t, retryCall(t, srv, "two", round1, accepted("a"))) // asks b

	env := retryCall(t, srv, "two", round1, accepted("a", "b"))
	if env.Error != nil {
		t.Fatalf("unexpected error: %+v", env.Error)
	}
	var ir struct {
		ResultType    string                     `json:"resultType"`
		InputRequests map[string]json.RawMessage `json:"inputRequests"`
	}
	_ = json.Unmarshal(env.Result, &ir)
	if ir.ResultType != ResultTypeInputRequired || ir.InputRequests["b"] == nil {
		t.Fatalf("round-1 blob with a round-2 answer: want b asked again, got %s", env.Result)
	}
}

// The honest client resends every answer with the latest requestState, and completes.
func TestMRTRMultiRoundPlainNeedInputCompletes(t *testing.T) {
	srv, plain, _ := newKeysServer(t, nil)
	round1 := firstCall(t, srv, "two")
	round2 := askState(t, retryCall(t, srv, "two", round1, accepted("a")))
	if got := resultText(t, retryCall(t, srv, "two", round2, accepted("a", "b"))); got != "accept+accept" {
		t.Fatalf("result %q", got)
	}
	if got := plain.last(); strings.Join(got, ",") != "a,b" {
		t.Errorf("final run saw %v, want [a b]", got)
	}
}

// A requestState signed before allowed keys were signed (no "k") strips every answer: the
// tool asks again.
func TestMRTRBlobWithoutKeysStripsAnswers(t *testing.T) {
	srv, plain, _ := newKeysServer(t, nil)
	body, _ := json.Marshal(map[string]interface{}{
		"p": "", "exp": time.Now().Add(time.Minute).Unix(),
		"d": digestMethodArgs("two", json.RawMessage(`{}`)),
	})
	mac := hmac.New(sha256.New, srv.config.RequestStateKey)
	mac.Write(body)
	old := base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	_ = askState(t, retryCall(t, srv, "two", old, accepted("a")))
	if got := plain.last(); len(got) != 0 {
		t.Errorf("tool saw %v from a blob without allowed keys, want nothing", got)
	}
}

func TestMRTRInputResponsesAreBounded(t *testing.T) {
	srv, plain, _ := newKeysServer(t, nil)
	state := firstCall(t, srv, "two")
	many := map[string]interface{}{}
	for i := 0; i <= MaxInputRequests; i++ {
		many[fmt.Sprintf("k%d", i)] = map[string]interface{}{"action": "accept"}
	}
	runs := len(plain.runs)
	env := retryCall(t, srv, "two", state, many)
	if env.Error == nil || env.Error.Code != transport.InvalidParams {
		t.Fatalf("%d inputResponses: want -32602, got error=%+v result=%s", len(many), env.Error, env.Result)
	}
	big := map[string]interface{}{"a": map[string]interface{}{"action": "accept", "content": map[string]interface{}{"x": strings.Repeat("y", maxMRTRInputBytes)}}}
	env = retryCall(t, srv, "two", state, big)
	if env.Error == nil || env.Error.Code != transport.InvalidParams {
		t.Fatalf("oversized inputResponses: want -32602, got error=%+v", env.Error)
	}
	if len(plain.runs) != runs {
		t.Errorf("the tool ran for a refused retry")
	}
}

// The configured key is copied: mutating the caller's slice later does not change what the
// server signs or verifies with.
func TestRequestStateKeyIsCopied(t *testing.T) {
	key := []byte(strings.Repeat("k", 32))
	srv, _, _ := newKeysServer(t, &ServerConfig{RequestStateKey: key})
	state := firstCall(t, srv, "two")
	for i := range key {
		key[i] = 'z'
	}
	_ = askState(t, retryCall(t, srv, "two", state, accepted("a")))
}

// The logger is a package global without a lock, so a test cannot swap it while other tests'
// goroutines log; the predicate NewServer warns on is tested instead.
func TestShortRequestStateKeyIsWeak(t *testing.T) {
	for _, tc := range []struct {
		n    int
		weak bool
	}{{0, false}, {1, true}, {31, true}, {32, false}, {64, false}} {
		if got := weakRequestStateKey(make([]byte, tc.n)); got != tc.weak {
			t.Errorf("%d-byte key: weak = %v, want %v", tc.n, got, tc.weak)
		}
	}
}

// An MRTR retry carrying an unasked key, promoted to a task, must not carry that key into the
// task's answers: the plain re-run after tasks/update must not see it either.
func TestMRTRUnaskedKeyNotCopiedIntoPromotedTask(t *testing.T) {
	spy := &keySpy{}
	reg := NewToolRegistry()
	reg.Register(Tool{Name: "two", InputSchema: keysObj, Task: &TaskOptions{}}, twoRoundTool(spy))
	srv := NewServer(reg, NewResourceRegistry(), &ServerConfig{Name: "t", Version: "0", Tasks: &TaskConfig{}})
	t.Cleanup(func() { _ = srv.Close(context.Background()) })

	// Blocking first call (no tasks extension) yields an MRTR blob asking "a".
	state := firstCall(t, srv, "two")
	// The retry declares Tasks: PromoteAfter 0 makes it a task at once.
	env := call(t, srv, 2, "tools/call", map[string]interface{}{
		"_meta": taskCaps(), "name": "two", "arguments": map[string]interface{}{},
		"inputResponses": accepted("a", "evil"), "requestState": state,
	})
	w := asTask(t, env)
	if w.ResultType != ResultTypeTask {
		t.Fatalf("want a task, got %s", env.Result)
	}
	var got wireTask
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		got = asTask(t, call(t, srv, 3, "tasks/get", map[string]interface{}{"_meta": taskCaps(), "taskId": w.TaskID}))
		if got.Status != TaskStatusWorking {
			break
		}
	}
	if got.Status != TaskStatusInputRequired {
		t.Fatalf("task status %q, want input_required", got.Status)
	}
	upd := call(t, srv, 4, "tasks/update", map[string]interface{}{"_meta": taskCaps(), "taskId": w.TaskID, "inputResponses": accepted("b")})
	if upd.Error != nil {
		t.Fatalf("tasks/update: %+v", upd.Error)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		got = asTask(t, call(t, srv, 5, "tasks/get", map[string]interface{}{"_meta": taskCaps(), "taskId": w.TaskID}))
		if got.Status != TaskStatusWorking {
			break
		}
	}
	if got.Status != TaskStatusCompleted {
		t.Fatalf("task status %q, want completed", got.Status)
	}
	if spy.sawKey("evil") {
		t.Errorf("an unasked MRTR key reached the task's runs: %v", spy.runs)
	}
}
