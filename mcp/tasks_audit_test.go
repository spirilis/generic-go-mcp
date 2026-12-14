package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/spirilis/generic-go-mcp/transport"
)

// Regression tests from the v0.13.0 audit of the Tasks extension. Each one names the defect it
// pins down; all of them failed (or took the test binary down) before the fix.

var auditObj = json.RawMessage(`{"type":"object"}`)

func auditAsk(msg string) json.RawMessage { return NewElicitRequest("form", msg, auditObj) }

func textResult(s string) *ToolCallResult { return &ToolCallResult{Content: []Content{Text(s)}} }

// noCaps is a request that declares nothing: the blocking path.
func noCaps() map[string]interface{} {
	return metaObject(ProtocolVersion, map[string]interface{}{})
}

// panicMarshaler panics when encoded, like a MarshalJSON that dereferences a nil pointer.
type panicMarshaler struct{}

func (panicMarshaler) MarshalJSON() ([]byte, error) { panic("marshal blew up") }

// A typed-nil result, or a result that panics while it is encoded, must fail that one task. The
// goroutine of a task has no HTTP server above it to recover, so before the fix either one took
// the whole process down.
func TestTaskOutcomePanicsAreContained(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	f.reg.Register(Tool{Name: "typednil", InputSchema: auditObj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			var r *ToolCallResult
			return r, nil
		})
	f.reg.Register(Tool{Name: "typednilask", InputSchema: auditObj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			var r *InputRequiredResult
			return r, nil
		})
	f.reg.Register(Tool{Name: "badjson", InputSchema: auditObj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{StructuredContent: panicMarshaler{}}, nil
		})
	for _, name := range []string{"typednil", "typednilask", "badjson"} {
		w := f.waitStatus(t, f.start(t, name).TaskID)
		if w.Status != TaskStatusFailed || w.Error == nil || w.Error.Code != transport.InternalError {
			t.Errorf("%s: want a failed task with -32603, got %+v (error %+v)", name, w, w.Error)
		}
	}
	// The same typed nil from a blocking call is an internal error, not a panic in the router.
	if env := f.tool(t, "typednil", noCaps()); env.Error == nil || env.Error.Code != transport.InternalError {
		t.Errorf("blocking typed nil: error %+v, result %s", env.Error, env.Result)
	}
	// The server is still alive and serving.
	if got := resultText(t, f.tool(t, "fast", taskCaps())); got != "fast done" {
		t.Errorf("after the failures: %q", got)
	}
}

// A tool may reuse one InputRequests map for every call. The manager must keep a copy: it
// deletes answered keys, and deleting them from the tool's map emptied it for every later call.
func TestTaskDoesNotMutateTheToolsInputRequests(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	shared := InputRequests{"ok": auditAsk("Proceed?")}
	f.reg.Register(Tool{Name: "sharedask", InputSchema: auditObj, Task: &TaskOptions{}},
		WithHooks(func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInputThen("go", nil, shared)
		}, Hooks{"go": func(ctx context.Context, req *ToolRequest) (Result, error) {
			return textResult("went"), nil
		}}))
	for round := 1; round <= 2; round++ {
		id := f.start(t, "sharedask").TaskID
		if w := f.waitStatus(t, id); w.Status != TaskStatusInputRequired || w.InputRequests["ok"] == nil {
			t.Fatalf("round %d: want input_required with inputRequests.ok, got %+v (error %+v)", round, w, w.Error)
		}
		f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{"_meta": taskCaps(), "taskId": id, "inputResponses": acceptOK()})
		if w := f.waitStatus(t, id); w.Status != TaskStatusCompleted {
			t.Fatalf("round %d: %+v", round, w)
		}
		if len(shared) != 1 {
			t.Fatalf("round %d: the tool's own InputRequests map now holds %d entries, want 1", round, len(shared))
		}
	}
}

// A blocking call's context ends when the request ends. A task's context must end when the tool
// returns, or whatever the tool parked on ctx.Done() leaks once per task.
func TestTaskContextEndsWhenTheToolReturns(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	seen := make(chan context.Context, 1)
	f.reg.Register(Tool{Name: "parks", InputSchema: auditObj, Task: &TaskOptions{}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			seen <- ctx
			return textResult("done"), nil
		})
	if w := f.waitStatus(t, f.start(t, "parks").TaskID); w.Status != TaskStatusCompleted {
		t.Fatalf("task: %+v", w)
	}
	select {
	case <-(<-seen).Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the task's context was never cancelled after the tool returned")
	}
}

