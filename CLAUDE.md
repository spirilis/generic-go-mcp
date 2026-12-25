# generic-go-mcp

A reusable Go framework for building Model Context Protocol (MCP) servers with support for both stdio and Streamable HTTP transports.

This library implements MCP protocol version **2026-07-28**. That revision made MCP stateless: there is
no `initialize` handshake and no `Mcp-Session-Id` — every request carries its own protocol version,
capabilities, and identity in `params._meta`, and a legacy client's `initialize` request gets a
diagnostic error naming the versions this server supports rather than a session. See
[GOLANG-MCP-CONVERT-TO-2026-07-28.md](GOLANG-MCP-CONVERT-TO-2026-07-28.md) for the full design
rationale, the hard-cutover decisions this library makes, and a worked wire-to-Go-types example.
Roots, Sampling, and MCP's own Logging utility are deprecated upstream in this revision and are not
implemented here; Prompts are not yet implemented (see that document's "Out of scope" section).
Parameterized resources **are** implemented: RFC 6570 resource templates via
`resources/templates/list`, matched back to a concrete URI on `resources/read`, plus an opt-in
`completion/complete` provider for narrowing a template variable — see "Resource Templates" below.
The `io.modelcontextprotocol/skills` extension (SEP-2640 Final, extension stage **Beta**; Claude
and Claude Code load skills through it) is implemented as an **opt-in** surface: `skills/list`,
`skills/get`, and `resources/directory/read`, off entirely unless `ServerConfig.Skills` is set — see
"Skills" below. An optional `compat` package (off
by default) can additionally serve clients still on 2025-11-25 or earlier alongside this native
2026-07-28 support — see [LEGACY-COMPAT.md](LEGACY-COMPAT.md).

## Build Commands

### Building the Example Application

```bash
go build -o go-mcp ./examples/go-mcp
```

### Cross-Compilation
For static binaries without CGO dependencies:
```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o go-mcp ./examples/go-mcp
```

### Multi-Platform Docker Builds
Following multi-platform build practices, leverage Go's cross-compilation:
```dockerfile
# Build stage - use native platform
FROM golang:1.21 AS builder
WORKDIR /build
COPY . .
# Cross-compile for target platform
ARG TARGETPLATFORM
RUN CGO_ENABLED=0 go build -o go-mcp ./examples/go-mcp

# Runtime stage
FROM alpine:latest
COPY --from=builder /build/go-mcp /usr/local/bin/
ENTRYPOINT ["go-mcp"]
```

Build for multiple platforms:
```bash
docker buildx build --platform linux/amd64,linux/arm64 -t go-mcp:latest .
```

## Using as a Library

This framework is designed to be used as a library for building custom MCP servers:

```go
package main

import (
    "github.com/spirilis/generic-go-mcp/mcp"
    "github.com/spirilis/generic-go-mcp/transport"
)

func main() {
    // Create tool registry and register your tools
    registry := mcp.NewToolRegistry()
    registry.Register(myToolDef, myToolFunc)

    // Create MCP server with custom name/version
    server := mcp.NewServer(registry, &mcp.ServerConfig{
        Name:    "my-mcp-server",
        Version: "1.0.0",
    })

    // Create and start transport, then wait for the client to close stdin
    trans := transport.NewStdioTransport()
    trans.Start(server)
    <-trans.Done()
    trans.Stop()
}
```

## Architecture Overview

The framework follows a layered architecture pattern:

### Transport Layer (`transport/`)
Abstracts communication mechanisms (stdio, UNIX domain sockets, Streamable HTTP) behind a common
interface. Allows MCP servers to run in different environments without protocol-specific code changes.
Because the protocol is stateless, a transport may have several requests in flight concurrently on
the same connection (e.g. a long-lived `subscriptions/listen` alongside an ordinary `tools/call`), so
`HandleMessage` takes a `context.Context` (cancelled when the request should stop) and a
`ResponseWriter` (through which notifications and the final response are written), rather than
returning a single buffered response.

`Start` is non-blocking; `Stop` initiates shutdown, and what it waits for is each transport's own
business. A transport whose run can end on its own — currently only `StdioTransport`, whose input
reaching EOF is a real ending — additionally implements the optional `DoneNotifier` interface, so
transport-agnostic startup code can wait on it with a type assertion (the same optional-interface
pattern as `HeaderSetter`). `HTTPTransport` and `UnixTransport` deliberately do not: they end only
when `Stop` is called.

`transport.InputClosed(ctx)` returns a channel the stdio/UNIX binding closes when its connection's
input ends (EOF or read error), and nil elsewhere (HTTP), so it is safe to select on. Only a request
that waits on its client alone, like `subscriptions/listen`, returns on it; ordinary requests are
not cancelled at EOF, so `printf '{...}' | server` still gets its answer.

**Key Interfaces:**
```go
type Transport interface {
    Start(handler MessageHandler) error
    Stop() error
}

type DoneNotifier interface {
    Done() <-chan struct{} // closed when the transport's run has ended
}

type MessageHandler interface {
    HandleMessage(ctx context.Context, data []byte, w ResponseWriter)
}

type ResponseWriter interface {
    WriteNotification(method string, params interface{}) error
    WriteMessage(data []byte) error
}
```

### MCP Protocol Layer (`mcp/`)
Handles JSON-RPC 2.0 message parsing, validation, and routing. Manages tool definitions and their registration.

**Responsibilities:**
- JSON-RPC 2.0 request/response handling
- Tool definition schema
- Method routing
- Error handling per MCP specification
- Server name/version configuration
- Resource templates: RFC 6570 compilation and URI-to-variable matching (`mcp/templates.go`), which
  is hand-rolled rather than taken from a library so `mcp` stays pure standard library
- Optional completion provider plumbing (`mcp/completion.go`)
- MRTR `requestState` signs the input keys a retry may answer (`k`, `allowedInputKeys`); any other
  `inputResponses` key is dropped before the tool runs (`filterInputResponses`), max 16 keys / 1 MiB
- `subscriptions/listen` caps (256 URIs, 16 per principal (`MaxListensPerPrincipal`), 1024 total; the oldest listen is closed,
  never a refusal), a per-URI index for `resources/updated`, and the optional
  `ServerConfig.CanSubscribe`
- `x-mcp-header` checks walk the raw arguments (`resolveBoundPath`), refusing a case-variant or
  repeated key on a bound path, never match a JSON `null`, and compare integers exactly within
  ±(2^53−1); duplicated mirrored headers are a 400, `Mcp-Param-*` on legacy requests too
  (`transport/http.go`) (v0.15.1)
- Continuation hooks over MRTR (`mcp/continuation.go`) and the opt-in MCP Tasks extension
  (`mcp/tasks.go`, `mcp/taskstore.go`, `mcp/taskstore_bolt.go`). The bbolt task store is why `mcp`
  imports `go.etcd.io/bbolt`

### Legacy Compatibility Overlay (`compat/`)
Optional: serves MCP protocol revisions 2025-11-25 and earlier (the connection-scoped, `initialize`
handshake era) alongside this library's native 2026-07-28 support, for the duration of upstream's
migration window. Off by default; wraps an `*mcp.Server` (or any `transport.MessageHandler`) rather
than modifying it, so a server that never opts in is byte-for-byte the modern-only server described
everywhere else in this file. See [LEGACY-COMPAT.md](LEGACY-COMPAT.md).

**Responsibilities:**
- Per-request era detection (`compat.Claims` / `transport.DeclaresModernProtocol`)
- Legacy session lifecycle (handshake, TTL, teardown) — the modern stack has none. Sessions are
  bound to `Config.PrincipalFromContext`'s principal (another's id reads as unknown), capped at 256
  and 16 per principal without ever evicting another principal's active session (one idle for
  5 minutes may give way), hold at most 32 KiB of
  `initialize` params, and have one GET stream each
