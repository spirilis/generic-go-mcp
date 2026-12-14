package mcp

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"sync"
	"time"

	"github.com/spirilis/generic-go-mcp/logging"
	"github.com/spirilis/generic-go-mcp/transport"
)

// TasksExtensionID identifies the MCP Tasks extension (SEP-2663, 2026-07-28). A client
// declares it in a request's clientCapabilities.extensions; a server declares it in
// server/discover. Its settings object is empty in both directions.
const TasksExtensionID = "io.modelcontextprotocol/tasks"

// Task statuses. working and input_required are live; the other three are terminal.
const (
	TaskStatusWorking       = "working"
	TaskStatusInputRequired = "input_required"
	TaskStatusCompleted     = "completed"
	TaskStatusFailed        = "failed"
	TaskStatusCancelled     = "cancelled"
)

// Defaults for TaskConfig's zero fields.
const (
	defaultTaskRetention    = time.Hour
	defaultTaskInputTimeout = 24 * time.Hour
	defaultTaskPollInterval = 5 * time.Second
	defaultTaskMaxPerCaller = 16
	defaultTaskMaxActive    = 256
	defaultTaskMaxResult    = 4 << 20
	defaultTaskMaxFinished  = 64 << 20
	defaultTaskMaxRunTime   = time.Hour
	defaultTaskMaxInput     = 1 << 20
	taskSweepEvery          = 30 * time.Second
	// finishedRecordOverhead is what a finished record costs beyond its result, for
	// MaxFinishedBytes: ids, timestamps, status, and the store's own bookkeeping.
	finishedRecordOverhead = 512
)

// taskFailure is the error of a task the library itself ended. Claude Code hands a failed
// task's error.message to the model (statusMessage only when there is none), so the sentence
// the model should act on goes here, not "Internal error".
func taskFailure(msg string) *transport.RPCError {
	return &transport.RPCError{Code: transport.InternalError, Message: msg}
}

const (
	msgRestarted = "The server restarted before the task finished; call the tool again."
	msgShutDown  = "The server shut down before the task finished; call the tool again."
	msgLost      = "The server lost this task's outcome; call the tool again."
	msgToolGone  = "The tool was removed from the server."
)

// shortTaskID is how logs name a task: a task id is a bearer token, so never the whole of it.
func shortTaskID(id string) string {
	if len(id) > 8 {
		return id[:8] + "…"
	}
	return id
}

// finishedRef is the manager's index entry for one finished task in the store.
type finishedRef struct {
	at, expires time.Time
	size        int
}

