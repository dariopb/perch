# SDK backend

`New(Options)` implements the frozen `service.Backend` contract with SDK v1.1.0.
No global registry, logger, tracer provider, listener, or exporter is installed.

## Ownership and integration

- Pass an **application-lifetime context** to `Connect`. Equal endpoint/token
  configurations share the supervisor; its original callback remains installed.
  Replacing configuration cancels the old actor and closes any late transport.
  `Shutdown` also waits for retired actors, not just hosts still registered.
  The first readiness result is immutable: later recovery/retirement cannot
  overwrite the error/success already published to waiting Connect callers.
- The transport factory receives the effective dial endpoint, including the
  credential in the `tkn` query parameter when supplied. It must honor dial
  cancellation, return a uniquely owned transport, unblock `Send` on `Close`,
  and never log the endpoint. The default factory uses coder WebSocket dialing
  with an HTTP client that rejects **all redirects**, including TLS downgrades;
  typed HTTP 401/403 handshake rejections and redirect rejection are terminal.
  Noncredential query parameters are preserved. Endpoint policy/credential
  ingestion belongs to the service, not this adapter.
- Callbacks run synchronously after commits, outside state/registry locks. They
  must return promptly and must not synchronously reenter backend methods.
  Payloads and typed snapshots are detached deep copies. Ignore obsolete host
  generations when ingesting callbacks; an already executing callback can
  overlap removal/configuration replacement. Explicit removal stops callbacks;
  the service owns the resulting local disconnected/deleted record.
- Each resource and catalog has an independent local revision. Revisions are
  not AHP checkpoints. Keep stale projections until the replacement snapshots
  and final `connected` transition arrive. Connection generations change on
  every transport recovery; selected-resource revisions continue within a
  supervisor, but restarting/replacing a supervisor starts a fresh revision set.
- Session/chat reads lazily subscribe. Selected resources remain desired,
  including active/idle chats and pending interactions, until host removal or
  authoritative resource retirement. Successful disposal and root session-removal
  notifications retire the session and only its explicitly cached member chats;
  no chat URI is inferred from session URI spelling. Nonroot subscribe
  `NotFound`/`SessionNotFound` retires desired interest and cached state, without
  failing the host. Restoration/reconciliation subscribes sessions before chats
  and skips retired resources. Other chats remain subscribed.
  The initial bound is **256 selected resources plus root**; exhaustion returns
  `resource_limit`, never silently evicts an active chat. The contract does not
  contain viewer-release/lease methods, so idle eviction is intentionally absent.
- Root and the complete paginated catalog are maintained independently of
  browser viewers. Root notifications trigger a coalesced catalog refresh.
  Every 30 seconds the catalog and root/selected snapshots are reconciled.
  Unselected-session discovery relies on upstream catalog summary/status/activity
  notifications and periodic catalog reconciliation; full pending-input metadata
  for every unselected session is **not** subscribed. Chat association checking,
  advertised capabilities, authorization and operation validation belong to the
  service; this backend never derives a chat URI from a session URI.

## Ingress and recovery guarantees

SDK subscription/event-stream fan-out silently drops on full buffers. Instead,
this adapter observes `TransportMessage.IntoParsed` before SDK fan-out and owns
one ordered notification ingress per connection. It still uses the SDK for all
requests, dispatch receipts, framing and official reducers. Snapshots/checkpoints
are installed before queued later actions are reduced. Old/duplicate actions at
or below a resource's snapshot checkpoint are not reapplied; server sequence
numbers need not be contiguous.

`channel/snapshot` replaces a desired channel atomically, including a lower
checkpoint after an upstream restart. A subscribe reply may deliver its snapshot
separately through this notification; queued actions wait for that checkpoint.
Replacements are marked as snapshots so restored tool/turn history is not
reported as new activity. Notifications for unselected channels are ignored.

Streaming ingress is coalesced for up to 20 ms, or flushed at 512 queued
notifications and before reads/commands/completions. A finite receive boundary
is reduced in ordered per-channel batches with one state decode/encode and one
web projection per channel, not per action. Duplicate/rejected/no-op actions
do not republish unchanged multi-megabyte state. Every origin/rejection envelope
is still delivered in receive order; batching never retries or drops mutations.

Ingress has a 4096-notification bound. Overflow or malformed frames faults the
transport; no overflow is silently accepted as current state. After detected
loss, subsequent state/action publication is suppressed, the UI is invalidated,
and recovery replaces **every desired resource and catalog**. There is no
unbounded memory queue and no blocking ingress/RPC-response deadlock during
handshake. A slow callback can therefore cause explicit recovery, not unnoticed
loss. Reducer failure and incompatible/missing snapshots fail visibly.

