# Perch Client

A modular Go HTTP server and browser UI for the Agent Host Protocol (AHP).

The server owns the upstream WebSocket connections, subscriptions and state. The browser uses an authenticated same-origin HTTP API plus SSE; closing a tab or switching chats does not cancel upstream turns. The UI is embedded HTML/CSS/native JavaScript, with **no React, Vite, CDN or frontend build step**.

The standalone client and the optional [perch web UI](../README.md#browser-ui)
share an HTTP adapter, browser assets, and WebSocket client.

## Run

Requires Go **1.27.5+**.

```sh
go run ./cmd/perch-client serve
```

Open **http://127.0.0.1:8080/**. The default listener is loopback; local browser authentication is bootstrapped with a same-origin session cookie and CSRF token. Register an AHP host using the UI. Saved credentials remain in server memory and are never returned to the browser.

For a private-network plaintext AHP host, explicitly enable it:

```sh
go run ./cmd/perch-client serve --allow-insecure-upstream
```

For startup configuration, put the upstream token in an operator-owned regular file with permissions `0600`, then:

```sh
go run ./cmd/perch-client serve \
  --host bridge=ws://127.0.0.1:8765/ahp-bridge \
  --host-token-file bridge=/private/bridge.token
```

Do **not** put tokens in `--host` URLs. Token files must have restrictive permissions; symlinks are rejected on Linux. Only a trailing line ending is removed, not arbitrary whitespace. Files are explicit secret inputs, not an encryption-at-rest mechanism.

Build a standalone binary:

```sh
go build -o ./bin/perch-client ./cmd/perch-client
./bin/perch-client serve --help
```

### Authentication and external access

To require browser login on loopback:

```sh
./bin/perch-client serve --auth-token-file /private/ui.token
```

The **HTTP bootstrap token is separate from AHP tokens**. Browser login exchanges it for an expiring HttpOnly, SameSite cookie; mutations require CSRF validation. Automation can use `Authorization: Bearer ...`, never a token URL.

Public listeners require authentication and TLS:

```sh
./bin/perch-client serve \
  --listen 0.0.0.0:8080 \
  --auth-token-file /private/ui.token \
  --tls-cert /private/server.crt --tls-key /private/server.key
```

`--allow-insecure-listen` is an explicit trusted-network plaintext override; authentication remains required. A reverse proxy must preserve same-origin browser semantics. Embedders can supply `httpserver.Options.PublicOrigin` for an explicitly trusted external origin. Do not enable generic CORS or a public unauthenticated agent-control endpoint.

### Configuration and telemetry

`serve` uses **urfave/cli v3**. Precedence is flags > `AHP_CLIENT_` environment > YAML/legacy JSON config > defaults. See [configuration documentation](../pkg/config/doc.go), [CLI documentation](../cmd/perch-client/README.md), or `serve --help` for all flags.

Example JSON (no inline credentials):

```json
{
  "listen": "127.0.0.1:8080",
  "basePath": "/agents",
  "logFormat": "json",
  "hosts": [
    {"id": "bridge", "label": "Local bridge", "endpoint": "ws://127.0.0.1:8765/ahp-bridge", "tokenFile": "/private/bridge.token"}
  ]
}
```

Structured slog logs cover HTTP method/route/status/duration, host lifecycle, session additions/removals/readiness, turn/queue/tool/input transitions, and operation outcomes. Content-only token deltas do not create lifecycle log floods. Upstream-controlled identifiers in lifecycle logs are hashed; titles, prompts, tool payloads, answers, saved tokens and full upstream URLs are excluded.

With `--log-level debug`, request diagnostics also include receipt metadata, a redacted payload summary, JSON validation, and the rejection stage/reason. Host summaries show the ID, endpoint scheme/hostname/port, field presence and lengths—not label contents, URL paths/query values, or tokens. Other command bodies expose only known field names and byte counts. No raw payload/header dump is enabled.

Successful reads also emit `http.response.hosts`, `http.response.catalog`, `http.response.connection`, `http.response.session`, and `http.response.chat` DEBUG summaries. These show connection status/generation, session/chat counts, resource revisions, and `stale` flags without content. A fast catalog `200` may be a `source: "stale_cache"` response, not an established connection. Connect/disconnect requests report before/after state; identifiers in response diagnostics are hashed.

SSE disconnects emit `http.sse.closed` DEBUG summaries with the close reason, initial/live phase, frame kind, bytes written, and lifetime. Write/flush failures also emit `http.sse.write_failed` with the frame size, frame write duration, and whether the write deadline was installed. Reasons distinguish write timeouts, peer disconnects, request cancellation, expired browser sessions, and closed subscriptions; raw errors, event contents, and cursors are not logged.

SSE frames are written and flushed in chunks of at most 64 KiB, each with a fresh 10-second write deadline. Large frames can take longer than 10 seconds overall while making progress; stalled writes still time out. Chunking does not change event boundaries or truncate history. Deadlines are cleared after flushing so idle streams remain open while waiting for the next event or heartbeat.

The UI proactively restores selected session/chat subscriptions when a host reconnects, preserves drafts/expanded views, and fences delayed HTTP responses against newer SSE state rather than waiting for periodic refresh. Host command banners follow actual connection status and catalog freshness/counts; synchronous connect/disconnect responses do not display an indefinite awaiting-state message. Only real operation DTOs display pending/confirmed/failed/unknown status.

The browser clears its SSE disconnection notice when live updates reconnect, without clearing newer command errors or operation feedback.

Tool approval buttons remain disabled after submission until authoritative tool state changes or the operation fails. Conflicts and ambiguous delivery are reconciled without resubmitting the decision. **Always allow** forwards the agent's exact advertised option; its scope is defined by the agent (for example a shell command rather than every shell invocation, with separate URL permissions).

While a turn or its subagents are active, intermediate answer text stays above the log tree and pending approvals. Expanded actions and input controls retain their state as new text arrives; completed turns retain the answer-after-logs layout.

The composer shows context usage as a bare percentage beside reasoning. Hover or focus reveals a **Session Info** card with context token counts, percentage, and a usage bar; click, tap, or keyboard activation opens the same card in a dialog. The bar changes color at 75% and 90%; no response-reservation segment is invented when the backend does not report one. Escape dismisses the hover card.

Every backend uses the same session `_meta.contextUsage` contract (`usedTokens`, positive `maxTokens`, `scope: "rootConversation"`, and `measurement: "currentContext"` or `"lastModelRequest"`). The client reads no backend-specific context aliases. Zot's request-based proxy explicitly says **last model request**; Copilot uses its explicit root context report. No limit is guessed from an unsent model choice. This requires a host publishing the normalized extension; old metadata locations are not fallbacks because they could resurrect invalidated measurements. Missing Copilot measurements show a dash with **Context unavailable** in the details; other backends without a valid context measurement hide the indicator. Stale session measurements have a dotted underline and a stale indication in the details. Turns show input/output token consumption from validated whole-turn totals when available, or explicitly labeled **Last request** counters otherwise. Only these numeric summaries cross the public metadata boundary; raw usage records, billing/quota details, and request identifiers remain private. Restored historical turns without reported usage do not receive invented zero totals.

Failed responses include a safe `reason`, actionable `message`, and `requestId`; the UI displays the request ID for correlation. INFO request summaries include failure reasons and `duration_ms`, even without debug enabled. When tracing is disabled, bogus all-zero trace IDs are omitted; request IDs still correlate diagnostics.

**The two plaintext options are independent:** `--allow-insecure-listen` affects browser-to-HTTP-server access; registering a non-loopback `ws://` agent requires `--allow-insecure-upstream` (or use `wss://`).

OpenTelemetry is injected into library components. Exporting is **off by default**, with no global provider mutation or unsolicited telemetry traffic:

```sh
./bin/perch-client serve --trace-exporter stdout
# Explicit network telemetry:
./bin/perch-client serve --trace-exporter otlp --otel-endpoint http://127.0.0.1:4318
```

Tracing captures meaningful API GET/POST/PUT/PATCH/DELETE routes, AHP operations and state boundaries. Asynchronous commands preserve trace correlation independently of request cancellation. Logs remain available independently of OTel sampling. Metrics and durable audit storage are not yet implemented.

## Implemented UI and API

- Multi-host registration, connection status, explicit connect/disconnect, credential replacement/clear.
- Complete paginated upstream session discovery; advertised session/chat selection with host-scoped opaque resource handles.
- New-session creation with provider configuration resolution, remote directory handling, and readiness tracking.
- Remote title/archive/configuration changes and separately confirmed disposal.
- Ordered streaming response parts, server-sanitized Markdown/GFM, collapsible reasoning/tools, visible tool approval controls.
- Exact-turn cancel/resume, explicit new-turn/steering/queue modes, upstream queue removal and reordering.
- Supported text/number/boolean/select input questionnaires; unsupported schemas fail visibly.
- Opt-in remote completions; composer keystrokes and drafts remain private per host/session/chat.
- Pending/confirmed/failed/unknown operation tracking, bounded in-memory idempotency, scoped SSE replay/reset.
- Auth/authorization hooks, CSRF/Origin checks, CSP, secret/metadata projection filtering, secure static asset routing.

Tool results are rendered by type instead of dumping the tool-state envelope: text preserves line breaks, inline PNG/JPEG/GIF/WebP images display as images, embedded WAV/OGG/MP3 audio uses native controls, and structured-only results display formatted JSON. Terminal previews/exit codes and file-change summaries have dedicated displays. Familiar JSON `content`/`result.content` wrappers are unwrapped with depth/block limits. Arguments and raw details remain separately collapsible.

Referenced tool content offers **Load result**: an authenticated read scoped to the exact host/session/chat/turn/tool/content index uses upstream AHP `resourceRead`, never a browser-supplied URI or generic HTTP proxy. Previews are capped at 4 MiB. Remote image URLs, active HTML/SVG and unsupported media do not become active content; malformed/unsupported results show a safe message. Inline images/audio must have matching allowed MIME/signatures. Markdown still blocks images and raw HTML. Configuration is currently an explicit JSON editor with schema display; full terminals, large/streamed uploads and rich changesets remain future work.

The **+** beside Submit attaches photos/documents or requests the mobile browser's native camera picker. Photos are re-encoded locally (stripping EXIF), resized to at most 1280 px and compressed to at most 256 KiB as JPEG/PNG. Up to four files / 512 KiB total stay private in the chat's in-memory draft until Submit, with previews/removal and retention on failure. The server validates and forwards canonical AHP embedded-resource attachments, including attachment-only messages. Text, PDF, Word and RTF documents are supported within the size limit; binary document interpretation depends on the AHP host/provider. Physical camera capture is device/browser dependent; Firefox tests exercise real file-input handling and image compression, not physical camera hardware.

Reported message attachments are rendered from authoritative AHP history, not the uploading tab's draft: photos have clickable thumbnails, audio opens a player, text opens a literal preview, PDFs use the browser viewer, and Office/other files download for their native handler. Referenced content is recovered through message-scoped `resourceRead`; previews/downloads are bounded to 4 MiB. Other clients and fresh reconnections use the same stored attachments. HTML/SVG remain non-active, and file links contain only local API scopes—not upstream resource URLs or credentials.

When AHP advertises `turnsNextCursor`, **Load older turns** appears above the conversation (and inside read-only subagent timelines). It fetches one page through AHP `fetchTurns`, uses authoritative `chat/turnsLoaded` state, and preserves the visible scroll anchor, active turn, expanded tools and private draft. No historical message is resubmitted. Cursor exhaustion hides the control; stale/offline state disables it. The updated AHP host must be running and advertise a cursor.

API routes are documented in the [HTTP package](../pkg/httpserver/README.md). UI writes never forward arbitrary RPC methods. A `202` or dispatch receipt means accepted/pending, not proof that the host applied the operation. Inspect the operation status before retrying an uncertain command.

### Chat-first mobile layout

The mobile visual direction follows the supplied Hosts reference: near-black
dark surfaces, larger headings, rounded controls, blue primary actions, grouped
host cards with status dots/pills, and a dashed Add host action. Theme Settings
also retain light/system modes. Host rows show only safe hostnames, truthful TLS
or plaintext indicators, and session counts from the matching loaded catalog;
server versions/providers are not invented. Advanced host controls and settings
are collapsed rather than always consuming space. Unsupported Resources,
Automations and terminal tabs are deliberately not copied as nonworking chrome.

The selected conversation is the full-height main scroll surface; messages,
compact titles, queue/status disclosures and composer scroll together. There
are no permanently stacked application/status/configuration sections above it.
A small hamburger opens the host/session/chat-settings drawer, which defaults
closed at widths up to 768px and closes when a session/chat is selected. Desktop
navigation can also collapse. Escape, backdrop and close-button handling retain
focus and private chat state.

Empty queues are hidden. Status/help/completion details are collapsed; errors
open the status details, and Cancel/Resume controls appear when relevant. Jump
to latest scrolls the main pane, while readers above the bottom stay in place
through streaming updates.

## Library layout and embedding

| Package | Responsibility |
| --- | --- |
| `pkg/ahpclient` | Official SDK adapter, per-host supervisors, typed RPCs, subscriptions and recovery |
| `pkg/state` | Official reducers and deep-copy authoritative snapshots |
| `pkg/service` | Host/resource policy, commands, projections, acknowledgements/idempotency |
| `pkg/events` | Bounded immutable event streams and replay/reset boundaries |
| `pkg/registry`, `pkg/credentials` | Injected host/secret stores; memory implementations |
| `pkg/httpserver` | Echo v4 routes, authentication/authorization, JSON/SSE and request instrumentation |
| `pkg/webui` | Embedded templates/assets and sanitized Markdown enrichment |
| `pkg/config`, `pkg/model`, `pkg/observability` | Validated options, API identities/types, injected logging/tracing |
| `cmd/perch-client` | CLI composition, listener, exporters and process signals |

Core packages do not depend on Echo or the CLI. There is no global connection singleton. Mounting HTTP handlers does not start listeners or take ownership of an injected service.

```go
backend := ahpclient.New(ahpclient.Options{Logger: logger})
svc, err := service.New(service.Options{Backend: backend, Logger: logger})
// Handle err; the embedding application owns svc.Run(ctx)/Shutdown(ctx).
err = httpserver.Register(existingEcho.Group("/agents"), svc, httpserver.Options{
    Authorizer: bridgeAuthorizer, // Implements authentication/CSRF hooks as needed.
    Logger: logger,
})
```

The `service.Backend` interface also allows a future in-process bridge adapter instead of WebSocket transport. Do not import ahp-bridge's private `internal/` packages or create another registry when embedding.

Runnable loopback example:

```sh
go run ./examples/embedded
# http://127.0.0.1:8081/agents/
```

See [backend ownership/SDK limits](../pkg/ahpclient/README.md) and [embedding security contracts](../pkg/httpserver/README.md).

## Validation

No live host is touched by ordinary tests:

```sh
go test ./...
go test -race ./...
go vet ./...
go build -o ./bin/perch-client ./cmd/perch-client
# Must produce no paths:
gofmt -l .
# Node is only a development test dependency; no npm install is needed.
node --test pkg/webui/tests/*.mjs
```

Tests use fake SDK transports, local `httptest` hosts and a minimal browser DOM harness. They cover host/resource isolation, lifetime races, reducers, snapshots, replay boundaries, command validation/outcomes, redaction, headers, authentication, CSRF, embedding, drafts and stable streaming UI state. The DOM harness is not a substitute for a real mobile/browser test suite.

### Opt-in real-browser test

With Firefox and `geckodriver` on PATH:

```sh
AHP_CLIENT_BROWSER_E2E=1 go test ./integration -run TestBrowser -count=1 -v -timeout 4m
```

This launches a fresh headless Firefox profile against the real Echo/service/UI stack with an injected fixture backend—**no live AHP host or remote mutations**. It exercises DOM login, cookie/CSRF writes, native host registration, actual LAN HTTP UUID fallback, session/chat rendering, authoritative host banners, disconnect/reconnect and draft retention. It checks runtime errors during interactions and skips by default.

Validated with Firefox 157.0.1 on a non-loopback HTTP origin: `isSecureContext=false`, `crypto.randomUUID` absent, and `getRandomValues` available. The mobile-width test checks actual main-pane scrolling/geometry, host-card metadata/typography, dark/light themes, hidden empty queue, hamburger/Escape/backdrop/focus behavior, session selection and reconnect/draft retention. Set `AHP_CLIENT_BROWSER_ARTIFACTS=/tmp/ahp-browser` to save fixture-only `mobile-hosts.png` and `mobile-chat.png` screenshots. Firefox clamped the requested 390×844 window to 500×844 (inner viewport 500×758); this exercises the mobile breakpoint, not a physical touch device. Virtual keyboards, Safari/WebKit and the full device/layout matrix remain unverified. No live model turn is demonstrated by these fixture tests.

### Explicit live smoke

`integration.TestLiveHTTPCreate` is disabled unless **both** `AHP_CLIENT_LIVE_URL` and `AHP_CLIENT_LIVE_CREATE=1` are provided. Supply the secret-bearing URL at runtime through your environment/secret manager, not source/config/logs.

```sh
# Requires runtime AHP_CLIENT_LIVE_URL already provisioned:
AHP_CLIENT_LIVE_CREATE=1 go test ./integration -run '^TestLiveHTTPCreate$' -count=1 -v
```

It creates exactly one dedicated session through the real Echo API/service/backend, follows its advertised chat, verifies readiness and emptiness, checks prior catalog membership, and tests log/trace redaction. It sends **no prompt** and leaves the new session intact. Never rerun an ambiguously failed creation without inspecting its generated resource.

Implementation smoke on 2026-11-29 created `ahp-session:/e7214a895fe28aa5ddb26d0f11aea1f8`, ready with zero turns; the catalog went from 4 to 5 and all previously listed resources remained present. Existing sessions were not targeted by any mutation. This does not validate a live model turn, tool execution, or reconnect replay.

## Licensing

Adapted UI assets retain their upstream Apache-2.0 attribution and license in `pkg/webui/NOTICE` and `pkg/webui/LICENSE`; both are embedded in the distributed assets. A repository-wide license for newly written code has not been selected—do not assume copied asset licensing silently licenses the entire module.