// isNilResult reports whether res is nil, or a nil pointer inside the interface. A tool that
// ends with `var r *ToolCallResult; return r, nil` passes a plain nil check and then panics at
// the first method call on it.
func isNilResult(res Result) bool {
	if res == nil {
		return true
	}
	v := reflect.ValueOf(res)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// rawMapBytes is the size of an InputRequests or InputResponses map, for MaxInputBytes.
func rawMapBytes[M ~map[string]json.RawMessage](m M) int {
	n := 0
	for k, v := range m {
		n += len(k) + len(v)
	}
	return n
}

// TaskConfig turns on the io.modelcontextprotocol/tasks extension (ServerConfig.Tasks). With
// it, a tools/call for a tool whose definition sets Task, from a request that declares the
// extension, may answer with a task handle and keep running; the client polls tasks/get.
//
// Tasks never replace the blocking call: a request that does not declare the extension (most
// clients today, and every legacy client through compat) runs the same tool exactly as before.
// Zero fields take the defaults shown.
type TaskConfig struct {
	// StorePath is a bbolt file of the library's own, never shared with an application's or
	// the OAuth store's file. Finished tasks, and tasks waiting for input, survive a restart
	// there. "" keeps everything in memory: nothing reaches disk, and a restart forgets every
	// task. Either way, run one replica: task state lives in this process.
	StorePath string
	// Retention is how long a finished task stays answerable to tasks/get (default 1h; Claude
	// Code asks for at least an hour, because a user may close a session and resume later).
	// Its record is deleted from the store within 30 seconds of that, whether or not any
	// request arrives. (bbolt reuses the freed pages; it does not scrub them.)
	Retention time.Duration
	// InputTimeout is how long a task waits in input_required before it is cancelled
	// (default 24h). Until then it holds one of its caller's MaxPerCaller slots.
	InputTimeout time.Duration
	// PollInterval is the pollIntervalMs suggested to clients (default 5s), unless the tool's
	// TaskOptions says otherwise.
	PollInterval time.Duration
	// MaxRunTime bounds one run of a task's tool: the first call, and each resumption after
	// an answer (default 1h; TaskOptions.MaxRunTime overrides it per tool). A task's context
	// outlives its request, so nothing else would ever stop a tool stuck on an upstream call:
	// clients do not reliably cancel the tasks they abandon. At the limit the context ends
	// with context.DeadlineExceeded and the task fails with a message saying so, whether or
	// not the tool returns.
	MaxRunTime time.Duration
	// MaxPerCaller bounds one principal's unfinished tasks: running goroutines (a cancelled
	// task whose tool ignores its context still counts until it returns) plus tasks waiting
	// for input (default 16). A call over the limit is not refused: it runs blocking, exactly
	// as for a client without Tasks. The caps limit background work, never the tool.
	MaxPerCaller int
	// MaxActive is the same bound across all callers (default 256).
	MaxActive int
	// MaxInputBytes bounds what one unfinished task may hold of its caller's data: the call's
	// arguments plus every answer given so far (default 1 MiB). They stay in memory, and for a
	// task waiting for input in the store, for as long as the task is unfinished. A call whose
	// arguments are larger runs blocking; a tasks/update that would pass the limit is refused
	// with -32602.
	MaxInputBytes int
	// MaxResultBytes bounds a finished task's result, as JSON (default 4 MiB). A larger one
	// fails the task with -32603. It applies only to a call that became a task: one that
	// finishes inline, or runs blocking, returns its result whatever the size. A tool whose
	// output can be large should bound it itself, so it behaves the same either way.
	MaxResultBytes int
	// MaxFinishedBytes bounds what finished tasks may hold in the store together: results plus
	// a fixed overhead per record (default 64 MiB). Past it the oldest finished tasks are
	// dropped before their Retention ends, and their ids answer "Unknown task". The caps above
	// bound only unfinished tasks, so without this a client calling in a loop would grow the
	// store without limit. With the memory store, keep it well under GOMEMLIMIT.
	MaxFinishedBytes int
}

// TaskOptions lets a tool run as a task. Set it on the tool's definition (Tool.Task); it never
// reaches the wire, since 2026-07-28 has no per-tool task declaration.
type TaskOptions struct {
	// PromoteAfter is how long the call runs inline before it becomes a task. A call that
	// finishes sooner answers normally (a cache hit stays instant); one that asks for input
	// sooner answers with an MRTR input_required, as the spec prefers. 0 promotes at once.
	PromoteAfter time.Duration
	// PollInterval overrides TaskConfig.PollInterval for this tool. Use 2s for jobs of
	// seconds, 10–30s for jobs of minutes.
	PollInterval time.Duration
	// MaxRunTime overrides TaskConfig.MaxRunTime for this tool: how long one run may take
	// before its context ends and the task fails.
	MaxRunTime time.Duration
}

// InTask reports whether ctx belongs to a call that runs as a task, or may become one: the
// tool has TaskOptions and the request declared the tasks extension. It is true from the
// tool's first line, before promotion, so a wrapper can replace a deadline meant for blocking
// calls with a longer one. (Replace, not remove: such a context already ends at MaxRunTime,
// and a wrapper should set the bound that suits its tool.) Outside a task it is false: on a
// bare context.Background(), and for a call that runs blocking because a task cap is
// reached.
func InTask(ctx context.Context) bool {
	_, ok := ctx.Value(taskCtxKey{}).(*taskCtx)
	return ok
}

// SetTaskStatus sets the statusMessage a client sees on tasks/get (Claude Code shows it in
// /tasks), for example "Compiling, 40 of 212 files done". Call it from anywhere the call's
// context reaches. Outside a task it does nothing, so a tool can call it unconditionally.
func SetTaskStatus(ctx context.Context, msg string) {
	tc, ok := ctx.Value(taskCtxKey{}).(*taskCtx)
	if !ok {
		return
	}
	tc.mu.Lock()
	tc.msg = msg
	tc.updated = time.Now()
	tc.mu.Unlock()
}

type taskCtxKey struct{}

// taskCtx is a running call's status line, written by SetTaskStatus.
type taskCtx struct {
	mu      sync.Mutex
	msg     string
	updated time.Time
}

func (tc *taskCtx) snapshot() (string, time.Time) {
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.msg, tc.updated
}

// taskRun is one goroutine executing a tool (or a continuation of it). Before promotion its
// outcome is handed back to the waiting tools/call; after, it goes into the task record.
type taskRun struct {
	mu       sync.Mutex
	promoted bool
	finished bool
	result   Result
	err      error
	done     chan struct{}

	ctx    context.Context // the run's own context: detached from its request, with a deadline
	cancel context.CancelFunc
	stop   func() bool // stops the watch for that deadline
	limit  time.Duration
	tool   string
	tc     *taskCtx

	// revoked is set (under taskManager.mu) when the tool is unregistered while this run is
	// still inline: it may finish and answer, but it may no longer become a task.
	revoked bool
}

// taskEntry is an unfinished task: its record, and the run executing it (nil while it waits
// for input).
type taskEntry struct {
	rec *taskRecord
	run *taskRun
}

// taskManager owns every task of one Server. Lock order: taskRun.mu, then taskManager.mu,
// then taskCtx.mu or the tool registry's lock; never the reverse.
type taskManager struct {
	s     *Server
	cfg   TaskConfig
	store taskStore

	mu           sync.Mutex
	active       map[string]*taskEntry // working and input_required
	runs         map[*taskRun]struct{} // every live goroutine, promoted or not
	live         map[string]int        // live goroutines per principal
	waiting      map[string]int        // input_required tasks per principal
	liveTotal    int
	waitingTotal int
	finished     map[string]finishedRef // finished tasks in the store, for MaxFinishedBytes
	finishedSize int
	// unsaved holds finished records the store refused to write (a full volume), so their
	// clients still get an answer. They count in finished like any other.
	unsaved    map[string]*taskRecord
	closed     bool
	sweepTimer *time.Timer // armed only while something can expire
	sweepEvery time.Duration
	wg         sync.WaitGroup
}

func newTaskManager(s *Server, cfg TaskConfig, store taskStore) *taskManager {
	if cfg.Retention <= 0 {
		cfg.Retention = defaultTaskRetention
	}
	if cfg.InputTimeout <= 0 {
		cfg.InputTimeout = defaultTaskInputTimeout
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultTaskPollInterval
	}
	if cfg.MaxPerCaller <= 0 {
		cfg.MaxPerCaller = defaultTaskMaxPerCaller
	}
	if cfg.MaxActive <= 0 {
		cfg.MaxActive = defaultTaskMaxActive
	}
	if cfg.MaxResultBytes <= 0 {
		cfg.MaxResultBytes = defaultTaskMaxResult
	}
	if cfg.MaxFinishedBytes <= 0 {
		cfg.MaxFinishedBytes = defaultTaskMaxFinished
	}
	if cfg.MaxRunTime <= 0 {
		cfg.MaxRunTime = defaultTaskMaxRunTime
	}
	if cfg.MaxInputBytes <= 0 {
		cfg.MaxInputBytes = defaultTaskMaxInput
	}
	return &taskManager{
		s:          s,
		cfg:        cfg,
		store:      store,
		active:     make(map[string]*taskEntry),
		runs:       make(map[*taskRun]struct{}),
		live:       make(map[string]int),
		waiting:    make(map[string]int),
		finished:   make(map[string]finishedRef),
		unsaved:    make(map[string]*taskRecord),
		sweepEvery: taskSweepEvery,
	}
}

// restore is the restart pass over a persistent store: a task that was running when the
// process stopped can never finish, so it fails with a definite answer (a client told
// "unknown" may run the work twice); a task waiting for input resumes waiting.
func (m *taskManager) restore() error {
	recs, err := m.store.unfinished()
	if err != nil {
		return err
	}
	done, err := m.store.finishedRefs()
	if err != nil {
		return err
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, ref := range done {
		m.finished[id] = ref
		m.finishedSize += ref.size
	}
	for _, rec := range recs {
		switch rec.Status {
		case TaskStatusInputRequired:
			m.active[rec.ID] = &taskEntry{rec: rec}
			m.waiting[rec.Principal]++
			m.waitingTotal++
		default:
			m.finishLocked(rec, now, TaskStatusFailed, msgRestarted, taskFailure(msgRestarted))
		}
	}
	// A task whose input deadline passed while the server was down is cancelled now, as the
	// sweep would have, rather than waiting up to a sweep interval for its answer; finished
	// tasks past their Retention go the same way.
	m.sweepLocked(now)
	m.armSweepLocked()
	return nil
}

func newTaskID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (m *taskManager) pollMs(opts *TaskOptions) int64 {
	if opts != nil && opts.PollInterval > 0 {
		return opts.PollInterval.Milliseconds()
	}
	return m.cfg.PollInterval.Milliseconds()
}

func (m *taskManager) runLimit(opts *TaskOptions) time.Duration {
	if opts != nil && opts.MaxRunTime > 0 {
		return opts.MaxRunTime
	}
	return m.cfg.MaxRunTime
}

// newRun makes the run for one call of tool, and its context: the request's values without
// its cancellation (a task outlives its request), a deadline of its own, and the status line
// SetTaskStatus writes. Call watch once the run's entry exists.
func (m *taskManager) newRun(ctx context.Context, tool string, limit time.Duration, promoted bool) *taskRun {
	tc := &taskCtx{}
	tctx, cancel := context.WithTimeout(context.WithValue(context.WithoutCancel(ctx), taskCtxKey{}, tc), limit)
	return &taskRun{promoted: promoted, done: make(chan struct{}), ctx: tctx, cancel: cancel, limit: limit, tool: tool, tc: tc}
}

// watch fails the task when the run's deadline passes, whether or not the tool returns: a
// client polling a tool that ignores its context must still get a definite answer.
func (m *taskManager) watch(entry *taskEntry, run *taskRun) {
	run.stop = context.AfterFunc(run.ctx, func() {
		if errors.Is(run.ctx.Err(), context.DeadlineExceeded) {
			m.expireRun(entry, run)
		}
	})
}

func (m *taskManager) overtimeMsg(run *taskRun) string {
	return fmt.Sprintf("The tool ran longer than this server allows (%s) and was stopped. Call it again, asking for less if you can.", run.limit)
}

// expireRun fails a task whose run passed its deadline. The goroutine keeps its cap slot
// until the tool returns; whatever it returns then is dropped.
func (m *taskManager) expireRun(entry *taskEntry, run *taskRun) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.active[entry.rec.ID]; !ok || cur != entry || entry.run != run {
		return
	}
	msg := m.overtimeMsg(run)
	m.finishLocked(entry.rec, time.Now(), TaskStatusFailed, msg, taskFailure(msg))
}

// start runs a tools/call that may become a task. handled is false when the call should run
// blocking instead, exactly as for a client without Tasks: the manager is closed, a cap is
// reached, or the call carries more than a task may hold. commit, when set, spends the
// continuation the call resumes; it runs only once the call is sure to run here, so a call
// handed back to the blocking path still has its requestState to spend there.
func (m *taskManager) start(ctx context.Context, tool Tool, req *ToolRequest, principal string, allowed func([]string, bool) bool, commit func() *transport.RPCError) (res Result, rerr *transport.RPCError, handled bool) {
	now := time.Now()
	held := len(req.Arguments) + rawMapBytes(req.InputResponses)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, nil, false
	}
	if held > m.cfg.MaxInputBytes {
		m.mu.Unlock()
		logging.Debug("task-capable call runs blocking: it carries more than MaxInputBytes", "tool", tool.Name, "bytes", held)
		return nil, nil, false
	}
	if m.live[principal]+m.waiting[principal] >= m.cfg.MaxPerCaller || m.liveTotal+m.waitingTotal >= m.cfg.MaxActive {
		// Not a refusal: the caps limit background work, and a refused call would lock a
		// caller out of the tool for as long as abandoned tasks hold the slots.
		m.mu.Unlock()
		logging.Info("task cap reached: the call runs blocking", "tool", tool.Name, "principal", principal)
		return nil, nil, false
	}
	if commit != nil {
		if rerr := commit(); rerr != nil {
			m.mu.Unlock()
			return nil, rerr, true
		}
	}
	run := m.newRun(ctx, tool.Name, m.runLimit(tool.Task), false)
	entry := &taskEntry{
		rec: &taskRecord{
			ID: newTaskID(), Principal: principal, Tool: tool.Name, Arguments: req.Arguments,
			Status: TaskStatusWorking, CreatedAt: now, UpdatedAt: now, PollIntervalMs: m.pollMs(tool.Task),
		},
		run: run,
	}
	if req.Continuation == "" && len(req.InputResponses) > 0 {
		// An MRTR retry arrives with answers. A tool that asks again with plain NeedInput is
		// re-run with every answer so far, and these are the first of them.
		entry.rec.Answers = copyRawMap(req.InputResponses)
	}
	m.watch(entry, run)
	m.addRunLocked(run, principal)
	if tool.Task.PromoteAfter <= 0 {
		// Promote before the goroutine starts, so 0 means a task every time, however fast the
		// tool is. (Set without run.mu: nothing else can see run yet.)
		run.promoted = true
		m.active[entry.rec.ID] = entry
		m.putLocked(entry.rec)
		created := m.wireLocked(entry, ResultTypeTask)
		m.mu.Unlock()
		go m.execute(entry, run, req, allowed)
		logging.Info("task started", "task", shortTaskID(entry.rec.ID), "tool", tool.Name, "principal", principal)
		return created, nil, true
	}
	m.mu.Unlock()

	go m.execute(entry, run, req, allowed)

	timer := time.NewTimer(tool.Task.PromoteAfter)
	defer timer.Stop()
	select {
	case <-run.done:
	case <-timer.C:
	case <-ctx.Done():
		// The client went away before the call became a task: nobody can ever collect it.
		run.cancel()
		return nil, internalErr(ctx.Err()), true
	}

	run.mu.Lock()
	if run.finished {
		r, err := run.result, run.err
		run.mu.Unlock()
		if err != nil {
			if errors.Is(run.ctx.Err(), context.DeadlineExceeded) {
				// The same answer the task would have given: the tool ran out of its time.
				return nil, taskFailure(m.overtimeMsg(run)), true
			}
			return nil, m.s.toolCallErr(tool.Name, err), true
		}
		m.s.signInputRequired(r, principal, tool.Name, req.Arguments, req.InputResponses)
		return r, nil, true
	}
	// Still running: promote it, unless nobody could collect the task or use its tool.
	if err := ctx.Err(); err != nil {
		run.mu.Unlock()
		run.cancel()
		return nil, internalErr(err), true
	}
	m.mu.Lock()
	if m.closed || run.revoked {
		revoked := run.revoked
		m.mu.Unlock()
		run.mu.Unlock()
		run.cancel()
		if revoked {
			// Unregister removed the tool while this call was inline. Its tasks were
			// cancelled then; this call must not become one now.
			return nil, invalidParamsErr("Unknown tool: %s", tool.Name), true
		}
		return nil, &transport.RPCError{Code: transport.InternalError, Message: "Server is shutting down"}, true
	}
	if errors.Is(run.ctx.Err(), context.DeadlineExceeded) {
		// MaxRunTime passed before PromoteAfter. The deadline's watch already ran and found no
		// task to fail, so a task made now would read "working" until the tool returned.
		// Checked under m.mu: a deadline passing after this check finds the task active.
		m.mu.Unlock()
		run.mu.Unlock()
		run.cancel()
		return nil, taskFailure(m.overtimeMsg(run)), true
	}
	m.active[entry.rec.ID] = entry
	m.putLocked(entry.rec)
	created := m.wireLocked(entry, ResultTypeTask)
	m.mu.Unlock()
	run.promoted = true
	run.mu.Unlock()
	logging.Info("task started", "task", shortTaskID(entry.rec.ID), "tool", tool.Name, "principal", principal)
	return created, nil, true
}