// Over a cap the call runs blocking, as for a client without Tasks: the caps limit background
// work, never the tool. (Before the fix it was refused with "Too many unfinished tasks", which
// locked a caller out of every task tool while abandoned tasks held the slots.)
func TestTaskOverCapRunsBlocking(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxPerCaller: 1}, false)
	f.start(t, "stubborn") // holds the only slot until f.release closes
	if got := resultText(t, f.tool(t, "huge", taskCaps())); !strings.HasPrefix(got, "xxxx") {
		t.Fatalf("over the cap, want the tool's own blocking result, got %.60q", got)
	}
	// Waiting-for-input tasks hold slots too, and must not lock the caller out either.
	g := newTaskFixture(t, &TaskConfig{MaxPerCaller: 1}, false)
	g.waitStatus(t, g.start(t, "asker").TaskID)
	if got := resultText(t, g.tool(t, "fast", taskCaps())); got != "fast done" {
		t.Fatalf("with a task waiting for input: %q", got)
	}
}

// failingStore fails every put once told to, like a full volume.
type failingStore struct {
	taskStore
	fail atomic.Bool
}

func (s *failingStore) put(rec *taskRecord) error {
	if s.fail.Load() {
		return errors.New("no space left on device")
	}
	return s.taskStore.put(rec)
}

// When the store write at finish fails, the store still holds the "working" marker written at
// promotion. tasks/get must not serve it: the client would poll a task that can never finish.
// The finished record is kept in memory instead, so the client still gets its result.
func TestTaskStoreFailureAtFinishIsNotWorkingForever(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{Retention: time.Hour}, false)
	m := f.srv.tasks
	fs := &failingStore{taskStore: m.store}
	m.store = fs
	id := f.start(t, "slow").TaskID
	fs.fail.Store(true)
	close(f.release)
	if err := <-f.sawCtx; err != nil {
		t.Fatalf("slow: %v", err)
	}
	w := f.waitStatus(t, id)
	if w.Status != TaskStatusCompleted || w.Result == nil || w.Result.Content[0].Text != "slow done" {
		t.Fatalf("after a failed store write, want the result all the same, got %+v (error %+v)", w, w.Error)
	}
	// It expires like any other finished task, and takes the stale marker with it.
	fs.fail.Store(false)
	m.mu.Lock()
	m.sweepLocked(time.Now().Add(2 * time.Hour))
	unsaved := len(m.unsaved)
	m.mu.Unlock()
	if env := f.get(t, context.Background(), id); unsaved != 0 || env.Error == nil || env.Error.Message != "Unknown task" {
		t.Fatalf("after expiry: %d unsaved, error %+v, result %s", unsaved, env.Error, env.Result)
	}
}

// A stored record that is not finished, for a task the manager does not hold, can never
// finish. It reads as a definite failure, not as "working".
func TestStaleWorkingMarkerReadsAsLost(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	now := time.Now()
	stale := &taskRecord{ID: newTaskID(), Tool: "slow", Status: TaskStatusWorking, CreatedAt: now, UpdatedAt: now}
	if err := f.srv.tasks.store.put(stale); err != nil {
		t.Fatal(err)
	}
	w := asTask(t, f.get(t, context.Background(), stale.ID))
	if w.Status != TaskStatusFailed || w.Error == nil || !strings.Contains(w.Error.Message, "lost") || w.TTLMs == nil {
		t.Fatalf("a stale marker: %+v (error %+v)", w, w.Error)
	}
}

