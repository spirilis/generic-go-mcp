package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/transport"
)

// taskFixture is a server with Tasks on and a set of tools that exercise every task path.
type taskFixture struct {
	srv      *Server
	reg      *ToolRegistry
	release  chan struct{} // closes to let "slow" and "stubborn" return
	inTask   atomic.Value  // what "slow" saw from InTask at entry
	sawCtx   chan error    // "slow" reports its context's fate when it returns
	firstRun int32         // "asker" first-phase runs
	hookMeta atomic.Value  // whether the hook's request declared "x-update"
}

func newTaskFixture(t *testing.T, cfg *TaskConfig, principal bool) *taskFixture {
	t.Helper()
	f := &taskFixture{release: make(chan struct{}), sawCtx: make(chan error, 8)}
	reg := NewToolRegistry()
	obj := json.RawMessage(`{"type":"object"}`)
	q := func(msg string) json.RawMessage { return NewElicitRequest("form", msg, obj) }

	reg.Register(Tool{Name: "slow", InputSchema: obj, Task: &TaskOptions{PromoteAfter: 20 * time.Millisecond, PollInterval: 2 * time.Second}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			f.inTask.Store(InTask(ctx))
			SetTaskStatus(ctx, "halfway")
			select {
			case <-f.release:
				f.sawCtx <- nil
				return &ToolCallResult{Content: []Content{Text("slow done")}}, nil
			case <-ctx.Done():
				f.sawCtx <- ctx.Err()
				return nil, ctx.Err()
			}
		})
	reg.Register(Tool{Name: "fast", InputSchema: obj, Task: &TaskOptions{PromoteAfter: time.Second}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{Content: []Content{Text("fast done")}}, nil
		})
	reg.Register(Tool{Name: "stubborn", InputSchema: obj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			<-f.release // ignores its context on purpose
			return &ToolCallResult{Content: []Content{Text("stubborn done")}}, nil
		})
	first := func(ctx context.Context, req *ToolRequest) (Result, error) {
		atomic.AddInt32(&f.firstRun, 1)
		return req.NeedInputThen("confirm", map[string]string{"plan": "drop table"}, InputRequests{"ok": q("Proceed?")})
	}
	reg.Register(Tool{Name: "asker", InputSchema: obj, Task: &TaskOptions{}}, WithHooks(first, Hooks{
		"confirm": func(ctx context.Context, req *ToolRequest) (Result, error) {
			f.hookMeta.Store(req.ClientCapabilities.HasExtension("x-update") && InTask(ctx))
			var st map[string]string
			_ = req.BindState(&st)
			action := "decline" // an answer that never came counts as no
			if ans, ok := req.ElicitResponse("ok"); ok {
				action = ans.Action
			}
			return &ToolCallResult{Content: []Content{Text(st["plan"] + ":" + action)}}, nil
		},
	}))
	reg.Register(Tool{Name: "rerun", InputSchema: obj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			a, okA := req.ElicitResponse("a")
			if !okA {
				return req.NeedInput(InputRequests{"a": q("a?")})
			}
			b, okB := req.ElicitResponse("b")
			if !okB {
				return req.NeedInput(InputRequests{"b": q("b?")})
			}
			return &ToolCallResult{Content: []Content{Text(a.Action + "+" + b.Action)}}, nil
		})
	reg.Register(Tool{Name: "dupe", InputSchema: obj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInput(InputRequests{"a": q("a again?")}) // asks "a" on every run
		})
	reg.Register(Tool{Name: "boom", InputSchema: obj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return nil, errors.New("database on fire")
		})
	reg.Register(Tool{Name: "iserr", InputSchema: obj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) { return ErrorResultf("bad input"), nil })
	reg.Register(Tool{Name: "panicker", InputSchema: obj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) { panic("oops") })
	reg.Register(Tool{Name: "huge", InputSchema: obj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{Content: []Content{Text(strings.Repeat("x", 2000))}}, nil
		})
	reg.Register(Tool{Name: "bigstate", InputSchema: obj, Task: &TaskOptions{PromoteAfter: time.Second}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInputThen("h", strings.Repeat("s", MaxContinuationState+1), InputRequests{"ok": q("?")})
		})

	sc := &ServerConfig{Name: "test-server", Version: "0.0.0", Tasks: cfg}
	if principal {
		sc.PrincipalFromContext = principalFromTestContext
	}
	f.srv = NewServer(reg, NewResourceRegistry(), sc)
	f.reg = reg
	t.Cleanup(func() {
		select {
		case <-f.release:
		default:
			close(f.release)
		}
		_ = f.srv.Close(context.Background())
	})
	return f
}

