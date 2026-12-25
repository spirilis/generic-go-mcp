# v0.15.2: provider logos on the sign-in page (2026-12-25)

- [x] `auth.WithProviderLogos(func(config.ProviderConfig) (*auth.Logo, error))`: bytes from the
      application, validated in `NewAuthService`, embedded as `data:` URIs (`auth/logo.go`)
- [x] Chooser buttons show them; `img-src data:` only on a chooser that has a logo
- [x] Docs: README, CLAUDE.md, SECURITY-DESIGN-DECISIONS.md

## Review

- A hook over the resolved providers, not a map by name: provider names are the operator's, and the
  legacy `auth.github` block has no entry in `Providers`. `Provider` (exported) is unchanged.
- `go vet`, `go test -race ./...` pass. Rendered in Chromium at 360 and 800 px, light and dark, with
  and without logos: images load, no CSP violation, labels line up, no request besides the page.

# v0.15.0: the remaining verified audit items (2026-12-13) — DONE (uncommitted, untagged)

Plan: ~/.claude/plans/take-a-look-at-federated-rose-of-26683c2b-ca65-56aa-a026-ca6b66efa06b.md (approved).
User decisions: token hashing in one release; refresh replay gets a 60s grace (recorded in
SECURITY-DESIGN-DECISIONS.md). Audit files stay untracked. Each item: failing test first.

- [x] A1 M-01: hash codes, access and refresh tokens (sha256: keys, plaintext fallback without ':')
- [x] A2 H-03: optional TokenTaker (Bolt tx, File rename claim), storagetest checks; delete refresh on failed re-check
- [x] A3 refresh families, 60s replay grace, RFC 7009 /revoke
- [x] B1 auth.registration.enabled
- [x] B2 Principal.ClientID, allowedClients / WithAllowedClients
- [x] B3 H-05: S256 only, challenge format, constant time
- [x] B4 M-03: http redirects on loopback only
- [x] B5 H-12: unknown auth: keys always fail startup
- [x] B6 H-02: UsedAt eviction at pressure, /register rate limit (429)
- [x] C1 H-07: signed input keys, strip unasked responses, caps, key copy
- [x] C2 H-08: reverse index, subscription caps, CanSubscribe, -32602 on bad params
- [x] C3 M-09: run.ctx before promotion, expired input_required cancelled, batched trim
- [x] C4 H-06 strict: duplicate headers 400, case-duplicate args -32602, integer compare
- [x] D1 M-08: Origin/OPTIONS before auth, warn on open non-loopback bind
- [x] E docs: SECURITY-DESIGN-DECISIONS.md, README upgrade notes, CLAUDE.md, HTTP-TRANSPORT.md
- [x] Conformance runs unchanged

## Review

- **Tests:** every new behaviour test is red with its fix reverted.
  - Checked by a mutation script after review: 16 mutations, plus the limiter and listen-knob tests.
  - `TestRefreshWithoutTokenTaker` is a no-regression test.
  - The concurrency tests use a slow-read store wrapper, so a missing atomic take fails them
    deterministically.
  - Nothing was struck.
- **Added after review:**
  - `ServerConfig.MaxListensPerPrincipal`;
  - `FileStorage.take` no longer creates a temp file per miss;
  - the decisions file states the two-rotation gap in replay detection;
  - `go test -race -count=5` for mcp, compat and auth passes.
- `go test -race -count=1 ./...` and `go vet ./...` pass.
- Conformance is identical to v0.14.1:
  - `server-stateless` 29/29, all `tasks-*`, every `input-required-result-*`, and `http-header-validation` 14/14;
  - known exceptions only: `tasks-required-task-error`, `input-required-result-non-tool-request`,
    and the two MRTR warnings;
  - skills 32/6/7 as 2026-07-28 and 30/6/7 as 2025-11-25.
- C1–C4 and D1 were done by an agent in a worktree and copied in (the file sets were disjoint).
- Changed from the plan:
  - **Tombstones** live under a separate key (`tombstoneKey`), not as a field on the original record,
    so a store that drops unknown fields can never revive a rotated token. Rotation time is the
    tombstone's `CreatedAt`.
  - **`NeverUsed` flag:** eviction at the cap uses a `NeverUsed` flag set at registration, not a
    `UsedAt` stamp, so clients from before v0.15.0 are never touched.
  - **Rate limit:** global only, 120 burst then 60/min, chosen by the user. A per-address
    bucket would apply to everyone behind an ingress. About 1 req/s sustained can still make
    connectors wait (429); the cap cannot fill.
  - **Agent deviations:**
    - an empty principal is exempt from the per-principal listen cap;
    - a lone case-variant key is refused;
    - integers outside ±(2^53−1) never match.
  - **Compat:** the agent found that a listen closed under the caps leaked its closing response to
    legacy streams as an `id:1` result. Fixed in `compat/listen.go`, with a test.
- Not done: a manual browser OAuth run (needs a real GitHub app).

# v0.14.1: fixes from the verified Gemini audit (2026-12-13) — DONE, v0.14.1

Ask (user): confirm GEMINI-NEON-ANALYSIS.md, offer fixes, analyse breaking changes, rank urgency.
Verdicts: SECURITY-AUDIT-VERIFICATION.md. Approved scope: v0.14.1 items 1-9 only; v0.15.0 is re-planned.
Each item: failing test first (strike the finding if it passes), then fix, then `go test -race ./...`.

- [x] 1 NEW-1: refuse http(s) redirect URIs with an empty host or opaque part; screen shows full URI
- [x] 2 H-01: remember consent per (user, destination, client), destination folded into the user half
- [x] 3 H-02: at the cap, a throttled sweep drops registrations unused for 15 min (both stores tested).
      Changed from the plan: the Sweeper contract (a live auth request keeps its client) is left alone,
      because storagetest asserts it and custom stores follow it; the per-client pending cap is dropped,
      since it bounds nothing against many clients. Remaining exposure needs ~2-3 req/s sustained (a rate limiter, v0.15)
- [x] 4 H-04 + M-04b: /admin/clients/{id} routes, body cap, URI checks, no-store, []; Source field, reconcile config clients
- [x] 5 H-06: resources/read compares uri; canonical Mcp-Param lookups; array `type`; xmcpheader tests
- [x] 6 H-14(3): input-closed signal on stream EOF; subscriptions/listen ends on it
- [x] 7 H-11: compat keeps only used capabilities, 32 KiB initialize cap, per-principal sessions, one GET per session, redacted id
- [x] 8 H-12: unknown auth: keys + LegacyOpen fail startup; otherwise warn
- [x] 9 H-13a: logging ReplaceAttr guard
- [x] Conformance runs unchanged; docs (README, CLAUDE.md, LEGACY-COMPAT.md, HTTP-TRANSPORT.md)

## Review

- Each item's test failed before its fix; nothing was struck.
- `go test -race -count=1 ./...` and `go vet ./...` pass.
- Conformance:
  - tasks, MRTR and `server-stateless` against `examples/conformance`;
  - skills against `examples/go-mcp` with `-legacy-compat`, as 2026-07-28 and as 2025-11-25.
  - Pass/fail counts are identical to a HEAD build, apart from the known exceptions.
- Items 5–7 were done by two agents in worktrees and merged here. I changed two of their choices:
  - the `LegacySessions` signature change became the optional `LegacySessionsForCaller`, keeping
    the patch release non-breaking;
  - refusing at the compat cap became evicting an idle session first, per lessons.md.
- The first skills conformance run for the new build hit a leftover base binary on the same port.
  I reran it against the new binary (confirmed with `ss`): 32/6/7 as 2026-07-28 and 30/6/7 as
  2025-11-25, the same as before.
- Added after review:
  - an end-to-end compat principal test through the HTTP transport and an auth middleware, which
    fails with binding off;
  - `compat.Config.MaxSessionsPerPrincipal`.
- H-02 is reduced, not closed (see SECURITY-AUDIT-VERIFICATION.md).
- Not done: a manual browser run of the OAuth flow, which needs a real GitHub app. The flows are
  covered through httptest.
