package mcp

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/spirilis/generic-go-mcp/transport"
)

// taskRecord is everything the server keeps about one task. It is what a store persists: a
// task waiting for input carries its continuation (hook, state, arguments) so it can resume
// after a restart; a finished one carries its result or error until it expires.
type taskRecord struct {
	ID             string              `json:"id"`
	Principal      string              `json:"principal"`
	Tool           string              `json:"tool"`
	Arguments      json.RawMessage     `json:"arguments,omitempty"`
	Status         string              `json:"status"`
	StatusMessage  string              `json:"statusMessage,omitempty"`
	CreatedAt      time.Time           `json:"createdAt"`
	UpdatedAt      time.Time           `json:"updatedAt"`
	ExpiresAt      time.Time           `json:"expiresAt"` // terminal: when it is dropped; input_required: input deadline
	PollIntervalMs int64               `json:"pollIntervalMs"`
	InputRequests  InputRequests       `json:"inputRequests,omitempty"` // outstanding (unanswered) only
	Continuation   string              `json:"continuation,omitempty"`
	State          json.RawMessage     `json:"state,omitempty"`
	AskedKeys      []string            `json:"askedKeys,omitempty"` // every key ever asked: keys are unique for life
	Answers        InputResponses      `json:"answers,omitempty"`   // all answers so far (a re-run without a hook sees them all)
	Pending        InputResponses      `json:"pending,omitempty"`   // answers to the current ask, until it is complete
	Result         json.RawMessage     `json:"result,omitempty"`
	Error          *transport.RPCError `json:"error,omitempty"`
}

func (r *taskRecord) terminal() bool {
	switch r.Status {
	case TaskStatusCompleted, TaskStatusFailed, TaskStatusCancelled:
		return true
	}
	return false
}

// clone copies rec deeply enough that the copy shares nothing the manager mutates in place:
// its maps (answers arrive one key at a time) and its asked-keys list.
func (r *taskRecord) clone() *taskRecord {
	c := *r
	c.InputRequests = copyRawMap(r.InputRequests)
	c.Answers = InputResponses(copyRawMap(r.Answers))
	c.Pending = InputResponses(copyRawMap(r.Pending))
	c.AskedKeys = append([]string(nil), r.AskedKeys...)
	return &c
}

func copyRawMap[M ~map[string]json.RawMessage](m M) M {
	if m == nil {
		return nil
	}
	out := make(M, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// taskStore keeps task records. The manager holds the live view of unfinished tasks in
// memory; the store is where a record goes at every transition, and where finished tasks
// live until they expire.
type taskStore interface {
	get(id string) (*taskRecord, bool, error)
	put(rec *taskRecord) error
	// unfinished returns every non-terminal record, for the restart pass at open.
	unfinished() ([]*taskRecord, error)
	// finishedRefs indexes the finished records already in the store, at open. From then on
	// the manager's index names what to delete: the store is never scanned to find it.
	finishedRefs() (map[string]finishedRef, error)
	// deleteAll drops the records with these ids: finished tasks that expired, or that
	// MaxFinishedBytes evicted early. An id that is not there is not an error.
	deleteAll(ids []string) error
	nonceStore
	close() error
}

// memoryTaskStore is the default store: nothing reaches disk, and a restart forgets every
// task. Right for stdio servers and for apps whose data must never be written to disk.
type memoryTaskStore struct {
	mu      sync.Mutex
	records map[string]*taskRecord
	*memoryNonces
}

func newMemoryTaskStore() *memoryTaskStore {
	return &memoryTaskStore{records: make(map[string]*taskRecord), memoryNonces: newMemoryNonces()}
}

func (m *memoryTaskStore) get(id string) (*taskRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[id]
	if !ok {
		return nil, false, nil
	}
	return r.clone(), true, nil
}

func (m *memoryTaskStore) put(rec *taskRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[rec.ID] = rec.clone()
	return nil
}

func (m *memoryTaskStore) unfinished() ([]*taskRecord, error) { return nil, nil }

func (m *memoryTaskStore) finishedRefs() (map[string]finishedRef, error) { return nil, nil }

func (m *memoryTaskStore) deleteAll(ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range ids {
		delete(m.records, id)
	}
	return nil
}

func (m *memoryTaskStore) close() error { return nil }

// openTaskStore opens the store TaskConfig.StorePath names: memory when empty.
func openTaskStore(path string) (taskStore, error) {
	if path == "" {
		return newMemoryTaskStore(), nil
	}
	return openBoltTaskStore(path)
}