// taskCaps declares the tasks extension and elicitation, plus any extra extension ids.
func taskCaps(extra ...string) map[string]interface{} {
	ext := map[string]interface{}{TasksExtensionID: map[string]interface{}{}}
	for _, e := range extra {
		ext[e] = map[string]interface{}{}
	}
	return metaObject(ProtocolVersion, map[string]interface{}{"elicitation": map[string]interface{}{}, "extensions": ext})
}

type wireTask struct {
	ResultType     string              `json:"resultType"`
	TaskID         string              `json:"taskId"`
	Status         string              `json:"status"`
	StatusMessage  string              `json:"statusMessage"`
	CreatedAt      string              `json:"createdAt"`
	LastUpdatedAt  string              `json:"lastUpdatedAt"`
	TTLMs          *int64              `json:"ttlMs"`
	PollIntervalMs int64               `json:"pollIntervalMs"`
	InputRequests  map[string]any      `json:"inputRequests"`
	Result         *ToolCallResult     `json:"result"`
	Error          *transport.RPCError `json:"error"`
}

func (f *taskFixture) callCtx(t *testing.T, ctx context.Context, method string, params map[string]interface{}) rpcResponseEnvelope {
	t.Helper()
	return decodeEnv(t, callCtx(t, ctx, f.srv, 1, method, params))
}

func (f *taskFixture) tool(t *testing.T, name string, meta map[string]interface{}) rpcResponseEnvelope {
	t.Helper()
	return f.callCtx(t, context.Background(), "tools/call", map[string]interface{}{"_meta": meta, "name": name, "arguments": map[string]interface{}{}})
}

func asTask(t *testing.T, env rpcResponseEnvelope) wireTask {
	t.Helper()
	if env.Error != nil {
		t.Fatalf("unexpected error: %+v", env.Error)
	}
	var w wireTask
	if err := json.Unmarshal(env.Result, &w); err != nil {
		t.Fatal(err)
	}
	return w
}

func (f *taskFixture) get(t *testing.T, ctx context.Context, id string) rpcResponseEnvelope {
	t.Helper()
	return f.callCtx(t, ctx, "tasks/get", map[string]interface{}{"_meta": taskCaps(), "taskId": id})
}