- Next: v0.15.0, items 10–20 of SECURITY-AUDIT-VERIFICATION.md. Re-plan before starting.

# A file-based auth store for several replicas (2026-12-04) — DONE, v0.14.0

Ask (user): keep the pluggable `auth.Storage` driver, but add a filesystem store usable on a
read-write-many volume, so multi-pod deployments do not need Postgres.

- [x] `auth.FileStorage` / `NewFileStorage(dir)` (`auth/filestorage.go`): one JSON file per
      record, temp file + rename, SHA-256 file names, rename as the consent claim. Implements
      `Sweeper` and `UserIterator`. No new dependency.
- [x] Config: `auth.storage.type` (`bolt` default, `file`) and `auth.storage.dir`; an unknown
      type or a missing dir fails `NewAuthService`.
- [x] Tests: `storagetest.Run` conformance; two instances on one directory (cross-replica reads,
      once-only consent claim, untorn concurrent upserts, overlapping sweeps, stale temp files);
      path-shaped keys; two `AuthService`s redeeming each other's codes and tokens. All `-race`.
- [x] Docs: README "A shared store", `config-oauth-example.yaml`, CLAUDE.md.

## Review

- `WithStorage` and the `Storage` contract are unchanged. The repo never shipped Postgres; the
  README only used it as the example of a custom store.
- Not tested on a real NFS/CephFS mount (only a local filesystem). The NFS-specific parts
  (ESTALE retry, the `lookupcache=positive` advice) are from reasoning, not from a run.
- Left alone: Get-then-Delete of codes and refresh tokens in `handlers.go` is not atomic on any
  store, bolt included.

# Audit of the v0.13.0 Tasks work, and its fixes (2026-11-30) — DONE (uncommitted, untagged)

Ask (user): audit the new Tasks code for memory leaks, corner cases that could break things
(long-running goroutines above all), and expectations that the protocol, the library and the
golang-mcp skill communicate badly to each other.

Every finding came from reading the code. Where a test could be written against the unfixed
code, it was written first and seen to fail; a finding whose test passed unfixed was struck. The
Review says which fixes were tested which way.

## Findings and fixes

- [x] **1. A panic after the tool returned exited the process.** The recover covered only the
      tool. Now: `isNilResult` (typed nil too, on the blocking path as well), `encode` recovers
      and runs before the lock, and `execute` recovers everything after the tool.
- [x] **2. The manager deleted keys from the tool's own `InputRequests` map.** `askLocked` copies it.
- [x] **3. Nothing bounded a task, and abandoned tasks locked a caller out.**
  - `TaskConfig.MaxRunTime` (1h) and `TaskOptions.MaxRunTime`: `newRun` gives every run a
    deadline; `watch`/`expireRun` fail the task at it even when the tool ignores its context.
  - Over `MaxPerCaller` or `MaxActive`, `start` hands the call back and it runs blocking. It is
    no longer refused with "Too many unfinished tasks".
- [x] **4. A task's context never ended when the tool returned.** `execute` cancels it.
- [x] **5. A failed store write at finish left the task `working` forever.** A finished record
      the store refuses is kept in `unsaved`; a stale non-terminal record reads `failed` ("lost").
- [x] **6. `Unregister` missed calls inside `PromoteAfter`.** `cancelTool` marks them
      (`taskRun.revoked`) and `start` refuses to promote them. Finished results are deliberately
      not withdrawn (the user was offered that and did not ask for it); the comment now says so.
- [x] **7. Unfinished tasks were bounded by count only.** `TaskConfig.MaxInputBytes` (1 MiB) over
      arguments plus answers: a larger call runs blocking, a larger `tasks/update` is `-32602`.
- [x] **8. The sweep waited for traffic and scanned the whole store under the lock.** It now runs
      on a `time.AfterFunc` timer (armed only while something can expire, stopped by `Close`) and
      deletes by id from the manager's index (`deleteAll`). bbolt `consume` drops old nonces.
- [x] **9. A promoted MRTR retry forgot the answers it arrived with.** `start` seeds `Answers`.
- [x] **10. Results were marshalled under the manager's lock.** Fixed with 1 (`encode`). bbolt
      still fsyncs under the lock: documented, not changed.
- [x] **11. A full task id reached the debug log** on an `Mcp-Name` mismatch. The error for
      `tasks/*` names no value.
- [x] **The example server** exits when `-task-store` names a file that cannot be opened
      (`Server.TasksError()`); it used to carry on with Tasks silently off.
- [x] **Docs.** README, CLAUDE.md (rules 4–8 and key behaviours), HTTP-TRANSPORT.md,
      `tasks/lessons.md`. The skill is logged in `~/src/skills/tasks/todo.md`.

Not changed, by decision:
- **`MaxFinishedBytes` evicts oldest-first across all callers.** Noted in the docs.
- **An MRTR hook can run with no answers.** SEP-2322 (as the conformance suite quotes it) asks
  servers to re-request a missing answer, not to refuse the retry, and enforcing it adds no
  security: a client can send a made-up "accept". It stays the hook's job, as documented.

## Review

**Reproduced.** Eight findings failed a test written against the unfixed code: 1 (the test
binary died of a nil dereference), 2, 3 (the cap), 4, 5, 6, 8 (the idle sweep) and 9. Findings 3
(run time), 7 and 11 were absent limits, so their tests came with the fix.

**Tested by removing the fix.** Three pieces had no test of their own at first: the top-level
recover in `execute`, the refusal to promote a call whose request is already done, and the nonce
sweep in bbolt `consume`. Each now has one, and each test fails when its fix is taken out.

**Departures from the approved plan.**
- A failed store write keeps the finished record in memory (`unsaved`), so the client gets its
  result. The plan said to answer "lost"; that is now only the answer for a stale marker with
  nothing behind it.
- A `tasks/update` that answers nothing outstanding no longer writes to the store.

**Struck.** The audit suspected that bbolt skips records when a sweep deletes through a cursor.
`TestBoltSweepRemovesEveryExpiredRecord` (700 expired records, one sweep) passes on bbolt 1.4.3
unfixed, so the open-time sweep keeps its cursor loop.

**Verified.**
- `go test -race ./...` passes (three times in a row, then twice more after later edits);
  `go vet`, `gofmt -l` and `go mod tidy -diff` are clean. New tests are in
  `mcp/tasks_audit_test.go`; the timing-sensitive ones pass `-race -count=20`.
- Conformance suite 0.2.0-alpha.12 against `examples/conformance`: every `tasks-*`,
  `input-required-result-*` and `server-stateless` scenario gives the same result as before the
  fixes (`tasks-lifecycle` 9/9, `server-stateless` 29/29, the same four expected exceptions).
- The six v0.12.0 consumers build, vet and pass their tests against the working tree through a
  throwaway `GOWORK`: genome-vcf-mcp 12 packages, mcp-kube-baker 11, mcp-linux-over-ssh 7,
  onenote-mcp 5, oura-mcp 7, youtube-mcp 4. None of their `go.mod` files was touched.

**Behaviour changes since the first v0.13.0 draft** (nothing was tagged, so no release changed):
- over a task cap a call runs blocking instead of being refused;
- a task run ends at `MaxRunTime` (1h by default);
- `tasks/update` refuses answers past `MaxInputBytes`, and ignores (without a store write) an
  update that answers nothing outstanding;
- a nil result is `-32603` on the blocking path too, where a typed nil used to panic.

**Not covered.** A real interactive Claude Code session against `slow_report`. Fairness of
`MaxFinishedBytes` eviction between callers. The store writes under the manager's lock.

**Older than Tasks, found on the way, fixed afterwards (user asked).**
- **A panicking tool exited a stdio or UNIX server.** `transport/stream.go` runs each request in a
  goroutine of its own with no recover. `recoverHandler` now recovers there, logs the panic and
  stack, and answers the request `-32603` unless it was already answered (a client on a byte
  stream sees no connection drop). `TestStreamHandlerPanicIsContained` killed the test binary
  before the fix.