func (m *taskManager) addRunLocked(run *taskRun, principal string) {
	m.runs[run] = struct{}{}
	m.live[principal]++
	m.liveTotal++
	m.wg.Add(1)
}

// execute runs one tool function (or continuation) and delivers its outcome.
func (m *taskManager) execute(entry *taskEntry, run *taskRun, req *ToolRequest, allowed func([]string, bool) bool) {
	principal := entry.rec.Principal
	defer func() {
		// The tool has returned: end its context, as a request's context ends with its
		// request. Whatever the tool parked on ctx.Done() is released, not leaked per task.
		run.stop()
		run.cancel()
		m.mu.Lock()
		delete(m.runs, run)
		m.live[principal]--
		if m.live[principal] <= 0 {
			delete(m.live, principal)
		}
		m.liveTotal--
		m.mu.Unlock()
		m.wg.Done()
	}()
	defer func() {
		// Nothing after the tool returned may take the process down, or leave the task
		// reading "working": this goroutine has no HTTP server above it to recover.
		if p := recover(); p != nil {
			logging.Error("task outcome could not be recorded", "tool", req.Name, "task", shortTaskID(entry.rec.ID), "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			m.finish(entry, run, taskOutcome{err: fmt.Errorf("tool %q: the outcome could not be recorded", req.Name)})
		}
	}()

	res, err := m.callTool(run.ctx, req, allowed)

	run.mu.Lock()
	if !run.promoted {
		run.result, run.err, run.finished = res, err, true
		close(run.done)
		run.mu.Unlock()
		return
	}
	run.mu.Unlock()
	m.finish(entry, run, m.encode(req.Name, res, err))
}

// callTool runs the tool, turning a panic into an error: a task's goroutine has no HTTP
// server above it to recover, and a panicking tool must not take the process down.
func (m *taskManager) callTool(ctx context.Context, req *ToolRequest, allowed func([]string, bool) bool) (res Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			logging.Error("tool panicked", "tool", req.Name, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			res, err = nil, fmt.Errorf("tool %q panicked", req.Name)
		}
	}()
	res, err = m.s.registry.call(ctx, req, allowed)
	if err == nil && isNilResult(res) {
		res, err = nil, fmt.Errorf("tool %q returned no result", req.Name)
	}
	return res, err
}