// waitStatus polls tasks/get until the task leaves "working".
func (f *taskFixture) waitStatus(t *testing.T, id string) wireTask {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := asTask(t, f.get(t, context.Background(), id))
		if w.Status != TaskStatusWorking || time.Now().After(deadline) {
			return w
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *taskFixture) start(t *testing.T, name string) wireTask {
	t.Helper()
	w := asTask(t, f.tool(t, name, taskCaps()))
	if w.ResultType != ResultTypeTask || w.TaskID == "" {
		t.Fatalf("%s: want a task handle, got %+v", name, w)
	}
	return w
}

func TestTasksOffByDefault(t *testing.T) {
	reg := NewToolRegistry()
	reg.Register(Tool{Name: "slow", InputSchema: json.RawMessage(`{"type":"object"}`), Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{Content: []Content{Text("ran blocking")}}, nil
		})
	srv := NewServer(reg, NewResourceRegistry(), nil)
	if raw, present := discoverCapabilities(t, srv)["extensions"]; present {
		t.Errorf("extensions declared without ServerConfig.Tasks: %s", raw)
	}
	for _, m := range []string{"tasks/get", "tasks/update", "tasks/cancel"} {
		env := call(t, srv, 1, m, map[string]interface{}{"_meta": taskCaps(), "taskId": "x"})
		if env.Error == nil || env.Error.Code != transport.MethodNotFound {
			t.Errorf("%s without Tasks: want -32601, got %+v", m, env.Error)
		}
	}
	// A Task tool on a server without Tasks is an ordinary tool, even for a client that
	// declares the extension.
	if got := resultText(t, call(t, srv, 2, "tools/call", map[string]interface{}{"_meta": taskCaps(), "name": "slow", "arguments": map[string]interface{}{}})); got != "ran blocking" {
		t.Errorf("got %q", got)
	}
}

func TestTasksCapabilityMergesWithSkills(t *testing.T) {
	rr := NewResourceRegistry()
	srv := NewServer(NewToolRegistry(), rr, &ServerConfig{Skills: NewSkillRegistry(rr), Tasks: &TaskConfig{}})
	defer srv.Close(context.Background())
	var ext map[string]json.RawMessage
	if err := json.Unmarshal(discoverCapabilities(t, srv)["extensions"], &ext); err != nil {
		t.Fatal(err)
	}
	if ext[TasksExtensionID] == nil || ext[SkillsExtensionID] == nil {
		t.Fatalf("want both extensions declared, got %v", ext)
	}
	if string(ext[TasksExtensionID]) != "{}" {
		t.Errorf("tasks settings = %s, want {}", ext[TasksExtensionID])
	}
}

// TestTaskBlockingBaseline: a client that does not declare the extension gets today's
// behaviour from a Task tool — a normal result after the full run, with no task context.
func TestTaskBlockingBaseline(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	go func() { time.Sleep(60 * time.Millisecond); close(f.release) }() // well past PromoteAfter
	env := f.tool(t, "slow", elicitCaps())
	if got := resultText(t, env); got != "slow done" {
		t.Fatalf("blocking call: %q", got)
	}
	if v, _ := f.inTask.Load().(bool); v {
		t.Error("InTask was true for a client without the tasks extension")
	}
	// No tools/call ever answers -32021 for a missing tasks extension.
	for _, name := range []string{"fast", "iserr", "rerun"} {
		if env := f.tool(t, name, elicitCaps()); env.Error != nil && env.Error.Code == transport.MissingRequiredClientCapability {
			t.Errorf("%s: -32021 for a client without Tasks", name)
		}
	}
	// A hooked tool works blocking too: MRTR carries the hook.
	state := askState(t, f.tool(t, "asker", elicitCaps()))
	env = f.callCtx(t, context.Background(), "tools/call", map[string]interface{}{
		"_meta": elicitCaps(), "name": "asker", "arguments": map[string]interface{}{},
		"inputResponses": acceptOK(), "requestState": state,
	})
	if got := resultText(t, env); got != "drop table:accept" {
		t.Errorf("hook over MRTR: %q", got)
	}
}

func TestTaskPromotion(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{Retention: time.Hour}, false)

	// Finishes inside PromoteAfter: an ordinary result, no task id ever exposed.
	if got := resultText(t, f.tool(t, "fast", taskCaps())); got != "fast done" {
		t.Fatalf("fast: %q", got)
	}

	w := f.start(t, "slow")
	if w.Status != TaskStatusWorking || w.CreatedAt == "" || w.LastUpdatedAt == "" || w.TTLMs != nil || w.PollIntervalMs != 2000 {
		t.Errorf("CreateTaskResult = %+v; want working, timestamps, ttlMs null, pollIntervalMs 2000", w)
	}
	if v, _ := f.inTask.Load().(bool); !v {
		t.Error("InTask was false at entry of a promotable call")
	}
	// tasks/get resolves the moment the handle is out, and shows the live status line.
	g := asTask(t, f.get(t, context.Background(), w.TaskID))
	if g.ResultType != ResultTypeComplete || g.Status != TaskStatusWorking || g.StatusMessage != "halfway" {
		t.Errorf("tasks/get while working = %+v", g)
	}
	close(f.release)
	done := f.waitStatus(t, w.TaskID)
	if done.Status != TaskStatusCompleted || done.Result == nil || len(done.Result.Content) != 1 || done.Result.Content[0].Text != "slow done" {
		t.Fatalf("finished task = %+v", done)
	}
	if done.Result.ResultType != ResultTypeComplete {
		t.Errorf("nested result resultType = %q, want complete", done.Result.ResultType)
	}
	if done.TTLMs == nil || *done.TTLMs < time.Hour.Milliseconds() {
		t.Errorf("ttlMs on a finished task = %v, want >= retention", done.TTLMs)
	}
}