- Translating a legacy request into the modern wire shape and forwarding it to the inner handler
  unchanged, then downgrading the result back (stripping `resultType`/`ttlMs`/`cacheScope`/`_meta`).
  Resource templates, `completion/complete`, and the skills extension's three methods
  (`skills/list`, `skills/get`, `resources/directory/read`) are all era-neutral and share an
  identical params object across eras, so they are forwarded like any other method. Downgrading does
  not descend into nested values, so a skill's frontmatter and per-file digests and sizes survive
  untouched,
  and `capabilities.extensions` reaches the legacy handshake because `mcp.ServerCapabilities` has a
  typed field for it
- Refusing MRTR (`input_required`) results visibly to legacy clients, which have no way to answer one
- Not forwarding a legacy client's `roots`, `sampling` or `elicitation` to the inner server
  (`capabilitiesToMeta`), so a tool that checks `HasElicitation()` takes its fallback instead of
  asking a question the client cannot answer (v0.13.1)

### Auth Layer (`auth/`)
Implements authentication and authorization for HTTP/SSE mode.

**Components:**
- GitHub OAuth 2.0 Authorization Code flow
- Optional logos on the sign-in chooser's buttons (`auth/logo.go`, `auth.WithProviderLogos`): the
  application returns image bytes per provider, checked at startup and embedded as `data:` URIs. Only
  the chooser, and only when it has a logo, adds `img-src data:` to the CSP; the consent screen
  never does (v0.15.2).