// taskOutcome is how a promoted run ended, in the form its record keeps.
type taskOutcome struct {
	err error                // the tool's Go error
	ask *InputRequiredResult // the tool asked for input
	raw json.RawMessage      // the tool's result, encoded
}

// encode turns a promoted run's result into its outcome. It runs before the manager's lock is
// taken (a large result takes a while to marshal), and it recovers: a MarshalJSON that
// panics fails this task, not the process.
func (m *taskManager) encode(name string, res Result, err error) (out taskOutcome) {
	if err != nil {
		return taskOutcome{err: err}
	}
	if ir, ok := res.(*InputRequiredResult); ok {
		return taskOutcome{ask: ir}
	}
	defer func() {
		if p := recover(); p != nil {
			logging.Error("tool result could not be encoded", "tool", name, "panic", fmt.Sprint(p), "stack", string(debug.Stack()))
			out = taskOutcome{err: fmt.Errorf("tool %q returned a result that cannot be encoded", name)}
		}
	}()
	res.setResultType(ResultTypeComplete)
	raw, merr := json.Marshal(res)
	if merr != nil {
		return taskOutcome{err: merr}
	}
	return taskOutcome{raw: raw}
}

// finish records a promoted run's outcome. A run whose task ended meanwhile (cancelled, out
// of time, or the server closed) is no longer active, and its outcome is dropped.
func (m *taskManager) finish(entry *taskEntry, run *taskRun, out taskOutcome) {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.active[entry.rec.ID]; !ok || cur != entry || entry.run != run {
		return
	}
	rec := entry.rec
	if msg, _ := run.tc.snapshot(); msg != "" {
		rec.StatusMessage = msg
	}
	switch {
	case out.err != nil && m.closed:
		m.finishLocked(rec, now, TaskStatusFailed, msgShutDown, taskFailure(msgShutDown))
	case out.err != nil && errors.Is(run.ctx.Err(), context.DeadlineExceeded):
		msg := m.overtimeMsg(run)
		m.finishLocked(rec, now, TaskStatusFailed, msg, taskFailure(msg))
	case out.err != nil:
		m.finishLocked(rec, now, TaskStatusFailed, "The tool failed.", m.s.toolCallErr(rec.Tool, out.err))
	case out.ask != nil:
		m.askLocked(entry, out.ask, now)
	case len(out.raw) > m.cfg.MaxResultBytes:
		msg := fmt.Sprintf("The result was too large to keep (%d bytes; the limit is %d). Ask for less, then call the tool again.",
			len(out.raw), m.cfg.MaxResultBytes)
		m.finishLocked(rec, now, TaskStatusFailed, msg, taskFailure(msg))
	default:
		rec.Result = out.raw
		m.finishLocked(rec, now, TaskStatusCompleted, rec.StatusMessage, nil)
	}
}

