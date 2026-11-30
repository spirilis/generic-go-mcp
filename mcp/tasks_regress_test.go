package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// TestTaskPollWhileAnswering: Claude Code polls tasks/get on a timer and answers with
// tasks/update separately, so the two overlap. Rendering must not share the map that answers
// delete from (a concurrent map write is fatal in Go, and recover cannot catch it).
func TestTaskPollWhileAnswering(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	keys := []string{"k0", "k1", "k2", "k3", "k4", "k5", "k6", "k7"}
	f.reg.Register(Tool{Name: "form", InputSchema: json.RawMessage(`{"type":"object"}`), Task: &TaskOptions{}},
		WithHooks(func(ctx context.Context, req *ToolRequest) (Result, error) {
			reqs := InputRequests{}
			for _, k := range keys {
				reqs[k] = NewElicitRequest("form", k+"?", json.RawMessage(`{"type":"object"}`))
			}
			return req.NeedInputThen("done", nil, reqs)
		}, Hooks{"done": func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{Content: []Content{Text("answered")}}, nil
		}}))
	for round := 0; round < 20; round++ {
		id := f.start(t, "form").TaskID
		f.waitStatus(t, id)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for p := 0; p < 4; p++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
						f.get(t, context.Background(), id)
					}
				}
			}()
		}
		for _, k := range keys { // one key per update, as a client answering form by form would
			f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{
				"_meta": taskCaps(), "taskId": id, "inputResponses": map[string]interface{}{k: map[string]interface{}{"action": "accept"}},
			})
		}
		close(stop)
		wg.Wait()
		if w := f.waitStatus(t, id); w.Status != TaskStatusCompleted {
			t.Fatalf("round %d: %+v", round, w)
		}
	}
}

// TestContinuationOverCapRunsBlocking: over the task cap a continuation is handed back to the
// blocking path with its nonce unspent, runs there, and is spent exactly once.
func TestContinuationOverCapRunsBlocking(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxPerCaller: 1}, false)
	f.reg.Register(Tool{Name: "asknow", InputSchema: json.RawMessage(`{"type":"object"}`), Task: &TaskOptions{PromoteAfter: time.Second}},
		WithHooks(func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInputThen("go", nil, InputRequests{"ok": NewElicitRequest("form", "?", json.RawMessage(`{}`))})
		}, Hooks{"go": func(ctx context.Context, req *ToolRequest) (Result, error) {
			return &ToolCallResult{Content: []Content{Text("went")}}, nil
		}}))
	state := askState(t, f.tool(t, "asknow", taskCaps()))
	f.start(t, "stubborn") // takes the caller's only slot
	retry := func() rpcResponseEnvelope {
		return f.callCtx(t, context.Background(), "tools/call", map[string]interface{}{
			"_meta": taskCaps(), "name": "asknow", "arguments": map[string]interface{}{}, "inputResponses": acceptOK(), "requestState": state,
		})
	}
	if got := resultText(t, retry()); got != "went" {
		t.Fatalf("over the cap the hook must run blocking: %q", got)
	}
	if env := retry(); env.Error == nil || !strings.Contains(env.Error.Message, "already used") {
		t.Fatalf("a replay of the continuation: error %+v, result %s", env.Error, env.Result)
	}
}

// TestTaskStoreOverOddFiles: StorePath may name an empty file, another application's bbolt
// file, or something that is not bbolt at all. None of them may panic NewServer.
func TestTaskStoreOverOddFiles(t *testing.T) {
	dir := t.TempDir()

	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	foreignBolt := filepath.Join(dir, "other-app.db")
	db, err := bolt.Open(foreignBolt, 0600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error { _, err := tx.CreateBucket([]byte("theirs")); return err }); err != nil {
		t.Fatal(err)
	}
	db.Close()
	garbage := filepath.Join(dir, "garbage.db")
	if err := os.WriteFile(garbage, []byte(strings.Repeat("not a database ", 1000)), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path    string
		enabled bool
	}{{empty, true}, {foreignBolt, true}, {garbage, false}} {
		t.Run(filepath.Base(tc.path), func(t *testing.T) {
			srv := NewServer(NewToolRegistry(), NewResourceRegistry(), &ServerConfig{Tasks: &TaskConfig{StorePath: tc.path}})
			defer srv.Close(context.Background())
			if got := srv.tasksEnabled(); got != tc.enabled {
				t.Fatalf("tasks enabled = %v, want %v (TasksError: %v)", got, tc.enabled, srv.TasksError())
			}
			if (srv.TasksError() != nil) == tc.enabled {
				t.Errorf("TasksError = %v with tasks enabled = %v", srv.TasksError(), tc.enabled)
			}
		})
	}
}