- Per-client consent screen (`auth/consent.go`) before a client the operator did not list in
  `auth.clients` first receives a code. It closes the open-registration confused-deputy hole: see
  the README's "The consent screen". An approval is remembered per user, client and destination
  (`consentSubject` folds the destination into the user argument, so `auth.Storage` and every
  sweep stay unchanged): a client with several redirect hosts is asked about each (v0.14.1).
- At the 2000-client cap `/register` sweeps registrations unused for 15 minutes before refusing
  (`relieveClientPressure`); the `Sweeper` contract itself is unchanged (v0.14.1). It also evicts
  `NeverUsed` registrations (no code ever issued) older than 15 minutes even when a pending
  `/authorize` names them, and `/register` is rate limited overall (`registrationLimiter`, 120 burst then 60/min, 429; no
  per-address limit, since behind a proxy every request shares one address) (v0.15.0).
- Codes and tokens are stored under `tokenKey` (`sha256:` + hash), the record holding the hash too;
  `lookupByToken` falls back to the plaintext key for pre-v0.15.0 records, never for a value with
  `:` (remove after 2027-01-31). Code redemption and refresh rotation claim the record through the
  optional `TokenTaker` (get+delete fallback). A rotated refresh token is kept as a tombstone under
  `tombstoneKey` (a key no presented token is looked up by, so a store dropping fields cannot revive
  it); a replay is refused, and after `replayGrace` (60s) also revokes the family. That grace is an
  intentional decision recorded in SECURITY-DESIGN-DECISIONS.md, along with the other behaviours
  analyzers tend to report: keep that file current. RFC 7009 `/revoke`; PKCE is S256 only;
  `http` redirect URIs only to loopback; `auth.registration.enabled`, `auth.access.allowedClients`
  (`Principal.ClientID`); every unknown `auth:` key fails startup (v0.15.0).
- Token persistence (BoltDB by default; `auth.WithStorage` plugs in any `auth.Storage`, checked
  by the `auth/storagetest` conformance suite. Optional `Sweeper` / `UserIterator` interfaces.)
- `auth.FileStorage` (`auth/filestorage.go`, `auth.storage.type: file` + `dir`): a directory of
  one-JSON-file-per-record that several replicas share on a read-write-many volume. No locks and
  no in-memory state: atomic rename for writes, SHA-256 file names (a key is never a path), and
  a rename as the once-only claim in `TakePendingConsent`. Standard library only (v0.14.0).
- Store outages are 503 / `temporarily_unavailable`, never 401 / `invalid_grant`: only the
  not-found sentinels mean a token, client or user is gone (v0.13.2)
- Session management
- Authentication middleware

### Config Layer (`config/`)
Flexible configuration loading supporting multiple sources:

**Sources (in priority order):**
1. Mounted secrets (Kubernetes/Docker)
2. Environment variables
3. YAML configuration files
4. Defaults

### Logging Layer (`logging/`)
Structured logging with multiple levels and formats.

**Features:**
- Trace, Debug, Info, Warn, Error levels
- JSON and text output formats
- Header sanitization for security

## Key Patterns

### Transport Interface Pattern
Enables MCP servers to support stdio, UNIX domain sockets, and Streamable HTTP without duplicating
protocol logic. Implementations:
- `StdioTransport` / `UnixTransport` - newline-delimited JSON-RPC over stdin/stdout or a UNIX socket,
  sharing a common framing (`transport/stream.go`) that dispatches each message concurrently.
  Each message runs in a goroutine of that file's own, so it recovers there
  (`recoverHandler`): a panicking tool must not exit a stdio or UNIX server, and the request
  is answered `-32603`, because a client on a byte stream sees no connection drop and would
  wait for ever. HTTP relies on net/http's recover, where the client's connection ends.
  `StdioTransport` serves arbitrary streams via `NewStdioTransportWithStreams(in, out)` (nil means
  the process default), which is what makes the stdio path testable with `io.Pipe`; its `Done()`
  closes when the input reaches EOF and `Err()` then says whether that was clean. Its `Stop()`
  cancels in-flight requests and returns immediately — it does not wait for the read loop, which is
  parked in a blocking read nothing portable can interrupt, so `Stop(); <-Done()` is the spelling
  for "wait for it to unwind"
