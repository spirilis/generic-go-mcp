package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestBoltTaskStoreSurvivesRestart: with StorePath, a finished task stays answerable, a task
// waiting for input resumes through its hook, a task that was running reads failed (never
// "unknown"), and MRTR continuations keep both their signing key and their single use.
func TestBoltTaskStoreSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.db")
	cfg := &TaskConfig{StorePath: path}

	f1 := newTaskFixture(t, cfg, false)
	if f1.srv.tasks == nil {
		t.Fatal("tasks disabled: the bolt store did not open")
	}
	finished := f1.start(t, "iserr").TaskID
	f1.waitStatus(t, finished)
	waiting := f1.start(t, "asker").TaskID
	f1.waitStatus(t, waiting)
	running := f1.start(t, "slow").TaskID
	// On disk, a running task is a marker without its arguments; a waiting one is whole.
	if rec, ok, _ := f1.srv.tasks.store.get(running); !ok || rec.Arguments != nil {
		t.Errorf("running task on disk: ok=%v arguments=%s", ok, rec.Arguments)
	}
	if rec, ok, _ := f1.srv.tasks.store.get(waiting); !ok || rec.Arguments == nil || rec.Continuation != "confirm" {
		t.Errorf("waiting task on disk must keep what it resumes with: %+v", rec)
	}

	// Two MRTR continuations from a client without Tasks: one used before the restart, one after.
	used := askState(t, f1.tool(t, "asker", elicitCaps()))
	retry := func(f *taskFixture, state string) rpcResponseEnvelope {
		return f.callCtx(t, context.Background(), "tools/call", map[string]interface{}{
			"_meta": elicitCaps(), "name": "asker", "arguments": map[string]interface{}{},
			"inputResponses": acceptOK(), "requestState": state,
		})
	}
	if got := resultText(t, retry(f1, used)); got != "drop table:accept" {
		t.Fatalf("continuation before restart: %q", got)
	}
	pending := askState(t, f1.tool(t, "asker", elicitCaps()))

	// A crash: the store closes under a running task, with no Close pass to mark it.
	if err := f1.srv.tasks.store.close(); err != nil {
		t.Fatal(err)
	}

	f2 := newTaskFixture(t, cfg, false)
	if f2.srv.tasks == nil {
		t.Fatal("tasks disabled after restart")
	}
	if _, err := os.Stat(path + ".compact"); !os.IsNotExist(err) {
		t.Errorf("compaction left its copy behind: %v", err)
	}

	if w := asTask(t, f2.get(t, context.Background(), finished)); w.Status != TaskStatusCompleted || w.Result == nil || !w.Result.IsError {
		t.Errorf("finished task after restart: %+v", w)
	}
	// Claude Code hands error.message to the model, so the actionable sentence must be there.
	if w := asTask(t, f2.get(t, context.Background(), running)); w.Status != TaskStatusFailed || w.Error == nil || !strings.Contains(w.Error.Message, "call the tool again") {
		t.Errorf("task that was running at the crash: %+v (error %+v)", w, w.Error)
	}
	w := asTask(t, f2.get(t, context.Background(), waiting))
	if w.Status != TaskStatusInputRequired || w.InputRequests["ok"] == nil {
		t.Fatalf("waiting task after restart: %+v", w)
	}
	f2.callCtx(t, context.Background(), "tasks/update", map[string]interface{}{"_meta": taskCaps(), "taskId": waiting, "inputResponses": acceptOK()})
	if w := f2.waitStatus(t, waiting); w.Status != TaskStatusCompleted || w.Result.Content[0].Text != "drop table:accept" {
		t.Errorf("resumed after restart: %+v", w)
	}
	if n := atomic.LoadInt32(&f2.firstRun); n != 0 {
		t.Errorf("the first phase ran %d times after restart; the hook must resume it", n)
	}

	if got := resultText(t, retry(f2, pending)); got != "drop table:accept" {
		t.Errorf("continuation issued before the restart, used after: %q", got)
	}
	if env := retry(f2, used); env.Error == nil || !strings.Contains(env.Error.Message, "already used") {
		t.Errorf("replay across a restart: %+v %s", env.Error, env.Result)
	}
}

func TestUnopenableTaskStoreFallsBackToBlocking(t *testing.T) {
	f := newTaskFixture(t, &TaskConfig{StorePath: filepath.Join(t.TempDir(), "missing-dir", "tasks.db")}, false)
	if f.srv.tasks != nil {
		t.Fatal("tasks enabled over a store that cannot open")
	}
	if raw, present := discoverCapabilities(t, f.srv)["extensions"]; present {
		t.Errorf("extension declared without a store: %s", raw)
	}
	close(f.release)
	if got := resultText(t, f.tool(t, "slow", taskCaps())); got != "slow done" {
		t.Errorf("task tool without a store: %q", got)
	}
}

func TestBoltStoreSweepsExpired(t *testing.T) {
	store, err := openBoltTaskStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	m := newTaskManager(nil, TaskConfig{}, store)
	rec := &taskRecord{ID: "t1", Principal: "p", Status: TaskStatusCompleted, Result: json.RawMessage(`{}`)}
	rec.ExpiresAt = rec.CreatedAt // long past
	if err := store.put(rec); err != nil {
		t.Fatal(err)
	}
	// The manager sweeps from its own index, which it builds from the store at open.
	if err := m.restore(); err != nil {
		t.Fatal(err)
	}
	defer m.close(context.Background())
	m.mu.Lock()
	m.sweepLocked(rec.CreatedAt.AddDate(1, 0, 0))
	m.mu.Unlock()
	if _, ok, _ := store.get("t1"); ok {
		t.Error("expired record survived the sweep")
	}
	if fresh, _ := store.consume("n1", rec.CreatedAt); !fresh {
		t.Error("first use of a nonce")
	}
	if fresh, _ := store.consume("n1", rec.CreatedAt); fresh {
		t.Error("second use of a nonce")
	}
}
