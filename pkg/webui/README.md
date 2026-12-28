# Embedded web UI

`pkg/webui` is self-contained: Go `embed` + `html/template`, local CSS, and native
ES modules. It registers no routes, binds no listener, owns no service, and has no
framework, build step, runtime CDN, telemetry, or direct upstream WebSocket.

## Exact public Go exports

```go
func Assets() fs.FS
func Shell(w io.Writer, basePath string) error
```

- `Assets()` is rooted at the **contents** of `static`, not the repository or
  `static/` itself. Serve `css/app.css`, `js/app.js`, `js/core.js`, and
  `js/timeline.js`, `js/navigation.js`, and `js/hosts.js` under `<mount>/assets/`. `LICENSE` and `NOTICE` can also be
  opened directly through this FS; attribution is embedded in binaries.
- `Shell` writes a complete HTML document. Pass the externally visible URL mount
  path (`/`, `/bridge/ahp`, or `/bridge/ahp/`), not a filesystem path. It normalizes
  to a trailing slash and rejects relative paths, authorities, dot/traversal
  segments, query/fragment delimiters, encoded separators, and control characters
  before writing. It returns template/writer errors. It does not set headers.
- The mount metadata makes asset, API, auth and EventSource URLs independent of
  the document URL/trailing-slash redirect and safe under a reverse-proxy prefix.
  HTTP resource identifiers are encoded individually; chat handles come from
  the session's advertised catalog/default chat, never a fabricated URI.

For an HTTP adapter, mount a file server using `http.FS(webui.Assets())`, stripping
`<mount>/assets/`, and render the shell on UI GET routes with
`webui.Shell(responseWriter, mount)`. Echo registration belongs to `pkg/httpserver`.
Do not serve the source tree, templates, tests, or `package.json`.

The HTTP owner must supply authentication/authorization, CSRF/Origin validation,
body limits, and sensitive-response `Cache-Control: no-store`. Recommended headers:

```text
Content-Type: text/html; charset=utf-8
Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'; object-src 'none'
X-Content-Type-Options: nosniff
Referrer-Policy: no-referrer
```

Assets are not fingerprinted; use revalidation rather than immutable caching.
Serve `.js` with a JavaScript MIME type. No inline scripts/styles are necessary.

## HTTP contract

The selected host's session list is grouped into expandable backend-provider
sections (for example `zot` and `copilot`), with counts and running indicators.
Session titles omit the repeated provider suffix. Groups retain their disclosure
state during streaming updates; sessions with no provider are under **Unknown agent**.
Session entries are borderless log-style rows; host cards use compact spacing
and a subtle selection marker rather than a filled highlight.

A background session waiting for input or tool approval is highlighted pale
yellow. A collapsed backend group carries the same attention indicator; when the
row is hidden by the group or sidebar, a persistent in-app notification opens
that session on click. Notifications are keyed by host/session, never submit an
answer or change selection automatically, and clear on resolution or stale
connection state. Turn, reasoning and tool summaries retain action icons when
idle/completed, with the existing animated marker while running; native
expand/collapse behavior is unchanged.

Copilot's reasoning picker uses only current-session choices advertised by the
bridge. Apply changes the idle session through the authenticated management API,
without a prompt; its model picker remains a local next-message override.
Changing models may change the available reasoning levels. Older bridges that
do not advertise reasoning controls leave that picker unavailable.

**Advanced turn options → Permissions** is a session-wide setting. It shows only
the selected agent's advertised policies (Copilot: Manual / Assisted / Allow All),
requires explicit acknowledgement and Apply, and sends no prompt. Labels update
only from confirmed host state. The Copilot bridge requires an idle session;
unsupported agents, including Zot without a mutable policy, leave it unavailable.
Agent-provided mutable session-config permission policies use the ordinary AHP
configuration path. Allow All skips individual approvals, while Assisted review
is not a security boundary; neither bypasses host-managed policy restrictions.

Routes are `<mount>/api/v1/...` (see the [HTTP adapter](../httpserver/README.md)):