- `HTTPTransport` - a single POST-only `/mcp` endpoint; responds with a plain JSON object, or
  upgrades to a request-scoped `text/event-stream` the moment a handler emits a notification
  (progress, or a `subscriptions/listen` change notification)

`transport` has no dependency on `auth`: `HTTPTransportConfig.AuthService` is typed as the small
`transport.AuthProvider` interface (`RegisterRoutes`, `RegisterAdminRoutes`, `Middleware`,
`UserFromContext`), not `*auth.AuthService`. `auth.AuthService` satisfies it (see the compile-time
assertion in `auth/middleware.go`), so passing one just works, but `transport` — and therefore
`mcp`, which depends on `transport` — never pulls in `auth`'s BoltDB dependency. A consumer
importing only `mcp` + `transport` (stdio, or unauthenticated HTTP) therefore gets a dependency
graph of `transport` (pure standard library) plus one library: `gopkg.in/yaml.v3`, which `mcp`
imports for `SkillRegistry.LoadFS` to parse `SKILL.md` frontmatter. It was already a direct module
dependency by way of `config`, so nothing new enters `go.mod`, but `mcp` is no longer stdlib-only.
When wiring this up, only assign `AuthService` when auth is actually enabled: an
unconditionally-assigned nil `*auth.AuthService` is a typed nil that reads as non-nil through the
interface (`NewHTTPTransport` also guards against this defensively, but callers should get it
right rather than lean on that).

### JSON-RPC 2.0 Protocol Handling
All MCP messages follow JSON-RPC 2.0 specification. Every request also carries its protocol version,
capabilities, and (optionally) identity in `params._meta` — there is no separate handshake:
```json
{
  "jsonrpc": "2.0",
  "method": "tools/call",
  "params": {
    "name": "my_tool",
    "arguments": {},
    "_meta": {
      "io.modelcontextprotocol/protocolVersion": "2026-07-28",
      "io.modelcontextprotocol/clientCapabilities": {}
    }
  },
  "id": 1
}
```

### OAuth 2.0 Authorization Code Flow
For HTTP/SSE mode, implements GitHub OAuth:
1. `/authorize` validates the client, the exact redirect_uri and PKCE, then redirects to GitHub
2. `/callback` exchanges GitHub's code, loads the user, and checks the allowlist
3. Unless the client is in `auth.clients` or this user already approved it, `/consent` shows the
   consent screen, bound to the browser by a one-shot cookie, and waits for Approve
4. An authorization code is issued to the client's redirect_uri; `/token` redeems it with PKCE
5. Tokens are stored in BoltDB and validated by the `/mcp` middleware

### BoltDB for Token/Session Storage
Embedded key-value store for persisting:
- OAuth access tokens
- Refresh tokens
- Session data
- User preferences

### Context-Based Authentication Middleware
HTTP requests carry authentication context:
```go
func AuthMiddleware(next http.Handler) http.Handler {
    return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        // Extract and validate token
        // Store user info in context
        ctx := context.WithValue(r.Context(), "user", user)
        next.ServeHTTP(w, r.WithContext(ctx))
    })
}
```

## Reference Tools

The framework includes reference tool implementations demonstrating best practices. For brevity, the
`_meta` field required on every real request (see above) is omitted from the example bodies below.

### `date(timezone)`
Returns the current date/time for a specified timezone.

**Parameters:**
- `timezone` (string) - IANA timezone (e.g., "America/New_York")

**Example:**
```json
{
  "method": "tools/call",
  "params": {
    "name": "date",
    "arguments": {
      "timezone": "Asia/Tokyo"
    }
  }
}
```

### `fortune()`
Executes the local `fortune` CLI command and returns output.

**Parameters:** None

**Example:**
```json
{
  "method": "tools/call",
  "params": {
    "name": "fortune",
    "arguments": {}
  }
}
```

**Note:** Demonstrates safe CLI execution patterns with proper error handling and output capture.

### `confirm_delete(count)`
Reference implementation of **Multi Round-Trip Requests (MRTR)** — the pattern that replaced
server-initiated requests (sampling, elicitation, roots) in protocol version 2026-07-28. Servers can
no longer send their own JSON-RPC requests to the client; instead they return `resultType:
"input_required"` and the client retries the same call with the answer attached.