// askLocked moves a task to input_required, waiting for the answers to ir.
func (m *taskManager) askLocked(entry *taskEntry, ir *InputRequiredResult, now time.Time) {
	rec := entry.rec
	if problem := m.checkAsk(rec, ir); problem != "" {
		logging.Warn("tool asked for input incorrectly", "tool", rec.Tool, "task", shortTaskID(rec.ID), "problem", problem)
		m.finishLocked(rec, now, TaskStatusFailed, "The tool failed.", internalErr(errors.New(problem)))
		return
	}
	rec.Status = TaskStatusInputRequired
	// A copy: answered keys are deleted from this map, and the tool may reuse its own for
	// every call.
	rec.InputRequests = copyRawMap(ir.InputRequests)
	rec.Continuation, rec.State = ir.Continuation, ir.State
	for k := range ir.InputRequests {
		rec.AskedKeys = append(rec.AskedKeys, k)
	}
	rec.Pending = nil
	rec.UpdatedAt = now
	rec.ExpiresAt = now.Add(m.cfg.InputTimeout)
	entry.run = nil
	m.waiting[rec.Principal]++
	m.waitingTotal++
	m.putLocked(rec)
	m.armSweepLocked()
}

// checkAsk validates an ask made inside a task: keys are unique for the task's lifetime, and a
// task asks at most MaxInputRequests keys in all (Claude Code ignores any beyond 16 per task, so
// a 17th would wait unanswered until InputTimeout; failing at once is the honest answer).
func (m *taskManager) checkAsk(rec *taskRecord, ir *InputRequiredResult) string {
	if len(ir.InputRequests) == 0 || len(ir.InputRequests) > MaxInputRequests {
		return fmt.Sprintf("an ask must hold 1 to %d input requests", MaxInputRequests)
	}
	if total := len(rec.AskedKeys) + len(ir.InputRequests); total > MaxInputRequests {
		return fmt.Sprintf("a task may ask at most %d input keys in all; this ask would make %d", MaxInputRequests, total)
	}
	for _, k := range rec.AskedKeys {
		if _, again := ir.InputRequests[k]; again {
			return fmt.Sprintf("input key %q was already asked in this task; keys must be unique for the task's lifetime", k)
		}
	}
	return ""
}

// finishLocked moves rec to a terminal status and out of the active set. The data only a
// live task needs (arguments, state, answers) is dropped from the record before it is kept.
func (m *taskManager) finishLocked(rec *taskRecord, now time.Time, status, msg string, rerr *transport.RPCError) {
	if rec.Status == TaskStatusInputRequired {
		m.waiting[rec.Principal]--
		if m.waiting[rec.Principal] <= 0 {
			delete(m.waiting, rec.Principal)
		}
		m.waitingTotal--
	}
	rec.Status = status
	rec.StatusMessage = msg
	rec.Error = rerr
	rec.UpdatedAt = now
	rec.ExpiresAt = now.Add(m.cfg.Retention)
	rec.Arguments, rec.State, rec.Continuation = nil, nil, ""
	rec.InputRequests, rec.Answers, rec.Pending, rec.AskedKeys = nil, nil, nil, nil
	delete(m.active, rec.ID)
	m.putLocked(rec)
	ref := finishedRef{at: now, expires: rec.ExpiresAt, size: len(rec.Result) + finishedRecordOverhead}
	if rec.Error != nil {
		ref.size += len(rec.Error.Message)
	}
	m.finished[rec.ID] = ref
	m.finishedSize += ref.size
	m.trimFinishedLocked(rec.ID)
	m.armSweepLocked()
	logging.Info("task finished", "task", shortTaskID(rec.ID), "tool", rec.Tool, "status", status, "duration", now.Sub(rec.CreatedAt).Round(time.Millisecond).String())
}