- **A result that does not encode got no answer at all.** `NewSuccessResponse` drops the marshal
  error and the writers skip nil, so a NaN in `structuredContent` left a stdio client waiting
  for ever (HTTP sent a 200 with an empty body; checked with a run). The router now answers
  `-32603`
  (`TestUnencodableResultIsAnInternalError`).
- The task goroutine's three recover sites now log the stack as well.
- **In `mcp`, `transport` and `compat`, no other goroutine the library starts runs a tool or
  handler:** the rest are accept loops, a keep-alive, channel selects and the compat overlay's
  notification stream. `auth` has two background goroutines of its own (OIDC discovery, and the
  store sweep, which calls `Sweep` on the configured storage); they were not part of this fix.

**The store writes under the manager's lock: measured, left as it is.** One state change holds
the lock for one bbolt commit. On this machine's ext4 disk: 1 ms median (4 ms max) for a marker
or a small result, 16 ms median (20 ms max) for a 4 MiB result; fsync is nearly all of a small
write. Only `tasks/*`, task-capable calls from clients that declare the extension, `Unregister`
and `Close` take that lock; plain blocking calls never do. (With a `StorePath`, a hook retry on
the blocking path still spends its nonce through bbolt's single writer, so it waits behind a
write in flight.) These numbers are a floor: a cluster volume is slower, and a small write is
nearly all fsync. Moving the I/O out would need a
write-behind queue in which every acknowledgement still waits for its own write (the `working`
marker must be durable before the handle is returned), and bbolt has one writer anyway, so the
only gain is that polls and cap checks stop waiting behind a write. Revisit if a volume makes a
commit take 100 ms or more, or polls visibly lag. Known edge: `close` takes the lock without a
bound, so a write stuck on a dead volume outlasts `Close`'s context.

# v0.13.0: MCP Tasks extension and continuation hooks (2026-11-30) — DONE (uncommitted, untagged)

Ask (user, 2026-11-30): MCP Tasks (`io.modelcontextprotocol/tasks`, 2026-07-28 extension). A long tools/call
returns a task handle; the client polls `tasks/get`; mid-task elicitation goes through `tasks/update`.
- Mid-task input: a **callback hook in the consuming app**, run with the answer.
- **Finished results in bbolt.**
- **Every tool still works in blocking mode:** many clients don't know Tasks.
- **Teach it in the golang-mcp skill.**

Full plan: ~/.claude/plans/for-generic-go-mcp-take-a-robust-zebra-of-839b1269-5b9f-47f4-b261-3cbf36ab526c.md.
Not committed, tagged or pushed: the user releases.

