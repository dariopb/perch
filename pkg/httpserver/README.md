# Echo HTTP adapter

```go
err := httpserver.Register(e.Group("/bridge/ahp"), svc, httpserver.Options{
    Token: bootstrapToken, // supply from a private runtime source
    Logger: logger,
    TracerProvider: provider,
    Authorizer: policy, // optional, single trusted operator if omitted
})
```

`Register(group *echo.Group, svc *service.Service, Options) error` only mounts
handlers. It never binds a listener, starts/stops the service, installs signals,
configures global logging/tracing, or owns the supplied service. `RegisterAPI`
accepts the exported narrow `API` interface for fake tests/custom adapters.

For a root mount use `e.Group("")`; Echo concatenates group prefixes literally.
All spec routes are relative to the group: `/healthz`, `/readyz`, `/api/v1/...`,
`/assets/*`, and shell GETs at the group root with and without a trailing slash.
Mount/asset/API URLs are inferred from registered **route templates**, not the
untrusted request URL. `BasePath` is an optional explicit externally visible
prefix for reverse-proxy deployments. `Assets` is a trusted `fs.FS` rooted like
`webui.Assets()` (`css/`, `js/`, and `perch.png`), not a filesystem browser.
Only CSS, JS, SVG, and the named PNG favicon are served; no source directories,
listings, or HTML assets.

## Shared UI settings

`Options.Settings` accepts an independent `SettingsStore` (the service `API`
interface is unchanged):

```go
type SettingsStore interface {
    GetSettings(context.Context) (model.Settings, error)
    PutSettings(context.Context, model.Settings) error
}
```

Inject the CLI-owned persistence file as `Options.Settings` to retain preferences
across restarts. A nil store uses private thread-safe memory, initially
`{"theme":"system"}`, without creating files. Stores must be concurrency-safe
and complete persistence before returning success from `PutSettings`.

Authenticated `GET /api/v1/settings` and `PUT /api/v1/settings` require
`settings.read` and `settings.update` respectively. PUT accepts only
`{"theme":"system"}`, `{"theme":"light"}`, or `{"theme":"dark"}` and returns
the saved object synchronously. Null/missing themes, unknown fields and arbitrary
startup configuration are rejected. Cookie PUTs use the standard Origin/CSRF
guards. Storage failures return safe HTTP 503 `persistence_failed` with a request
ID, never raw filesystem paths or store error text.

These preferences belong to the **shared trusted operator**, not a browser or
individual principal. The browser loads settings only after authentication and
applies theme changes only after successful saves; no browser storage is used.

## Authentication and CSRF

Authentication is required unless explicitly configured with
`AllowUnauthenticated: true`. The embedding application **must bind that mode to
loopback**; the adapter additionally accepts unauthenticated requests only with
a loopback IP/localhost Host header, preventing simple DNS-rebinding attacks.
The adapter has no listener with which to enforce network binding or TLS.

- Automation: `Authorization: Bearer <Token>`. Tokens are compared in constant
  time, never accepted from queries, never returned, and never logged/traced.
  An invalid Authorization header does not fall back to cookies/loopback.
- Browser: `POST /api/v1/login` with `{ "token": "..." }`, JSON Content-Type and
  exact same-origin `Origin`. It creates a cryptographically random server-side
  session and independent CSRF token, not a cookie containing the bootstrap token.
  The response is `{principal,csrfToken}`. Session fixation is prevented by
  replacing/invalidation of an old session on login.
- `GET /api/v1/auth` returns `{principal,csrfToken}` for a browser session;
  explicit loopback mode creates a browser session here. The UI keeps CSRF only
  in memory. Bearer/custom authentication returns the principal and empty CSRF.
- Cookie mutations require an exact `Origin` plus `X-CSRF-Token`. Cookies are
  HttpOnly, SameSite=Strict, mount-path scoped, and Secure with TLS. Default
  absolute expiration is 12 hours; `SessionTTL` accepts 1 minute through 7 days.
  The session registry is bounded at 1024 entries and cleans expired entries on
  access/creation. `POST /api/v1/logout {}` invalidates the session and expires
  its cookie. Stream frames also recheck expiration/logout validity.
- Every mutation, **including bearer/loopback/login**, rejects foreign/null
  Origin and cross-site Fetch Metadata. No CORS is installed. Loopback automation
  without cookies must use application/json and omit browser Origin/Fetch
  Metadata; browser loopback mutations use the same session/CSRF flow.
- Behind an explicitly trusted TLS proxy, set `PublicOrigin` to the exact public
  origin, e.g. `https://example.org`, to check Origin and set Secure cookies.
  Forwarded headers are deliberately not trusted by default. Configure transport
  trust, listener/TLS policy, rate limiting and HSTS in the embedding application.

Bootstrap and upstream host tokens are separate. Token replacement/clear uses
`model.HostInput` semantics; safe host responses never include saved tokens.

## Authorization contract

