# Security design decisions

This file lists behaviours of generic-go-mcp that look like weaknesses to a code reader or an
automated analyzer, but are deliberate. Each entry says what the code does, why, where it lives,
and what bounds it. Before filing one of these as a bug, check whether the stated reason still
holds; if it does not, that is worth a report.

Last reviewed: v0.15.0 (2026-12-13).

## OAuth (`auth/`)

### A replayed refresh token revokes nothing within 60 seconds of its rotation

**What.** Every refresh rotates the refresh token. The old one is kept as a *tombstone*, under a
key no presented token is ever looked up by (`tombstoneKey`, `auth/grants.go`). Presenting a
rotated token again is a replay, and it is always refused with `invalid_grant`. How hard the
server reacts depends on how soon the replay comes:

- **Within 60 seconds** of the rotation (`replayGrace`): the grant is refused and nothing else
  happens. The sign-in keeps working.
- **After that:** the whole sign-in is revoked, which means the refresh token issued after the
  rotated one, and the access tokens issued with each.

**Why.** Two legitimate patterns present an old refresh token within seconds:

- a client that never received the refresh response, because the connection dropped, and retries
  with the token it still holds;
- two processes sharing one stored credential that refresh at the same moment, such as several
  Claude Code sessions on one machine.

RFC 9700 §4.14.2 recommends revoking on replay. Doing so with no grace period signs real users out
after harmless races, and they would see it as random logouts. An attacker who stole a refresh
token gains nothing from the window:
- a rotated token never yields new tokens, inside the window or out of it;
- only the *revocation* waits.

**Bounds.** Every replay is logged at Warn with the family's id prefix and the client id.

### Replay detection reaches back one rotation

**What.** A sign-in (token family) keeps only the tombstone of its most recent rotation. Each
rotation deletes the tombstone before it (`RefreshToken.Prev`). A token rotated two or more
generations ago is therefore unknown: it is refused, but it revokes nothing.

**Why.** Keeping every tombstone would mean a record per refresh (about one an hour per client)
for 30 days. On `FileStorage` that is a file each, on a shared volume. The common theft case is
still detected: an attacker and the real client both use the same token, and whichever comes
second presents the latest tombstone. Being refused is the security property. Revocation is the
extra.

**The gap.** Detection fails when the attacker rotates twice before the real client comes back:
- the first rotation leaves a tombstone for the stolen token;
- the second rotation deletes it;
- the real client's token is then simply unknown, refused without revoking anything.

The attacker keeps the stolen sign-in until it expires, or until the user signs in again or the
client calls `/revoke`. Closing the gap needs a tombstone for every rotation of a family's lifetime,
which is the cost the paragraph above declines.

### Tokens issued before v0.15.0 are still looked up under their plaintext value

**What.** Since v0.15.0, codes and tokens are stored under `sha256:` plus the hash of their value.
`lookupByToken` (`auth/tokens.go`) also tries the presented value itself, which is how they were
stored before.

**Why.** Without the fallback, the upgrade would sign everyone out. A plaintext record lasts at
most 30 days (the refresh-token lifetime), and the fallback is to be removed after 2027-01-31.

**Bounds.** The fallback never applies to a value containing `:`. A storage key copied out of the
store, which always contains `:`, therefore never works as a credential.

### Dynamic client registration is open by default

**What.** Anyone can `POST /register` (RFC 7591).

**Why.** MCP connectors such as claude.ai and Claude Code register themselves. A server that
refuses them cannot be added as a connector.

**Bounds:**
- **Consent screen.** Any client not listed in `auth.clients` gets a consent screen before its
  first code, once per user and per redirect destination (`auth/consent.go`).
- **Rate limit.** `/register` is limited overall: 120 at once, then 60 a minute
  (`registrationLimiter`, `auth/limits.go`). At that rate never-used registrations cannot fill the
  cap below.
- **Cap.** Registrations are capped at 2000. At the cap, registrations that have never received a
  code are evicted after 15 minutes (`evictNeverUsedClients`).
- **Switches.** Deployments with a known set of clients can turn registration off
  (`auth.registration.enabled: false`), restrict redirect hosts
  (`auth.registration.allowedRedirectHosts`), or accept only some clients' tokens
  (`auth.access.allowedClients`).

