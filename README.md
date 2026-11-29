# zot-ahp

An [Agent Host Protocol](https://github.com/microsoft/agent-host-protocol) (AHP) host for the
[zot](https://github.com/patriceckhart/zot) coding agent, written in Go.

It lets the VS Code **Agents window** (or any other AHP client) create zot sessions, chat with zot,
watch its tool calls stream in, cancel turns and queue follow-ups, over a plain WebSocket. No
GitHub tunnels or SSH are needed.

By default, each AHP session owns a private `zot continuous serve` subprocess in its working
directory. Alternatively, `--endpoint` attaches to an existing continuous host without owning
its lifetime. Both modes allow an interactive zot TUI to attach to the same conversation.
Zot uses its own provider configuration and credentials; the bridge does not expose them through AHP.

> **Status:** early. It is tested end to end with Microsoft's official AHP Go client, against
> both a scripted fake zot and a real `zot` binary. It has **not yet been tried against a real
> VS Code window**. The VS Code-specific workarounds come from
> [Qusic/pi-ahp](https://github.com/Qusic/pi-ahp), which is tested against VS Code.

## Install

Requires Go 1.22+ and a recent `zot` with experimental `continuous serve` support on your `PATH`
(or pass `--zot`). CLI parsing uses `urfave/cli/v3` v3.14.0. Local continuous connections currently
use Unix sockets (Linux/macOS); Windows named-pipe attachment is not implemented.

```sh
go build -o zot-ahp ./cmd/zot-ahp
```

## Run

```sh
zot-ahp                                            # uses zot's configured provider/model
zot-ahp -- --provider anthropic --model claude-sonnet-4-5
zot-ahp --cwd ~/code/myproject --debug
```

Everything after `--` is passed to bridge-managed `zot continuous serve` processes, including
the temporary startup probe. Store, socket and other lifecycle flags belong to the bridge;
use the bridge's `--cwd` instead of forwarding it. Zot flags after `--` are rejected with an
external endpoint, since that host is configured separately.

The managed probe discovers the configured provider, model and model list. If it fails, the
bridge logs a warning and still starts; session creation can subsequently fail. An external
probe connects directly and never creates a probe conversation or launches zot. Failure to
connect to an external endpoint is a startup error. Without `--conversation`, its model catalog
is advertised without guessing the default model from the first catalog entry.

The first run creates `settings.json` in your user config directory (`~/.config/zot-ahp/` on
Linux, `~/Library/Application Support/zot-ahp/` on macOS, `%AppData%\zot-ahp\` on Windows).
It holds a free port and a random connection token, so the URL stays the same between runs.
`ZOT_AHP_DIR` (an absolute path) overrides the directory.

On startup the host prints the URL to connect to:

```
zot-ahp listening on ws://127.0.0.1:34791/ahp-bridge?tkn=8e1e…
```

| Flag | Default | Description |
|---|---|---|
| `--server-name` | `zot-ahp` | Agent host name advertised in AHP `serverInfo` |
| `--agent-name` | `zot` | Agent display name advertised to AHP clients |
| `--host` | settings (`127.0.0.1`) | Interface to listen on |
| `--port` | settings | Port to listen on |
| `--no-token` | off | Disable the connection token for this run |
| `--cwd` | current directory | Default working directory for new sessions |
| `--zot` | `zot` | The zot executable |
| `--debug` | off | Log AHP requests and actions, including incoming action payloads |
| `--version` | | Print the host version and exit |
| `--endpoint` | unset (managed) | Existing continuous Unix socket or TCP `host:port` |
| `--conversation` | unset | Attach to this existing external conversation ID |
| `--workspace` | `ahp-<session-id>` | External workspace root to open/create; mutually exclusive with `--conversation` |
| `--endpoint-token-file` | unset | Private file containing one external-host token |
| `--endpoint-tls-ca` | unset | CA bundle for TLS 1.3 to an external TCP host |

For example, `zot-ahp --server-name "Lab bridge" --agent-name "Lab zot"` customizes
both advertised names. These are display names: the stable AHP provider ID remains
`zot`. VS Code may use its locally configured remote-host label instead of the
server name. Name overrides apply only to the current run.

Listener flag overrides apply only to the current run; they do not update `settings.json`. To
turn the token off permanently, set `"token": null` in that file. Keep it on whenever the port
can be reached from anywhere other than localhost. Debug logs can contain messages, attachments
or other sensitive action data; protect them accordingly.

### Managed hosts and TUI attachment (default)

At startup, the bridge creates an initial session in `--cwd` (the current directory by default),
so you get a TUI attachment command **without connecting VS Code or creating a chat first**.
This session is listed in VS Code; open it to share the TUI's conversation. Creating a different
session creates a separate conversation and host.

Each AHP session starts its own continuous host with a private **persistent store** under
`<settings-directory>/sessions/stores/<storage-id>/` and a temporary runtime socket. On Linux,
that defaults to `~/.config/zot-ahp/sessions/`; `ZOT_AHP_DIR` overrides the settings directory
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
zot --continuous '/tmp/zot-ahp-host-.../host.sock' --continuous-conversation '<conversation-id>' --cwd '/path/to/project'
```

Run this command on the machine running `zot-ahp`: the Unix socket is local, not the AHP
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
zot-ahp --endpoint /path/to/store/host.sock --cwd /path/to/project --workspace main
```

Or attach to an existing conversation instead of opening a workspace root:

```sh
zot-ahp --endpoint /path/to/store/host.sock --cwd /path/to/project --conversation '<id>'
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

- **Tailscale/WireGuard:** run `zot-ahp --host <tailnet-ip>` and connect to that address.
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
| Usage ledger entries | `chat/usage` (running total for the turn) |
| Chain settlement | `chat/turnComplete`, `chat/turnCancelled` or `chat/error` |
| `chat/turnCancelled` (client) | `conversation.abort`; completion is observed before starting another prompt |
| `chat/pendingMessageSet` | the next message starts when zot and the changeset scan are idle |
| `model.list` | the model picker; reasoning models get `off`…`max` |

The adapter speaks newline-delimited `{id, method, params}` frames, not subprocess RPC frames.
It loads the newest 1000 history entries on initial attachment and watches committed changes,
with optional RAM previews for streaming. Dropped watches resume from their durable revision;
expired cursors and disconnected hosts are reported rather than silently retrying submissions.

Activity is derived from committed host state, not guessed from a lack of output. Approval,
retry and recovery waits remain visible even if text arrives; the bridge only reports these
states and does not make approval or recovery decisions. Tool cards include concise paths,
commands, read ranges, search queries or delegation summaries when arguments expose them.

Live tool progress uses bounded, per-source snapshots: repeated updates and rolling tails do
not duplicate output, and nested calls update their parent's card without creating orphan
child cards. Early progress is buffered until its committed tool call is ready. Progress is
restricted to tasks belonging to the session's conversation. Completed results replace live
progress, and settlement clears activity. Active attachment snapshots restore available
progress and activity as well as conversation history.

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

Local file attachments are passed to zot as paths in the prompt, with any selection included;
zot must read the files itself. Embedded text attachments are inlined in the prompt, and embedded
images are decoded and passed to zot as images. Invalid base64 image data is silently omitted.
Other resource URIs are passed as references rather than fetched by the host.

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

Rebuild and restart the host to use this feature, then create a new session. Actual changeset
rendering still needs verification against a real VS Code Agents window.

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
  creation time and zot conversation data, but history import is limited to the newest 1000
  entries. Replayed AHP turn IDs/timestamps are regenerated. Drafts, bridge-local deferred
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
OPENAI_API_KEY=x bin/zot-ahp -- --provider openai --model gpt-4o-mini --base-url http://127.0.0.1:8899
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
go test ./...                              # end-to-end tests, using a scripted fake zot
ZOT_BIN=$(which zot) go test ./...         # also runs a real zot against fakeopenai
go test -race -count=5 ./...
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
cmd/zot-ahp/          CLI: settings, zot probe, listener
cmd/fakeopenai/       scripted OpenAI endpoint for keyless testing
internal/ahphost/     agent-agnostic AHP server core (state, sequencing, replay, routing, WebSocket, files)
internal/bridge/      zot integration: sessions, turn lifecycle, event → action mapping, file snapshots
internal/zotcontinuous/ continuous host client, managed lifecycle and commit → event projection
internal/zotrpc/      legacy `zot rpc` client and shared event types (RPC compatibility tests)
internal/fakeopenai/  the fake chat-completions handler (shared by the command and the tests)
internal/testdata/    fakezot, a scripted stand-in for RPC and continuous hosts
```

The repository and Go module path is `github.com/dariopb/zot-ahp`.