- Host list/register/replace/remove and explicit connect/disconnect.
- Session catalog/detail, configuration resolve, dedicated creation,
  explicit title/archive/config PATCH, separately confirmed remote disposal.
- Session/chat selection and snapshots; `messages` bodies are `{text,mode}`
  with **`send`, `steer`, or `queue`**, matching `pkg/model`/`pkg/service`.
  Enter submits the composer in its selected mode; Shift+Enter inserts a newline.
  IME composition does not submit. Images pasted into the composer use the same
  local preview, compression, removal and size limits as file attachments, and
  are not sent until explicit submission. Ordinary text paste is unchanged.
- Exact-turn cancel/resume; resume is offered only for the final errored turn
  whose final error part explicitly has `resumable:true`.
- Tool confirmation `{approved,turnId,selectedOptionId?}` targeting `toolCall.toolCallId`.
  Host-advertised options (including “Always allow”, when offered) are rendered
  with their labels and forwarded by ID; the service validates the option and
  its approve/deny kind against the current pending tool. Without options,
  the UI falls back to Approve/Reject. The host owns the scope and persistence
  of an “Always allow” choice; the web UI does not create its own approval rules.
  Both `pending-confirmation` and `pending-result-confirmation` are supported;
  approval buttons are outside collapsed `<details>`.
  Timeline response data uses `node.responsePart`, not the browser-owned
  `Element.part` token list.
- Input `answers` are keyed by question ID and contain generated SDK unions:
  `{state:"submitted",value:{kind:"text"|"number"|"boolean"|"selected"|"selected-many",value:...}}`
  or `{state:"skipped"}` for optional questions. Text, number, boolean,
  single-select and multi-select questions are understood. Integer/unknown
  schemas, URL elicitation and freeform selection entry are visibly unavailable.
  Answers remain local until explicit final submission, never draft broadcasts.
- Queue removal targets upstream message IDs. Native **Move up / Move down**
  buttons swap adjacent queued messages via `PUT queue/order {order:[...]}` with
  the complete current reorderable queued ID list (only absent/null `kind` or
  `kind:"queued"`). Compatibility `kind:"steering"` entries in `queuedMessages`
  and separate steering messages are excluded from reorder buttons and IDs.
  Boundary buttons are disabled; native Tab/Enter/Space activation is supported.
  Queue ordering/removal controls stay disabled during the request and while its
  operation is pending/unknown, until confirmed or failed via SSE/operation GET.
  HTTP rejection restores controls; ambiguous delivery without an operation ID
  waits for a matching authoritative queue snapshot. There is no optimistic
  queue mutation: displayed order changes only with authoritative chat state.
- Completions transmit partial text only after an explicit consent dialog.
  Results are shown as text; there is no automatic composer transmission.
- Asynchronous writes accept either an operation DTO or `{operation: DTO}`;
  pending/confirmed/failed/unknown status comes from SSE and operation GETs.
  Errors read `error.message`, with sanitized generic fallbacks; `error.reason`
  and `error.requestId` are retained on API errors and the request ID is displayed
  for server-log correlation. Mutating POSTs
  carry a new `Idempotency-Key`; writes are never automatically retried.
  UUID generation uses `crypto.randomUUID()` when available and falls back to
  cryptographic `crypto.getRandomValues()` on non-secure LAN HTTP origins.
  If neither facility exists, generation fails clearly rather than using
  `Math.random()`. Explicit caller-provided keys remain unchanged.

Authentication uses `POST login {token}`, then `GET auth` returning
`{principal,csrfToken}`. Cookies are same-origin. Mutations include
`X-CSRF-Token`; logout is `POST logout {}` with CSRF. Tokens never enter URLs,
EventSource queries, browser storage, or logs. Upstream token replacement/clear
semantics are explicit; saved tokens are never requested or displayed.