**No per-address limit.** Behind a reverse proxy, which is how these servers are deployed, every
request has the proxy's address, so a per-address limit would apply to all callers together.
Trusting `X-Forwarded-For` would let any caller pick its own address. The cost: someone sending
about a registration a second keeps new connectors waiting (429) for as long as they keep it up.
That ends when they stop, unlike filling the client cap, which this design prevents.

### A registered redirect URI may use `http`, but only to this machine

**What.** `http://localhost`, `http://127.x.x.x` and `http://[::1]` are accepted, on any port. Any
other host must use `https` (`checkRegisteredRedirectURI`, `auth/handlers.go`).

**Why.** Native apps receive the code on a loopback listener (RFC 8252 §7.3), and Claude Code does
exactly this. Clients from `auth.clients` are exempt: the operator chose them.

### The sign-in chooser may show application-supplied images

**What.** With `auth.WithProviderLogos`, the chooser embeds images as `data:` URIs, marks them safe
for `html/template` (`template.URL`), and adds `img-src data:` to its Content-Security-Policy
(`auth/logo.go`, `auth/signin.go`). SVG is accepted.

**Why.** The images come from the application's own code at startup, never from a request, a client
registration or an identity provider. The URI is built from a content type on a fixed list plus
base64, so nothing in it can leave the attribute. An SVG in an `<img>` runs no scripts and loads
nothing.

**Bounds.** 64 KiB an image. No URL form, so the page contacts no other host. The consent screen, and
a chooser without logos, keep the policy with no `img-src`.

### `invalid_client` and `unauthorized_client` answer 400, not 401

The token endpoint answers client errors with 400 (`invalid_client`, `unauthorized_client`,
`invalid_grant`, `invalid_request`, etc.), internal errors with 500 (`server_error`), and store
outages with 503 (`temporarily_unavailable`) (`tokenError`). The reason is that a client treats a
401 at the token endpoint inconsistently, and some start a new sign-in. This is long-standing
behaviour, kept for compatibility.

## MCP protocol (`mcp/`)

### A plain `NeedInput` `requestState` can be replayed until it expires

**What.** The `requestState` of a plain `NeedInput` round trip is signed: it carries the
principal, the tool name, a digest of the arguments, the input keys that may be answered, and an
expiry. It has no nonce, so the same blob works more than once within its TTL (5 minutes,
`RequestStateTTL`).

**Why.** A plain `NeedInput` tool re-runs from the top on every retry, with the answers the client
sends. Replaying the blob gives the client nothing it could not get by calling the tool again with
those answers. `NeedInputThen` continuations, which carry server state forward, are single-use
(they carry a nonce).

### Continuation nonces are kept per process

**What.** A `NeedInputThen` nonce is recorded in the process that spends it: in memory, or in the
Tasks bbolt file.

**Why.** Sharing nonces across replicas would need a shared store this library does not have. With
several replicas, a continuation can therefore be spent once on each replica within its TTL. A
continuation is bound to its principal and its arguments, so a replay re-runs the same step for
the same caller.

### Resource template variables arrive percent-decoded

`req.Vars` holds decoded values (`mcp/templates.go`). Handlers must treat them as untrusted input,
like any argument: a value may contain `/` or `..`. This is how RFC 6570 matching is meant to work,
and the README says so next to the template API.

### Tasks fall back to a blocking call at every cap

**What.**
- A `tools/call` from a client without the Tasks extension always runs blocking.
- A call over `MaxPerCaller`, `MaxActive` or `MaxInputBytes` also runs blocking, rather than being
  refused.

**Why.** Many clients never declare Tasks. Clients also abandon tasks without cancelling them, so a
cap that refused would lock a caller out of the tool for hours. See CLAUDE.md, "Rules the code must
never soften".

## Transport (`transport/`)

### The HTTP server binds `0.0.0.0` by default

**What.** An HTTP server listens on all interfaces unless `server.http.host` says otherwise.

**Why.** Containers, which are the usual deployment, must listen beyond loopback to be reachable
at all. A loopback default would break every Kubernetes deployment. The server logs a warning at
startup when it listens beyond loopback with auth off.