```go
type Authorizer interface {
    Authorize(ctx context.Context, principal string, resource Resource) error
}
```

`Resource` contains fixed `Action`, host ID, opaque session/chat handles and
optional target (turn/tool/input/queue/operation ID). Authorization errors are
always sanitized to 403. Standalone bearer/bootstrap sessions use principal
`operator`; explicit loopback uses `loopback`.

The policy must be concurrency-safe, fast and **must not reenter the service**:
service/event filters can run under the service commit/event hub locks. Read
policy must support a host-scoped session/chat handle even where the other
handle is absent. Actions are:

- `host.list`, `host.read`, `host.register`, `host.update`, `host.remove`,
  `host.connect`, `host.disconnect`;
- `catalog.read`, `session.read`, `chat.read`, `session.resolve`;
- `session.create`, `session.patch`, `session.dispose`, `chat.message`,
  `turn.cancel`, `turn.resume`, `tool.confirm`, `input.submit`, `queue.remove`,
  `queue.order`, `chat.completions`;
- `operation.read`, `events.subscribe`;
- `settings.read`, `settings.update` (global/shared scope).

Collection access and each returned child are checked separately. Session
snapshots filter denied chat metadata/default-chat references. Chat reads also
check session access. Operation GETs require both service principal ownership
and resource authorization. Commands pass principal/idempotency key through to
the service, never arbitrary RPC names.

SSE supplies the **same filter to service.Subscribe** for cached initial/reset,
replay and live events, and checks again before serialization. Nested
catalog/session events are conservatively withheld entirely if any nested child
is denied (HTTP snapshots instead return a partially filtered list). This avoids
leaking denied titles/URIs without altering the frozen event DTO. Reset operation
ownership is revalidated through `Operation(principal,id)` because the event's
principal is intentionally excluded from JSON. Unknown event kinds are denied.

An embedding policy may additionally implement `Authenticator` to authenticate
request headers/cookies to its own stable principal. It must not use URL/query
credentials. Non-bearer custom browser mutations also require exact Origin and
an implementation of `CSRFValidator`; its frontend obtains its CSRF through the
embedding application's own flow. Built-in UI login supports bootstrap/loopback
sessions, not an arbitrary embedding application's login UI.

## Safe request diagnostics

With an injected DEBUG-enabled slog logger, the adapter emits correlated
`http.request.received`, `http.request.payload`, `http.request.validated`, and
`http.request.rejected` records. Payloads are bounded structural summaries:
known field names, unknown-field count, and body byte count. Authenticated host
registration/replacement also reports safe ID, endpoint scheme/hostname/port,
path length/query count, token redaction, label length, and boolean flags.
Never log raw bodies, arbitrary JSON keys, labels, URL paths/queries, credentials,
headers, prompts, configuration values, tool payloads, or answers. Malformed
JSON is summarized without echoing any bytes. Unauthorized requests are not
body-inspected. No unsafe debug-dump switch exists.

Validation failures report safe static reasons such as `invalid_host_id`,
`unknown_json_field`, `json_type_mismatch`, or `insecure_upstream_disabled`.
Replies contain `{error:{code,reason,message,requestId}}`; the UI shows the ID.
INFO summaries include `error_code`, `reason`, `stage`, and `duration_ms`.
Traces record only safe error categories; when no trace exists, no all-zero trace
ID is logged. Unexpected upstream/embedding errors remain generic and are never
printed verbatim, even at DEBUG.

Successful reads emit `http.response.hosts`, `http.response.catalog`,
`http.response.connection`, `http.response.session`, and `http.response.chat`
DEBUG records: counts, freshness, revisions, and connection status/generation,
not labels, history or credentials. Catalog `source` distinguishes
`stale_cache` from the connected `local_mirror`; HTTP 200 alone proves neither
upstream availability nor subscription restoration. Connect/disconnect report
`http.host.command.before`/`after` state. Response diagnostic IDs are hashed.

Remote plaintext agent registration requires the service's
`AllowInsecureUpstream`; HTTP `--allow-insecure-listen` does not change it.

## HTTP and event behavior

JSON bodies are capped at 1 MiB by default (`MaxBodyBytes`), must be objects,
reject unknown fields and trailing values, and require application/json when
present. Command DTOs are whitelisted; free-form config and typed answer maps
are validated by the service. Empty bodies are permitted only for bodyless
commands. Opaque handles are validated centrally before invoking the service.
`Idempotency-Key` is passed through (bounded to 256 bytes); deduplication,
capability/current-target validation and asynchronous outcomes remain service
responsibilities. Commands return 202 operation DTOs without claiming upstream
confirmation. Queue ordering dispatches the official typed action only after
validating a complete permutation of the current authoritative queue IDs.

Errors have `{error:{code,reason,message,requestId}}`, allowlisted status/code mappings,
and no raw upstream/error details. Headers include CSP, nosniff, restrictive
referrer policy, frame denial and no-store, including shell/assets/errors.
GET/POST/PATCH/PUT/DELETE API requests get injected OTel server spans and slog
records with method, route **template**, status, duration, generated request ID
and trace ID. No global provider, HTTP URL/query/body/header attributes, raw
errors, prompts or credentials are recorded. Health/assets are not traced.