SSE consumes known projected replacement events and `reset` arrays of cached
`pkg/events.Event` records (`{kind,data}`), also tolerating `{state:projection}`
wrappers. Session/chat revisions are monotonic for both HTTP and SSE, even while
cached state is stale. Only projections carried by an explicit SSE `reset` may
start a lower revision baseline; merely marking a cache stale does not reset it.
Observation clocks discard HTTP host/catalog/session/chat reads superseded by
SSE while pending. Selected-host status/generation transitions and SSE reset/error
invalidate old in-flight snapshots and mark caches stale without changing the full
selection, drafts, expanded tools or scroll. A stale/obsolete catalog cannot prove
the selected session was removed. Connected-host and fresh-catalog recovery
transitions proactively refetch selected session/chat snapshots to resubscribe;
recovery does not depend on a successful connect response or the 20-second poll.
Commands schedule reconciliation on failure as well as success, never retrying
the mutation. Connect/disconnect have per-host, per-action busy guards; the
opposite action remains available while one request is pending.

Command feedback distinguishes actual operation DTOs (an ID and a documented
pending/confirmed/failed/unknown state) from Host DTOs and empty responses.
Synchronous connect/disconnect 204 responses never imply a connection status:
host feedback follows the latest observed host snapshot and matching catalog,
including connecting/reconnecting/connected/disconnected/failed and error code.
`session_count` is the length of the authorized catalog's `sessions`, not an
upstream total or a field supplied by the Host DTO; cached counts are explicitly
marked stale, and missing/mismatched catalogs are unavailable, never assumed zero.
Register/update Host DTOs can seed feedback but lose to newer host SSE observations.
Host removal reports completion; other successful responses without an operation
report `Request completed.` There is no indefinite generic awaiting banner.
Host feedback updates only while it owns the notice, so rendering recovery does
not erase command/CSRF errors, operation outcomes, or the SSE-outage warning.
Unchanged operation polls do not reannounce over those notices. Command sequence
and selection fences keep delayed older successes/errors/operation outcomes from
overriding the latest action's banner; operation/draft bookkeeping still runs.

Rendering coalesces to 50ms. Unknown
payloads use a coalesced snapshot refetch, with suppression around fetches to
avoid loops from read-generated events; duplicate host/catalog projections and
lower-revision or unselected chat/session events do not trigger per-token reads.
The refresh gate retains coalesced trailing work arriving during a pending read;
bounded periodic reconciliation covers unknown named events. SSE failure marks state stale and disables remote commands.
Browser reconnection/logout/selection never sends cancel or dispose.

## State and rendering

Drafts/modes and timeline expansion/input controls/scroll are scoped by the full
`[host,session,chat]` tuple, held only in this tab's memory. HTTP acceptance clears
only the exact submitted draft, not a newer edit. Failure/ambiguous delivery
retains text. An asynchronous failure restores the submitted text when the draft
is empty, or offers **Recover failed draft** to append it without erasing a newer
edit. No blind resend or optimistic remote approval/streaming turn is created.

The actual v1.1.0 SDK was inspected: turns use ordered `responseParts`; text and
reasoning use `id/content`; tools use `toolCall.toolCallId/status`; input requests
use `request.id/questions`, optional `response`, and typed answer unions.
`StringOrMarkdown` can be a string or `{markdown:...}`. Response nodes are keyed
by turn and part IDs (position only for SDK parts with no stable ID). Native
`details` and input nodes survive token updates; altered input schemas rebuild
only that form. Near-bottom scrolling follows streaming; readers above the
bottom retain their position and get a jump-to-latest button.

Markdown uses goldmark v1.7.13 (GFM, raw HTML disabled) and a strict bluemonday
v1.0.27 allowlist on the server. GET chat and authorized `chat.updated` events
(including reset snapshots) carry `renderedMarkdown`, keyed by `turn.id+":"+partIndex`.
Upstream enrichment is discarded and rebuilt from typed markdown content. Only
strings in that server-generated map reach the browser's single HTML insertion
point; unchanged HTML leaves the keyed node untouched. Missing enrichment uses
literal text, as do reasoning and arguments. Tool outputs use a separate typed
renderer described below. Markdown images, styles, raw HTML and request-producing
elements are disallowed. Only
HTTP(S) links survive, with `rel="nofollow noreferrer noopener"` and `target="_blank"`;
there is no automatic external navigation or content fetching. Each render owns
its parser/policy and retains no global cache. Enrichment covers the latest 100
completed turns plus active state, with a 2048-entry/1 MiB markdown input budget
(active first); older/oversized content remains visible as text. Canonical tool
result references can be explicitly loaded as described below; full terminals,
large/streamed uploads and rich diffs remain unavailable. Composer + supports
small inline attachments: native file/camera pickers, local JPEG/PNG compression
(≤1280 px / 256 KiB), up to four files / 512 KiB total, previews/removal and
scoped draft retention. Only explicit Submit sends canonical AHP embedded data;
document interpretation depends on the host/provider. Physical camera capture
is browser/device dependent and is not emulated by the Firefox tests.
Configuration uses an explicit JSON-object editor with the resolved/current schema displayed; the
service remains authoritative for capability/schema/mutability validation
(the current public projections do not expose all host capabilities).