**First call** (no confirmation yet) returns an `input_required` result:
```json
{
  "resultType": "input_required",
  "inputRequests": {
    "confirm": {
      "method": "elicitation/create",
      "params": {"mode": "form", "message": "Delete 12 record(s)?", "requestedSchema": {"...": "..."}}
    }
  },
  "requestState": "<HMAC-signed opaque blob>"
}
```

**Retry** (new JSON-RPC `id`, same tool name/arguments, plus the client's answer and the echoed
`requestState`) completes the call:
```json
{
  "method": "tools/call",
  "params": {
    "name": "confirm_delete",
    "arguments": {"count": 12},
    "inputResponses": {"confirm": {"action": "accept", "content": {"confirm": true}}},
    "requestState": "<the exact blob from the previous response>"
  }
}
```

See `mcp.ToolRequest.NeedInput` / `ElicitResponse` (`mcp/tools.go`, `mcp/mrtr.go`) and
`examples/tools/confirm.go` for the Go side of this exchange.

### `slow_report(steps, step_ms)`
Reference implementation of a **long-running tool that works for every client**
(`examples/tools/slow_report.go`). It runs `steps` timed steps, calling `mcp.SetTaskStatus` at each,
then asks "include the raw samples?" with `req.NeedInputThen("format", state, ...)`. The `format`
hook (`SlowReportHooks`, folded in with `mcp.WithHooks`) builds the answer from the saved state.
- A client that declares the tasks extension gets a task handle after 2s (`Tool.Task.PromoteAfter`).
  It polls `tasks/get` and answers the question through `tasks/update`.
- A client without Tasks gets a plain blocking call, with the question as an MRTR round trip.
- A client without elicitation is never asked.

In every case the slow phase runs once. The example server enables Tasks in every mode
(`-task-store` names a bbolt file; the default is memory) and calls `server.Close` after the
transport stops.

### Resource Templates

`examples/go-mcp/main.go`'s UNIX-socket mode registers `mcp+unix:///env/{name}` as a resource
*template*: the environment is an unbounded keyspace, so the server advertises the shape through
`resources/templates/list` and the client expands it locally, then reads a concrete
`mcp+unix:///env/PATH`. It also attaches a `mcp.CompletionFunc` over `os.Environ()`, which is what
makes that server declare the `completions` capability at all.

Only two RFC 6570 forms are supported, and anything else is a `RegisterTemplate` error naming the
offending expression:

| Form | Matches |
|---|---|
| `{var}` | one path segment, never `/` |
| `{+var}` | one or more characters including `/`; **final expression only** |

Key behaviors: a concrete `Resource` always beats a template; templates match in registration order
(first match wins, so register the specific one first); `req.Vars` arrives percent-decoded;
`contents[0].uri` is always the concrete URI, never the template; template registration fires the
ordinary `notifications/resources/list_changed`; and a registry holding only templates still
advertises the `resources` capability. A handler returning `mcp.ErrResourceNotFound` (or wrapping it)
produces `-32602 "Unknown resource"` rather than `-32603` — absent is not a server fault, and empty
content is never the right way to say "not found".

See `mcp/templates.go`, `mcp/completion.go`, and the template API on `ResourceRegistry` in
`mcp/resources.go`.

### Skills (Beta — SEP-2640)

`examples/go-mcp/main.go` embeds `examples/go-mcp/skills/` and hands it to
`SkillRegistry.LoadFS` in every mode, which is what makes that server declare the
`io.modelcontextprotocol/skills` extension and answer `skills/list`, `skills/get`, and (because it
also sets `SkillsDirectoryRead`) `resources/directory/read`.

**Status.** SEP-2640 is Final and the extension is published at stage Beta
(`specification/beta/skills.mdx` in modelcontextprotocol/ext-skills, read 2026-11-25): a breaking
change is possible but expected to be rare. It is an extension, not part of the 2026-07-28 core
spec. Claude Code (v2.1.331+) and claude.ai connectors consume it in public beta. The single most
important design property is that `ServerConfig.Skills == nil` means *nothing changes*: no
capability key, no method answering anything but `-32601`.

**Acceptance test for any change here:** the skills scenarios of
`@modelcontextprotocol/conformance@alpha` against the example over HTTP, once as a 2026-07-28
client and once with `-legacy-compat` as a 2025-11-25 client:

```bash
go build -o /tmp/go-mcp ./examples/go-mcp && /tmp/go-mcp -config config-http.yaml -legacy-compat &
for s in enumeration manifest directory; do
  npx @modelcontextprotocol/conformance@alpha server --url http://127.0.0.1:8080/mcp \
    --scenario sep-2640-skills-$s --spec-version 2026-07-28 --force
done   # then again with --spec-version 2025-11-25
```

(`--force` is needed because extension scenarios are not on the spec timeline. On 2025-11-25 the two
cache-attribute checks are skipped as not applicable.)

Two rules from the specification that the code must never soften:

1. **`skill://` is not privileged.** A server MAY serve skills under any scheme native to its domain,
   so nothing inspects or requires a scheme.
2. **Skill-ness is established only by `skills/list`/`skills/get`.** The library must never
   synthesize a skill entry by scanning the resource registry for a URI shape.

Key behaviors: a skill's files ARE resources, registered through the same `ResourceRegistry`, so
`resources/read` serves them and registration fires the ordinary
`notifications/resources/list_changed` — once per skill, not once per file, via the unexported
`ResourceRegistry.mutateBatch`. **Everything a host verifies is derived from the file bytes, never
supplied by a caller**: the `sha256:` digest, the `size`, and the entry's `frontmatter` (parsed
from the `SKILL.md`; a supplied `SkillDef.Frontmatter` that differs is an error). Frontmatter is
converted by `yamlJSONValue` under the YAML 1.2 core schema, not by yaml.v3's own resolution, because
hosts re-parse the file and compare field by field; `TestFrontmatterIsWhatAYAML12HostParserReads`
pins it against output from the npm `yaml` package. An entry's `resources` is always on the wire: the
manifest array, or the string `"dynamic"` (`Skill.Dynamic`, custom `MarshalJSON`). `Register` refuses
a skill over `MaxSkillResources` (512) or `MaxSkillBytes` (16 MiB) unless `AllowOversizedSkills`. A
configured `SkillRegistry` always declares the `resources` capability too. The last path segment of
a skill's URI must equal its frontmatter `name`. Nested skills publish flat and share files with the
enclosing skill, which is why `SkillRegistry` refcounts file URIs. `skills/get` falls back to an
optional `SkillResolver` for unenumerable catalogs; that resolver owns its own digests and sizes,
must be paired with a `ResourceTemplate` to keep the files readable, and its entry goes through
`validateSkillEntry` before it is sent (`-32603` if invalid). `resources/directory/read` derives
direct children lexically from registered resource URIs rather than bookkeeping directories, so it
is scheme-agnostic and cannot go stale; a directory with no registered descendants and one that
never existed both answer `-32602`. `skills/list`, `skills/get` and `resources/directory/read` all
carry the required `ttlMs`/`cacheScope` (list TTL). The extension defines no skills notification and
none is invented here.

See `mcp/skills.go` (types, registry, loader, handlers), `DirectoryChildren` and `mutateBatch` in
`mcp/resources.go`, and the `Skills` / `SkillsDirectoryRead` fields on `ServerConfig`.

### MCP Tasks (`io.modelcontextprotocol/tasks`, SEP-2663) and continuation hooks

**What it is.** In the 2026-07-28 Tasks extension the server decides per call whether a
`tools/call` becomes a task, and only when that request's `clientCapabilities.extensions` declares
it. The flow:
- The server answers with a flat `CreateTaskResult` (`resultType: "task"`).
- The client polls `tasks/get` and answers mid-task questions with `tasks/update`
  (`inputRequests`/`inputResponses`, MRTR-shaped).
- It stops a task with `tasks/cancel`.

There is no `task` request param, no per-tool declaration on the wire, and no `tasks/list` or
`tasks/result`. Those were 2025-11-25 core Tasks, which is not implemented.

**Rules the code must never soften:**
1. **Blocking mode is the baseline.** A request that does not declare the extension takes the
   pre-Tasks path exactly. No `tools/call` ever answers `-32021` for a missing tasks extension, and
   no option makes Tasks required. Many clients (kagent agents, `claude -p`, everything through
   `compat`) never declare it.
2. **`ServerConfig.Tasks == nil` changes nothing:** no capability, and `-32601` for `tasks/*`.
3. **A continuation re-enters the *registered* function** with `req.Continuation` set, never a
   separately registered hook. Applications wrap every handler at `Register` time (quotas, audit
   logs, deadlines), and a hook must not bypass that. `WithHooks` is a pure combinator for the
   same reason.