// TestFinishedTasksAreBounded: the caps bound unfinished tasks only, so finished ones need
// their own bound, or a client calling in a loop grows the store without limit.
func TestFinishedTasksAreBounded(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxFinishedBytes: 3 * (finishedRecordOverhead + 200)}, false)
	var ids []string
	for i := 0; i < 6; i++ {
		id := f.start(t, "iserr").TaskID
		f.waitStatus(t, id)
		ids = append(ids, id)
		time.Sleep(2 * time.Millisecond) // distinct finish times
	}
	if env := f.get(t, context.Background(), ids[0]); env.Error == nil {
		t.Errorf("the oldest finished task survived past MaxFinishedBytes")
	}
	if w := asTask(t, f.get(t, context.Background(), ids[len(ids)-1])); w.Status != TaskStatusCompleted {
		t.Errorf("the newest finished task was dropped: %+v", w)
	}
	f.srv.tasks.mu.Lock()
	n, size := len(f.srv.tasks.finished), f.srv.tasks.finishedSize
	f.srv.tasks.mu.Unlock()
	if size > 3*(finishedRecordOverhead+200) || n >= len(ids) {
		t.Errorf("index holds %d tasks, %d bytes", n, size)
	}
}

// TestTaskAsksAtMost16KeysInAll: Claude Code ignores keys beyond 16 per task, so a task's 17th
// key would wait unanswered until InputTimeout. It fails at once instead.
func TestTaskAsksAtMost16KeysInAll(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	ask := func(prefix string) InputRequests {
		r := InputRequests{}
		for i := 0; i < 10; i++ {
			r[prefix+string(rune('a'+i))] = NewElicitRequest("form", "?", json.RawMessage(`{}`))
		}
		return r
	}
	f.reg.Register(Tool{Name: "chatty", InputSchema: json.RawMessage(`{"type":"object"}`), Task: &TaskOptions{}},
		WithHooks(func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInputThen("more", nil, ask("x"))
		}, Hooks{"more": func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInputThen("done", nil, ask("y")) // 20 keys in all
		}}))
	id := f.start(t, "chatty").TaskID
	f.waitStatus(t, id)
	answers := map[string]interface{}{}
	for k := range ask("x") {
		answers[k] = map[string]interface{}{"action": "accept"}
	}
	f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{"_meta": taskCaps(), "taskId": id, "inputResponses": answers})
	if w := f.waitStatus(t, id); w.Status != TaskStatusFailed {
		t.Fatalf("a task asking 20 keys in all: %+v", w)
	}
}

// TestPromotedContinuation: an MRTR retry is itself a tools/call, so a hook that outlives
// PromoteAfter becomes a task (how a hook waiting on an outside event works).
func TestPromotedContinuation(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	f.reg.Register(Tool{Name: "waiter", InputSchema: json.RawMessage(`{"type":"object"}`), Task: &TaskOptions{PromoteAfter: 30 * time.Millisecond}},
		WithHooks(func(ctx context.Context, req *ToolRequest) (Result, error) {
			return req.NeedInputThen("wait", map[string]string{"for": "sign-in"}, InputRequests{"ok": NewElicitRequest("form", "?", json.RawMessage(`{}`))})
		}, Hooks{"wait": func(ctx context.Context, req *ToolRequest) (Result, error) {
			if !InTask(ctx) {
				return ErrorResultf("not in a task"), nil
			}
			select {
			case <-time.After(150 * time.Millisecond): // the outside event
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			var st map[string]string
			_ = req.BindState(&st)
			return &ToolCallResult{Content: []Content{Text("waited for " + st["for"])}}, nil
		}}))
	state := askState(t, f.tool(t, "waiter", taskCaps()))
	handle := asTask(t, f.callCtx(t, context.Background(), "tools/call", map[string]interface{}{
		"_meta": taskCaps(), "name": "waiter", "arguments": map[string]interface{}{}, "inputResponses": acceptOK(), "requestState": state,
	}))
	if handle.ResultType != ResultTypeTask {
		t.Fatalf("a hook outliving PromoteAfter must become a task, got %+v", handle)
	}
	if w := f.waitStatus(t, handle.TaskID); w.Status != TaskStatusCompleted || w.Result.Content[0].Text != "waited for sign-in" {
		t.Fatalf("promoted continuation: %+v", w)
	}
}

// TestPromoteAfterZeroIsAlwaysATask: 0 promotes at once, however fast the tool is. It used to
// race the tool: one that finished before the handler looked answered inline.
func TestPromoteAfterZeroIsAlwaysATask(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{MaxPerCaller: 1000, MaxActive: 1000}, false)
	for i := 0; i < 200; i++ {
		if w := asTask(t, f.tool(t, "iserr", taskCaps())); w.ResultType != ResultTypeTask {
			t.Fatalf("call %d: an instant tool with PromoteAfter 0 answered inline: %+v", i, w)
		}
	}
}