### Hosts overview design

The drawer is a real hosts overview, not a second application home screen. A large
**Hosts** heading and saved/connected summary lead into keyed cards grouped by
**Connected** and **Other**. The near-black (`#0d1117`) canvas, blue primary
buttons, rounded cards/pills, muted secondary text and generous spacing are
screenshot-inspired; no OS status/navigation bars, pretend bottom tabs, Resources,
Automations, or terminal features are added. Light and system themes remain.
The desktop sidebar is 360px; mobile uses the available width minus 48px for the
backdrop. Long labels, hostnames, status pills and controls wrap at narrow widths.
Status dots always accompany readable state text, never color alone.

Cards use only the actual Host projection: label/ID, observed connection state,
and endpoint-derived hostname/transport. `safeEndpoint` accepts only absolute
`ws:`/`wss:` URLs and returns `URL.hostname` (no userinfo, port, path, query or
fragment); invalid/unsupported values get a constant fallback, never raw endpoint
text or parser errors. `ws:` is explicitly **Not encrypted** in amber; `wss:` is
**TLS**. There is no invented server version or provider: the public Host model
does not supply those fields. Session counts appear only for a matching
`catalog.hostId` with an actual sessions array; stale counts say cached/stale,
and other hosts say **Sessions not loaded**, not zero.

A card's label button selects the host locally using the same scope/draft logic
as the labeled **Current host** select. Switching hosts clears the old catalog
and schedules reads, never connect/disconnect or another remote mutation; clicking
the already-selected card preserves the current chat. Each connected card's blue
**+ Session** selects its host and opens the existing creation dialog. Both
configuration resolve and creation capture that explicit host path when the
modal opens, so later selection changes cannot redirect the submission. Other
cards' session buttons are disabled. The dashed **+ Add host** footer opens the
existing registration dialog. Existing integration IDs (`#hosts`, `#add-host`,
`#new-session`, `#sessions`, `#host-status`, etc.) remain; new overview hooks are
`#host-cards` and `#hosts-summary`.

Advanced edit/connect/disconnect/remove controls are grouped in native **Host
actions**, and theme/refresh/sign out in native **Settings**. Sessions and their
primary creation button remain outside disclosures; chat/configuration/disposal
controls are grouped separately. The compact main title and normal-flow composer
remain independent of navigation. Host command feedback text/ownership and
failure reporting are unchanged.

### Typed tool results

Expanded tool cards show actual `content` blocks rather than their surrounding
state JSON. `tool-output.js` preserves plain text/line breaks, decodes base64
UTF-8 text and JSON, previews PNG/JPEG/GIF/WebP images, and supplies native
WAV/OGG/MP3 controls (no autoplay/preload). Structured-only output is formatted
JSON; terminal previews/exit codes, file-change summaries and subagent labels
have typed displays. Familiar JSON `content` and `result.content` envelopes in
text results are unwrapped (four levels / 256 blocks). Arguments and raw state
are separate disclosures. Image/loaded-result nodes survive repeated updates.

Only inline base64 raster/audio data with allowlisted MIME/signatures is used;
never HTML insertion, remote image URLs, SVG, iframes or model-supplied fetches.
Invalid/unsupported content displays a readable fallback. A 4 MiB preview limit
bounds binary decoding. CSP permits images from data and audio from data only;
Markdown's separate no-images policy remains unchanged.