func TestTasksRequireTheExtension(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	for _, m := range []string{"tasks/get", "tasks/update", "tasks/cancel"} {
		env := call(t, f.srv, 1, m, map[string]interface{}{"_meta": elicitCaps(), "taskId": "x"})
		if env.Error == nil || env.Error.Code != transport.MissingRequiredClientCapability {
			t.Fatalf("%s without the extension: want -32021, got %+v", m, env.Error)
		}
		var data struct {
			RequiredCapabilities struct {
				Extensions map[string]json.RawMessage `json:"extensions"`
			} `json:"requiredCapabilities"`
		}
		_ = json.Unmarshal(env.Error.Data, &data)
		if _, ok := data.RequiredCapabilities.Extensions[TasksExtensionID]; !ok {
			t.Errorf("%s: data = %s, want requiredCapabilities.extensions[%s]", m, env.Error.Data, TasksExtensionID)
		}
	}
}

func TestTaskBelongsToItsCaller(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, true)
	env := f.callCtx(t, asPrincipal("alice"), "tools/call", map[string]interface{}{"_meta": taskCaps(), "name": "slow", "arguments": map[string]interface{}{}})
	w := asTask(t, env)
	unknown := f.get(t, asPrincipal("alice"), "no-such-task")
	for _, m := range []string{"tasks/get", "tasks/update", "tasks/cancel"} {
		env := f.callCtx(t, asPrincipal("mallory"), m, map[string]interface{}{"_meta": taskCaps(), "taskId": w.TaskID})
		if env.Error == nil || env.Error.Code != transport.InvalidParams || env.Error.Message != unknown.Error.Message {
			t.Errorf("%s by another principal: got %+v, want the unknown-task answer %+v", m, env.Error, unknown.Error)
		}
	}
	if g := asTask(t, f.get(t, asPrincipal("alice"), w.TaskID)); g.Status != TaskStatusWorking {
		t.Errorf("owner's view after a foreign cancel: %+v", g)
	}
}

func TestTaskOutcomes(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxResultBytes: 1000}, false)
	cases := []struct {
		tool, status string
		code         int
	}{
		{"iserr", TaskStatusCompleted, 0},
		{"boom", TaskStatusFailed, transport.InternalError},
		{"panicker", TaskStatusFailed, transport.InternalError},
		{"huge", TaskStatusFailed, transport.InternalError},
	}
	for _, tc := range cases {
		w := f.waitStatus(t, f.start(t, tc.tool).TaskID)
		if w.Status != tc.status {
			t.Errorf("%s: status %q, want %q (%+v)", tc.tool, w.Status, tc.status, w)
			continue
		}
		if tc.code != 0 && (w.Error == nil || w.Error.Code != tc.code) {
			t.Errorf("%s: error %+v, want code %d", tc.tool, w.Error, tc.code)
		}
		if tc.tool == "huge" && !strings.Contains(w.Error.Message, "too large") {
			t.Errorf("huge: the model must read why: %q", w.Error.Message)
		}
		if tc.tool == "iserr" && (w.Result == nil || !w.Result.IsError) {
			t.Errorf("iserr: an isError result is completed and carries the result: %+v", w)
		}
	}
}

func TestTaskHookResumesWithoutRerun(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	w := f.waitStatus(t, f.start(t, "asker").TaskID)
	if w.Status != TaskStatusInputRequired || w.InputRequests["ok"] == nil || w.TTLMs != nil {
		t.Fatalf("want input_required with inputRequests.ok, got %+v", w)
	}
	update := func(meta map[string]interface{}, responses map[string]interface{}) {
		env := f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{"_meta": meta, "taskId": w.TaskID, "inputResponses": responses})
		if r := asTask(t, env); r.ResultType != ResultTypeComplete {
			t.Fatalf("tasks/update ack = %s", env.Result)
		}
	}
	// A key that is not outstanding is ignored: the task keeps waiting.
	update(taskCaps(), map[string]interface{}{"nope": map[string]interface{}{"action": "accept"}})
	if g := asTask(t, f.get(t, context.Background(), w.TaskID)); g.Status != TaskStatusInputRequired {
		t.Fatalf("after an unknown key: %+v", g)
	}
	update(taskCaps("x-update"), acceptOK())
	done := f.waitStatus(t, w.TaskID)
	if done.Status != TaskStatusCompleted || done.Result.Content[0].Text != "drop table:accept" {
		t.Fatalf("resumed task = %+v", done)
	}
	if n := atomic.LoadInt32(&f.firstRun); n != 1 {
		t.Errorf("first phase ran %d times, want 1", n)
	}
	if v, _ := f.hookMeta.Load().(bool); !v {
		t.Error("the hook must see the tasks/update request's capabilities, inside a task context")
	}
}

