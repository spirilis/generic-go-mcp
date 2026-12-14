package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spirilis/generic-go-mcp/transport"
)

// A run that passes MaxRunTime before PromoteAfter must not become a task: its deadline watch
// already fired while the run was not yet a task, so nothing would ever fail it, and the
// client would poll "working" until the tool returned.
func TestTaskOvertimeBeforePromotionIsNotPromoted(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	f.reg.Register(Tool{Name: "overtime", InputSchema: keysObj,
		Task: &TaskOptions{PromoteAfter: 300 * time.Millisecond, MaxRunTime: 20 * time.Millisecond}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			<-block // ignores its context on purpose
			return textResult("late"), nil
		})
	env := f.tool(t, "overtime", taskCaps())
	if env.Error == nil {
		w := asTask(t, env)
		if w.TaskID != "" {
			time.Sleep(50 * time.Millisecond)
			t.Fatalf("an overtime run became a task, which now reads %q", asTask(t, f.get(t, context.Background(), w.TaskID)).Status)
		}
		t.Fatalf("want the overtime failure, got %s", env.Result)
	}
	if env.Error.Code != transport.InternalError || !strings.Contains(env.Error.Message, "ran longer than this server allows") {
		t.Fatalf("want -32603 with the overtime message, got %+v", env.Error)
	}
	f.srv.tasks.mu.Lock()
	active := len(f.srv.tasks.active)
	f.srv.tasks.mu.Unlock()
	if active != 0 {
		t.Errorf("%d active tasks after an overtime inline run", active)
	}
}

// A tool that honours its context and returns at MaxRunTime, still inline, gets the same
// overtime message a task would, not a bare "context deadline exceeded".
func TestTaskOvertimeInlineHonouringToolGetsOvertimeMessage(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{}, false)
	f.reg.Register(Tool{Name: "polite", InputSchema: keysObj,
		Task: &TaskOptions{PromoteAfter: 300 * time.Millisecond, MaxRunTime: 20 * time.Millisecond}},
		func(ctx context.Context, req *ToolRequest) (Result, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
	env := f.tool(t, "polite", taskCaps())
	if env.Error == nil || !strings.Contains(env.Error.Message, "ran longer than this server allows") {
		t.Fatalf("want the overtime message, got error=%+v result=%s", env.Error, env.Result)
	}
}

// An input_required task whose InputTimeout passed while the server was down is cancelled at
// restore, not resumed waiting.
func TestTaskRestoreCancelsExpiredInputRequired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.db")
	f1 := newTaskFixture(t, &TaskConfig{StorePath: path, InputTimeout: 30 * time.Millisecond}, false)
	id := f1.start(t, "asker").TaskID
	if w := f1.waitStatus(t, id); w.Status != TaskStatusInputRequired {
		t.Fatalf("status %q", w.Status)
	}
	if err := f1.srv.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)

	f2 := newTaskFixture(t, &TaskConfig{StorePath: path}, false)
	w := asTask(t, f2.get(t, context.Background(), id))
	if w.Status != TaskStatusCancelled || !strings.Contains(w.StatusMessage, "No answer") {
		t.Fatalf("restored expired task: %+v", w)
	}
	f2.srv.tasks.mu.Lock()
	waiting := f2.srv.tasks.waitingTotal
	f2.srv.tasks.mu.Unlock()
	if waiting != 0 {
		t.Errorf("an expired task still holds a waiting slot (%d)", waiting)
	}
}

// tasks/update on a task past its InputTimeout (not yet swept) cancels it instead of resuming.
func TestTaskUpdateAfterInputTimeoutDoesNotResume(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{InputTimeout: 20 * time.Millisecond}, false)
	id := f.start(t, "asker").TaskID
	if w := f.waitStatus(t, id); w.Status != TaskStatusInputRequired {
		t.Fatalf("status %q", w.Status)
	}
	time.Sleep(40 * time.Millisecond) // the sweep runs every 30s: this task is expired, not swept
	upd := f.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{
		"_meta": taskCaps(), "taskId": id, "inputResponses": acceptOK(),
	})
	if upd.Error != nil {
		t.Fatalf("tasks/update: %+v", upd.Error)
	}
	w := f.waitStatus(t, id)
	if w.Status != TaskStatusCancelled {
		t.Fatalf("an expired task resumed: %+v (result %+v)", w, w.Result)
	}
	if f.hookMeta.Load() != nil {
		t.Error("the hook ran for an expired task")
	}
}

// tasks/get on a task past its InputTimeout (not yet swept) cancels it immediately instead of
// still advertising input_required and prompting the user for an answer that will be rejected.
func TestTaskGetAfterInputTimeoutReturnsCancelled(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{InputTimeout: 20 * time.Millisecond}, false)
	id := f.start(t, "asker").TaskID
	if w := f.waitStatus(t, id); w.Status != TaskStatusInputRequired {
		t.Fatalf("status %q", w.Status)
	}
	time.Sleep(40 * time.Millisecond) // expired, before the 30s sweep timer fires
	w := asTask(t, f.get(t, context.Background(), id))
	if w.Status != TaskStatusCancelled {
		t.Fatalf("tasks/get after InputTimeout returned %q, want cancelled", w.Status)
	}
}

// countingStore counts deleteAll calls.
type countingStore struct {
	*memoryTaskStore
	mu    sync.Mutex
	calls [][]string
}

func (c *countingStore) deleteAll(ids []string) error {
	c.mu.Lock()
	c.calls = append(c.calls, append([]string(nil), ids...))
	c.mu.Unlock()
	return c.memoryTaskStore.deleteAll(ids)
}

// Trimming to MaxFinishedBytes deletes every dropped record in one store call.
func TestTrimFinishedDeletesInOneCall(t *testing.T) {
	srv := NewServer(NewToolRegistry(), NewResourceRegistry(), nil)
	store := &countingStore{memoryTaskStore: newMemoryTaskStore()}
	m := newTaskManager(srv, TaskConfig{MaxFinishedBytes: 3 * finishedRecordOverhead}, store)
	defer func() { _ = m.close(context.Background()) }()
	now := time.Now()
	m.mu.Lock()
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("t%02d", i)
		_ = store.put(&taskRecord{ID: id, Status: TaskStatusCompleted, Result: json.RawMessage(`{}`)})
		m.finished[id] = finishedRef{at: now.Add(time.Duration(i) * time.Millisecond), expires: now.Add(time.Hour), size: finishedRecordOverhead}
		m.finishedSize += finishedRecordOverhead
	}
	m.trimFinishedLocked("t09")
	left := len(m.finished)
	_, keptNewest := m.finished["t09"]
	m.mu.Unlock()

	if left != 3 || !keptNewest {
		t.Fatalf("%d finished left (newest kept: %v), want the 3 newest", left, keptNewest)
	}
	for _, id := range []string{"t07", "t08", "t09"} {
		if _, ok, _ := store.get(id); !ok {
			t.Errorf("%s was deleted", id)
		}
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.calls) != 1 || len(store.calls[0]) != 7 {
		t.Fatalf("deleteAll calls: %v, want one call with the 7 oldest", store.calls)
	}
}