A canonical AHP `resource` block offers an explicit Load result button. The
browser supplies only the turn/tool/content index through the owning chat path.
The server verifies association and retrieves bounded data through AHP
`resourceRead`. No arbitrary URL/URI endpoint is exposed; unavailable hosts or
unsupported resource reads produce an error/retry control. References inside a
JSON-encoded wrapper without a canonical indexed AHP block cannot be loaded.

### Mobile-first workspace

`#timeline` is the full-height `<main class="chat-view">` and the **only chat
scroll surface**, on desktop and mobile. Its normal in-flow toolbar shows
`#session-title` and optional `#chat-title`; keyed turn children live in `#turns`,
not in the structural main. View caching stores those turn nodes/keys and main
scroll position. Streaming follows the bottom only when already near it; readers
above it stay in place. The small floating `#latest` button jumps the entire main
to its bottom. The composer is in flow, never fixed to the viewport. Pending
messages use collapsed `#queue-panel`/`#queue-summary` (hidden when empty); notices
use collapsed `#status-panel` near the composer, which opens for failures or
unknown operation outcomes. Help/completions are collapsed native disclosures;
Cancel and Resume appear directly beside the composer when relevant. Existing
server Markdown policy is retained.

All application, host, session and chat-picker/configuration controls are inside
`aside#sidebar`, which has its own navigation scroll. `#sidebar-toggle` is a
floating 44px button, not a reserved header strip. At **768px and below**, the
drawer defaults closed so the selected conversation fills the viewport. Desktop
starts with navigation visible and can also collapse it. `#sidebar-close`, the
mobile `#sidebar-backdrop`, and Escape close it. `workspace[data-nav-open]`,
`aria-expanded`, and sidebar `hidden`/`inert` stay synchronized; mobile-open main
is inert and Tab/Shift+Tab are contained inside the drawer. Closing restores the
opener with `preventScroll`; explicit session/chat selection closes mobile only
and focuses the main title. Breakpoint changes reset navigation to the relevant
default without changing chat selection, drafts, turn nodes or scrolling in JS.
Authentication loss hides all navigation/backdrop and focuses the token input.
Menu operations issue no HTTP/AHP commands.

Native modal dialogs retain their own focus containment/Escape behavior and
restore an available opener; drawer key handling yields to an open dialog.
Controls are labeled; CSS supports system/light/dark theme, reduced motion,
safe-area padding, `100dvh`, 16px mobile inputs and 44px touch targets. Code blocks
and tables can scroll independently without horizontal page overflow.

### Shared theme setting

Theme is a server-persisted **shared operator setting**, not a per-browser or
per-user preference. After authentication the browser reads `GET /api/v1/settings`
(`{theme: "system" | "light" | "dark"}`). Selecting a theme sends
`PUT /api/v1/settings` with `{theme}` using the authenticated session and CSRF
token. The appearance changes only after the server confirms the same theme;
failed or unconfirmed saves retain the previous appearance and restore the
selector. Errors appear safely as text in Status and notices, including the
server request ID when supplied. No localStorage or sessionStorage is used.
`system` removes the explicit theme override and follows the OS color scheme.
Other browsers pick up the shared value on their next authentication/reload;
there is no live cross-tab theme synchronization. An older server without the
settings route (404) keeps the system default and disables theme selection;
other settings read errors remain visible.

Keyboard caveats: these DOM tests cannot certify OS virtual-keyboard resizing,
browser chrome/safe-area changes, screen-reader announcements inside collapsed
status details, or native select/dialog behavior on a particular mobile browser.
The viewport declares `interactive-widget=resizes-content`; support varies.
Expand Status and notices to read feedback. No upstream controls are invoked by
opening/closing navigation or dialogs.

## Validation

From the module root:

```sh
go test ./pkg/webui
go test -race ./pkg/webui
go vet ./pkg/webui
cd pkg/webui
node --test tests/*.test.mjs
npm run check
```