**Recovery currently uses fresh `Initialize` plus ordinary `subscribe` snapshots,
not SDK `Reconnect` replay.** Every connection gets a fresh process-owned client
ID and generation, avoiding SDK client-sequence reuse. State continuity is
restored, but intermediate actions/origin/rejection envelopes during an outage
cannot be reconstructed. Keep affected asynchronous operations `unknown` unless
operation-specific authoritative evidence establishes their outcome. Never
retry an ambiguous mutation automatically. Windowed delivery is not requested;
windowed flow-control negotiation and delivery failures remain incompatible
and fail visibly rather than claiming support. Protocol/authentication RPC
rejection is terminal; transport failures use capped exponential retry with
jitter. Explicit `Connect` can restart a terminated supervisor.

`Dispatch` reports notification delivery, **not acceptance**, and never mutates
local state optimistically. The service must correlate committed `action`
envelopes with generation/client ID/client sequence and rejection/origin data.
Caller cancellation after actor acceptance does not stop request/dispatch work;
all such work uses the host lifetime plus the configured request deadline.
Request parameters/results are detached so a timed-out caller's result object
cannot receive a late SDK write.

Public `Request` now runs in bounded asynchronous workers (64 outstanding per
connection). Results, disposal retirement and refresh scheduling are committed
on the actor after draining received notifications; old-generation completions
cannot commit into a replacement connection. A slow public RPC response no
longer freezes notification reduction or cached reads. Catalog RPCs also run
off-actor while the actor continues reducing notifications. Subscription
snapshots still serialize network wait and commit on the actor, deliberately
installing their checkpoints before draining later actions. Dispatch sends,
subscription waits, reconciliation admission and synchronous callbacks can still
delay actor calls; this is **not a complete nonblocking actor refactor**.

Every transport `Send` has a deadline bounded by `RequestTimeout`, even though
SDK v1.1.0 supplies its writer-lifetime context instead of the request context.
An error/stuck write latches a fault, closes the transport and stops the SDK
writer rather than letting it keep draining queued mutations. Custom transports
that ignore both context and `Close` can still leak their underlying write/close
goroutines; the adapter cannot forcibly terminate arbitrary Go code.

**Unresolved SDK queue limitation:** this bounds each write from the start of
`Send`, not from RPC admission. SDK v1.1.0 privately assigns RPC IDs/clientseq
and queues messages without exposing a pre-enqueue deadline registration hook.
The adapter cannot reliably associate an admitted deadline with a queued ID
without duplicating SDK sequencing or ambiguously matching identical concurrent
parameters. An expired unsent mutation behind a healthy, nonfaulting writer can
therefore still be transmitted after its request timed out. The stalled-write
fault path drops subsequent queued writes, but does not solve that general case.
Treat timed-out mutations as **outcome unknown** and never automatically retry.
A future SDK queue/context hook is needed for per-message expiration.

## Typed request boundary

`Request` permits only SDK typed params/results for `createSession`,
`disposeSession`, `resolveSessionConfig`, `listSessions`, `completions`,
`sessionConfigCompletions`, `fetchTurns`, `authenticate`, and `resourceRead`.
The service restricts browser-triggered resource reads to an observed tool-result
reference with a bounded read length; it is not an arbitrary resource proxy.
Params may be values
or nonnil pointers; results must be the corresponding SDK result pointers or
nil. Creation/disposal have no generated result type: pass nil (or `*struct{}`).
No arbitrary RPC forwarding is exposed. Subscriptions/handshakes are adapter
owned. Additional methods require an explicit typed allowlist entry.

## Bridge model/reasoning management

The optional `service.InferenceBackend` adapter detects the bridge's documented
HTTP configuration route with `GET /api/sessions/:id/config` (405 with PATCH in
Allow), cached for 10 seconds per connection. It derives only the same origin
as a configured `/ahp-bridge` endpoint; server-owned bearer credentials stay in
headers, with no redirects, proxy, cookies or token URLs. `ConfigureInference`
sends exactly one typed PATCH, bounds/validates its confirmation, and never
retries. Busy/unsupported errors remain failures; ambiguous responses remain
unknown. Session read projections expose `modelState.canConfigure`, enabling
Apply without requiring an unrelated AHP `session.config` mutable property.
The existing session-patch operation accepts `inference: {model?, reasoning?}`
separately from ordinary configuration/title/archive edits, retaining command
validation, authorization, idempotency and authoritative AHP label updates.

## Validation

Fake transports exercise connection deduplication, replacement/removal races,
host-local resource isolation, deep clones, root/session/chat reducers,
pagination, ingress overflow recovery, snapshot checkpoints, typed requests,
dispatch receipts, request-lifetime isolation, shutdown, and secret redaction.
Review regressions cover slow RPC/action ingestion with cached reads, successful
watched-session disposal, missing-resource restoration/reconciliation, unrelated
chat survival, typed 401/403 terminal behavior, redirect rejection (including a
trusted local TLS-to-plain redirect), and stalled/context-ignoring sends with
queued mutation suppression after a write fault. Network tests use only local
`httptest` servers; no live hosts or prompts/remote turns are contacted.

Use the repository's ready module metadata; these packages do not change root
contracts or module files:

```sh
go test ./...
go test -race ./pkg/ahpclient ./pkg/state -count=5
go vet ./pkg/ahpclient ./pkg/state
```
