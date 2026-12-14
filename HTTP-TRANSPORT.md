# Streamable HTTP Transport Guide

## Overview

The Streamable HTTP transport (MCP protocol version 2026-07-28) lets an MCP server run as a network
service. As of this protocol revision, MCP is **stateless**: there is no session, no handshake, and no
standalone SSE channel. The server exposes exactly one endpoint — `POST /mcp` — and every request is
self-contained.

* Each JSON-RPC request is its own HTTP POST.
* The server answers with either a single JSON object, or (only if the handler emits at least one
  notification — progress, or a change notification on a `subscriptions/listen` stream) a
  request-scoped `text/event-stream`.
* There is no `Mcp-Session-Id`, no `GET`/`DELETE` on `/mcp`, and no persistent connection to manage.
  `GET` and `DELETE` return `405 Method Not Allowed`.

See [GOLANG-MCP-CONVERT-TO-2026-07-28.md](GOLANG-MCP-CONVERT-TO-2026-07-28.md) for the full protocol
background and a worked example spanning discovery, a plain tool call, Multi Round-Trip Requests, and
subscriptions.

## Configuration

Create a configuration file (e.g., `config-http.yaml`):

```yaml
server:
  mode: "http"
  http:
    host: "0.0.0.0"        # Listen on all interfaces (default)
    port: 8080              # Port number (default: 8080)
    allowed_origins: []     # Optional Origin allow-list; see "Origin Validation" below
```

## Starting the Server

```bash
./go-mcp -config config-http.yaml
```

```
time=... level=INFO msg="Starting MCP server in HTTP mode" host=0.0.0.0 port=8080
time=... level=INFO msg="HTTP server listening" addr=0.0.0.0:8080 transport="Streamable HTTP"
```

## Required Headers

Every POST to `/mcp` (other than a legacy `initialize` request — see below) **must** carry:

| Header | Value | Required for |
| --- | --- | --- |
| `MCP-Protocol-Version` | Must match `params._meta["io.modelcontextprotocol/protocolVersion"]` in the body | every request |
| `Mcp-Method` | Must match the body's `method` | every request |
| `Mcp-Name` | Must match `params.name` or `params.uri` | `tools/call`, `resources/read`, `prompts/get` |
| `Mcp-Name` | Must match `params.taskId` | `tasks/get`, `tasks/update`, `tasks/cancel` (the Tasks extension) |