// Nothing else bounds a task: its context outlives the request, and clients do not reliably
// cancel what they abandon. At MaxRunTime the context ends and the task fails with a message
// the model can act on, whether or not the tool returns.
func TestTaskMaxRunTime(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxRunTime: 200 * time.Millisecond}, false)
	// A tool that honours its context.
	w := f.waitStatus(t, f.start(t, "slow").TaskID)
	if w.Status != TaskStatusFailed || w.Error == nil || !strings.Contains(w.Error.Message, "longer than this server allows") {
		t.Fatalf("cooperative tool past its limit: %+v (error %+v)", w, w.Error)
	}
	if err := <-f.sawCtx; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the tool's context at the limit: %v", err)
	}
	// A tool that ignores it still gets a definite answer for its client.
	w = f.waitStatus(t, f.start(t, "stubborn").TaskID)
	if w.Status != TaskStatusFailed || w.Error == nil || !strings.Contains(w.Error.Message, "longer than this server allows") {
		t.Fatalf("stubborn tool past its limit: %+v (error %+v)", w, w.Error)
	}
	// TaskOptions.MaxRunTime overrides the server's limit for one tool.
	f.reg.Register(Tool{Name: "patient", InputSchema: auditObj, Task: &TaskOptions{MaxRunTime: time.Minute}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			time.Sleep(400 * time.Millisecond)
			if _, ok := ctx.Deadline(); !ok {
				return nil, errors.New("the task context carries no deadline")
			}
			return textResult("took its time"), ctx.Err()
		})
	if w := f.waitStatus(t, f.start(t, "patient").TaskID); w.Status != TaskStatusCompleted {
		t.Fatalf("a tool with its own limit: %+v (error %+v)", w, w.Error)
	}
}

// A task holds its arguments and answers for as long as it is unfinished, so their size is
// bounded: a larger call runs blocking, and a larger answer is refused.
func TestTaskMaxInputBytes(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxInputBytes: 256}, false)
	big := strings.Repeat("a", 400)
	env := f.callCtx(t, context.Background(), "tools/call", map[string]interface{}{
		"_meta": taskCaps(), "name": "huge", "arguments": map[string]interface{}{"pad": big},
	})
	if got := resultText(t, env); !strings.HasPrefix(got, "xxxx") {
		t.Fatalf("a call with oversized arguments must run blocking: %.60q", got)
	}
	id := f.start(t, "asker").TaskID
	f.waitStatus(t, id)
	update := func(note string) rpcResponseEnvelope {
		return f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{"_meta": taskCaps(), "taskId": id,
			"inputResponses": map[string]interface{}{"ok": map[string]interface{}{"action": "accept", "content": map[string]interface{}{"note": note}}}})
	}
	if env := update(big); env.Error == nil || env.Error.Code != transport.InvalidParams {
		t.Fatalf("an oversized answer: error %+v, result %s", env.Error, env.Result)
	}
	if w := asTask(t, f.get(t, context.Background(), id)); w.Status != TaskStatusInputRequired || w.InputRequests["ok"] == nil {
		t.Fatalf("a refused answer must leave the question open: %+v", w)
	}
	if env := update("fine"); env.Error != nil {
		t.Fatalf("a small answer: %+v", env.Error)
	}
	if w := f.waitStatus(t, id); w.Status != TaskStatusCompleted {
		t.Fatalf("after the answer: %+v", w)
	}
}