4. **Task logs carry id, tool, status, duration and principal only:** never arguments, state or
   results. The id is an 8-character prefix: a task id is a bearer token. That holds for error
   text too, since errors are logged (the `Mcp-Name` mismatch error for `tasks/*` names no value).
5. **A task cap is never a refusal.** Over `MaxPerCaller` or `MaxActive`, and for a call carrying
   more than `MaxInputBytes`, `start` hands the call back and it runs blocking. Abandoned tasks
   hold slots for hours (clients do not cancel what they abandon), and a refusal would lock a
   caller out of the tool for that long.
6. **Nothing a tool does may take the process down from a task's goroutine**, which has no HTTP
   server above it to recover. `callTool` recovers the tool; `encode` recovers result encoding and
   runs before the lock; `execute` recovers everything after. A nil result, typed nil included,
   is an error in both modes (`isNilResult`). The same holds off the task path: the stream
   transport recovers its per-request goroutine, and the router answers `-32603` for a result
   that does not encode (a NaN in `structuredContent`) instead of writing nothing.
7. **Every task run is bounded.** Its context ends when the tool returns, and at `MaxRunTime`.
   Never start a run on a context with no deadline: `newRun` is the only place that makes one.
8. **The manager never keeps or mutates a value the tool owns.** It copies the `InputRequests` of
   an ask (`askLocked`); answered keys are deleted from the copy.

**Key behaviors.**
- **Promotion and handoff.** A tool opts in on its definition (`Tool.Task`, `json:"-"`).
  - The call runs in a goroutine on `context.WithoutCancel(reqCtx)` with a deadline of its own
    (`newRun`: `MaxRunTime`, 1h by default), and the handler waits `PromoteAfter`.
  - It returns the result inline if it finishes in time, an inline MRTR `input_required` if the
    tool asks in time, and otherwise persists the record and returns `CreateTaskResult`.
  - The handoff is guarded by `taskRun.mu`. Lock order is `taskRun.mu` → `taskManager.mu` →
    `taskCtx.mu` or the tool registry's lock.
  - A call is not promoted when its request context is already done, or when `Unregister`
    removed its tool meanwhile (`taskRun.revoked`): it is cancelled and answers "Unknown tool".
- **Context helpers.** `InTask(ctx)` is true from the tool's first line for a promotable call.
  `SetTaskStatus(ctx, msg)` feeds `statusMessage`.
- **Outcomes.**
  - An `isError` result is `completed`. A Go error is `failed`, and so are a panic, a nil
    result, a result that cannot be encoded, and a run past `MaxRunTime` (`watch`/`expireRun`
    fail the task at the deadline even when the tool ignores its context). `cancelled` comes from
    `tasks/cancel`, from `Unregister`, or from an input timeout.
  - `Unregister` cancels the tool's unfinished tasks and stops inline calls from being promoted.
    It does not withdraw finished results: they stay collectable by their caller until
    `Retention`. Re-`Register` cancels nothing, and the continuation runs the new function.
  - Input keys are unique for a task's lifetime: a re-asked key fails the task.
- **Resuming input.** `tasks/update` resumes once every outstanding key is answered. It calls the
  hook with this ask's answers and the saved state; a plain `NeedInput` tool is instead re-run with
  every answer so far, including the answers an MRTR retry arrived with before it was promoted.
  The resumed call's context, `Meta` and `ClientCapabilities` come from the `tasks/update`
  request.
- **Limits.**
  - Caps count live goroutines plus tasks waiting for input. A cancelled tool that ignores its
    context keeps its slot. Over a cap the call runs blocking (rule 5).
  - `MaxInputBytes` (1 MiB) bounds the arguments plus answers an unfinished task holds.
  - The state cap is 8 KiB, and an ask holds at most 16 keys, in both modes. A task also asks at
    most 16 keys in all: Claude Code ignores keys beyond 16, so a 17th fails the task at once
    rather than waiting.
  - `MaxFinishedBytes` (64 MiB) bounds finished tasks, oldest dropped first; the caps bound only
    unfinished ones. Trimming and the sweep release memory even when the store's delete fails:
    a full volume refuses deletes and new results alike, and those results wait in memory.
  - A failure the library causes (restart, shutdown, oversized result, overtime, a lost outcome)
    puts its actionable sentence in `error.message`, which is what Claude Code hands the model.
  - A running task is stored without its arguments.
  - **The sweep runs on a `time.AfterFunc` timer**, armed only while something can expire and
    stopped by `Close`. There is no standing goroutine, and expiry does not wait for traffic.
    It deletes by id from the manager's index (`deleteAll`); the store is scanned only at open.
  - **A finished record the store refuses** (a full volume) is kept in `unsaved`, so the client
    still gets its result. A stored record that is not terminal and not active reads `failed`
    ("lost"), never `working`.