// trimFinishedLocked drops the oldest finished tasks while they hold more than
// MaxFinishedBytes, never the one just finished (keep, its client has not collected it yet).
// The dropped records leave the store in one deleteAll: with bbolt, one transaction and one
// fsync rather than one per record.
func (m *taskManager) trimFinishedLocked(keep string) {
	var dropped []string
	for m.finishedSize > m.cfg.MaxFinishedBytes && len(m.finished) > 1 {
		oldest, at := "", time.Time{}
		for id, ref := range m.finished {
			if id != keep && (oldest == "" || ref.at.Before(at)) {
				oldest, at = id, ref.at
			}
		}
		m.finishedSize -= m.finished[oldest].size
		delete(m.finished, oldest)
		delete(m.unsaved, oldest)
		dropped = append(dropped, oldest)
		logging.Info("finished task dropped early: MaxFinishedBytes reached", "task", shortTaskID(oldest))
	}
	if len(dropped) == 0 {
		return
	}
	// Memory is released whether or not the store manages the delete. A store that cannot
	// write (a full volume) refuses deletes too, and it is then also refusing new results,
	// which wait in m.unsaved: holding on to them until a delete succeeds would let memory grow
	// without bound in exactly the case MaxFinishedBytes exists for. A record left behind is
	// found again when the store is next opened (finishedRefs) and expires then.
	if err := m.store.deleteAll(dropped); err != nil {
		logging.Error("task store delete failed", "tasks", len(dropped), "error", err)
	}
}

// putLocked writes rec to the store. A running task is stored without its arguments and
// answers: after a restart it can only read failed, so nothing would ever read them, and they
// stay in memory alone. A task waiting for input is stored whole, since it resumes from them.
//
// A finished record the store refuses (a full volume) is kept in memory instead, so its
// client still gets the answer: the store would otherwise go on holding the "working" marker
// written at promotion, and the client would poll a task that can never finish.
func (m *taskManager) putLocked(rec *taskRecord) {
	stored := rec
	if rec.Status == TaskStatusWorking {
		c := *rec
		c.Arguments, c.State, c.Answers, c.Pending = nil, nil, nil, nil
		stored = &c
	}
	if err := m.store.put(stored); err != nil {
		logging.Error("task store write failed", "task", shortTaskID(rec.ID), "error", err)
		if rec.terminal() {
			m.unsaved[rec.ID] = rec.clone()
		}
	}
}

// armSweepLocked keeps the sweep timer running while anything can expire: a finished task
// (Retention) or a task waiting for input (InputTimeout). Expiry must not wait for a request
// to arrive: on an idle server a result would otherwise outlive its Retention indefinitely.
// An idle manager holds no timer, and there is never a standing goroutine.
func (m *taskManager) armSweepLocked() {
	if m.sweepTimer != nil || m.closed || (len(m.finished) == 0 && m.waitingTotal == 0) {
		return
	}
	every := m.sweepEvery
	if every <= 0 {
		every = taskSweepEvery
	}
	m.sweepTimer = time.AfterFunc(every, m.sweepTick)
}

func (m *taskManager) sweepTick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepTimer = nil
	if m.closed {
		return
	}
	m.sweepLocked(time.Now())
	m.armSweepLocked()
}

// sweepLocked drops expired finished tasks and cancels tasks whose input never came. The
// expired ids come from the manager's own index, so the store is told which records to
// delete and never has to be scanned (or its results decoded) to find them.
func (m *taskManager) sweepLocked(now time.Time) {
	var expired []string
	for id, ref := range m.finished {
		if now.After(ref.expires) {
			expired = append(expired, id)
			m.finishedSize -= ref.size
			delete(m.finished, id)
			delete(m.unsaved, id)
		}
	}
	// As in trimFinishedLocked, memory is released even when the store cannot delete. A
	// record left behind reads as expired (storedTask) and is swept when the store is next
	// opened.
	if len(expired) > 0 {
		if err := m.store.deleteAll(expired); err != nil {
			logging.Error("task store sweep failed", "error", err)
		}
	}
	for _, e := range m.active {
		if e.rec.Status == TaskStatusInputRequired && now.After(e.rec.ExpiresAt) {
			m.expireInputLocked(e.rec, now)
		}
	}
}

// expireInputLocked cancels a task whose input never came within InputTimeout.
func (m *taskManager) expireInputLocked(rec *taskRecord, now time.Time) {
	m.finishLocked(rec, now, TaskStatusCancelled,
		fmt.Sprintf("No answer arrived within %s; the task was cancelled.", m.cfg.InputTimeout), nil)
}