## Hard constraints
- Stdlib + bbolt only. No new module dependencies.
- Unchanged: the `NewServer`, `Register`/`RegisterWithOptions`, `ToolFunction` and `transport.ResponseWriter`
  method sets (oura's `ouratest` implements ResponseWriter by hand).
- `ServerConfig.Tasks == nil` changes nothing: no capability, -32601 for `tasks/*`, tools/call byte-identical.
- **Blocking mode is the baseline.** A request that doesn't declare the extension takes today's path. No
  tools/call ever answers -32021 for a missing tasks extension, and no option makes Tasks required.
- Hooks re-enter the *registered* function, so app wrappers apply to them: youtube `wrap`, onenote
  `loggingRegistrar`, oura `t.wrap`.
- Task logs never carry arguments, state or results (oura rule).

## Spec checks (step 1) — DONE
- Core 2026-07-28 `MissingRequiredClientCapabilityError.data.requiredCapabilities` is a **ClientCapabilities
  object**. The library sent `["elicitation"]`, a pre-existing bug fixed first, separately (below).
- `CompletedTask.result` is "the structure of the original result", i.e. a CallToolResult. That extends
  Result, so it carries its own `resultType: "complete"`.
- URL-mode elicitation is `{mode:"url", message, url}`; there is no `elicitationId` in 2026-07-28. The
  client capability is `elicitation: {form?, url?}`. Phase D is a follow-up.

## Steps
- [x] Fix (pre-existing): -32021 `data.requiredCapabilities` as an object; `MissingCapabilityError.Extensions`.
- [x] Phase A — continuation hooks over MRTR:
  - [x] `ToolRequest.Continuation`/`State`, `BindState`, `NeedInputThen`, `WithHooks`/`Hooks`.
  - [x] requestState `c`/`s`/`n`.
  - [x] Single-use nonces.
  - [x] `ServerConfig.RequestStateTTL`.
  - [x] Nil-safe on a literal ToolRequest; 8 KiB state cap.
- [x] Phase B — Tasks core:
  - [x] `TaskConfig`, `Tool.Task`/`TaskOptions`, memory store, `tools/call` promotion and handoff.
  - [x] `tasks/get|update|cancel`.
  - [x] `InTask`/`SetTaskStatus`.
  - [x] Caps counted by goroutine; `Unregister` cancels (re-`Register` does not).
  - [x] `Server.Close`, capability merge, `HasExtension`.
  - [x] `Mcp-Name` for `tasks/*`; compat strips the extension.
  - [x] Example `slow_report`.
- [x] 7a: does `Start`'s ReadTimeout cancel a long blocking call? **No.** `startBackgroundRead` clears the read
      deadline once the body hits EOF, and handlePost reads the whole body before dispatching. The v0.12.0 note
      below ("SSE streams under Start likely end after ~30s") was wrong. The Handler doc comment is corrected,
      and TestLongBlockingCallOutlivesReadTimeout guards the ordering.
- [x] Phase C — bbolt store:
  - [x] Terminal and `input_required` records; restart sweep from `working` to `failed`.
  - [x] Persisted signing key; on-disk nonces; compaction.
- [x] Docs: README, CLAUDE.md, LEGACY-COMPAT.md, HTTP-TRANSPORT.md, GOLANG-MCP-CONVERT §6.
- [x] Skill `~/src/skills/golang-mcp-2026-07-28`:
  - [x] references/tasks-and-continuations.md, plus edits to the existing references.
  - [x] Skeleton `Close` wiring.
  - [x] Stamp checks.
- [x] Six consumers build and test against the working tree (throwaway go.work).

## Review

**Verified:**
- `go test -race ./...`, 5 runs green; `go vet`, gofmt and `go mod tidy` are clean (no go.mod change).
- New tests:
  - `mcp`: tasks_test.go, tasks_regress_test.go, continuation_test.go, taskstore_bolt_test.go;
  - `transport`: http_tasks_test.go, http_readtimeout_test.go;
  - `compat`: tasks_test.go;
  - `examples/tools`: slow_report_test.go.
- Mutation-checked: the compat strip, the poll-while-answering map race (fatal before the fix), the
  nil-bucket panic on a foreign bbolt file, and the early nonce spend.
- End to end over real HTTP with the example binary and curl:
  - discover declares both extensions;
  - promotion after 2 s, then live `statusMessage`;
  - a wrong `Mcp-Name` → -32020;
  - `input_required`, then a SIGTERM restart, then the task is still `input_required`;
  - `tasks/update` → the hook ran and the task completed, with the nested result's `resultType`
    "complete" and `ttlMs` ≈ 1h;
  - a client without Tasks or elicitation gets a plain blocking result after 3 s.
- 7a measured on Go 1.24.0, 1.26.6 and 1.27.2: ReadTimeout does not cancel a long blocking call.
- Six consumers built, vetted and tested against the working tree via a throwaway go.work (oura e2e
  and `ouratest` included), with no go.mod touched: mcp-kube-baker, genome-vcf-mcp, onenote-mcp,
  oura-mcp, youtube-mcp and mcp-linux-over-ssh.
- The skill stamps twice (plain, `--passthrough`) with `--replace-generic-go-mcp`. Both pass tidy,
  gofmt, vet, `test -race` and `helm lint`; the overlay also passes `-count=20` and
  `-short -count=20`.

**Departures from the approved plan:**
- **Lazy sweep:** piggybacked on task traffic every 30 s, with no sweeper goroutine to own and stop.
- **Input timeout:** an `input_required` task whose time runs out ends `cancelled` with a status
  message, not `failed`, which the spec reserves for JSON-RPC errors.
- **Compaction:** bbolt compaction runs at open only. Freed pages are reused while running.
- **`NeedInput` behaviour changes:**
  - it refuses an empty ask and more than 16 keys (shared validation with `NeedInputThen`);
  - signing moved from `NeedInput` to the router, so a bare `ToolRequest` literal no longer panics;
  - `ToolRequest` lost its unexported `ctx`/`server` fields.
- **An unopenable `StorePath`** turns Tasks off (logged at error), and the new `Server.TasksError()`
  lets `main` refuse to start. The user chose bbolt for durability, so it is surfaced, not silent.
- **`mcp` now imports bbolt** (and with it x/sys), so a server without OAuth links it too. The README
  dependency note is updated.
- **The `-32021` data fix is wire-visible:** `requiredCapabilities` is now an object, per the core
  schema, not a list.
- **Skill assets:** `Server.Close` went into `App.Close` (skeleton) and `App.Shutdown` (overlay),
  which is where they close stores, not `main.go`.

**Fixed after review (advisor), each with a test:**
- **Fatal map race:** `tasks/get` rendered the live `inputRequests` map after unlocking while
  `tasks/update` deleted from it, a fatal concurrent map write. Now copied (`clone` and the wire).
  Mutation-checked.
- **Panic on a foreign file:** a foreign bbolt file at `StorePath` panicked `NewServer`, because the
  compaction sweep ran with no buckets. Mutation-checked.
- **Nonce spent too early:** a continuation's nonce was spent before a "too many tasks" refusal, so
  the caller's retry failed as already used. Now it is spent only once the call is sure to run.
  Mutation-checked.
- **Failure text:** library-caused failures (restart, shutdown, oversized result) carry the
  actionable sentence in `error.message`, which is what Claude Code hands the model; before, it
  said "Internal error" there.
- **Unbounded retention:** finished tasks were retained without a bound, so a looping client could
  grow the store forever. Added `TaskConfig.MaxFinishedBytes` (default 64 MiB), dropping the oldest
  first. Mutation-checked.
- **Log ids:** logs carried whole task ids (bearer-like). Now an 8-character prefix.
- **Arguments on disk:** a running task's arguments were written to bbolt. A `working` record is now
  stored without arguments or answers; a waiting one keeps them, since it resumes from them.
- **Per-task key total:** a task asking more than 16 keys in all would wait forever (Claude Code
  ignores keys beyond 16 per task). It now fails at once. Mutation-checked.
- **`PromoteAfter: 0` race:** it raced the tool, so an instant tool could answer inline. A full run
  under load caught it. 0 now promotes before the goroutine starts, deterministic by construction.
  `TestPromoteAfterZeroIsAlwaysATask` guards the behaviour, but cannot reproduce the old race
  without load.

**Conformance suite** (`@modelcontextprotocol/conformance` 0.2.0-alpha.12, 2026-11-30, run with
the user's consent):
- **New `examples/conformance` fixture server.** It serves the tools the scenarios call by name;
  test-only, with no auth and no compat.
- **Tasks:** `tasks-lifecycle` 9/9, `capability-negotiation` 5/5, `wire-fields` 4/4,
  `request-state-removal` 3/3, `mrtr-input` 4/4, `request-headers` 5/5, `dispatch-and-envelope`
  9/9, `mrtr-composition` 2/2. Every message also passed the suite's JSON-schema check
  (`wire-schema-valid`).
  - `tasks-required-task-error` 1/2 **by design**: it wants a "task-required" tool that answers
    blocking clients `-32021`, and the user's rule forbids that. The `data` shape check passed.
  - `tasks-status-notifications` is skipped by the suite itself (harness pending).
- **MRTR (`input-required-result-*`):** all pass except three cases.
  - `non-tool-request` fails: no prompts (pre-existing).
  - `missing-input-response` and `ignore-extra-params` warn. Both send `inputResponses` with no
    `requestState`, which v0.12.0 refuses on purpose.
  - `multi-round` (4/4) passes only through continuation hooks, since state must carry from
    round 2 to round 3.
- **`server-stateless` 29/29** against the fixture, including
  `sep-2575-server-rejects-undeclared-capability`, which requires `requiredCapabilities` to be an
  object: the pre-existing `-32021` fix.
- **Skills acceptance:** enumeration 32/32 (30/30 legacy), manifest 6/6, directory 7/7, on
  2026-07-28 and 2025-11-25 against examples/go-mcp with `-legacy-compat`.
- **No regressions.** 23 general 2026-07-28 scenarios against examples/go-mcp give identical
  results on this tree and on a v0.12.0 baseline (`git archive HEAD`). Their shared failures are
  pre-existing:
  - fixture tools that example lacks;
  - no prompts;
  - no `x-mcp-header` tool;
  - `-legacy-compat` routing `_meta`-less requests as legacy (LEGACY-COMPAT.md known limitation 1).

**Not done or not verified:**
- **No real Claude Code interactive session** was run against the example; this environment is
  headless. To do: run `go-mcp -mode http -task-store /tmp/t.db`, connect Claude Code 2.1.304+
  interactively, call `slow_report`, and watch `/tasks`.
- **Phase D (URL-mode elicitation helpers)** is a follow-up.
- **Consumer adoptions** are follow-ups after the user tags v0.13.0.


# v0.12.0: any OIDC provider, access rules, app-defined roles (2026-11-26) — DONE (uncommitted, untagged)

Ask (user, 2026-11-26): OAuth beyond GitHub. GitHub stays the privileged, two-value setup (easy in a Helm
chart); any OIDC provider can be added ad hoc with every OIDC parameter exposed. Access is either
pass/fail entry or app-specific roles, granted by OIDC identity or by group claims. The roles are an
enumerated list the embedding application passes in. Not committed, tagged or pushed: the user releases.

## Hard constraints
- Stdlib + bbolt only. No new module dependencies (JWT/JWKS verification by hand: RS256, ES256).
- Backward compatible for the six consumers (v0.10.1–v0.11.1): `auth.github` + `auth.allowlist` YAML load
  unchanged and behave as before (including the empty-allowlist-admits-all warning, legacy form only);
  `/callback` stays the redirect path registered in live GitHub OAuth Apps; `User` JSON tags in bbolt are
  never renamed (a stored user with no provider is GitHub); `transport.AuthProvider` signature unchanged;
  `NewAuthService(cfg)` still compiles (options are variadic); `ToolRegistry.Register(tool, fn)` still
  compiles.
- Verify consumers with a throwaway go.work in the scratchpad (GOWORK=…), never touching their go.mod.

## Config (auth.*)
```yaml
auth:
  enabled: true
  issuer: https://mcp.example.com          # this server, as OAuth AS (unchanged)
  storage: {dbPath: /data/oauth.db}
  github: {clientId, clientSecret, clientIdFile, clientSecretFile}   # legacy == providers[{name: github, type: github}]
  allowlist: {users, orgs, teams}                                     # legacy == one rule on provider github
  providers:                       # new; may be combined with legacy github (then no github entry here)
    - name: github                 # [a-z][a-z0-9-]{0,31}; prefix of principal ids; unique
      type: github
      displayName: GitHub
      clientId/clientSecret/clientIdFile/clientSecretFile
      baseURL: https://github.com          # optional, GitHub Enterprise Server
      apiURL: https://api.github.com       # optional
    - name: corp
      type: oidc
      displayName: Corp SSO
      issuerURL: https://login.example.com/realms/corp   # discovery: <issuerURL>/.well-known/openid-configuration
      clientId/clientSecret/clientIdFile/clientSecretFile  # secret optional (public client + PKCE)
      tokenEndpointAuthMethod: client_secret_basic|client_secret_post|none   # default basic if secret
      scopes: [openid, profile, email]     # default; "openid" forced
      claims:                              # dotted paths into the merged id_token(+userinfo) claims
        subject: sub                       # fixed; documented, not configurable
        username: preferred_username
        email: email                       # email_verified applies only when this is "email"
        name: name
        groups: groups                     # e.g. "realm_access.roles", "cognito:groups"; string or array
        usernameIsUnique: false            # (fix round 1) required for users: rules on this provider
      userInfo: false                      # also fetch userinfo_endpoint and merge (needed by some IdPs for groups)
      authParams: {prompt: select_account} # extra /authorize params (hd, domain_hint, acr_values…); cannot override reserved ones
      allowedAlgorithms: [RS256, ES256]    # default; never "none", never HS*
      caFile: ""                           # PEM for a private CA; else system roots
      audience: ""                         # extra accepted aud besides clientId (rare)
      allowedJWKSHosts: []                 # hosts besides the issuer's that jwks_uri (and userinfo_endpoint
                                           # when userInfo) may use
      requireVerifiedEmail: true           # emails/emailDomains rules need email_verified (IdP property); oidc only
  access:
    rules:                         # admitted iff >=1 rule matches; roles = union of matching rules' roles
      - provider: github
        users: [spirilis]          # github login (case-insensitive); oidc only with claims.usernameIsUnique
        roles: [admin]
      - provider: github
        orgs: [acme]               # github only: alias for groups "acme"
        teams: [acme/devs]         # github only: alias for groups "acme/devs"
      - provider: corp
        subjects: ["0b5c…"]        # exact sub
        emails: [a@x.com]          # requires email_verified=true (provider's requireVerifiedEmail, default true)
        emailDomains: [example.com]
        groups: [mcp-admins]       # from the groups claim (github: orgs and org/team)
        roles: [admin, writer]
      - provider: corp
        anyone: true               # explicit "every user this IdP authenticates"; warned at startup
    identityMaxAge: 168h           # refresh grant refused after this since the last browser login, so group
                                   # changes at the IdP take effect; 0 = refresh-token TTL (30d)
```
- Validation at NewAuthService (refuse to start): unknown provider in a rule; empty rule (no matcher); duplicate
  provider name; bad name; oidc without issuerURL/clientId; issuerURL not https (http only on loopback, which
  also lets that IdP's endpoints be http on loopback);
  `orgs`/`teams` on a non-github rule; a role not in the app's enumerated list; roles in config but app declared
  none; reserved authParams (client_id, redirect_uri, state, nonce, code_challenge*, response_type, scope).
- Also refused: `anyone: true` combined with other matchers; empty matcher entries (`users: [""]`); a team not
  `org/slug`; an email without `@`; `claims.subject` other than `sub`; algorithms other than RS256/ES256;
  tokenEndpointAuthMethod inconsistent with the secret; a `*File` secret that is unreadable or empty.
- Also refused (fix round 1, deviations): `users` on an OIDC rule unless the provider sets
  `claims.usernameIsUnique: true` (preferred_username may be chosen or changed by the user, OIDC Core 5.7);
  `emails`/`emailDomains` on a GitHub rule (they could never match); `requireVerifiedEmail` or `claims` on a
  GitHub provider (OIDC-only settings; `requireVerifiedEmail: false` would have let email rules match
  GitHub's unverified profile email).
- Matching: a rule matches when ANY of its matchers matches (the legacy allowlist's users/orgs/teams were
  alternatives). users and emails case-insensitive; subjects exact; emailDomains exact domain after the last
  `@` (no suffix match), verified email only; groups case-insensitive for GitHub providers, exact for OIDC.
  GitHub identities have EmailVerified=false, so email rules never match GitHub users. `email_verified` is
  applied only when `claims.email` is the standard `email` claim; any other path is unverified.
- Legacy `auth.allowlist` is exempt from the entry checks: malformed entries (empty user, team missing org or
  slug, `org/team` under orgs) are dropped and never match, as before, instead of refusing to start.
- An `access:` key that is present but null/empty (commented-out rules, Helm `null`) counts as the new form,
  so it never falls back to legacy admit-all. Deviation (fix round 1): detected in `config.LoadFromBytes` by
  walking the parsed yaml.Node, not by an `AuthConfig.UnmarshalYAML` hook, which re-decoded with a fresh
  decoder and so dropped an embedder's `KnownFields(true)` (a misspelt `allowlist` was then silently ignored
  and admitted everyone). Embedders decoding AuthConfig themselves get nil for a null `access:` (documented).
- Fail closed: new-form config with no rule for a provider admits nobody from it (warn at startup).
  Legacy form (`github`+`allowlist`, no `providers`/`access`) keeps today's semantics, warning included.

## Go API
```go
svc, err := auth.NewAuthService(cfg.Auth,
    auth.WithRoles(
        auth.Role{Name: "admin",  Description: "manage everything"},
        auth.Role{Name: "writer", Description: "create and edit"},
    ))
p, ok := auth.PrincipalFromContext(ctx) // *Principal
type Principal struct {
    ID       string   // stable: "github:<login>" legacy-compatible? -> see below
    UserID   string   // internal store id (unchanged meaning)
    Provider string   // "github", "corp"
    Subject  string   // github numeric id as string / oidc sub
    Username string   // github login / username claim
    Email    string
    EmailVerified bool
    Name     string
    Groups   []string
    Roles    []string // sorted, from current rules (evaluated per request)
}
func (p *Principal) HasRole(role string) bool
auth.HasRole(ctx, "admin") bool
svc.Roles() []auth.Role                      // what the app declared (for docs/UI)
svc.RolesFromContext(ctx) []string           // plugs into mcp.ServerConfig.RolesFromContext
```
- Principal.ID: github → `github:<login>` (lowercased login; bin-inventory's ids are lowercased, but
  mcp-kube-baker's and genome-vcf-mcp's keep the login's case, so README tells them to lowercase stored ids
  when switching); oidc → `<provider>:<sub>`. A GitHub login can be renamed and reclaimed, so the ID is not
  reassignment-safe; Provider+Subject is (documented). User records keyed for OIDC by (provider, issuer,
  sub), never email/username.
- Roles/admission evaluated in Middleware on every request from the stored identity snapshot + current rules:
  config edits apply immediately; a user no rule matches any more gets 403 insufficient_scope.
- Group snapshot is taken at browser login; refresh grant re-checks rules and refuses past identityMaxAge
  (invalid_grant → client re-runs /authorize). Documented residual staleness ≤ identityMaxAge.
- `UserFromContext` (transport.AuthProvider) still returns (UserID, login) — login = Username.
- Principal.ID prefix is the provider *name*; the provider type decides login (github) vs sub (oidc).
- Pre-v0.12 user records (no `last_login_at`) carry no groups, since the old callback never stored orgs/teams.
  If no rule matches such a record and some rule for its provider matches on groups (orgs/teams included),
  Middleware answers 401 (not 403) so the client signs in again and the login takes the snapshot; a 403 would
  strand org/team-admitted users after the upgrade. With no such rule a login cannot change the outcome, so
  it answers 403 as v0.11 did (fix round 1; genome-vcf-mcp's removed-user test pins it).
- Pre-v0.12 records read as issuer `https://github.com` (the only one v0.11 could produce), and a record is
  judged only while its issuer is its provider's current one (authorizeUser and the legacy login fallback),
  so pointing `github` at a GHES or redefining it as OIDC does not hand old records to the new user space. An
  issuer mismatch answers 401 (a login makes the user under the new issuer), not 403.
  Deviation (fix round 2): Principal.ID has no issuer, so the per-request check alone still let the new
  issuer's users take the old ones' ids. NewAuthService now refuses to start when the store holds users of a
  configured provider name from another issuer (pre-v0.12 records = github / https://github.com), and the error
  says to use a new provider name. Records of removed providers are ignored. The per-request check (401) stays
  as a second line for records written after startup. The guard lasts only as long as the store.
- Refresh grant: re-evaluates the rules (invalid_grant if the user is no longer admitted), and refuses once
  `now - last_login_at > identityMaxAge` (0 = RefreshTokenTTL, 30d). A pre-v0.12 record has no `last_login_at`;
  deviation (fix round 1): its age counts from the refresh chain's first refresh after the upgrade,
  `RefreshToken.LegacyAgeFrom` (`legacy_age_from`), carried across rotations. It is on the token so the grant
  never rewrites a user record a concurrent login may be updating. Upgrade consequence: before v0.12 a client
  could refresh forever; now every user re-runs the browser login at least every identityMaxAge (30 days by
  default), pre-v0.12 users within identityMaxAge of their chain's first refresh after the upgrade (so at
  most RefreshTokenTTL + identityMaxAge after it).
- GitHub login always fetches orgs and teams (per_page=100, following `Link: rel="next"` up to 10 pages, only
  within apiURL) so a rule added later finds them in the snapshot. Non-200 answers are errors now; a failed
  orgs or teams lookup is logged and leaves those groups out (login still succeeds), as the allowlist did.

## Flow
- `/authorize` (unchanged validation) → one provider: straight redirect; several: a chooser page (same CSP/style
  as consent.go) → `/authorize/provider` POST {request id, provider} → redirect. PendingAuthRequest gains
  Provider, Nonce, UpstreamVerifier (PKCE S256 toward the IdP, always for oidc).
- `/callback` for all providers; provider read from the pending request (state = request id, unchanged).
- OIDC callback: exchange code (with verifier) → id_token verify: alg allowlist, kid in cached JWKS, iss ==
  discovered issuer == configured issuerURL, aud contains clientId (+audience), azp == clientId when multiple
  aud, exp/iat/nbf with 60s leeway, nonce matches; optional userinfo merge (sub must match).
- Discovery/JWKS: lazy, background, single-flight on the service context with timeout + backoff; never on a
  request context; startup never fails because an IdP is down (that provider answers 503 until ready);
  jwks_uri must be https on the issuer's host unless `jwksURLHostCheck: false`... (keep: same host or
  explicitly allowed via `allowedJWKSHosts`); response size caps (1 MiB); JWKS refreshed on a timer (1h) and
  on an unknown kid at most once per minute; issuer mismatch in the discovery doc is fatal for that provider.
- GitHub becomes a provider implementation (orgs/teams fetched at login → Groups "org", "org/team").

### As built (step 2)
- `Provider` interface: `Name()`, `DisplayName()`, `Type()`,
  `AuthCodeURL(ctx, callback, state, nonce, pkceChallenge) (string, error)`,
  `Exchange(ctx, code, callback, verifier, nonce) (Identity, error)`. AuthCodeURL takes a ctx and returns an
  error (deviation from the sketch): an OIDC provider that is still fetching discovery answers
  `ErrProviderUnavailable` after a bounded wait (5s or the request ending), and /authorize answers 503 with
  Retry-After before storing anything.
- Discovery is lazy: no network I/O in NewAuthService; the first sign-in (or callback) starts one goroutine per
  provider on the service's context (`background`, stopped and waited for by Close). It retries with backoff
  1s→5m, then refreshes the JWKS hourly and on an unknown kid at most once a minute (a failed refresh keeps the
  old keys). Requests only wait on it. Fatal (no retry until restart): discovery issuer != issuerURL; jwks_uri,
  and userinfo_endpoint when `userInfo` is on (fix round 1: its unsigned claims decide admission), not https
  or not on the issuer's hostname / `allowedJWKSHosts` (hostnames compared without port). Other failures
  (unreachable, non-200, missing endpoints, authorization/token endpoints not https) are retried. The
  authorization and token endpoints may be on any host (some IdPs serve them elsewhere; what comes back is
  trusted only once the id_token verifies). http is accepted for any endpoint only on loopback and only when
  issuerURL itself is http on loopback (a local development IdP), so a document cannot aim the client secret
  or a bearer token at local services from an https issuer.
- Unknown-kid refresh waits for a fetch that *began* after it asked (fetch generation counter): one already
  in flight may hold the pre-rotation key set.
- HTTP to IdPs: redirects are not followed; bodies capped at 1 MiB; `caFile` is added to the system roots and
  an unreadable/empty caFile refuses to start.
- id_token: alg in allowlist checked first (none/HS* never reach verification); `crit` refused; RSA ≥ 2048 bits;
  EC P-256 point validated; ES256 raw r||s; kid matched (no kid: any key of the alg's type); iss exact; sub
  required; aud must contain clientId or the configured `audience` (either one suffices); azp must equal
  clientId when present and is required when aud has several values; exp and iat required, nbf optional, 60s
  leeway; nonce must match.
- Userinfo (when `userInfo: true`): JSON only (application/jwt refused); sub must equal the id_token's; merged
  over the id_token claims except iss/sub/aud/exp/iat/nbf/nonce/azp/auth_time/at_hash/c_hash/jti.
- Claims: a configured path is tried as a literal key first, then split on dots (longest key first), so
  `https://x/groups` and `cognito:groups` work; groups may be a string or an array of strings; `email_verified`
  may be a bool or "true"; `picture` → AvatarURL.
- GitHub provider: no PKCE or nonce sent to GitHub (no id_token; older GHES lacks PKCE; the client secret binds
  the code). `apiURL` defaults to `<baseURL>/api/v3` when baseURL is not github.com.
- Users: every login is looked up by the new `users_by_identity` index (provider NUL issuer NUL subject; issuer
  = OIDC issuerURL or GitHub baseURL), GitHub included, so github.com and a GHES with the same login are two
  users. Fallback for pre-v0.12 records: only for the provider named `github`, by login, and only if the record
  is a GitHub record of that provider, from the same issuer (pre-v0.12 records are github.com), with the same
  numeric id (or none): a renamed-then-reclaimed login does not inherit the old record and its consents. `GitHubLogin` (and its index) is set only for the provider named
  `github`. `User.Issuer` added (`issuer,omitempty`). `Storage` gained `GetUserByIdentity` (an exported
  interface; no consumer implements it). authorizeUser refuses a record whose stored issuer differs from the
  provider's current one (401 while the provider is configured, 403 once it is gone).
- /callback: dispatches on the pending request's provider; a request with none is accepted only when exactly one
  provider is configured (in flight across the upgrade), else 400. An IdP `error=` is relayed as access_denied
  without the IdP's description. Exchange failures → server_error (temporarily_unavailable when the provider is
  not ready). Consent screen names the provider's display name.
- Admin API (fix round 2, not in the original spec): `/admin/clients` was served to every admitted user. New
  `auth.WithAdminRole(role)` (validated against the declared roles in compileAccess) serves it only to holders
  of that role (403 otherwise). Without it, only the pure legacy form (`ResolvedAuth.LegacyForm`: no providers,
  no access block) keeps the v0.11 behaviour; a new-form config does not register the route. The route is the
  exact path `/admin/clients`, so the by-id GET and DELETE branches were never reachable through the mux;
  left as is. The example passes `WithAdminRole("admin")`.
- Chooser: same headers as consent (shared `setPageHeaders`), POST /authorize/provider {request, provider}, 8 KiB
  body, unknown provider / unknown or expired request → 400; choosing again re-binds nonce and verifier.

## mcp package (role-gated tools)
- `ServerConfig.RolesFromContext func(ctx) []string` (nil = no gating).
- `ToolRegistry.RegisterWithOptions(tool, fn, opts ...ToolOption)` (see As built: not a variadic on Register);
  `mcp.RequireRoles("admin", "writer")` (any-of).
- tools/list hides tools the caller lacks; tools/call on one → same -32602 as an unknown tool (no oracle).
  Applies to the compat (legacy) path too. When any tool is gated, list results get cacheScope "private".

### As built (step 3)
- Deviation: options go on a new `RegisterWithOptions(tool, fn, opts ...ToolOption)`; `Register(tool, fn)` keeps
  its exact signature. A variadic Register still compiles for direct calls, but onenote-mcp and youtube-mcp
  declare `Registrar` interfaces with `Register(mcp.Tool, mcp.ToolFunction)`, which a variadic method no longer
  satisfies (their builds failed against the tree with it).
- Gate = any-of over `RolesFromContext(ctx)`, read once per request. `RequireRoles()` with no roles hides the tool
  from everyone (fail closed); a set `RolesFromContext` returning nil hides every gated tool. Only a nil func
  turns gating off (stdio, UNIX, HTTP without auth).
- tools/list filters before paginating (cursors are offsets into the caller's own list). tools/call gates before
  `x-mcp-header` validation and requestState verification, whose errors would otherwise confirm the tool; the gate
  is checked again in `registry.call` under the lock that fetches the function, so a concurrent re-Register behind
  a gate cannot run for an unauthorized caller. Re-registering without `RequireRoles` ungates.
- cacheScope "private" applies to tools/list only, while `RolesFromContext != nil` and some tool is gated.
- Caller-independent, by design: server/discover declares `tools` whenever any tool is registered (gated or not);
  `notifications/tools/list_changed` goes to every listener and carries no params beyond `_meta`, so it names no
  tool (registering a gated tool is visible to role-less listeners only as "something changed").
- compat needs no code: `forward` and `StreamNotifications` call the inner server with the request ctx. Tests in
  `compat/gating_test.go` prove list, call (whole-response equality with an unknown tool) and listen.
- Example: roles admin/reader; `confirm_delete` gated to admin; `RolesFromContext` and `PrincipalFromContext`
  (`Principal.ID`) wired only in http mode with auth on (elsewhere no request carries a principal, so gating would
  hide the tool from everyone). Auth service now built before `mcp.NewServer`. `examples/go-mcp/main_test.go`
  loads config-oauth-example.yaml and starts NewAuthService with and without the declared roles.
- Docs deviation: the "Upgrading to v0.12.0" note says config- and API-compatible, not "fully backward
  compatible", and lists the behaviour changes from steps 1-2 (identityMaxAge ends refresh-forever, one 401 for
  org/team-admitted pre-v0.12 users, unreadable *File secrets refuse to start, GitHub lookup failures drop groups,
  GitHubLogin-based principal ids).

## Steps
- [x] config: Providers, Access, validation (+ legacy mapping) with table tests (`config.AuthConfig.Resolve`)
- [x] auth: Provider interface; GitHub provider (refactor, enterprise URLs, groups); OIDC provider (discovery,
      JWKS, id_token verify, userinfo, PKCE+nonce) with an httptest fake IdP
- [x] auth: rules engine + roles (WithRoles, validation, evaluation), Principal, context accessors; Middleware
      evaluates per request (403 insufficient_scope); GitHub callback decides through the engine
- [x] auth: chooser page; /callback dispatch; refresh-grant re-check + identityMaxAge; user store keyed by
      provider identity, legacy users read as github
- [x] mcp: RolesFromContext + RequireRoles gating (modern + compat), cacheScope private
- [x] example app: declares roles, one gated tool; config-oauth-example.yaml with github + oidc + rules
- [x] docs: README auth section (+ Upgrading to v0.12.0, consumption-skill pointer removed), HTTP-TRANSPORT.md,
      LEGACY-COMPAT.md note on gating
- [x] delete .claude/skills/generic-go-mcp-consumption (user, 2026-11-26): ~/src/skills/golang-mcp-2026-07-28 becomes
      the one build-or-migrate skill; its content is folded in there first
- [x] go vet, go test -race ./...; consumers build against the tree via go.work
      (step 2 run, 2026-11-26: bin-inventory, mcp-kube-baker, onenote-mcp, youtube-mcp pass; genome-vcf-mcp
      `TestOAuthOnlyEndToEnd/user_removed_from_the_allowlist_is_refused_per_request` fails: 401 "Sign in again",
      wants 403. Cause: step 1's Middleware branch answering 401 for records with no snapshot. Proposed narrow
      fix: 401 only when some rule for that provider has a groups/orgs/teams matcher (only then can a re-login
      change the outcome), else 403 as v0.11. Not applied.)
      (step 3 run, 2026-11-26: same five build, vet and test clean except the same genome-vcf-mcp case; a variadic
      `Register` broke onenote-mcp and youtube-mcp `Registrar` interfaces, hence `RegisterWithOptions`.)
      (fix round 1, 2026-11-26: the 401 narrowed to "a group rule exists for the provider" (or an issuer
      mismatch); all six consumers build, vet and test clean, genome-vcf-mcp's removed-user case included.)
      Migration note for docs (done in README "Upgrading to v0.12.0"): mcp-kube-baker, genome-vcf-mcp, bin-inventory and onenote-mcp build their principal
      as "github:"+User.GitHubLogin. GitHubLogin is empty for OIDC users and for GitHub providers not named
      `github`, so a consumer must move to auth.PrincipalFromContext before enabling such a provider, or all
      those users collapse into the principal "github:".
- [x] adversarial review (security, compat, correctness) and fixes

## Review
- Two review rounds (OIDC security, authz logic, compat, test quality): 19 findings, all fixed with tests that fail
  without the fix (see the deviations recorded above). Verified: gofmt, vet, go test -race, -count=20 on auth; all six
  consumers build, vet and test against the tree through a scratch go.work; example server end to end against a fake
  OIDC IdP (chooser, PKCE+nonce, roles, gated tool hidden and refused as unknown, admin API by role).
- Found while rebuilding the skill: tools/call accepted inputResponses with no requestState, skipping the signed
  round trip (a client could pre-confirm a confirm-before-act tool). Now -32602 before the tool runs
  (mcp/tools.go); TestMRTRRoundTrip covers it and fails with the check removed.
- README's `go get` line said @v0.2.0; now @v0.12.0.
- The repo-local skill is deleted; ~/src/skills/golang-mcp-2026-07-28 is the one build-or-migrate skill.

---

# v0.11.1: compact the OAuth store (2026-11-25) — DONE

From the mcp-kube-baker security audit: anonymous `/authorize` and `/register` traffic can grow the bbolt
file, which sweeping never shrinks, and a store failure made the refresh grant burn the token and panic.

- [x] `BoltStorage.Compact(ctx)`: copy live data to `<path>.compact` (`bolt.Compact`), close, atomic rename,
      reopen. Writes are gated for the whole run (`writeGate`), reads only for the swap (`dbMu`). Every
      storage method now goes through `view`/`update`.
- [x] `AuthService.CompactStore(ctx)`: sweep, then compact; returns `CompactResult`. Not scheduled by the
      library: the embedder runs it hourly or on SIGUSR1 (README "Keeping the token store small").
- [x] Refresh grant: mint the new tokens before deleting the old one; a store failure answers `server_error`.
- [x] Tests: flood + sweep + compact shrinks the file and keeps live data; write waits and read proceeds
      between copy and swap; no acknowledged write lost under concurrent load (-race); leftover temp file;
      cancelled run; refresh survives a failing store (panics without the fix).

Not done: no cap or rate limit on pending `/authorize` records (a cap lets an attacker block sign-ins for
the 10-minute TTL instead); `/register` slots can still be pinned; a POST form to `/authorize` is bounded
by the 64 KiB body limit, not the embedder's query limit.

# Skills extension: August draft -> released Beta spec (2026-11-25) — DONE

Target: `specification/beta/skills.mdx` in modelcontextprotocol/ext-skills (SEP-2640 Final,
extension stage Beta per SEP-3392). Claude Code >= 2.1.331 and claude.ai connectors consume it
(public beta, 2026-11-24). Acceptance: `@modelcontextprotocol/conformance@alpha` server skills
scenarios against the example over HTTP.

## Wire and API
- [x] `SkillResource.size` (required): byte length of the same bytes the digest covers.
- [x] `Skill.resources` is always present: an array, or the string `"dynamic"` (`Skill.Dynamic`).
- [x] `Skill._meta` (optional), from `SkillDef.Meta`.
- [x] `SkillDef.Dynamic`: list a generated skill without files.
- [x] Resolver output is validated before it is sent (shape, name, digest format, size).
- [x] Frontmatter is derived from the SKILL.md bytes; a supplied map that differs is rejected.
- [x] YAML -> JSON as a YAML 1.2 host parser reads it (unquoted dates stay strings).
- [x] Per-skill limits: 512 files, 16 MiB; `AllowOversizedSkills` opts out.
- [x] Declaring the extension always declares `resources`.

## Around it
- [x] Example serves skills in every mode (conformance needs a URL).
- [x] Legacy overlay: tests for `initialize` (extension + resources) and `size` on skills/list.
- [x] Comments, README, CLAUDE.md, consumption skill: Beta, clients exist, Claude's host limits.
- [x] `go test -race ./...`, `go vet`, `gofmt`; conformance run on 2026-07-28 and 2025-11-25.

## Review
- Conformance (`@modelcontextprotocol/conformance@alpha`, skills scenarios) against the example:
  45/45 as a 2026-07-28 client; 43/43 as a 2025-11-25 client through the overlay, the two
  cache-attribute checks skipped as not applicable before 2026-07-28. The v0.10.2 code fails
  `sep-2640-resources-size-required`, so the suite does discriminate.
- Same result against a scratch server with a nested skill, a `Dynamic` skill, a resolver-only
  skill and frontmatter holding an unquoted date, `014` and `yes`.
- MCP Inspector `--cli --method skills/list --verify`: every digest, size and frontmatter
  verified; the dynamic skill reported `unverifiable`, as it should be.
- Not tested: loading a skill in Claude or Claude Code. MCP skills are not available in the
  session type this work ran in.
- The legacy overlay still strips `ttlMs`/`cacheScope` from skills results. That is deliberate:
  the fields are undefined before 2026-07-28 and the conformance suite skips them there.

## Not doing
- No tag: a module tag is permanent and no Claude client has loaded these skills yet.

# Audit remediation — Skills (SEP-2640) & general codebase — DONE

Source: security/correctness audit (plan file take-a-look-at-encapsulated-creek.md).

## Fixes
- [x] G1 (HIGH): `auth/errors.go` — removed the `http.Redirect(w, nil, …)` nil-request panic
      (set Location directly); handle url.Parse error; reordered `handleAuthorize` so client +
      redirect_uri are validated FIRST and reported directly (never redirect an error to an
      unvalidated URI). Added `authErrorDirect`. Regression tests in auth/handlers_test.go.
- [x] G2 (MED, decision=ENFORCE): `authenticateClient` verifies client_secret for confidential
      (client_secret_post) clients in both grants; public clients (no stored secret) still pass
      on PKCE. `verifySecret` now constant-time and live. Tests cover wrong/missing/correct.
- [x] G3 (MED): `NewAuthService` logs a Warn when auth is enabled with an empty allowlist.
- [x] G4 (MED): `transport/http.go` — ReadHeader/Read/Idle timeouts (WriteTimeout omitted so
      it can't sever long-lived SSE), plus `http.MaxBytesReader` body cap (MaxBodyBytes,
      default 16 MiB) → 413. Tests: oversized→413, within-cap→200.
- [x] G5 (LOW): `internalErr` logs detail, returns generic "Internal error" (no raw Go text).
- [x] S1 (LOW): SkillRegistry `digests` map + pre-mutation guard rejects two skills publishing
      one file URI with different bytes (excludes a skill's own replacement). Tests added.
- [x] S2 (LOW): `Register`/`Unregister` hold the registry lock through `rr.mutateBatch`, so a
      skill is never listable before its files are readable (lock order is one-way, no deadlock).
- [x] S3 (VLOW): `DirectoryChildren` skips empty-segment children on degenerate prefixes.

## Verification
- [x] `gofmt -l .` clean, `go vet ./...` clean, `go test -race ./...` all green (fresh cache).
- [x] Example server builds.
- [x] New auth tests: denied authorize redirects (no panic); invalid redirect_uri / unknown
      client reported directly (no open redirect); token grant enforces client_secret.
- [x] New transport tests: oversized POST → 413 (handler not invoked); within-cap → 200.

## Review
Nine findings from the audit addressed. The only HIGH (G1) was a confirmed nil-request panic
that broke the entire OAuth error-redirect path and was unauthenticated-triggerable; the fix
also closes the latent open-redirect it masked by validating redirect_uri before redirecting.
G2 was resolved per the user's decision to enforce secrets. New tests were added for auth
(previously untested) and for the two mechanical protections (G4 body cap, S1 digest guard).
The skills code itself needed only low-severity hardening — the audit found it sound, and there
is no SQL/injection surface anywhere (BoltDB key/value).

Not done (out of scope / no user request): nothing committed; no new tag; config-file plumbing
for MaxBodyBytes was not added (the 16 MiB default protects every HTTP deployment, and the knob
is available on HTTPTransportConfig for embedders who need it).

# v0.10.0: mount /mcp on an embedder's own server (2026-10-17, for bin-inventory Phase 4)

- [x] `HTTPTransport.Handler(handler) http.Handler`: the /mcp endpoint (auth middleware included) for an
      embedder that owns its http.Server and mux; registers no routes; `buildMux` uses the same `mcpHandler`.
- [x] Legacy requests' JSON-RPC errors answer HTTP 200 (the 2026-07-28 status table is modern-only; a 404
      told 2025-11-25 clients their session was gone). Unknown-session 404 unchanged.
- [x] `responseRecorder.Unwrap` so http.ResponseController reaches the connection through it.
- [x] Docs: HTTP-TRANSPORT.md (mounting section, server timeout guidance, legacy status note), README,
      LEGACY-COMPAT.md, ExtraRoutes comment lists /consent.
- [x] Tests: Handler on an embedder mux (POST, own 405, Origin, embedder route), auth middleware only (no
      route registration), recorder Unwrap, legacy error → 200 vs modern → 404 (fails without the fix).

Known, not fixed here: `Start` sets `ReadTimeout: 30s`, and an expired read deadline cancels the request
context once net/http's background read starts, so SSE streams under `Start` likely end after ~30s.

# v0.10.1: dynamic client registration as MCP clients send it (2026-10-18)

Claude Desktop's custom connector failed at `POST /register` with 400 `invalid_client_metadata` "Invalid JSON":
`ClientRegistrationRequest.Scope` was `[]string`, but RFC 7591 §2 makes `scope` a space-separated string, and Claude
sends one (the metadata advertises `scopes_supported`).

- [x] `ScopeList`: accepts the string (and the old array form), written back as the RFC string; the response now
      carries `scope`. A decode failure names its cause instead of "Invalid JSON".
- [x] `token_endpoint_auth_method: "none"` (advertised in the metadata) registers a public client (no secret; PKCE is
      mandatory at /authorize; /token already treats a secret-less client as public). Others: client_secret_post.
- [x] `client_secret_expires_at: 0` whenever a secret is issued (RFC 7591 §3.2.1 requires it).
- [x] Tests: Claude's registration body (fails on v0.10.0 with the production error), array scope, numeric scope,
      public vs confidential registration and /token client authentication.

## v0.13.1: legacy clients' elicitation no longer reaches tools (2026-11-30)

Found while planning onenote-mcp's delete confirmation: `compat` forwarded a legacy client's
`roots`, `sampling` and `elicitation` to the inner server. A tool that asks only when
`HasElicitation()` (the house rule) then asked a legacy client that declared elicitation, and the
client got the MRTR refusal instead of the tool's fallback, contrary to LEGACY-COMPAT.md.

- [x] `capabilitiesToMeta` forwards extensions (minus Tasks) only.
- [x] Tests: `TestSessionCapabilitiesVisibleMidCall` rewritten (a probe tool sees no
      elicitation/sampling/roots/tasks, and does see a custom extension);
      `TestLegacyElicitationGetsToolFallback`; `TestDowngradeRefusesInputRequired` keeps the refusal
      covered now that `confirm_delete` no longer reaches it. The first two fail without the fix.
- [x] LEGACY-COMPAT.md, CLAUDE.md, README `go get` line; the skill's library-api.md and
      dual-stack-compatibility.md.

### Review
- Behaviour change, legacy sessions only: a tool with a capability check now takes its fallback; a
  tool without one still gets the refusal. Modern requests are untouched.