// Unregister must also stop a call that is still inside its PromoteAfter window from becoming
// a task afterwards.
func TestUnregisterRefusesLaterPromotion(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	entered, fate := make(chan struct{}), make(chan error, 1)
	f.reg.Register(Tool{Name: "window", InputSchema: auditObj, Task: &TaskOptions{PromoteAfter: 80 * time.Millisecond}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			close(entered)
			select {
			case <-ctx.Done():
				fate <- ctx.Err()
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				fate <- nil
				return textResult("ran to the end"), nil
			}
		})
	got := make(chan rpcResponseEnvelope, 1)
	go func() { got <- f.tool(t, "window", taskCaps()) }()
	<-entered
	if !f.reg.Unregister("window") {
		t.Fatal("Unregister found nothing")
	}
	select {
	case env := <-got:
		if env.Error == nil || env.Error.Code != transport.InvalidParams {
			t.Fatalf("want -32602 Unknown tool, got error %+v, result %s", env.Error, env.Result)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the call never returned")
	}
	if err := <-fate; !errors.Is(err, context.Canceled) {
		t.Errorf("the tool's context: %v", err)
	}
}

// An MRTR retry that is promoted to a task arrived with answers of its own. A plain NeedInput
// tool is re-run with every answer so far, and that must include those.
func TestPromotedRetryKeepsItsAnswers(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	f.reg.Register(Tool{Name: "twostep", InputSchema: auditObj, Task: &TaskOptions{PromoteAfter: 150 * time.Millisecond}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			a, okA := req.ElicitResponse("a")
			if !okA {
				return req.NeedInput(InputRequests{"a": auditAsk("a?")})
			}
			b, okB := req.ElicitResponse("b")
			if !okB {
				time.Sleep(450 * time.Millisecond) // long enough to be promoted
				return req.NeedInput(InputRequests{"b": auditAsk("b?")})
			}
			return textResult(a.Action + "+" + b.Action), nil
		})
	state := askState(t, f.tool(t, "twostep", taskCaps()))
	h := asTask(t, f.callCtx(t, context.Background(), "tools/call", map[string]interface{}{
		"_meta": taskCaps(), "name": "twostep", "arguments": map[string]interface{}{},
		"inputResponses": map[string]interface{}{"a": map[string]interface{}{"action": "accept"}}, "requestState": state,
	}))
	if h.ResultType != ResultTypeTask {
		t.Fatalf("the retry should have been promoted: %+v", h)
	}
	if w := f.waitStatus(t, h.TaskID); w.Status != TaskStatusInputRequired || w.InputRequests["b"] == nil {
		t.Fatalf("want input_required for b, got %+v", w)
	}
	f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{
		"_meta": taskCaps(), "taskId": h.TaskID, "inputResponses": map[string]interface{}{"b": map[string]interface{}{"action": "decline"}},
	})
	if w := f.waitStatus(t, h.TaskID); w.Status != TaskStatusCompleted || w.Result.Content[0].Text != "accept+decline" {
		t.Fatalf("the re-run lost the answer the retry arrived with: %+v (asked again: %v)", w, w.InputRequests)
	}
}