A missing or mismatched header is rejected with `400 Bad Request` and a JSON-RPC error, code `-32020`
(`HeaderMismatch`) — the request never reaches the tool/resource handler. If `Mcp-Name`'s value isn't
plain ASCII (or happens to collide with the encoding's own sentinel pattern), encode it with the
base64 sentinel format: `Mcp-Name: =?base64?<base64>?=`.

For `tasks/*` the mismatch error names the header and the field but neither value: a task id is a
bearer token, and this error is logged.

Every request body must also carry, inside `params._meta`:

```json
{
  "io.modelcontextprotocol/protocolVersion": "2026-07-28",
  "io.modelcontextprotocol/clientCapabilities": {}
}
```

`io.modelcontextprotocol/clientInfo` is optional but recommended. A request missing a required `_meta`
field is rejected with JSON-RPC error `-32602` (`Invalid params`).

## Example Session

No handshake — call whatever you need directly. `server/discover` is the closest analogue to the old
`initialize`, useful for learning the server's capabilities up front, but it's optional.

```bash
curl -X POST http://localhost:8080/mcp \
  -H "Content-Type: application/json" \
  -H "MCP-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: server/discover" \
  -d '{
    "jsonrpc": "2.0", "id": 1, "method": "server/discover",
    "params": {"_meta": {
      "io.modelcontextprotocol/protocolVersion": "2026-07-28",
      "io.modelcontextprotocol/clientCapabilities": {}
    }}
  }'
```

```bash
curl -X POST http://localhost:8080/mcp \
  -H "Content-Type: application/json" \
  -H "MCP-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/call" \
  -H "Mcp-Name: date" \
  -d '{
    "jsonrpc": "2.0", "id": 2, "method": "tools/call",
    "params": {
      "name": "date", "arguments": {"timezone": "America/New_York"},
      "_meta": {
        "io.modelcontextprotocol/protocolVersion": "2026-07-28",
        "io.modelcontextprotocol/clientCapabilities": {}
      }
    }
  }'
```

Both return a single JSON object immediately — no SSE connection to open first, no session ID to
capture.

Run `./test-http.sh` for a scripted version of this session, including the header-validation and
legacy-`initialize`-diagnostic error cases.

## When the Response Is an SSE Stream

The server responds with `Content-Type: text/event-stream` only when the request needs to carry
notifications before its final result:

* A tool call that reports `notifications/progress` while it runs.
* `subscriptions/listen`, which never sends a single result at all — its response stream stays open
  and delivers `notifications/tools/list_changed`, `notifications/resources/list_changed`, and
  `notifications/resources/updated` (whichever the request opted into) until the client disconnects,
  or until the server closes it to stay within its caps (at most 256 URIs per listen, 16 listens
  per principal, 1024 in all; the oldest is closed with a `resultType: "complete"` result).

The two `list_changed` notifications are emitted automatically whenever a registry is mutated at
runtime. `notifications/resources/updated` — opted into by naming URIs in the request's
`notifications.resourceSubscriptions` array, and carrying `{"uri": "..."}` — cannot be automatic: a
resource's content is produced on demand by server code that the library cannot inspect. The server
announces it explicitly with `ResourceRegistry.NotifyUpdated(uri)`. URIs are matched exactly, so a
client hears only about the URIs it actually named. Re-registering an existing URI also fires it,
since the replacement may have swapped the content function.

Every event is a `data: <JSON-RPC message>` line. There is no event `id` and no `Last-Event-ID`
resumability — this protocol revision does not support resuming a broken stream; re-issue the request
instead. Long-lived streams periodically emit a `:` keep-alive comment line, which conforming clients
must ignore.

## Notifications (Client → Server)

A JSON-RPC message with no `id` is a notification. The server responds `202 Accepted` with an empty
body. In practice this protocol revision defines no client-to-server notification carried over
Streamable HTTP — request cancellation, in particular, is signaled by closing the request's own
response stream, not by sending `notifications/cancelled` (that notification is stdio/UNIX-only).

## Origin Validation

Per the transport's DNS-rebinding protection, the server validates the `Origin` header on every
request that includes one (requests without an `Origin` — i.e. not from a browser — are always
allowed):

* If `http.HTTPConfig.allowed_origins` is unset, only `http(s)://localhost` and `http(s)://127.0.0.1`
  are accepted.
* Set `allowed_origins: ["https://your-app.example.com"]` to allow specific origins, or `["*"]` to
  allow any (e.g. behind a trusted reverse proxy that already restricts access).

A disallowed `Origin` gets `403 Forbidden`. The check, the CORS headers and the answer to an
`OPTIONS` preflight run before the auth middleware (since v0.15.0), so a browser's preflight
succeeds without a token and a foreign `Origin` is refused even with a valid one.

## Error Handling

| Condition | HTTP status | JSON-RPC error code |
| --- | --- | --- |
| Disallowed `Origin` | 403 | — |
| `GET` or `DELETE` on `/mcp` | 405 | `-32601` |
| Missing/mismatched required header | 400 | `-32020` (`HeaderMismatch`) |
| Missing/invalid `_meta` field | 400 | `-32602` (`InvalidParams`) |
| Unsupported protocol version | 400 | `-32022` (`UnsupportedProtocolVersion`), `data.supported` lists what this server accepts |
| Missing client capability needed for MRTR | 400 | `-32021` (`MissingRequiredClientCapability`) |
| Legacy `initialize` request | 404 | `-32601`, `data.supported` names the versions this server speaks |
| Unknown method | 404 | `-32601` |
| Unknown tool/resource name | 200 | `-32602` (never the retired `-32002`) |
| Tool execution failure | 200 | not a JSON-RPC error — `isError: true` in the result, so the model can see and self-correct |

The table is the 2026-07-28 binding. With the [legacy overlay](#legacy-compatibility-overlay) on, a
JSON-RPC error answering a request the overlay claimed travels in a `200` response instead: the
connection-scoped revisions carry errors in the body, and a `404` there tells the client its session
is gone and it must re-`initialize`. Only an unknown `Mcp-Session-Id` is a legacy `404`.

## Serving your own endpoints alongside `/mcp`

There are two ways to share a listener with `/mcp`: let `Start` own the `http.Server` and hand it
extra routes (`ExtraRoutes`, below), or own the server yourself and mount the endpoint `Handler`
returns ([next section](#mounting-mcp-on-your-own-server)).

`HTTPTransportConfig.ExtraRoutes` is the seam for the endpoints that need to share the transport's
listener — Kubernetes liveness/readiness probes, a Docker `HEALTHCHECK`, a metrics scrape:

```go
tr := transport.NewHTTPTransport(transport.HTTPTransportConfig{
    Host: "0.0.0.0",
    Port: 8080,
    ExtraRoutes: func(mux *http.ServeMux) {
        mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
            w.Write([]byte(`{"status":"healthy"}`))
        })
        mux.HandleFunc("/ready", func(w http.ResponseWriter, r *http.Request) {
            w.Write([]byte(`{"status":"ready"}`))
        })
    },
})
```

The hook runs **before** `/mcp` and any auth routes are registered, so a pattern collision panics at
startup instead of silently shadowing an endpoint the protocol depends on. That means the embedder
must not claim `/mcp`, and — when `AuthService` is set — must not claim `/authorize`,
`/authorize/provider`, `/token`, `/callback`, `/consent`, `/register`, `/admin/` or `/.well-known/`
either.

Routes registered here are **not** behind the auth middleware: that wraps `/mcp` alone. A health
endpoint should stay unauthenticated (a probe has no token), but do not use this hook for anything
that needs protecting.

Leaving `ExtraRoutes` nil is byte-for-byte the behavior this transport had before the field
existed — an unmatched path is a plain `404`.

## Mounting `/mcp` on your own server

An application that already runs an `http.Server` (its own REST API, a web UI, OAuth routes it
registers itself) mounts the endpoint instead of calling `Start`:

```go
tr := transport.NewHTTPTransport(transport.HTTPTransportConfig{
    AuthService:    authService,    // optional: its Middleware guards /mcp
    AllowedOrigins: allowedOrigins,
    LegacySessions: legacySessions, // optional: compat.Overlay.LegacySessions()
})
mux.Handle("/mcp", tr.Handler(handler)) // no method in the pattern: the endpoint answers its own 405s
if authService != nil {
    authService.RegisterRoutes(mux) // Handler registers nothing but what it returns
}
```

`Handler` honors `AllowedOrigins`, `LegacySessions`, `MaxBodyBytes` and `AuthService` (as the
middleware in front of `/mcp` only); `Host`, `Port` and `ExtraRoutes` are ignored, and `Start` must
not also be called. Mount it at exactly `/mcp`: the OAuth protected-resource metadata names
`Issuer + "/mcp"`.

Your server's timeouts must not cut the long-lived responses. A `subscriptions/listen` response
and a legacy `GET` stream are SSE streams that stay open, and a blocking `tools/call` from a client
without the Tasks extension may run for minutes:

- leave `WriteTimeout` unset (or clear the write deadline per request with
  `http.ResponseController`);
- `ReadTimeout` is safe. The handler reads the whole request body before dispatching, and net/http
  clears the read deadline when it starts its background read at the end of the body, so the
  deadline never cancels a request context. `TestLongBlockingCallOutlivesReadTimeout` holds this,
  verified on Go 1.24.0, 1.26.6 and 1.27.2. `Start` uses `ReadTimeout: 30s` only against slow
  senders;
- make sure any middleware `ResponseWriter` wrapper implements `http.Flusher` (forwarding to the
  wrapped writer), or SSE events sit in the buffer;
- an open stream ends when its request context does, so cancel long-lived requests from
  `http.Server.RegisterOnShutdown` if `Shutdown` should finish promptly.

## Legacy compatibility overlay

Everything above describes this transport with `HTTPTransportConfig.LegacySessions` left unset (the
default) — a client speaking 2025-11-25 or earlier cannot get past `initialize`. The optional `compat`
package restores a legacy-compatible surface on this same `/mcp` endpoint when wired in; see
[LEGACY-COMPAT.md](LEGACY-COMPAT.md) for the full story. In short:

| | compat off (default) | compat on |
| --- | --- | --- |
| `POST /mcp` | 2026-07-28 only | both eras, selected per request |
| `GET /mcp` | `405` | standalone SSE stream, scoped to a live session; one per session, a newer GET ends the older |
| `DELETE /mcp` | `405` | session teardown → `204` |
| `Mcp-Session-Id` | ignored, never echoed | validated on legacy requests; minted at a legacy handshake |
| Header validation (`MCP-Protocol-Version`, `Mcp-Method`, `Mcp-Name`) | every non-`initialize` request | modern requests only |
| CORS | `Access-Control-Allow-Methods: POST, OPTIONS` | adds `GET, DELETE`, and exposes `Mcp-Session-Id` |

A `LegacySessions` that also implements `LegacySessionsForCaller` is asked with the request's
context, so a session can be bound to the principal that created it
(`compat.Config.PrincipalFromContext`): to anyone else its id answers `404` exactly as an unknown one
does. compat's store implements it; `LegacySessions` itself is unchanged.

With compat off, this binding is byte-for-byte what the rest of this document describes — that's a
deliberate, tested property, not an incidental one.

## Authentication

Set `HTTPTransportConfig.AuthService` (an `*auth.AuthService`, through the `transport.AuthProvider`
interface) and `/mcp` requires `Authorization: Bearer <access token>`, issued by the same service's
OAuth endpoints. The middleware wraps `/mcp` alone.

| Request | Status | Body |
| --- | --- | --- |
| No token, or an unknown or expired one | 401, `WWW-Authenticate: Bearer resource_metadata="<issuer>/.well-known/oauth-protected-resource"` | `{"error":"invalid_token"}` |
| Valid token, but no access rule admits the user any more | 403 | `{"error":"insufficient_scope"}` |
| Valid token, but only a new sign-in could admit the user: a user stored before v0.12 (no groups on record) while a group rule exists for the provider, or a user of the provider's former issuer (stored after startup; the server refuses to start over such users) | 401, as above | `{"error":"invalid_token","error_description":"Sign in again"}` |
| Valid token, admitted | the MCP response | the request context carries `*auth.Principal` |

The 401 is what starts an MCP client's OAuth flow: it reads the protected-resource metadata, finds
the issuer, registers at `/register` if it must, and sends the user to `/authorize`. There the user
signs in with GitHub or an OpenID Connect provider (a chooser page appears when several are
configured), approves the client on the consent screen the first time, and the client exchanges the
code at `/token`. Every provider returns to the one redirect URI `<issuer>/callback`.

Access rules are evaluated on every `/mcp` request, so a config change takes effect immediately.
Roles the rules grant reach the MCP layer through `mcp.ServerConfig.RolesFromContext`
(`authService.RolesFromContext`), where `mcp.RequireRoles` hides tools from callers without them, in
`tools/list` and `tools/call` alike, for modern and legacy clients. Providers, rules, roles and
`identityMaxAge` are described in the README's
[Authentication](README.md#authentication) section; every key is annotated in
[config-oauth-example.yaml](config-oauth-example.yaml).

## Testing

```bash
chmod +x test-http.sh
./test-http.sh
```

This exercises `server/discover`, `tools/list`, `tools/call`, a request missing required headers
(expect `400`/`-32020`), and a legacy `initialize` request (expect `404`/`-32601`).

## Differences from stdio/UNIX Transport

| Feature | stdio / UNIX | Streamable HTTP |
| --- | --- | --- |
| Framing | Newline-delimited JSON-RPC over a shared stream | One HTTP POST per JSON-RPC message |
| Response delivery | Same shared stream, demultiplexed by JSON-RPC id / `subscriptionId` | Per-request: a JSON object, or a request-scoped SSE stream |
| Multiple clients | One connection at a time (UNIX) / one process (stdio) | Any number of concurrent HTTP requests |
| Network access | Local only | Network accessible |
| Authentication | Environment/process-level | `Authorization: Bearer` (OAuth), validated per request |
| Cancellation | `notifications/cancelled` naming the request id | Closing the request's response stream |