No npm install is needed. The root module owner must add the renderer dependencies:
`go get github.com/yuin/goldmark@v1.7.13 github.com/microcosm-cc/bluemonday@v1.0.27`.
Go tests cover actual markdown/code/GFM rendering, malicious raw HTML/images/URLs,
bounded enrichment, concurrent rendering, shell/base paths, traversal rejection,
asset/security invariants and writer failures. Shell layout tests parse the HTML
and verify drawer control placement, accessible initial attributes, the structural
main/turn split, native Settings/Host actions grouping, visible primary host/session
controls, disclosure defaults and retained policy. `js/hosts.js` is included in
the embedded-asset security checks. `hosts.test.mjs` tests grouping, matching-host
counts, stale/empty catalogs, endpoint redaction, explicit status text, disabled
session actions, keyed stability, and literal text rendering using DOM nodes with
no `dataset` and a rejecting HTML setter. `host-actions.test.mjs` exercises real
application handlers: selection performs no mutation, and both card/global session
dialogs resolve/submit to their captured host with the actual form body even if
selection changes before submission. Navigation Node tests
exercise responsive defaults, authentication, Escape/dialog precedence, Tab
containment, focus restoration and no-request preservation of local state. HTTP adapter tests also cover
sanitized GET/SSE/reset projections and discarded upstream rendering hints.
Node tests use a lightweight DOM/HTTP/EventSource double: scoped drafts, failed/unknown
submissions, auth/CSRF, queue swaps/full ID bodies, pending/unknown disabling,
authoritative ordering and rejection, actual command bodies, stable keyed ordered streaming,
collapsed approvals, input controls, stale revisions/reset arrays, scroll and
coalescing, enrichment-only HTML insertion, text fallback, and unchanged-HTML
node preservation. The reconnect regression uses a virtual clock and explicit
HTTP barriers: high-revision caches, disconnect, initial connect rejection then
connected SSE, cached catalogs, proactive selected GETs, delayed host/catalog/
session/chat snapshots, generation fencing, monotonic stale revisions, explicit
reset baselines, busy duplicate suppression and event storms. It asserts preserved
selection/drafts/modes/expanded tools/scroll and restored send/cancel controls
without running periodic poll callbacks. The same deterministic regression also
covers empty 204 vs operation 202 bodies, registration connecting -> SSE/
catalog connected with actual counts, delayed update DTOs, disconnect/removal,
non-host completion, sticky errors/CSRF/outage warnings, preserved drafts,
operation pending/confirmed/failed/unknown notices, opposite-action and selection
fencing, and a host disappearing before its delayed 204 arrives. Async DTOs on
connect in the double exercise response classification, not a claim that the
current HTTP adapter makes lifecycle commands asynchronous. The DOM double does not parse HTML; Go tests check sanitized
elements/attributes. These are not real-browser layout/mobile-keyboard or live-host
validation; no remote sessions are mutated by tests. The adapted CSS's
Apache-2.0 attribution/license are retained in `NOTICE` and `LICENSE`.

### Files & Changes

The focused session-rooted file browser and safe host-advertised accept/reject
workflow live inside the selected session's collapsed **Advanced turn options**.
**File explorer…** opens a lazy, nested folder-tree popup; **Review changes…**
opens the review popup. Neither is permanently visible or in the sidebar.
See [FILES.md](FILES.md) for bounds, authorization,
protocol/host limitations and fixture-only Firefox coverage.

### Older chat entries

**Advanced turn options → Load older chat entries** loads the selected chat's
next read-only history page and reveals it at the top of the conversation.
The original **Load older turns** action above the first entry still preserves
the current scroll anchor. Both actions share pending/cursor state and are
disabled when the host advertises no further history. The top action can be
off-screen because opening a chat normally scrolls to the latest entries.
The shortcut is tested in real Firefox with fixture-only history fetches;
no model turn or live conversation mutation is needed for validation.

### Multiple host agents

New-session dialogs discover the clicked host's advertised agents and offer an
explicit **Agent** dropdown with directory capability hints. Session labels
preserve provider identity. Copilot models use local per-chat selection sent
only with explicit message submission, not Zot's management configuration API.
See [AGENTS.md](AGENTS.md) for routing, capability and credential boundaries.
