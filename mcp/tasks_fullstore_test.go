package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"
)

// fullStore refuses every write, as a store on a full volume does: new results cannot be saved
// (they wait in the manager's unsaved map) and old ones cannot be deleted.
type fullStore struct{ *memoryTaskStore }

var errFull = errors.New("no space left on device")

func (fullStore) put(*taskRecord) error    { return errFull }
func (fullStore) deleteAll([]string) error { return errFull }

// addUnsaved records a finished task the store refused, as finishLocked does.
func addUnsaved(m *taskManager, id string, at, expires time.Time) {
	m.unsaved[id] = &taskRecord{ID: id, Status: TaskStatusCompleted, Result: json.RawMessage(`{}`), ExpiresAt: expires}
	m.finished[id] = finishedRef{at: at, expires: expires, size: finishedRecordOverhead}
	m.finishedSize += finishedRecordOverhead
}

// MaxFinishedBytes bounds memory even when the store cannot delete: that is when results pile
// up in memory, because the store is refusing them too.
func TestTrimBoundsMemoryWhenStoreIsFull(t *testing.T) {
	srv := NewServer(NewToolRegistry(), NewResourceRegistry(), nil)
	m := newTaskManager(srv, TaskConfig{MaxFinishedBytes: 3 * finishedRecordOverhead}, fullStore{newMemoryTaskStore()})
	defer func() { _ = m.close(context.Background()) }()
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 0; i < 10; i++ {
		id := fmt.Sprintf("t%02d", i)
		addUnsaved(m, id, now.Add(time.Duration(i)*time.Millisecond), now.Add(time.Hour))
		m.trimFinishedLocked(id)
	}
	if m.finishedSize > 3*finishedRecordOverhead || len(m.unsaved) > 3 || len(m.finished) > 3 {
		t.Fatalf("store full: %d bytes, %d finished, %d unsaved results held in memory; want at most 3",
			m.finishedSize, len(m.finished), len(m.unsaved))
	}
	if _, ok := m.unsaved["t09"]; !ok {
		t.Error("the newest result was dropped")
	}
}

// Expired results leave memory even when the store cannot delete them.
func TestSweepReleasesMemoryWhenStoreIsFull(t *testing.T) {
	srv := NewServer(NewToolRegistry(), NewResourceRegistry(), nil)
	m := newTaskManager(srv, TaskConfig{}, fullStore{newMemoryTaskStore()})
	defer func() { _ = m.close(context.Background()) }()
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 0; i < 5; i++ {
		addUnsaved(m, fmt.Sprintf("t%02d", i), now.Add(-2*time.Hour), now.Add(-time.Hour))
	}
	m.sweepLocked(now)
	if len(m.finished) != 0 || len(m.unsaved) != 0 || m.finishedSize != 0 {
		t.Fatalf("after sweep with a full store: %d finished, %d unsaved, %d bytes; want none",
			len(m.finished), len(m.unsaved), m.finishedSize)
	}
}
