# Lessons

## New protocol features never replace the blocking path (2026-11-30)

**Correction.** While planning MCP Tasks, the user had to point out that many MCP clients do not
know Tasks yet, so every tool must keep working as a traditional blocking call.

**Rule.** Treat any optional protocol feature (an extension, elicitation, URL mode, Tasks) as an
accelerator layered on the baseline, never as a requirement.
- Before designing it, write the client-support matrix (feature yes/no × elicitation yes/no) and
  give every cell a defined, tested behaviour.
- Never add an option that makes a tool require the feature.
- Test the same call with `clientCapabilities: {}`.

## Stress the concurrency, not just the paths (2026-11-30)

**What happened.** Tests that drive one request at a time missed a fatal concurrent map write: a
rendered result shared a map with a concurrent update. A race in `PromoteAfter: 0` showed up only
when the suite ran next to a heavy background job.

**Rule.**
- **Copy maps on the way out.** Anything rendered after a lock is released must own its maps.
- **Overlap the requests real clients overlap**, under `-race`, such as polling while answering.
- **Make a documented guarantee deterministic by construction**, not likely by timing.

## A goroutine that outlives its request needs everything the request gave it (2026-11-30)

**What happened.** The audit of the Tasks work found that moving a tool call off the request's
goroutine dropped three protections nobody had written down, because net/http supplied them:
- **A recover.** The tool was recovered, but not the code that recorded its outcome, so a typed-nil
  result or a panicking `MarshalJSON` exited the process.
- **An end to the context.** `context.WithoutCancel` removed the cancel at request end, and
  nothing put one back: the context never ended when the tool returned, and had no deadline.
- **A client holding the other end.** A blocking call dies with its client. A task does not, and
  clients do not cancel the tasks they abandon.

**Rule.** When work leaves the request's goroutine, list what the request was providing and
replace each item on purpose:
- Recover the whole goroutine, not only the callback.
- End the detached context when the work returns, and give it a deadline.
- Assume nobody will ever collect or cancel the work, and bound it anyway.

## Never keep what the caller handed you (2026-11-30)

**What happened.** The task manager stored a tool's `InputRequests` map and deleted answered keys
from it. A tool that reused one map for every call was left with an empty map, for every client.

**Rule.** Copy a map or slice when it crosses into long-lived state, in both directions. The
earlier lesson covered the way out; this is the way in.

## A cap that refuses turns abandoned work into an outage (2026-11-30)

**What happened.** Over the per-caller task cap the library refused the call. Tasks waiting for
input held slots for 24 hours, so sixteen abandoned questions locked a caller out of every task
tool.

**Rule.** When a limit protects an optional mode, degrade to the baseline mode at the limit
instead of refusing. Here that is the blocking call, which every tool must support anyway.

## Reproduce before reporting (2026-11-30)

**What happened.** Every finding of the audit came from reading alone. Eight then failed a test
written for them. One did not: bbolt's doc comment suggested that deleting through a cursor skips
records, and a test with 700 expired records showed it does not.

**Rule.** Label a finding from reading as unconfirmed, write its failing test first, and strike it
when the test passes.