- **MRTR hooks.** A hook asked for outside a task rides the signed `requestState` (`c`, `s`, `n`).
  Its nonce makes it single-use and is spent only once the call is sure to run.
- **Stores.**
  - **Memory**, the default: nothing touches disk.
  - **`StorePath`**, the library's own bbolt file. It keeps finished tasks, tasks waiting for input
    (which resume after a restart), nonces, and the signing key when none is configured. A record
    left `working` reads `failed` after a restart. The file is compacted at open.
  - **An unopenable store turns Tasks off, logged and reported by `Server.TasksError()`**, and every
    tool still works blocking.
- **Shutdown.** `Server.Close(ctx)` stops taking tasks, cancels and waits, fails what is still
  running, and closes the store.
- **Compat** strips the extension from the legacy handshake and from forwarded capabilities.
- **Deployment.** Task state lives in one process, so deploy a single replica.

Not implemented: `notifications/tasks` and `taskIds` on `subscriptions/listen` (optional; Claude
Code polls; the listen acknowledgment already omits `taskIds`), and URL-mode elicitation helpers.

**Acceptance test for any change here:** the conformance suite's `tasks-*`,
`input-required-result-*` and `server-stateless` scenarios against `examples/conformance`. That
server serves the fixture tools those scenarios call by name; it has no auth and no compat.

```bash
go build -o /tmp/conf ./examples/conformance && /tmp/conf -port 3001 &
for s in tasks-lifecycle tasks-capability-negotiation tasks-wire-fields tasks-request-state-removal \
         tasks-mrtr-input tasks-request-headers tasks-dispatch-and-envelope tasks-mrtr-composition; do
  npx @modelcontextprotocol/conformance@alpha server --url http://127.0.0.1:3001/mcp --scenario $s --force
done
```

As of 0.2.0-alpha.12 (2026-11-30), all of these pass, as do `server-stateless` (29/29) and every
`input-required-result-*` scenario but three. The expected exceptions:
- **`tasks-required-task-error` fails by design.** It wants a "task-required" tool that refuses
  blocking clients, and rule 1 above forbids one.
- **`tasks-status-notifications`** is skipped by the suite itself.
- **`input-required-result-non-tool-request`** fails: there are no prompts.
- **Two MRTR warnings** (`missing-input-response`, `ignore-extra-params`) come from the v0.12.0 rule
  that refuses `inputResponses` without a `requestState`.

See `mcp/tasks.go`, `mcp/continuation.go`, `mcp/taskstore*.go`, `examples/tools/slow_report.go`.

## Project Structure

```
generic-go-mcp/
├── config/               # PUBLIC: Configuration types and loading
├── logging/              # PUBLIC: Structured logging
├── auth/                 # PUBLIC: OAuth authentication (HTTP mode)
│   └── storagetest/      # PUBLIC: conformance suite for a custom auth.Storage
├── transport/            # PUBLIC: Transport abstractions (stdio, HTTP/SSE)
├── mcp/                  # PUBLIC: MCP protocol implementation
├── compat/               # PUBLIC: Optional legacy (2025-11-25 and earlier) compatibility overlay
├── examples/             # Example implementations
│   ├── go-mcp/           # Example MCP server application
│   │   └── skills/       # Embedded demonstration skill (Skills extension, every mode)
│   ├── conformance/      # Fixture server for the conformance suite's tasks/MRTR scenarios (test-only)
│   └── tools/            # Reference tools (date, fortune, confirm_delete/MRTR, slow_report/Tasks)
├── CLAUDE.md             # This file
└── go.mod                # Go module definition
```

All packages under the root are public and importable by third-party code, enabling you to build custom MCP servers using this framework as a library.

## Development Guidelines

1. **Transport Independence:** Tools should not depend on transport implementation details
2. **Error Handling:** Follow JSON-RPC 2.0 error codes and MCP error conventions
3. **Security:** Never log tokens or sensitive data; use secure token storage
4. **Testing:** Write tests for both stdio and HTTP/SSE transports
5. **Configuration:** Support all config sources (files, env vars, secrets)