// Expiry must not wait for task traffic: on an idle server a finished result would otherwise
// stay in the store past Retention, and a task waiting for input past InputTimeout.
func TestTaskSweepRunsOnAnIdleServer(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{Retention: 30 * time.Millisecond, InputTimeout: 30 * time.Millisecond}, false)
	m := f.srv.tasks
	m.mu.Lock()
	m.sweepEvery = 10 * time.Millisecond
	m.mu.Unlock()
	// start returns once the record is stored, so there is something to expire from here on.
	// (No polling: a poll after a 30ms Retention could find the task already gone.)
	f.start(t, "iserr")
	f.start(t, "asker")
	store := m.store.(*memoryTaskStore)
	left := func() (records, active int) {
		store.mu.Lock()
		records = len(store.records)
		store.mu.Unlock()
		m.mu.Lock()
		active = len(m.active)
		m.mu.Unlock()
		return
	}
	// No request from here on: only the manager's own timer can do this.
	deadline := time.Now().Add(3 * time.Second)
	for {
		records, active := left()
		if records == 0 && active == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("an idle server still holds %d stored records and %d unfinished tasks", records, active)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// One sweep must remove every expired record. (bbolt asks callers to reposition a cursor after
// a mutation; this pins down that no expired record is skipped.)
func TestBoltSweepRemovesEveryExpiredRecord(t *testing.T) {
	store, err := openBoltTaskStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	now := time.Now()
	const expired, live = 700, 9
	for i := 0; i < expired+live; i++ {
		rec := &taskRecord{ID: newTaskID(), Status: TaskStatusCompleted, CreatedAt: now, UpdatedAt: now,
			ExpiresAt: now.Add(-time.Minute), Result: json.RawMessage(`{"content":[]}`)}
		if i >= expired {
			rec.ExpiresAt = now.Add(time.Hour)
		}
		if err := store.put(rec); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 300; i++ {
		if _, err := store.consume(newNonce(), now.Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.sweep(now); err != nil {
		t.Fatal(err)
	}
	refs, err := store.finishedRefs()
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != live {
		t.Errorf("after one sweep %d records remain, want %d", len(refs), live)
	}
	var remainingNonces int
	if err := store.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(boltNoncesBucket).ForEach(func(k, v []byte) error {
			remainingNonces++
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if remainingNonces != 0 {
		t.Errorf("after one sweep %d expired nonces remain, want 0", remainingNonces)
	}
}

// panickingStore panics on put once told to, standing in for any fault in the code that
// records an outcome.
type panickingStore struct {
	taskStore
	armed atomic.Bool
}

func (s *panickingStore) put(rec *taskRecord) error {
	if s.armed.Load() {
		panic("store exploded")
	}
	return s.taskStore.put(rec)
}

// A panic while an outcome is being recorded (after the tool returned, outside its recover) must
// not exit the process, and must not leave the task reading "working".
func TestPanicWhileRecordingAnOutcomeIsContained(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	ps := &panickingStore{taskStore: f.srv.tasks.store}
	f.srv.tasks.store = ps
	id := f.start(t, "slow").TaskID
	ps.armed.Store(true)
	close(f.release)
	if err := <-f.sawCtx; err != nil {
		t.Fatalf("slow: %v", err)
	}
	w := f.waitStatus(t, id)
	ps.armed.Store(false) // let the fixture close cleanly
	if w.Status != TaskStatusFailed || w.Error == nil {
		t.Fatalf("after a panic while recording, want a definite failure, got %+v (error %+v)", w, w.Error)
	}
	if got := resultText(t, f.tool(t, "fast", taskCaps())); got != "fast done" {
		t.Errorf("the server after the panic: %q", got)
	}
}

// A call whose client is already gone must never become a task: nobody holds its id. The
// PromoteAfter timer and the request's cancellation can be ready together, and the timer
// winning that race used to promote it.
func TestCallOfADepartedClientIsNeverPromoted(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxPerCaller: 10000, MaxActive: 10000}, false)
	f.reg.Register(Tool{Name: "waits", InputSchema: auditObj, Task: &TaskOptions{PromoteAfter: time.Nanosecond}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 300; i++ {
		env := f.callCtx(t, gone, "tools/call", map[string]interface{}{"_meta": taskCaps(), "name": "waits", "arguments": map[string]interface{}{}})
		if env.Error == nil {
			t.Fatalf("call %d of a departed client was answered with %s", i, env.Result)
		}
	}
	m := f.srv.tasks
	m.mu.Lock()
	active := len(m.active)
	m.mu.Unlock()
	if active != 0 {
		t.Errorf("%d tasks were created for clients that had gone", active)
	}
}

// The bbolt store drops expired nonces as it records new ones: MRTR hooks are used without
// Tasks too, so no task traffic is sure to come by and sweep them.
func TestBoltConsumeDropsExpiredNonces(t *testing.T) {
	store, err := openBoltTaskStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	consume := func(nonce string, expiry time.Time) bool {
		t.Helper()
		store.nonceSweep.Store(0) // make the next consume sweep
		fresh, err := store.consume(nonce, expiry)
		if err != nil {
			t.Fatal(err)
		}
		return fresh
	}
	now := time.Now()
	if !consume("old", now.Add(-time.Minute)) || !consume("live", now.Add(time.Hour)) {
		t.Fatal("first use of a nonce")
	}
	if !consume("other", now.Add(time.Hour)) {
		t.Fatal("first use of a nonce")
	}
	if consume("live", now.Add(time.Hour)) {
		t.Error("a nonce that has not expired was dropped: it could be replayed")
	}
	if !consume("old", now.Add(-time.Minute)) {
		t.Error("an expired nonce was still stored after later consumes")
	}
}

// A result that cannot be encoded must be answered with an error. The router used to drop the
// marshal error and write nothing at all, which leaves a client on stdio waiting for ever.
func TestUnencodableResultIsAnInternalError(t *testing.T) {
	reg := NewToolRegistry()
	reg.Register(Tool{Name: "nan", InputSchema: auditObj},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{StructuredContent: map[string]float64{"ratio": math.NaN()}}, nil
		})
	srv := NewServer(reg, NewResourceRegistry(), nil)
	w := transport.NewBufferedResponseWriter()
	srv.HandleMessage(context.Background(), buildRequest(t, 7, "tools/call", map[string]interface{}{
		"_meta": noCaps(), "name": "nan", "arguments": map[string]interface{}{},
	}), w)
	if w.Message() == nil {
		t.Fatal("no response was written at all")
	}
	env := decodeEnv(t, w.Message())
	if string(env.ID) != "7" || env.Error == nil || env.Error.Code != transport.InternalError {
		t.Fatalf("want -32603 for id 7, got id %s error %+v result %s", env.ID, env.Error, env.Result)
	}
}