func TestTaskRerunWithoutHook(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	id := f.start(t, "rerun").TaskID
	for _, key := range []string{"a", "b"} {
		w := f.waitStatus(t, id)
		if w.Status != TaskStatusInputRequired || w.InputRequests[key] == nil {
			t.Fatalf("want input_required for %q, got %+v", key, w)
		}
		action := map[string]string{"a": "accept", "b": "decline"}[key]
		f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{
			"_meta": taskCaps(), "taskId": id, "inputResponses": map[string]interface{}{key: map[string]interface{}{"action": action}},
		})
	}
	if w := f.waitStatus(t, id); w.Status != TaskStatusCompleted || w.Result.Content[0].Text != "accept+decline" {
		t.Fatalf("re-run saw every answer so far? %+v", w)
	}
}

func TestTaskInputKeysAreUniqueForLife(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	id := f.start(t, "dupe").TaskID
	f.waitStatus(t, id)
	f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{
		"_meta": taskCaps(), "taskId": id, "inputResponses": map[string]interface{}{"a": map[string]interface{}{"action": "accept"}},
	})
	if w := f.waitStatus(t, id); w.Status != TaskStatusFailed {
		t.Fatalf("re-asking a key must fail the task, got %+v", w)
	}
}

func TestTaskCancel(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	id := f.start(t, "slow").TaskID
	cancelTask := func(id string) {
		env := f.callCtx(t, context.Background(), "tasks/cancel", map[string]interface{}{"_meta": taskCaps(), "taskId": id})
		if env.Error != nil {
			t.Fatalf("tasks/cancel: %+v", env.Error)
		}
	}
	cancelTask(id)
	if err := <-f.sawCtx; !errors.Is(err, context.Canceled) {
		t.Errorf("the tool's context after tasks/cancel: %v", err)
	}
	if w := asTask(t, f.get(t, context.Background(), id)); w.Status != TaskStatusCancelled {
		t.Errorf("after cancel: %+v", w)
	}
	cancelTask(id) // terminal: a no-op ack

	waiting := f.start(t, "asker").TaskID
	f.waitStatus(t, waiting)
	cancelTask(waiting)
	if w := asTask(t, f.get(t, context.Background(), waiting)); w.Status != TaskStatusCancelled {
		t.Errorf("cancelled while waiting for input: %+v", w)
	}
}

func TestTaskCapsCountGoroutines(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxPerCaller: 1}, false)
	id := f.start(t, "stubborn").TaskID
	f.callCtx(t, context.Background(), "tasks/cancel", map[string]interface{}{"_meta": taskCaps(), "taskId": id})
	// Cancelled, but its goroutine ignores the context and still runs: it holds the slot. So
	// "huge", a task every time it can be one, runs blocking and answers with its own result.
	if w := asTask(t, f.tool(t, "huge", taskCaps())); w.ResultType != ResultTypeComplete || w.TaskID != "" {
		t.Fatalf("over the cap: %+v", w)
	}
	if got := resultText(t, f.tool(t, "huge", taskCaps())); !strings.HasPrefix(got, "xxxx") {
		t.Fatalf("over the cap, the tool's own result: %.40q", got)
	}
	close(f.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if w := asTask(t, f.tool(t, "huge", taskCaps())); w.ResultType == ResultTypeTask {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slot never freed after the goroutine returned")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTaskUnregisterCancelsReRegisterDoesNot(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	waiting := f.start(t, "asker").TaskID
	f.waitStatus(t, waiting)

	// Replacing the tool keeps the task; the continuation runs the new function.
	f.reg.Register(Tool{Name: "asker", InputSchema: json.RawMessage(`{"type":"object"}`), Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{Content: []Content{Text("new function, hook " + req.Continuation)}}, nil
		})
	if w := asTask(t, f.get(t, context.Background(), waiting)); w.Status != TaskStatusInputRequired {
		t.Fatalf("re-Register cancelled the task: %+v", w)
	}
	f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{"_meta": taskCaps(), "taskId": waiting, "inputResponses": acceptOK()})
	if w := f.waitStatus(t, waiting); w.Status != TaskStatusCompleted || w.Result.Content[0].Text != "new function, hook confirm" {
		t.Fatalf("continuation after re-Register: %+v", w)
	}

	running := f.start(t, "slow").TaskID
	f.reg.Unregister("slow")
	if err := <-f.sawCtx; !errors.Is(err, context.Canceled) {
		t.Errorf("Unregister did not cancel the running task: %v", err)
	}
	if w := asTask(t, f.get(t, context.Background(), running)); w.Status != TaskStatusCancelled {
		t.Errorf("after Unregister: %+v", w)
	}
}