// cancelTool ends the work a removed tool still has: Unregister removes a tool for good (oura
// does on sign-out). Its unfinished tasks are cancelled, and a call still inside its
// PromoteAfter window may finish and answer, as a blocking call in flight does, but may no
// longer become a task. Results already finished are not withdrawn: they stay collectable by
// the caller that started them, until Retention. Replacing a tool with Register does not come
// here, and its tasks continue with the new function.
func (m *taskManager) cancelTool(name string) {
	now := time.Now()
	var cancels []context.CancelFunc
	m.mu.Lock()
	for _, e := range m.active {
		if e.rec.Tool != name {
			continue
		}
		if e.run != nil {
			cancels = append(cancels, e.run.cancel)
		}
		m.finishLocked(e.rec, now, TaskStatusCancelled, msgToolGone, nil)
	}
	for run := range m.runs {
		if run.tool == name {
			run.revoked = true
		}
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// close stops taking tasks, cancels every running one and waits for them (bounded by ctx),
// fails those still marked working, and closes the store. Tasks waiting for input are left as
// they are: a persistent store resumes them after a restart.
func (m *taskManager) close(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	if m.sweepTimer != nil {
		m.sweepTimer.Stop()
		m.sweepTimer = nil
	}
	var cancels []context.CancelFunc
	for run := range m.runs {
		cancels = append(cancels, run.cancel)
	}
	m.mu.Unlock()
	for _, c := range cancels {
		c()
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	var err error
	select {
	case <-done:
	case <-ctx.Done():
		err = fmt.Errorf("tasks still running at close: %w", ctx.Err())
	}

	now := time.Now()
	m.mu.Lock()
	for _, e := range m.active {
		if e.rec.Status == TaskStatusWorking {
			m.finishLocked(e.rec, now, TaskStatusFailed, msgShutDown, taskFailure(msgShutDown))
		}
	}
	m.mu.Unlock()
	if cerr := m.store.close(); err == nil {
		err = cerr
	}
	return err
}

// taskResult is the wire form of a task: CreateTaskResult (resultType "task") from
// tools/call, and GetTaskResult (resultType "complete") from tasks/get.
type taskResult struct {
	BaseResult
	TaskID         string              `json:"taskId"`
	Status         string              `json:"status"`
	StatusMessage  string              `json:"statusMessage,omitempty"`
	CreatedAt      string              `json:"createdAt"`
	LastUpdatedAt  string              `json:"lastUpdatedAt"`
	TTLMs          *int64              `json:"ttlMs"`
	PollIntervalMs int64               `json:"pollIntervalMs,omitempty"`
	InputRequests  InputRequests       `json:"inputRequests,omitempty"`
	Result         json.RawMessage     `json:"result,omitempty"`
	Error          *transport.RPCError `json:"error,omitempty"`
}

func taskTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// wireLocked renders an active entry, folding in the live status line of a running call.
func (m *taskManager) wireLocked(e *taskEntry, resultType string) *taskResult {
	rec := *e.rec
	if e.run != nil {
		if msg, at := e.run.tc.snapshot(); msg != "" {
			rec.StatusMessage = msg
			if at.After(rec.UpdatedAt) {
				rec.UpdatedAt = at
			}
		}
	}
	return wireRecord(&rec, resultType)
}

func wireRecord(rec *taskRecord, resultType string) *taskResult {
	out := &taskResult{
		TaskID:         rec.ID,
		Status:         rec.Status,
		StatusMessage:  rec.StatusMessage,
		CreatedAt:      taskTime(rec.CreatedAt),
		LastUpdatedAt:  taskTime(rec.UpdatedAt),
		PollIntervalMs: rec.PollIntervalMs,
	}
	out.ResultType = resultType
	if rec.terminal() {
		ttl := rec.ExpiresAt.Sub(rec.CreatedAt).Milliseconds()
		out.TTLMs = &ttl
	}
	switch rec.Status {
	case TaskStatusInputRequired:
		// A copy: the result is marshalled after the manager's lock is released, while
		// tasks/update may be deleting answered keys from the live map.
		out.InputRequests = copyRawMap(rec.InputRequests)
	case TaskStatusCompleted:
		out.Result = rec.Result
	case TaskStatusFailed:
		out.Error = rec.Error
	}
	return out
}

// emptyResult answers tasks/update and tasks/cancel: an acknowledgement and nothing else.
type emptyResult struct {
	BaseResult
}

// tasksEnabled reports whether this server serves the tasks extension.
func (s *Server) tasksEnabled() bool {
	return s.tasks != nil
}

type taskIDParams struct {
	TaskID         string         `json:"taskId"`
	InputResponses InputResponses `json:"inputResponses,omitempty"`
}

// taskRequest is the checking every tasks/* method shares: the extension must be declared on
// this request, and the id present.
func (s *Server) taskRequest(meta *RequestMeta, params json.RawMessage) (*taskIDParams, *transport.RPCError) {
	if !meta.ClientCapabilities.HasExtension(TasksExtensionID) {
		return nil, missingClientCapabilityErr(nil, []string{TasksExtensionID})
	}
	var p taskIDParams
	if err := json.Unmarshal(params, &p); err != nil || p.TaskID == "" {
		return nil, invalidParamsErr("taskId is required")
	}
	return &p, nil
}

func unknownTaskErr() *transport.RPCError { return invalidParamsErr("Unknown task") }

// storedTask finds a task that is no longer active. Another principal's task answers exactly
// like one that does not exist.
func (m *taskManager) storedTask(id, principal string, now time.Time) (*taskRecord, *transport.RPCError) {
	m.mu.Lock()
	rec, ok := m.unsaved[id]
	m.mu.Unlock()
	if !ok {
		var err error
		if rec, ok, err = m.store.get(id); err != nil {
			return nil, internalErr(err)
		}
	}
	if !ok || rec.Principal != principal {
		return nil, unknownTaskErr()
	}
	if !rec.terminal() {
		// Every unfinished task is in memory, and the caller looked there first. So this is
		// a marker the store never got to replace when its task ended, and the outcome is
		// gone. Say so: "working" would keep the client polling a task that cannot finish.
		lost := *rec
		lost.Status, lost.StatusMessage, lost.Error = TaskStatusFailed, msgLost, taskFailure(msgLost)
		lost.ExpiresAt = now.Add(m.cfg.Retention)
		return &lost, nil
	}
	if now.After(rec.ExpiresAt) {
		return nil, invalidParamsErr("Task has expired")
	}
	return rec, nil
}

func (s *Server) handleTasksGet(ctx context.Context, meta *RequestMeta, params json.RawMessage) (Result, *transport.RPCError) {
	p, rerr := s.taskRequest(meta, params)
	if rerr != nil {
		return nil, rerr
	}
	m, principal, now := s.tasks, s.config.PrincipalFromContext(ctx), time.Now()
	m.mu.Lock()
	if e, ok := m.active[p.TaskID]; ok {
		defer m.mu.Unlock()
		if e.rec.Principal != principal {
			return nil, unknownTaskErr()
		}
		if e.rec.Status == TaskStatusInputRequired && now.After(e.rec.ExpiresAt) {
			m.expireInputLocked(e.rec, now)
			return wireRecord(e.rec, ResultTypeComplete), nil
		}
		return m.wireLocked(e, ResultTypeComplete), nil
	}
	m.mu.Unlock()
	rec, rerr := m.storedTask(p.TaskID, principal, now)
	if rerr != nil {
		return nil, rerr
	}
	return wireRecord(rec, ResultTypeComplete), nil
}

// handleTasksUpdate records answers to a task's outstanding input requests. Answers to keys
// that are not outstanding are ignored. Once every outstanding key is answered the task
// resumes: in the hook NeedInputThen named, with the answers to this ask and the saved state;
// or, after a plain NeedInput, by running the tool again with every answer so far. Either way
// the call's context, Meta and ClientCapabilities are this request's.
func (s *Server) handleTasksUpdate(ctx context.Context, meta *RequestMeta, params json.RawMessage) (Result, *transport.RPCError) {
	p, rerr := s.taskRequest(meta, params)
	if rerr != nil {
		return nil, rerr
	}
	m, principal, now := s.tasks, s.config.PrincipalFromContext(ctx), time.Now()
	m.mu.Lock()
	e, ok := m.active[p.TaskID]
	if !ok {
		m.mu.Unlock()
		if _, rerr := m.storedTask(p.TaskID, principal, now); rerr != nil {
			return nil, rerr
		}
		return &emptyResult{}, nil // finished already: nothing to answer
	}
	if e.rec.Principal != principal {
		m.mu.Unlock()
		return nil, unknownTaskErr()
	}
	rec := e.rec
	if rec.Status != TaskStatusInputRequired {
		m.mu.Unlock()
		return &emptyResult{}, nil
	}
	if now.After(rec.ExpiresAt) {
		// Past its input deadline, and not yet swept: it is cancelled now, as the sweep would
		// have, and the answers are not applied. The acknowledgement is the one an answer to
		// a finished task gets; tasks/get then reads cancelled.
		m.expireInputLocked(rec, now)
		m.mu.Unlock()
		return &emptyResult{}, nil
	}
	if m.closed {
		m.mu.Unlock()
		return nil, &transport.RPCError{Code: transport.InternalError, Message: "Server is shutting down"}
	}
	// What the task would hold with these answers: it keeps them, in memory and in the store,
	// for as long as it is unfinished.
	held, answered := len(rec.Arguments)+rawMapBytes(rec.Answers)+rawMapBytes(rec.Pending), 0
	for k, v := range p.InputResponses {
		if _, outstanding := rec.InputRequests[k]; outstanding {
			held += len(k) + len(v)
			answered++
		}
	}
	if held > m.cfg.MaxInputBytes {
		m.mu.Unlock()
		return nil, invalidParamsErr("inputResponses are too large: a task holds at most %d bytes of arguments and answers", m.cfg.MaxInputBytes)
	}
	if answered == 0 {
		m.mu.Unlock()
		return &emptyResult{}, nil // nothing outstanding was answered: nothing changed
	}
	for k, v := range p.InputResponses {
		if _, outstanding := rec.InputRequests[k]; !outstanding {
			continue
		}
		if rec.Pending == nil {
			rec.Pending = InputResponses{}
		}
		rec.Pending[k] = v
		delete(rec.InputRequests, k)
	}
	rec.UpdatedAt = now
	if len(rec.InputRequests) > 0 {
		m.putLocked(rec)
		m.mu.Unlock()
		return &emptyResult{}, nil
	}

	// Every outstanding key is answered: resume.
	if rec.Answers == nil {
		rec.Answers = InputResponses{}
	}
	for k, v := range rec.Pending {
		rec.Answers[k] = v
	}
	inputs := rec.Pending
	if rec.Continuation == "" {
		inputs = copyRawMap(rec.Answers)
	}
	req := &ToolRequest{
		Name: rec.Tool, Arguments: rec.Arguments, Meta: meta, ClientCapabilities: meta.ClientCapabilities,
		InputResponses: inputs, Continuation: rec.Continuation, State: rec.State,
	}
	rec.Status = TaskStatusWorking
	rec.StatusMessage = ""
	rec.Pending, rec.InputRequests, rec.Continuation, rec.State = nil, nil, "", nil
	rec.ExpiresAt = time.Time{}
	m.waiting[principal]--
	if m.waiting[principal] <= 0 {
		delete(m.waiting, principal)
	}
	m.waitingTotal--
	// The tool as it is registered now gives the run its time limit (a tool that is gone
	// fails the run at once, in registry.call).
	tool, _ := s.registry.Get(rec.Tool)
	run := m.newRun(ctx, rec.Tool, m.runLimit(tool.Task), true)
	e.run = run
	m.watch(e, run)
	m.addRunLocked(run, principal)
	m.putLocked(rec)
	m.mu.Unlock()

	go m.execute(e, run, req, s.toolGate(ctx))
	return &emptyResult{}, nil
}

// handleTasksCancel cancels a task. Cancellation is cooperative: a running tool sees its
// context cancelled, and whatever it returns afterwards is dropped.
func (s *Server) handleTasksCancel(ctx context.Context, meta *RequestMeta, params json.RawMessage) (Result, *transport.RPCError) {
	p, rerr := s.taskRequest(meta, params)
	if rerr != nil {
		return nil, rerr
	}
	m, principal, now := s.tasks, s.config.PrincipalFromContext(ctx), time.Now()
	m.mu.Lock()
	e, ok := m.active[p.TaskID]
	if !ok {
		m.mu.Unlock()
		if _, rerr := m.storedTask(p.TaskID, principal, now); rerr != nil {
			return nil, rerr
		}
		return &emptyResult{}, nil
	}
	if e.rec.Principal != principal {
		m.mu.Unlock()
		return nil, unknownTaskErr()
	}
	var cancel context.CancelFunc
	if e.run != nil {
		cancel = e.run.cancel
	}
	m.finishLocked(e.rec, now, TaskStatusCancelled, "Cancelled by the client.", nil)
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return &emptyResult{}, nil
}

// Close stops the server's background work: with Tasks on, it stops taking new tasks (task
// tools then run blocking), cancels the running ones, waits for them until ctx is done,
// marks any still running as failed, and closes the task store. Call it after the transport
// has stopped, and before closing stores the tools use. Without Tasks it does nothing.
func (s *Server) Close(ctx context.Context) error {
	if s.tasks == nil {
		return nil
	}
	return s.tasks.close(ctx)
}
