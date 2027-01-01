# Perch

**perch: Come and go. Your agents stay.**

An [Agent Host Protocol](https://github.com/microsoft/agent-host-protocol) (AHP) host for the
[zot](https://github.com/patriceckhart/zot) coding agent and, optionally, **Copilot CLI via ACP**, written in Go.

Use the browser UI or connect the VS Code **Agents window** (or another AHP client) over
WebSocket. Clients can create sessions, chat, follow streaming tool activity, cancel turns and
queue follow-ups. No GitHub tunnel or SSH connection is required.

By default, each AHP session owns a private `zot continuous serve` subprocess in its working
directory. Alternatively, `--endpoint` attaches to an existing continuous host without owning
its lifetime. Both modes allow an interactive zot TUI to attach to the same conversation.
Zot uses its own provider configuration and credentials; the bridge does not expose them through AHP.

> **Status:** early. It is tested end to end with Microsoft's official AHP Go client, against
> both a scripted fake zot and a real `zot` binary. Both zot and GitHub Copilot CLI have
> been tested with each of these clients: the VS Code Agents window and
> [AgentHost Client](https://agenthostclient.com/) on mobile.
> The VS Code-specific workarounds come from [Qusic/pi-ahp](https://github.com/Qusic/pi-ahp).

## Build

From the repository root, using Go 1.27.5 or newer:

```sh
go build -o bin/ ./cmd/perch ./cmd/perch-client
```

This produces `bin/perch` (the AHP host with optional web UI) and
`bin/perch-client` (the standalone web client for AHP hosts).
Both build from this Go module. The UI assets are embedded; no Node.js,
frontend build, sibling checkout, or build tags are needed to compile or run.

### Use Perch from an ACP client

Register the **same binary** as a custom stdio agent, using one entry per
backend. For example, a local ACP client can launch:

```sh
perch acp --agent zot --endpoint ws://127.0.0.1:8765/ahp-bridge --token-file /path/to/token
perch acp --agent copilot --endpoint ws://127.0.0.1:8765/ahp-bridge --token-file /path/to/token
```

Start the upstream host with `perch --agents zot,copilot --ahp-token-file
/path/to/token`. The token file must be a private regular file. The adapter
also accepts the normal Perch URL with `?tkn=...` via `--endpoint` or
`PERCH_ACP_ENDPOINT` instead of a token file. It does not launch a new host,
and its stdout carries ACP frames only. Both sides
must see the same absolute project directories; use `--workspace-root` to
restrict accepted `cwd` values. This restricts session selection, not the
backend agent's filesystem permissions. For clients such as bb that probe the
catalog from their own daemon directory, `--allow-model-probes` allows
temporary, prompt-disabled probe sessions under the workspace root.

MCP tools supplied on ACP session setup are refreshed before each prompt.
Clients that recognize `agentCapabilities._meta["perch.dev/turn-mcp"]` can
send `_meta["perch.dev/turn-mcp"] = {"mcpServers": [...]}` on `session/prompt`
to replace that session's MCP server list. An empty list removes the servers;
omitting the extension keeps the current list. The remote backend session
and conversation are unchanged. Set `--diagnostics-file` (or
`PERCH_ACP_DIAGNOSTICS_FILE`) to capture session IDs, tool names, catalog
fingerprints and instruction-block presence without prompt content or credentials.

The ACP client gets the backend's model catalog and advertised reasoning
options, streaming output and tool approvals, and persistent session IDs for
`session/load` or `session/resume`. `session/close` detaches; `session/delete`
disposes the session. ACP-supplied MCP tools run through the adapter in the
ACP client's environment and are registered as Perch client tools. The adapter
lists MCP tools during session setup; it does not forward MCP prompts or
resources. AHP-only controls such as chat queues, subagent views, and structured
questions are not exposed by this adapter.

The adapter reports per-turn token consumption and context usage when the
backend supplies them. Zot also reports cumulative USD cost when accounting is
complete. Copilot's billing units are not reported as dollars.

## Run the AHP host

For zot, install a recent `zot` with `continuous serve` support. For Copilot,
install and sign in to a Copilot CLI that supports `--acp`. Put the executables
on your `PATH`, or set `--zot` and `--copilot`. Copilot-only mode does not require
zot. Local zot continuous connections use Unix sockets; Windows named-pipe
attachment is not implemented.

```sh
./bin/perch                                             # zot only, saved loopback address
./bin/perch --listen 127.0.0.1:8765 --agents zot,copilot  # both agents on one listener
./bin/perch --agents copilot --cwd ~/code/myproject      # Copilot only
./bin/perch -- --provider anthropic --model claude-sonnet-4-5
```

The host prints a token-bearing `ws://.../ahp-bridge` URL. Paste it into the
[VS Code Agents window](#connect-from-vs-code) or another AHP client, and keep it private.
The browser UI is off unless you pass `--web-ui`.

Everything after `--` is passed to bridge-managed `zot continuous serve` processes, including
the temporary startup probe. Store, socket and other lifecycle flags belong to the bridge;
use the bridge's `--cwd` instead of forwarding it. Zot flags after `--` are rejected with an
external endpoint, since that host is configured separately.

The managed probe discovers the configured provider, model and model list. If it fails, the
bridge logs a warning and still starts; session creation can subsequently fail. An external
probe connects directly and never creates a probe conversation or launches zot. Failure to
connect to an external endpoint is a startup error. Without `--conversation`, its model catalog
is advertised without guessing the default model from the first catalog entry.

The first run creates `settings.json` in your user config directory (`~/.config/perch/` on
Linux, `~/Library/Application Support/perch/` on macOS, `%AppData%\perch\` on Windows).
It holds a `listen` address and a random connection token, so the URL stays the same between runs.
Existing settings with separate `host` and `port` keys still load; new settings use `listen`.
`PERCH_DIR` (an absolute path) overrides the directory. If no Perch settings
exist, the host reuses the old `zot-ahp` settings directory so sessions and
tokens remain available. The previous `ZOT_AHP_DIR` override still works.

At startup, Perch prints a color banner on an interactive terminal. Redirected
output, `NO_COLOR=1`, and `TERM=dumb` use a plain ASCII summary. Explicit
`--log-format json` writes the readiness summary as a structured event instead.

### Browser UI

The embedded UI uses the same sessions as other AHP clients. Enable it with a
**separate browser login token**, either `--auth-token` or `--auth-token-file`.
This example generates a token with OpenSSL; use the printed token to sign in:

```sh
WEB_TOKEN=$(openssl rand -hex 24)
printf 'Browser login token: %s\n' "$WEB_TOKEN"
./bin/perch --listen 127.0.0.1:8765 --agents zot,copilot \
  --web-ui --auth-token "$WEB_TOKEN" --log-level debug
```

Open **http://127.0.0.1:8765/ui/**. For a trusted LAN setup, prefer a private
token file rather than passing the token in an argument:

```sh
(umask 077; set -C; openssl rand -hex 24 > ./token.txt)
./bin/perch --listen 0.0.0.0:8765 --agents zot,copilot \
  --web-ui --auth-token-file ./token.txt --log-level debug --allow-insecure-listen
```

From another machine, open `http://<server-ip>:8765/ui/`. If you bind to a
specific LAN IP instead (`--listen 192.168.1.166:8765`), also pass
`--allow-insecure-upstream`. With the wildcard bind, the embedded client
connects over loopback and does not need that flag. Do not expose the plaintext
listener to the Internet: credentials and traffic are not encrypted. A
command-line token can appear in process listings; use a file on shared machines.

| Endpoint | Purpose | Authentication |
|---|---|---|
| `/ahp-bridge` | AHP over WebSocket | AHP connection token in `?tkn=` |
| `/api` | [Bridge management API](#management-http-api) | AHP connection token; prefer Bearer |
| `/ui/` | Browser UI, opt-in | Browser login token exchanged for a session cookie |
| `/ui/api/v1/...` | [UI API and event stream](pkg/httpserver/README.md), opt-in | Browser session or browser token as Bearer |

The embedded client connects over WebSocket to the preconfigured local host.
You cannot add, edit, or remove host entries in embedded mode. Both binaries
share structured web diagnostics: `--log-level debug` includes HTTP, service,
and AHP client events; `--log-format text` selects text instead of JSON. The
bridge's `--debug` wire logging is separate.

### Standalone browser client

Use the standalone binary to connect to one or more existing AHP hosts without
starting a local zot or Copilot backend:

```sh
./bin/perch-client serve --listen 127.0.0.1:8080 --log-level debug
```

Open **http://127.0.0.1:8080/** and add a host. This loopback example does not
require a browser login token. In the host form, use the WebSocket URL without
the token query and enter the AHP token separately. Use `--auth-token` or
`--auth-token-file` to require browser login. The standalone client saves host
configuration and UI preferences in private `./config.yaml` by default; use
`--config` to select another file. See the
[standalone client guide](docs/ahp-client.md) for startup host configuration,
TLS, logging, and persistence.

### Host flags

| Flag | Default | Description |
|---|---|---|
| `--server-name` | `perch` | Agent host name advertised in AHP `serverInfo` |
| `--agent-name` | `zot` | Zot display name advertised to AHP clients |
| `--listen` | saved loopback address | Address and port for HTTP/AHP (e.g. `192.168.1.166:8765`) |
| `--no-token` | off | Disable the connection token for this run |
| `--ahp-token-file` | unset | Use a private AHP token file instead of the saved connection token; omit it from startup logs |
| `--web-ui` | off | Serve the browser UI at `/ui/` and its REST API at `/ui/api/v1` |
| `--auth-token` | unset | Browser login token, supplied at runtime and never saved |
| `--auth-token-file` | unset | Private file containing the browser login token |
| `--allow-insecure-listen` | off | Permit the authenticated UI on a non-loopback plaintext listener |
| `--allow-insecure-upstream` | off | Permit the embedded client to reach a non-loopback plaintext AHP address |
| `--log-level` | `info` | Web diagnostics: `debug`, `info`, `warn`, or `error` |
| `--log-format` | `json` | Web diagnostics: `json` or `text` |
| `--cwd` | current directory | Default working directory for new sessions |
| `--zot` | `zot` | The zot executable |
| `--agents` | `zot` | Enabled providers: `zot`, `copilot`, or `zot,copilot` |
| `--default-agent` | zot if enabled, otherwise first agent | Provider used when `createSession` omits `provider` |
| `--copilot` | `copilot` | Copilot CLI executable for managed ACP subprocesses |
| `--copilot-arg` | unset | One literal Copilot argument; repeat for multiple arguments; commas are preserved |
| `--debug` | off | Log AHP requests and actions, including incoming action payloads |
| `--sequential-tools` | off | Opt managed sessions out of parallel tool rounds; not valid with `--endpoint` |
| `--version` | | Print the host version and exit |
| `--endpoint` | unset (managed) | Existing continuous Unix socket or TCP `host:port` |
| `--conversation` | unset | Attach to this existing external conversation ID |
| `--workspace` | `ahp-<session-id>` | External workspace root to open/create; mutually exclusive with `--conversation` |
| `--endpoint-token-file` | unset | Private file containing one external-host token |
| `--endpoint-tls-ca` | unset | CA bundle for TLS 1.3 to an external TCP host |

For example, `perch --server-name "Lab bridge" --agent-name "Lab zot"` customizes
both advertised names. These are display names: the stable AHP provider ID remains
`zot`. VS Code may use its locally configured remote-host label instead of the
server name. Name overrides apply only to the current run.

Listener flag overrides apply only to the current run; they do not update `settings.json`. To
turn the token off permanently, set `"token": null` in that file. Keep it on whenever the port
can be reached from anywhere other than localhost. Debug traces record methods/action types,
not message bodies or attachment bytes. Protect connection URLs and provider-side logs separately.

### Copilot CLI via ACP

Enable `--agents copilot` or `--agents zot,copilot`. The root catalogue advertises stable
providers `zot` and `copilot`; clients choose with `createSession.provider`. Both backends
share the same WebSocket authentication policy and management HTTP listener. IDs are global
across agents, so duplicate session URIs are rejected. `--endpoint` still means an external
**zot** host; an external ACP socket is not implemented.

Each Copilot session owns a `copilot --acp --stdio` subprocess. The bridge passes that
session's absolute working directory to ACP `session/new` and sets the subprocess cwd to
match. Sessions can therefore use different projects without exposing another listener.
Copilot uses its own login, provider configuration and inherited environment; the bridge
never reads its credential store, requires a separate controller GitHub login, or exposes
provider credentials in AHP. No Copilot SDK/runtime control, native AHP hosting, tunnels or
TUI scraping is used.

Use `--copilot-arg=--model=<id>`, `--copilot-arg=--reasoning-effort=high`, or other ordinary CLI agent
settings. Each repeated flag is one argv entry, with no shell splitting. Everything after
`--` remains **zot-only**. Transport/lifecycle flags such as `--acp`, `--stdio`, `--port`,
`--prompt`, `--resume` and `-C` are bridge-owned and rejected as Copilot arguments.

When Copilot is first enabled, a normal persistent `copilot-initial` session is created in
`--cwd` to discover its model catalogue. Existing Copilot sessions are restored instead.
The model list arrives after ACP session creation; an unavailable CLI/credential setup
marks its session failed without preventing the other agent from working. Models can be
selected per turn through `message.model.id`. Advertised reasoning levels, labels and the
running value are exposed in session `_meta["copilot.reasoning"]` as
`{ "value": "...", "schema": { "type": "string", "title": "Reasoning", "enum": [...], "enumLabels": [...] } }`.
These choices are session/model-specific and refresh on ACP configuration updates;
models without reasoning controls omit the field rather than reporting reasoning as off.
Management snapshots also expose the running `reasoning` and the current model's
`configSchema.properties.reasoning`.

An idle Copilot session accepts `PATCH /api/sessions/:id/config` with
`{"reasoning":"<advertised-value>"}`. This calls ACP `session/set_config_option`
without a prompt, waits for confirmed state and preserves the CLI's managed-policy
checks. A separate `{"model":"<advertised-id>"}` patch switches models while idle
and refreshes model-specific options. Active turns, pending queues and overlapping
changes return **409**. Provider or combined model-and-reasoning changes return
**501**: ACP does not provide an atomic update for them. Tool-filtering defaults
remain CLI settings.

Session-wide permission policy is exposed separately in
`_meta["copilot.permissions"]` using the same `{value,schema}` shape. Only ACP's
advertised `allow_all` choices are forwarded: typically `off` (Manual),
`auto` (Assisted), and `on` (Allow All / YOLO). An idle session accepts a separate
`PATCH /api/sessions/:id/config` with `{"permissions":"<advertised-value>"}`;
combined permission/inference changes are rejected. The response includes the
confirmed `permissions` value. No prompt or slash command is sent, and CLI policy
restrictions remain authoritative. Assisted is agent review, not a security
boundary; Allow All skips individual tool/path/URL approval prompts. This setting
is never enabled automatically. Zot currently advertises no mutable equivalent
and rejects permission-policy changes rather than silently ignoring them.

Text/reasoning stream into AHP response parts. Tool progress/results and textual file-diff
previews are displayed, and ACP permission options are exposed as AHP confirmations. The
bridge publishes session/catalog metadata only when it changes, so text-only chunks
do not force per-chunk catalog refreshes or interrupt downstream streaming batches. The
bridge returns the user's selected option ID; it does not add `--yolo` to bypass approvals.
Any subscribed AHP client may resolve an approval once. Cancellation drains the outstanding
prompt before starting a queued follow-up; an agent that fails to settle cancellation is
stopped after ten seconds. Foreground/background completion follows the ACP prompt response.

Supported input includes text, simple attachments with `modelRepresentation`, embedded
UTF-8 documents/images (images require advertised ACP support), and regular local files
within the session workspace. Attachments are bounded; unsupported selections, remote
resource references and binary documents are rejected rather than silently discarded.
Separate subagent chats, paginated history, changeset operations and historical usage accounting are
not currently exposed for Copilot. Slash-command prompts are passed to the CLI, but there
is no bridge command-completion menu yet.

Copilot's `assistant.usage` and `session.usage_info` ACP runtime events are subscribed
without enabling a separate SDK controller. `chat/usage` carries the latest root model
request's input/output/cache counts, while `_meta.turnTokenTotals` sums reported calls
within the current user turn, including reported subagent calls. Copilot input counts
already include cached tokens; they are not added again. Replayed accounting/event
identities are deduplicated within the turn. Session `_meta.contextUsage` exposes
the normalized root context report with `measurement: "currentContext"`, so clients use the
effective selected context tier rather than a guessed model maximum. Model/tier changes
invalidate the old context measurement until Copilot reports a new one. These transient
events do not reconstruct consumption for restored historical turns. The previous
`_meta["copilot.context"]` remains a compatibility alias.

Copilot restoration publishes completed history with the standard
`chat/turnsLoaded` action. Direct clients that subscribe while ACP `session/load`
is still running receive the historical turns when loading finishes; they do not
need to resubscribe or interpret a windowed-only snapshot notification. Historical
messages are not replayed as live turn/tool activity.

History replay preserves ACP user-message image and embedded-resource blocks as
AHP message attachments, including attachment-only messages and mixed text/image
chunks. Local resource links remain references; they are not read from arbitrary
paths during replay. Invalid or unsupported blocks produce an explicit unavailable
attachment and a sanitized diagnostic instead of disappearing. Recovery depends
on what ACP replays: the bridge does not scrape Copilot's private journal or recover
deleted temporary upload files, and cannot restore bytes omitted by the backend.

Other ACP controls not yet forwarded include context-size selection (`contextTier`),
agent/plan/autopilot modes, structured
`elicitation/create` questions, plan/available-command updates, optional MCP-server
configuration, and Copilot-specific foreground/background activity notifications.
The installed CLI advertises these controls conditionally; this is not a promise that
every model/version supports them. Both per-tool approval choices and advertised
session-wide permission policy are supported.

The private identity registry is `<settings-directory>/sessions/copilot/sessions.json`.
Conversation history remains in Copilot's normal CLI profile. Restart uses ACP `session/load`
and replaces the AHP chat with recovered history; unrelated personal CLI sessions are never
imported automatically. Changing the CLI profile/credentials may make saved IDs unavailable,
which is reported as a failed session rather than silently creating a new conversation.
Stopping/deleting an AHP session stops its owned process and removes its bridge registry
entry, **but preserves Copilot's saved CLI history**. Shutdown preserves registry entries.
Live work is interrupted; drafts/queued follow-ups are not restored.

**There is no live native Copilot TUI attachment in this ACP mode.** Management snapshots
identify `agent: "copilot"` and its CLI conversation ID but omit `attachCommand`/endpoint.
Reasoning is omitted only when ACP does not advertise its running state.
Do not force `copilot --session-id` against an open ACP session: it resumes disk history and
can create conflicting live state. Multiple AHP clients can still share through the bridge.
Native AHP support remains a possible future backend, not part of this implementation.

### Client-provided tools (Zot and Copilot)

AHP clients can register session-scoped tools with
`session/activeClientSet.activeClient.tools` (or `createSession.activeClient`).
Copilot discovers and calls them through a private MCP adapter; bridge-managed
Zot hosts receive `ahp_list_client_tools` and `ahp_call_client_tool` through an
explicit extension. The owning AHP client executes requests from
`session/inputNeededSet` (`toolClientExecution`) and returns
`chat/toolCallComplete`; the host validates ownership and routes the result back
to the waiting agent. Calls are cancelled on disconnect, withdrawal, turn end,
or timeout. External Zot hosts cannot be injected with the adapter.

See [client tool registration and execution](docs/client-tools.md) for wire
examples, lifecycle details, and limitations.

### Managed zot hosts and TUI attachment (default)

At startup, the bridge creates an initial session in `--cwd` (the current directory by default),
so you get a TUI attachment command **without connecting VS Code or creating a chat first**.
This session is listed in VS Code; open it to share the TUI's conversation. Creating a different
session creates a separate conversation and host.

**Managed sessions default to parallel tool rounds.** The bridge sets zot's
`parallel_tools: true` conversation policy; independent calls in the same model response,
including subagent delegations, may execute concurrently. New child conversations inherit
it. This applies to **all tools**, not just subagents: agents editing shared files or running
conflicting shell commands must order dependent work in separate responses. Zot still keeps
rounds containing `handoff` sequential.

Use `perch --sequential-tools` to retain zot's sequential default. The bridge merges only
this policy into the saved configuration, preserving provider/model, reasoning, instructions
and tool restrictions. Idle saved conversations adopt the chosen policy on restoration.
Active restored work is left alone; policy application is deferred until settlement and
checked before the next bridge prompt. Existing persisted `after` edges are never rewritten.
External hosts (`--endpoint`) and model probes retain their own scheduling settings.

Each AHP session starts its own continuous host with a private **persistent store** under
`<settings-directory>/sessions/stores/<storage-id>/` and a temporary runtime socket. On Linux,
that defaults to `~/.config/perch/sessions/`; `PERCH_DIR` overrides the settings directory
and therefore the session directory too. The private `sessions.json` registry maps stable AHP
session IDs to their working directories, titles, creation timestamps and zot conversations.
A directory lock prevents two managed bridges from using the same session directory.

On restart, saved sessions are restored automatically instead of creating another initial
session. Zot supplies the conversation history and running model configuration. If a saved
working directory cannot be resolved, startup reports an error and leaves the saved data
intact; restore that directory before retrying. Stores that fail to open also remain intact.
When a host is ready, the bridge prints a **copyable TUI attachment command to stderr**, including
that session's exact conversation ID and working directory. The complete command appears on
its own line, without the log prefix, so you can run it from any directory:

```sh
zot --continuous '/tmp/perch-host-.../host.sock' --continuous-conversation '<conversation-id>' --cwd '/path/to/project'
```

Run this command on the machine running `perch`: the Unix socket is local, not the AHP
WebSocket URL. The temporary startup model-probe socket is closed and is not an attachment endpoint.

The TUI and AHP see the same conversation, including prompts submitted by the other view.
Closing the TUI only detaches it. Shutting down the bridge stops owned hosts but **preserves
the registry and stores**. Explicitly deleting a session removes its registry entry, stops its
host and then deletes its persistent store. If deletion is interrupted by a crash, the next
startup cleans up unreferenced managed store directories. The temporary startup model probe
is always disposable.

On Linux, a parent-death signal also kills an owned host if the bridge is abruptly killed.
Other Unix platforms currently only guarantee process cleanup on orderly shutdown. A crash
can leave orphaned temporary runtime directories. Runtime socket paths change after restart;
use the newly printed TUI attachment commands. Active work is interrupted when an owned host
stops; persistence does not keep its process running.

### Management HTTP API

The bridge also serves an **Echo-based JSON API at `/api` on the same port** as
its AHP WebSocket listener. No additional listener or configuration is needed.
Use the same connection token, preferably via `Authorization: Bearer <token>`;
`?tkn=` and `?token=` are accepted too. `--no-token` disables API authentication
as well, but requests carrying an `Origin` header are rejected in that mode.
No CORS access is enabled, and API responses use `Cache-Control: no-store`.

| Method | Path | Result |
|---|---|---|
| GET | `/api` | Session count and total AHP connection count |
| GET | `/api/sessions` | `{ "sessions": [...] }` catalogue |
| GET | `/api/sessions/:id` | One session, including its TUI attachment command |
| PUT / PATCH | `/api/sessions/:id/config` | Apply model/provider/reasoning fields atomically; return updated session (200) |
| POST | `/api/sessions/:id/stop` | Dispose the session (204 on success) |
| DELETE | `/api/sessions/:id` | Same disposal operation |

Use the bare session ID (`initial`, for example), not the `ahp-session:/` URI.
Session details include title, status (AHP bitset), lifecycle, cwd, timestamps,
`managed`, `starting`, and `connected` (the bridge-to-zot connection). Once the
continuous connection is ready they also include `endpoint`, `conversationId`,
and `attachCommand`. Startup/failed sessions may have no attachment details.
Commands reference credential-file paths, never secret token contents.

Session list and detail responses also report the **running** model configuration:

- `model`: AHP `SessionModelInfo`, with `id`, `provider: "zot"`, display `name`,
  and `vendor` for the underlying zot provider. Advertised metadata can include
  context/output limits, `supportsVision`, a reasoning `configSchema`, and
  `_meta.input` (for example, `["text", "image"]`).
- `capabilities`: catalogue metadata with `input`, tri-state `supportsVision`,
  and boolean `supportsReasoning`. This describes advertised support, not whether
  reasoning is currently enabled.
- `reasoning`: zot's current reasoning level; an empty string is preserved.

#### Change the current session's model or reasoning

GET `/api/sessions/:id` remains the read equivalent. PUT and PATCH
`/api/sessions/:id/config` both use **partial-update semantics**: omitted fields stay as-is.
The request uses flat string fields, not the GET response's AHP model descriptor:

```sh
# Apply reasoning immediately, without sending a prompt.
curl -X PATCH -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"reasoning":"high"}' \
  http://127.0.0.1:8765/api/sessions/initial/config

# Select a model in the current provider and change reasoning in one commit.
curl -X PUT -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"model":"your-model-id","reasoning":"medium"}' \
  http://127.0.0.1:8765/api/sessions/initial/config
```

Optional `provider` selects the **underlying zot provider** (the GET response's
`model.vendor`, not the bridge provider `"zot"`); supply `model` in the same request when
switching providers. Reasoning accepts `""`, `off`, `minimum`, `low`, `medium`, `high`,
`xhigh`, or `max`; `off` is stored as the empty string. Zot validates model/provider
availability and compatibility; credentials continue to come from zot, never this API.

The bridge snapshots current host configuration, merges only these fields, and sends one
`conversation.configure` with the conversation's expected revision. It never submits a
prompt, changes drafts/history/cwd, restarts a host, or changes existing child conversations.
Unrelated settings (instructions, tools, parallel policy, etc.) are preserved. Updates
persist in the continuous store and publish `session/metaChanged` to connected AHP clients.
Model catalogue metadata may refresh asynchronously after a provider switch.

The session must be ready and idle, with no pending messages: active/busy or conflicting
updates return **409**, missing sessions **404**, unavailable hosts **503**, unsupported
hosts **501**, and refused permissions **403**. Transport/upstream failures return **502**;
timeouts **504** have an unknown outcome—GET the session state before retrying. Conflicts
and timeouts never automatically replay writes. Request JSON must be a single object,
under 8 KiB, with no nulls, duplicate or unknown keys. Invalid requests return **400**
(or **415** for a non-JSON content type, **413** for oversized bodies).

This applies to both managed and explicitly attached external conversations, using their
existing connection permissions. Other conversations on the host are untouched. It does
not implement client-dispatched `session/configChanged` (a server-authored action), nor
change the existing AHP turn-time `message.model` selection mechanism.

`supportsVision` is **true**, **false**, or **omitted (unknown)**, not a guessed
boolean. Explicit zot `supports_vision` metadata takes precedence. Otherwise,
nonempty `input` containing `image` (case-insensitive) implies true; a nonempty
list without it implies false. Missing/empty input and no explicit flag means
unknown. Input metadata is preserved as advertised.

Lookup uses the running model ID **and its underlying provider** when known,
so another provider's same-named model cannot supply capabilities. An unlisted
model still has an ID/name/vendor but no guessed limits or capabilities;
`capabilities` is omitted. If there is no running model yet, both `model` and
`capabilities` are omitted. Management snapshots are detached copies, not mutable
references into the bridge's model catalogue.

For example, the model-related portion of a response might be:

```json
{
  "model": {
    "id": "example-model", "provider": "zot", "name": "Example Model",
    "vendor": "example-provider", "supportsVision": false,
    "_meta": { "input": ["text"] }
  },
  "capabilities": {
    "input": ["text"], "supportsVision": false, "supportsReasoning": false
  },
  "reasoning": ""
}
```

AHP clients receive the same `{ model, capabilities, reasoning }` object in
`SessionState.Meta["zot"]` (wire field `_meta.zot`), initially in session snapshots
and subsequently through `session/metaChanged` actions. Other session metadata
is preserved. The agent's model picker also advertises each model's tri-state
`supportsVision` and input metadata. Running state updates after successful
AHP turn-time model/reasoning changes and external continuous conversation config
commits, including switches made by another client while idle. Model/provider
changes refresh the session catalogue. **Draft model selections are not running
configuration** and do not change these fields; no bridge restart is needed.

`connections.ahp` on a session counts live AHP transports subscribed to its
session, chat, or changeset, counting each transport once. The total at `/api`
includes transports that have not subscribed to a session. These are transport
counts, not client-reported presence hints. **`connections.tui` is `null`
(unknown)**: the continuous protocol does not expose TUI connection presence;
a TUI connects directly to zot and is not visible to the bridge.

```sh
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:34791/api/sessions
curl -H "Authorization: Bearer $TOKEN" http://127.0.0.1:34791/api/sessions/initial
curl -X POST -H "Authorization: Bearer $TOKEN" http://127.0.0.1:34791/api/sessions/initial/stop
```

**Stopping is destructive in managed mode:** it removes the session from AHP,
interrupts active work, stops the owned host and asynchronously removes its
persistent store; attached TUIs disconnect. A 204 means disposal was accepted,
not that subprocess cleanup has finished. In external mode it only disconnects
the bridge; the external host, conversation and other clients remain alive.
Missing sessions return 404. The API has the same trust requirements as AHP:
it exposes local paths and can dispose sessions with history.

### Attach to an external host

Start zot separately, then point the bridge at its socket:

```sh
zot continuous serve --store /path/to/store --cwd /path/to/project
perch --endpoint /path/to/store/host.sock --cwd /path/to/project --workspace main
```

Or attach to an existing conversation instead of opening a workspace root:

```sh
perch --endpoint /path/to/store/host.sock --cwd /path/to/project --conversation '<id>'
```

The bridge creates and lists an initial AHP session in this mode too, and prints its matching
TUI command at startup. With a fixed `--conversation` or `--workspace`, reuse that initial
session in VS Code rather than creating another. If a token/CA file is configured,
the command references its path, never embeds the secret token.

**External ownership is never transferred:** bridge shutdown and AHP disposal only disconnect;
they do not abort work, stop the server or delete its store. An explicit AHP cancellation *does*
request `conversation.abort` and requires an admin token. A fixed `--conversation` or `--workspace`
allows one AHP session at a time; reuse that session rather than creating duplicate views inside
the same bridge. Without either selector, each AHP session opens its own `ahp-<session-id>` root.

Unix-socket hosts must operate on the same local project as the AHP session's directory; the
bridge cannot discover or change the external host's cwd. TCP attachment supports chat, but
local changesets/revert are disabled because the protocol does not expose the remote filesystem.
Folder browsing still accesses the bridge machine, not the remote zot host.

TCP loopback may be plaintext. Non-loopback endpoints require `--endpoint-tls-ca`. Use
`--endpoint-token-file` with a private file containing **one token**, not the server's
`<token> <role>` mapping. The external server's tool policies remain authoritative; AHP approval
forwarding is not implemented, so approvals must be handled through another host client.

## Connect from VS Code

1. In your user `settings.json` (**Preferences: Open User Settings (JSON)**), add:
   ```json
   "chat.remoteAgentHostsEnabled": true,
   "chat.agentHost.allowSignedOutWhenUsable": true
   ```
   The second setting is only needed if you want to connect without signing in to GitHub.
2. Run **Chat: Open Agents Window**. Remote hosts are only available in that window.
3. In the Agents window's Command Palette, run **Agents: Add Remote Agent Host...** and paste the
   URL.

If that command isn't available in your build, add the host to `settings.json` instead.
Third-party AHP hosts document this shape:

```json
"chat.remoteAgentHosts": [{ "name": "zot", "address": "ws://127.0.0.1:34791/ahp-bridge?tkn=…" }]
```

### Reaching it from another machine

The listener is bring-your-own-network. Options:

- **Tailscale/WireGuard:** run `perch --listen <tailnet-ip>:8765` and connect to that address.
- **TLS:** put a reverse proxy (Caddy, nginx) in front and connect with `wss://…/ahp-bridge?tkn=…`.
- **SSH port forward:** works too, if you are fine with SSH.

### Security

The WebSocket endpoint is available only at `/ahp-bridge`. The connection token is accepted as
`?tkn=` or `?token=` on the WebSocket URL. Treat the URL as a
secret: the host prints it to stderr, and URLs may appear in client or proxy logs. The token is
authentication, not encryption; use a protected network or TLS for remote connections. With the
token disabled, upgrade requests carrying an `Origin` header are rejected, but other reachable
clients are not authenticated.

An authorized client can create sessions in host directories, browse and read host files, create
directories, and prompt zot to run tools **as the host user**. The bridge does not broker tool
approvals; the continuous host's configuration and policies decide whether tools can run.
The CLI does not restrict filesystem access to the selected working directory or configure resource
roots. Run the host only for trusted clients and use OS-level isolation if needed. The lack of VFS
file writes does not prevent zot's own tools from changing files or executing commands.

## How it maps

| AHP | Continuous host |
|---|---|
| `createSession` | start an owned host or connect to `--endpoint`; open/select conversation, snapshot and watch → `session/ready` |
| `chat/turnStarted` (client) | `conversation.configure` for explicit selection changes, then `conversation.submit` with a unique request ID and busy rejection |
| Committed user entry from another client | host-authored `chat/turnStarted` |
| Live/committed partials | `chat/responsePart`, `chat/delta` / `chat/reasoning` without replaying overlapping suffixes |
| Committed assistant tool calls | `chat/toolCallStart` / `chat/toolCallReady` |
| Task-scoped tool progress/results | `chat/toolCallContentChanged` / `chat/toolCallComplete`; nested progress stays on the parent tool card |
| Run/task/approval/recovery state | `chat/activityChanged`: queued, thinking, executing tools, waiting, retrying, approval, subagent and recovery status |
| Usage ledger entries | `chat/usage`: latest root model request for context; `_meta.turnTokenTotals` for whole-turn consumption, including descendants |
| `fetchTurns` | Read older durable entries and publish completed pages via `chat/turnsLoaded` |
| Chain settlement | `chat/turnComplete`, `chat/turnCancelled` or `chat/error` |
| `chat/turnCancelled` (client) | `conversation.abort`; completion is observed before starting another prompt |
| `chat/pendingMessageSet` | the next message starts when zot and the changeset scan are idle |
| `model.list` | the model picker; reasoning models get `off`…`max` |

The adapter speaks newline-delimited `{id, method, params}` frames, not subprocess RPC frames.
It starts with a recent history window based on 1000 entries, aligned to real user-turn
boundaries, and watches committed changes with optional RAM previews. Older durable history is
available through `turnsNextCursor` and `fetchTurns`. Dropped watches resume from their durable
revision; expired cursors and disconnected hosts are reported rather than retrying submissions.

### Older-history pagination

A chat with older visible history advertises `turnsNextCursor`. An authenticated client
subscribed to that chat requests the next page with:

```json
{"method":"fetchTurns","params":{"channel":"ahp-chat:/session-id","cursor":"history-opaque-token"}}
```

Omitting `cursor` opportunistically loads the next older page, if present. Unrecognized or
cross-chat cursors return `InvalidParams`; expired reset/generation cursors require a new
subscription snapshot. Recognized repeated requests are idempotent. The result is `{}`;
before that response, the host publishes `chat/turnsLoaded` containing completed turns ordered
oldest-first and the next cursor, omitted when exhausted. The official reducer prepends and
deduplicates turns by stable IDs. Fetching never ends active work or submits a model request.
Root and read-only child chats both support this flow, including recovered attachments and
authorized durable attachment resources.

The bridge reads entry positions with `conversation.search`, not guessed prompt text or
browser-local data. Zot's `More` indicates a truncated snapshot, not deleted history. Reset
markers remain in durable history. Initial attachment shows only the conversation after the
latest reset, but its older cursor also advertises retained **pre-reset archived history**.
Explicit `fetchTurns` can cross reset markers without restoring those messages into zot's
active model context. Pre-reset completed turns carry
`message._meta["zot.archivedHistory"] = { archived: true, readOnly: true, resetSequence: N }`.
Post-reset turns are not marked archived. Historical reset markers separate recovered segments;
they are never replayed as live resets while publishing an archived page. A newly performed
reset still invalidates old cursors, clears the current view and advertises the retained archive
again. Attachments and durable resource access are preserved in archived turns too.

Archived turns are display-only completed history: browsing performs no submit/configure/reset
writes and cannot resume or cancel an archived turn as active work. HTTP/UI adapters should
preserve the safe archive marker and label that history appropriately. An initial partial older
turn is withheld until its complete older page is fetched; unusually large turns may exceed the
1000-entry soft budget so their actual user boundary and results are not split or lost.

History reads run outside the host lock and connection read loop. Already loaded pages remain
in authoritative chat state, so fresh clients can receive them; pagination is a shared chat
window, not a separate per-client history cache. HTTP/UI adapters must preserve
`turnsNextCursor`, invoke `fetchTurns`, and wait for `chat/turnsLoaded` rather than treating the
RPC acknowledgement as new history. Their older-history control should prepend while keeping
the visible scroll anchor. No HTTP-client/UI implementation is included in this bridge.

Activity is derived from committed host state, not guessed from a lack of output. Approval,
retry and recovery waits remain visible even if text arrives; the bridge only reports these
states and does not make approval or recovery decisions. Tool cards include concise paths,
commands, read ranges, search queries or delegation summaries when arguments expose them.

Live tool progress uses bounded, per-source snapshots: repeated updates and rolling tails do
not duplicate output, and nested calls update their parent's card without creating orphan
child cards. Early progress is buffered until its committed tool call is ready. Progress is
restricted to the selected conversation and ownership-verified descendants. Completed results
replace live progress, and settlement clears activity. Active attachment snapshots restore
available progress and activity as well as conversation history.

### Delegation visibility

The bridge recursively snapshots and watches owned subagent conversations on the existing
continuous connection. A checkpoint alone is not sufficient: the child's snapshot must name
both the exact parent conversation and the owning `call/<run-id>/<call-id>`. Unrelated roots,
foreign task records and stale previews cannot contribute output or usage.

Delegation cards show **Queued — waiting for <dependency>**, running, approval/retry/recovery
waits, and nested agent status with model-turn counters. Readable child reasoning, answer
text, tool names, result text and committed tool-output tails stream into the parent's card;
child tool arguments and opaque reasoning are not rendered as progress. The chat activity
also names active descendants, so collapsed tool cards need not look frozen. Invocation
updates use confirmed ready refreshes compatible with the pinned reducer and restore the
current content without asking for approval or executing tools again.

Owned children also have **native, subscribable AHP chats**. Each spawning card carries
`_meta.toolKind: "subagent"`, `subagentChatUri`, task/agent description metadata and
`progressMessage`, plus a typed `subagent` content reference. The child records the reverse
edge in `origin: { kind: "tool", chat, toolCallId }`, identifying its **immediate** parent's
card. Nested children therefore link inside their parent child chat, not all to the root.
VS Code can open the worker timeline with its own messages, readable reasoning summaries,
tool cards/inputs/results and live output. Opaque reasoning is never forwarded.

Child chats are read-only: turn submission/cancellation, drafts and queued mutations are
rejected. Their stable URIs are scoped to the owning AHP session and zot conversation.
The main chat remains the default, and children use the existing host/watch connection;
no extra zot processes or prompts are created. Completed transcripts and links remain
available until the session is disposed. Session/root catalogs include their summaries.

Restoration joins terminal task inputs with exact conversation-owner edges and revalidates
each snapshot; it does not derive child identities from provider call IDs. Links are omitted
when historical call IDs are ambiguous or the spawning card is outside loaded history.
Up to 128 child chats are retained per session, starting with a recent complete-turn window;
older pages are available through `fetchTurns`.
A child resnapshot replaces its timeline through `channel/snapshot`; reconnects crossing
that replacement boundary receive full snapshots rather than stale action replay. Clients
whose SDK does not expose snapshot notifications must resubscribe/reconnect to reload them.

Observation is bounded to 64 descendants per root run and 16 levels, with 16 KiB progress
per card; state headers are retained when output tails roll over. Monitoring limits/failures
are reported explicitly and mark accounting incomplete. Child watches resume independently;
an expired child cursor falls back to an ownership-verified snapshot and replacement watch.
Ending observation cancels watches only, never host work.

### Tokens, context and cost

All adapters follow the [agent usage reporting contract](docs/agent-usage.md).
Context is published at **session `_meta.contextUsage`** through
`session/metaChanged`, including idle updates; clients need no backend-specific
lookup. Zot labels its root prompt measurement `lastModelRequest`, while Copilot's
explicit context report is `currentContext`. Limits are optional when unknown.
These are documented bridge extensions, not new standard AHP fields.

The bridge distinguishes **context occupancy** from **consumption**:

- Native `chat/usage` input/output/cache fields describe the **latest root model request**.
  Input includes uncached, cache-read and cache-write tokens. Child usage and compaction
  cannot inflate the root's context window. Fields remain absent when that measurement
  is unknown.
- `_meta.turnTokenTotals` contains `{ model, inputTokens, cachedTokens, outputTokens }`
  rows for whole-turn consumption, including descendants, tool usage and compaction.
  `_meta.directTurnTokenTotals` excludes descendants. These are the optional keys VS Code
  reads for aggregate consumption; clients that do not support them may ignore them.
- `_meta.zot` includes aggregate token counts, cache writes, separately known reasoning
  tokens, `knownCostUSD`, `unknownAttempts`, `tokensComplete` and `costComplete`.
  `costUSD` is emitted only for complete accounting. `context` identifies the last root
  request's prompt tokens and, when advertised, its model window and percentage;
  that nested context object is retained as a compatibility alias, not the
  canonical location for new clients.
- Ledger row IDs deduplicate replay; child subtotals replace earlier contributions.
  A final child snapshot prevents parent/child watch ordering from losing final usage.
- The management API's `usage` and session `_meta.zot.usage` expose persistent cumulative
  **root-conversation** usage, even while idle. They are not whole-tree lifetime totals.

Snapshot limitations are explicit: zot supplies lifetime root totals, not historical
per-turn ledger rows, so an active turn restored after attachment is marked
`historyIncomplete` rather than assigning earlier turns' tokens to it. Completed
current-run delegations are recovered through scoped task records. Child snapshot totals
have no per-model breakdown, so their consumption uses the `unknown` model bucket rather
than guessing that all earlier requests used the current model.

USD is never placed in VS Code's `_meta.cost` (a model multiplier) or converted to Copilot
nano-AIU/credits. Zot does not expose authoritative credit billing; a VS Code credit-cost
widget may therefore remain unavailable. USD subtotals are available in zot metadata and
the management API, and unknown spend is never silently presented as zero.

This improves AHP presentation without modifying zot. The continuous protocol still does not
provide standalone-style token-by-token tool-argument previews; tool cards appear when calls
are committed. Rendering and whether tool details are expanded remain up to the AHP client.

Every action goes through the official AHP reducers (`ahp.ApplyActionTo*`), so the host's state
is exactly what a conforming client rebuilds.

Also implemented:
- `reconnect` with replay (4096-action buffer) or fresh snapshots
- `listSessions` plus the `root/session*` catalogue notifications
- automatic session titles from the first message, and client-initiated renaming
- session changesets with changed-file lists, temporary before/after content for diffs, acceptance and rejection
- host-local `file:` resources (`resourceRead`/`List`/`Resolve` and `resourceMkdir`), for folder browsing
- protocol versions 1.0.0 and 0.9.0

The model picker is seeded from the startup probe. Model and reasoning selections are applied to
zot when a turn starts, not when the draft changes. While the title is `New Session`, a message
with a nonempty first line supplies the session title, truncated to 60 characters.

### Message attachments

Continuous sessions preserve the structured AHP `Message.attachments`, including attachment-only
messages. Embedded resources remain inline with their original base64 bytes, labels, MIME types,
display/range/selection fields, completion `_meta`, and additional attachment fields. Invalid
base64, unsupported attachment kinds, and messages exceeding 16 attachments or 1 MiB of decoded
attachment content are rejected rather than silently losing content.

Resource attachments are captured through the host's authorized resource handler before the
message is accepted. Their source URI is replaced with an opaque immutable `zot-attachment:/…`
reference; labels and relevant fields are preserved. The referenced bytes/MIME are stored with
the message and remain readable after restart even if the original file is removed. No browser
`blob:` URLs, client-local paths, arbitrary HTTP fetches, or temporary content references are
retained. Clients must send local browser files as embedded content unless they already exist
as readable resources on this host. `resourceRead`/`resourceResolve` require subscription to the
owning chat or session, and attachment resources are read-only. Reads support byte ranges.

Zot's actual stored user entries contain `content`, `images` (`mime_type` and base64 `data`),
and a stable `submission_id`; they do not contain the original AHP attachment structure. The
bridge therefore syncs a private versioned message record **before** zot admission, keyed by
conversation and request identity, then binds it to the actual zot submission. A crash before
binding is recovered through `submission.get`, not by interpreting `promptFor()` text. The
record preserves the original AHP message/turn identity plus captured resource content.

The CLI stores these records under `<settings-directory>/attachments/` (0700 directories,
0600 files, atomic synced writes). Managed library sessions without an explicit attachment
directory use their persistent store's `ahp-messages/`; ephemeral stores remain ephemeral.
Library callers attaching external hosts must set `bridge.Options.AttachmentDir` to a stable
private directory. External metadata uses conversation/submission/request identities, not
rotating socket paths. Explicit owned-store disposal also removes its attachment metadata;
external detachment preserves metadata for reattachment.

Live subscribers, fresh chat snapshots, reconnects, root history restoration, and child-chat
restoration receive the structured message rather than only model-input text. Recovery never
resubmits messages or executes model turns. The model receives embedded image bytes and inlined
document content; captured resource bytes are resolved for that input without changing the
canonical AHP attachment. Provider history created before this preservation was enabled cannot
recover original labels or document metadata: only actually stored image bytes/MIME can be
exposed, with generic image labels. Documents are never guessed from transformed prompt text.
Drafts and the bridge's existing non-durable pending-message queue semantics are unchanged.

### Folder browsing and selection

VS Code browses the **host's filesystem**, not the client machine's: `resourceList` returns
immediate file/directory entries and `resourceResolve` returns metadata and canonical symlink
paths. Encoded folder names (spaces, `#`, `%`, Unicode) are supported. Missing files return
`NotFound`; the host does not create placeholder `.vscode/tasks.json` files.

When a selected folder is sent in `createSession.workingDirectories`, the host validates and
canonicalizes it and publishes it in the session state. Managed hosts launch with their process
working directory and `--cwd` set to that folder. External hosts are not reconfigured: their
working directory must already match. The bridge's stderr confirms the selected directory and
prints the TUI attachment command. Browsing alone does not change an agent's working directory.

One working directory is supported per session. To change projects, create a new session;
the continuous protocol does not expose live cwd changes. File reads support byte offsets and lengths, with a
16 MiB maximum per read; directory creation creates missing parents. File writes, copies, moves,
deletes, and watches through the VFS are not implemented.

### Changed files and diffs

Each session and its chat advertise a **Session Changes** changeset. Clients subscribe to its
`ahp-changeset:/<session-id>` channel for the file list and computation status. The host snapshots
the working directory before starting or attaching the session's host and compares it with the files
after each completed turn. It also refreshes after a cancelled turn finishes unwinding or the
process crashes. Scans run outside the host state lock, and the next prompt waits for them.

This works **without Git** and catches changes made by `bash`, not just `write` or `edit` tools.
It reports modifications, additions and deletions; renames appear as a deletion and an addition.
The changeset shows net changes since session creation (or acceptance), not Git's uncommitted
changes or a per-turn diff. Pre-existing edits are part of the baseline. Manual edits and changes made by
other sessions in the same directory can also appear; there is no live filesystem watch.

Each file entry has saved before/after content references, served through `resourceRead` using
`zot-content:` URIs, so clients can open diffs even after a file is deleted or edited again.
`resourceResolve` also provides metadata for these read-only resources.
Text diffs include line counts where inexpensive to compute; binary files and large diffs omit
those optional counts. Saved versions are deduplicated in private, per-changeset temporary directories, created only
when changed-file content is first published. Unchanged files are not copied to disk. The initial
baseline and latest scan still live in memory so changes made by any tool (including `bash`)
can be detected after the turn. Saved versions remain readable until the session is disposed or
the host shuts down; temporary directories are removed at those points. A crash may leave orphaned
temporary directories, but snapshots are not recovered on restart. No Git stage or review
capabilities are advertised.

#### Rejecting / reverting changes

The changeset also advertises **Reject changes** for individual files and the whole changeset.
Invoke AHP `invokeChangesetOperation` with `operationId: "reject"` (or the equivalent `"revert"`
alias); omit `target` for all files or provide a `resource` target for one file. Ranges are not
supported. Like acceptance, rejection requires an idle session and a ready changeset, and
validates an optional target nonce.

Rejection restores the saved **before** content: the session-start baseline or last accepted
version, not Git HEAD or the preceding turn. Modified files are replaced, deleted files are
recreated (with their baseline permission bits), and session-added files are removed. The
conversation, baseline and historical diff resources are retained, and the changeset is rescanned.

Before touching files, the host reads all selected backups and checks that every selected disk
file still matches the published after version (including permission bits). Newer manual edits,
recreated deleted paths, symlinks and non-directory parents cause rejection to fail without
applying the plan. Files are checked again before restoration; external filesystem writers are
not locked, so avoid concurrent editing or submitting from attached TUIs during rejection.
Continuous conversations must also be reachable and idle, but this is a check, not a remote
filesystem lock. Replacement is atomic per file, not
transactional across a whole changeset: an IO failure during application can leave a partial
revert, followed by a rescan of the actual disk state. Restored directory permissions, ownership,
timestamps and other metadata are not preserved.

#### Accepting changes

The changeset advertises an **Accept changes** operation for individual files and the whole
changeset. Accepting keeps the displayed edits and removes them from **Session Changes** without
modifying files, committing to Git, or resetting the conversation. Later edits to an accepted
file appear again, compared with its accepted version. Git commits alone do not clear this list.

Acceptance requires an idle session and a successfully computed changeset; wait for an active
turn or scan to finish. Only the published versions are accepted, so disk edits not yet scanned
are not silently accepted. Existing saved diff resources remain readable. Line-range acceptance
is not supported. The operation uses AHP `invokeChangesetOperation` with `operationId: "accept"`;
omit `target` to accept all, or provide a `resource` target for one file. Actual button/menu
placement depends on the VS Code build and still needs verification in the Agents window.

Snapshot limits and exclusions:
- Only regular files inside the working directory are tracked. Symlinks, special files and files
  larger than 1 MiB are omitted; `.git`, `node_modules`, `vendor` and `.venv` directories are skipped.
- Each scan is limited to 32 MiB of content and 20,000 visited entries, with a five-second deadline
  checked during traversal. `.gitignore` is not interpreted.
- Saved diff content is limited to 128 MiB per session. Scan or storage failures publish a
  changeset error and preserve the last completed file list rather than showing false deletions;
  chatting still works. If the initial baseline scan fails, tracking is unavailable for that session.

Rebuild and restart the host to use this feature, then create a new session.

### VS Code compatibility

- `root/configChanged` is acknowledged. With no advertised root configuration schema, it is
  a no-op; VS Code settings do not override zot's provider or networking configuration.
- `getNetworkDiagnosticsInfo` returns the host version and OS/architecture, with empty proxy
  maps and endpoint list. Provider credentials and proxy environment variables are not exposed.

For compatibility, `completions` sent to a session channel are routed to its chat for any client;
the result is always empty because zot resolves paths itself.

The following workarounds match pi-ahp's and apply when the client identifies as VS Code:

- `session/titleChanged` sent on the chat channel is applied to the session.
- `disposeSession` is refused for sessions that have history. VS Code disposes every loaded
  session when a window's workspace folders change; this must not destroy its saved store.

## Limitations

- **Restoration is not an exact AHP snapshot.** Managed sessions retain identity, title,
  creation time and zot conversation data. Initial history is a recent complete-turn window;
  older history is loaded on demand through `fetchTurns`. Native-entry IDs produce stable turn
  IDs, and bridge-preserved messages retain their original AHP IDs; timestamps may be regenerated.
  Drafts, bridge-local deferred
  work, connections and changeset baselines are not persisted; changesets get a new baseline
  on restoration. A managed host crash restarts against its saved conversation on the next
  prompt. Missed history during a host disconnection is not imported into an existing AHP
  chat; restart the bridge to load a fresh managed snapshot. External conversations persist
  independently and can be attached again, but their AHP catalogue is not saved by the bridge.
- One chat per session. Forks, side chats and `createChat` aren't advertised.
- Tool approval decisions are owned by the continuous host; the bridge does not forward them.
- The bridge currently sends steering messages as later turns, ahead of ordinary queued messages,
  rather than using continuous host steering admission.
- Not implemented: terminals, Git changeset operations (stage/commit), per-turn changesets, resource
  watches, MCP lifecycle, `@` completions, and file writes through `resource*`.

## Try it without an API key

`cmd/fakeopenai` is a scripted stand-in for OpenAI's chat-completions API. It runs real zot turns,
including tool calls, against your files, with no key and no network:

```sh
go build -o bin/ ./cmd/...
bin/fakeopenai &                         # listens on 127.0.0.1:8899
OPENAI_API_KEY=x bin/perch -- --provider openai --model gpt-4o-mini --base-url http://127.0.0.1:8899
```

Then connect VS Code as above and send:

| Message | What happens |
|---|---|
| `what's in the readme?` / `read <path>` | zot calls its `read` tool, then replies with the file's first line |
| `run <command>` | zot calls its `bash` tool (it really runs, in the session's directory) |
| a message containing lowercase `slow` | 300 slowly streamed chunks, for trying cancel and queued messages |
| a message containing lowercase `fail` | the provider returns HTTP 400, and the turn ends with an error |
| anything else | `Hi! You said: …` |

The fake chooses the first matching rule: tool results, `read <path>`, `readme`, `run <command>`,
`fail`, then `slow`. `--delay` sets the pause between streamed chunks (default 30ms; a slow
response uses 20ms if the delay is zero), `--addr` sets the listen address, and `--quiet` turns
off request logging. `OPENAI_API_KEY` just needs to be set; the fake never checks it.

## Development

```sh
go test ./...                            # Go unit and integration tests with fake agents
ZOT_BIN=$(command -v zot) go test ./...  # also runs real zot against fakeopenai
go test -race ./...
node --test pkg/webui/tests/*.mjs         # browser JavaScript tests (Node.js required)
```

The tests drive the host with Microsoft's official AHP Go client
(`github.com/microsoft/agent-host-protocol/clients/go`). They rebuild the chat state client-side
with the official reducers and check that it matches a fresh host snapshot. They cover:

- streaming, tool calls and usage
- live task activity, approval/retry waits, early and nested tool progress, cumulative snapshot
  replacement, conversation isolation and terminal cleanup over the AHP WebSocket
- cancelling a turn, then sending another straight away
- queued messages
- provider errors, and zot crashing then recovering
- persistent managed sessions across bridge restarts, stable session identity and conversation
  history/model restoration, explicit store deletion, startup orphan cleanup and directory locking
- rejecting invalid client actions
- reconnect replay and the snapshot fallback
- the VS Code workarounds
- `file:` resources
- changesets, immutable temporary diff content, accept/reject operations, cancellation/crash updates, replay and scan errors
- connection tokens and protocol version negotiation
- urfave CLI parsing/validation, managed continuous lifetime, external-host detachment,
  imported history and multi-client prompts; an optional real continuous-host round trip

Layout:

```
cmd/perch/          CLI: settings, zot probe, listener
cmd/perch-client/ standalone HTTP/UI CLI for AHP hosts
cmd/fakeopenai/       scripted OpenAI endpoint for keyless testing
internal/ahphost/     agent-agnostic AHP server core (state, sequencing, replay, routing, WebSocket, files)
internal/bridge/      zot integration: sessions, turn lifecycle, event → action mapping, file snapshots
internal/copilotbridge/ Copilot ACP integration
internal/webhead/     optional /ui mount and WebSocket connection to the local AHP host
internal/zotcontinuous/ continuous host client, managed lifecycle and commit → event projection
internal/zotrpc/      legacy `zot rpc` client and shared event types (RPC compatibility tests)
internal/fakeopenai/  the fake chat-completions handler (shared by the command and the tests)
internal/testdata/    fake zot and Copilot agents for tests
pkg/                  reusable AHP client, application service, HTTP adapter and embedded UI
```

The repository and Go module path is `github.com/dariopb/perch`.

## License

Perch is licensed under the [MIT License](LICENSE). Third-party web assets
retain their [Apache 2.0 license](pkg/webui/LICENSE) and [notices](pkg/webui/NOTICE).