func TestTaskInputTimeout(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{InputTimeout: 10 * time.Millisecond}, false)
	f.srv.tasks.sweepEvery = 5 * time.Millisecond // before any task: nothing is armed yet
	id := f.start(t, "asker").TaskID
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := asTask(t, f.get(t, context.Background(), id))
		if w.Status == TaskStatusCancelled && strings.Contains(w.StatusMessage, "No answer") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the input timeout: %+v", w)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestTaskExpiry(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{Retention: 10 * time.Millisecond}, false)
	id := f.start(t, "iserr").TaskID
	f.waitStatus(t, id)
	time.Sleep(20 * time.Millisecond)
	env := f.get(t, context.Background(), id)
	if env.Error == nil || env.Error.Message != "Task has expired" {
		t.Fatalf("expired task: %+v", env.Error)
	}
	// Until the sweep (at most 30s later) the record is still there and says why; after it,
	// the id is simply unknown.
	m := f.srv.tasks
	m.mu.Lock()
	m.sweepLocked(time.Now())
	m.mu.Unlock()
	if env := f.get(t, context.Background(), id); env.Error == nil || env.Error.Message != "Unknown task" {
		t.Fatalf("swept task: %+v", env.Error)
	}
}

func TestTaskStateCapHoldsInBothModes(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	// Before promotion (PromoteAfter 1s): the ask fails inline.
	if env := f.tool(t, "bigstate", taskCaps()); env.Error == nil || env.Error.Code != transport.InternalError {
		t.Errorf("inline oversized state: %+v", env.Error)
	}
	// After promotion: the same ask fails the task.
	f.reg.Register(Tool{Name: "bigstate", InputSchema: json.RawMessage(`{"type":"object"}`), Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInputThen("h", strings.Repeat("s", MaxContinuationState+1), InputRequests{"ok": NewElicitRequest("form", "?", json.RawMessage(`{}`))})
		})
	if w := f.waitStatus(t, f.start(t, "bigstate").TaskID); w.Status != TaskStatusFailed {
		t.Errorf("promoted oversized state: %+v", w)
	}
}

func TestTaskInlineAskIsMRTR(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	f.reg.Register(Tool{Name: "asker", InputSchema: json.RawMessage(`{"type":"object"}`), Task: &TaskOptions{PromoteAfter: time.Second}},
		WithHooks(func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInputThen("confirm", nil, InputRequests{"ok": NewElicitRequest("form", "?", json.RawMessage(`{}`))})
		}, Hooks{"confirm": func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{Content: []Content{Text("confirmed")}}, nil
		}}))
	state := askState(t, f.tool(t, "asker", taskCaps()))
	env := f.callCtx(t, context.Background(), "tools/call", map[string]interface{}{
		"_meta": taskCaps(), "name": "asker", "arguments": map[string]interface{}{}, "inputResponses": acceptOK(), "requestState": state,
	})
	if got := resultText(t, env); got != "confirmed" {
		t.Errorf("retry of an inline ask: %q", got)
	}
}

func TestTaskClose(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	id := f.start(t, "slow").TaskID
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.srv.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-f.sawCtx; !errors.Is(err, context.Canceled) {
		t.Errorf("Close did not cancel the running task: %v", err)
	}
	if w := asTask(t, f.get(t, context.Background(), id)); w.Status != TaskStatusFailed || w.Error == nil || !strings.Contains(w.Error.Message, "shut down") {
		t.Errorf("a task Close interrupted: %+v (error %+v)", w, w.Error)
	}
	// After Close, Task tools run blocking.
	if got := resultText(t, f.tool(t, "fast", taskCaps())); got != "fast done" {
		t.Errorf("after Close: %q", got)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = f.srv.Close(context.Background()) }() // idempotent
	wg.Wait()
}