SSE accepts `host`, `session`, `chat` filters and `Last-Event-ID`. Browser cursors
are opaque HMAC-bound to principal/filter/registration and the service cursor;
changed scope/principal, tampering or restart forces an authorized reset. SSE
uses immediate flush, no compression, no proxy buffering, 15-second heartbeats
(`Heartbeat`), refreshed 10-second socket write deadlines and request cancellation.
Disconnect closes only its browser subscription, never AHP sessions/operations.
The service's bounded queue handles slow-consumer continuity by reconnect/reset.

Compose `SSESkipper` into embedding compression/timeout middleware. For supported
writers with `Unwrap` (including Echo gzip), the stream bypasses their buffering
chain before writing; therefore wrappers' byte-accounting hooks are not invoked
for SSE. Middleware without Unwrap must explicitly skip SSE. Proxy/HTTP write
and request timeouts must likewise accommodate stream lifetimes.

Health means process liveness and readiness means the supplied service has been
successfully constructed/mounted; individual disconnected hosts do not affect
readiness. There is no extra readiness introspection in the frozen service API.
The frozen Catalog DTO exposes complete sessions/stale metadata, not HTTP page
cursors or resource revision; pagination of upstream catalogs remains service
work. No remote writes are simulated, and no automatic ambiguous-write retry is
performed. GET chat and authorized `chat.updated` SSE/reset snapshots embed the
unchanged Chat model and add `renderedMarkdown`, keyed by `turn.id+":"+partIndex`.
Goldmark v1.7.13 and a strict bluemonday v1.0.27 policy render recent/active state
without service refetches or a persistent cache. Upstream enrichment is discarded.
The UI inserts only this sanitized HTML, falling back to text when absent; raw
HTML/images are disabled and only HTTP(S) links with noopener/noreferrer survive.
See `../webui/README.md` for render budgets and browser behavior.

Tool results use separate typed text/inline-media rendering, not Markdown's HTML
pipeline. CSP allows inline data images and `media-src data:` audio only. The
optional API extension `ToolContent(ctx,host,session,chat,turn,tool,index)` backs
`GET /api/v1/hosts/:host/sessions/:session/chats/:chat/turns/:turn/tools/:tool/content/:content`.
It requires both chat and session read authorization, validates a canonical
result reference against the exact tool/turn, and retrieves at most 4 MiB through
upstream AHP `resourceRead`. No arbitrary URI parameter is accepted. Embedders
without the extension return unsupported; errors remain sanitized/no-store.

The optional `AttachmentContent(ctx,host,session,chat,turn,index)` extension backs
`GET .../chats/:chat/turns/:turn/attachments/:attachment` (bounded base64 JSON)
and the `/file` suffix (binary file handler). Both check chat/session read access
and derive content only from the exact observed message attachment. Embedded
bytes are used directly; referenced bytes use upstream `resourceRead`. No browser
URI is accepted. Raster images/PDFs can open inline; text is forced to plain text;
Office, SVG and unknown files download as octet streams. `?download=1` forces
attachment disposition. Filenames are header-sanitized and responses stay
no-store/nosniff. Both read paths have a 4 MiB content limit.

## Older chat history

Chat HTTP/SSE projections preserve `turnsNextCursor`. The optional
`FetchTurns(ctx,host,session,chat,cursor)` adapter backs
`POST .../chats/:chat/history` with `{ "cursor": "opaque token" }`.
It requires chat and session read authorization plus normal browser CSRF/origin
checks, supports read-only children, and returns a fresh rendered Chat snapshot.
The service sends only typed AHP `fetchTurns` and waits for the promised reducer
commit/cursor progression; it never dispatches or resubmits old model turns.
The UI prepends with a keyed visible-row scroll anchor and preserves drafts,
attachments, tool expansion and active state. Duplicate clicks are fenced and
opaque cursor values are not logged or placed in URLs. Pagination remains
host-controlled; client/server history-retention limits are separate work.

## Validation

Interface-based Echo/httptest tests cover authentication, cookie/CSRF/logout and
expiration, loopback/rebinding guards, custom authentication, proxy-origin/TLS
cookies, strict body limits, safe errors, every command route mapping, nested
snapshot/event authorization, SSE reset/replay/scope binding/heartbeat/cancellation,
compression-wrapper bypass, base paths/assets/CSP and redacted in-memory OTel/slog.
No listener/live host is started. Service shutdown is not part of the API adapter.

Run `go test`, `go test -race`, and `go vet` on `./pkg/httpserver ./pkg/webui`.
If dependency metadata has not yet been finalized by its owner, use a scratch
`-modfile` rather than modifying the shared root go.mod/go.sum. Browser checks
and their test-double limitations are documented in `../webui/README.md`.
