# AHP client-provided tools

Client tools are session-scoped tools **implemented by an AHP client**, not by
zot-ahp. Both bridge-managed Zot sessions and Copilot ACP sessions can discover
and invoke them. No separate helper installation is needed: the server binary
also implements its private agent adapters.

## Register

Initialize with a stable `clientId`, subscribe to the session channel, then
send a normal `dispatchAction` notification:

```json
{
  "jsonrpc": "2.0",
  "method": "dispatchAction",
  "params": {
    "channel": "ahp-session:/example",
    "clientSeq": 1,
    "action": {
      "type": "session/activeClientSet",
      "activeClient": {
        "clientId": "weather-client",
        "tools": [{
          "name": "weather",
          "description": "Get the current weather for a city",
          "inputSchema": {
            "type": "object",
            "properties": { "city": { "type": "string" } },
            "required": ["city"]
          }
        }]
      }
    }
  }
}
```

The `clientId` must match the connection's initialized identity. Tool names
must be unique within that client's registration and contain only ASCII
letters, digits, `_`, or `-` (1–64 characters). Schemas, when supplied, must be
JSON objects. The executor is responsible for validating invocation arguments
against its schema and applying its own authorization policy.

`createSession.activeClient` supports the same registration. An
`activeClientSet` replaces that client's complete tool set; to withdraw all
its tools, send an empty `tools` array, or `session/activeClientRemoved` with
its `clientId`. Replacement/removal cancels that client's outstanding calls.

## Execute

When an agent invokes a client tool, the host emits:

1. `chat/toolCallStart` with `contributor: {kind: "client", clientId: ...}`.
2. `chat/toolCallReady` with JSON arguments encoded in the inline `toolInput`
   string, in running state (`confirmed: "not-needed"`).
3. `session/inputNeededSet` with `request.kind: "toolClientExecution"`.

The session-level request contains the owning `clientId`, `chat`, `turnId`, and
running `toolCall`, including its ID, name, and input. The executor needs only
a **session subscription** to discover work; it does not need a chat
subscription. Execute only requests addressed to your client identity.

Return the result to the request's **chat channel**, not the session:

```json
{
  "jsonrpc": "2.0",
  "method": "dispatchAction",
  "params": {
    "channel": "ahp-chat:/example",
    "clientSeq": 2,
    "action": {
      "type": "chat/toolCallComplete",
      "turnId": "the-request-turn-id",
      "toolCallId": "the-request-tool-call-id",
      "result": {
        "success": true,
        "pastTenseMessage": "Fetched weather",
        "content": [{ "type": "text", "text": "Berlin: sunny, 21°C" }],
        "structuredContent": { "temperature": 21 }
      }
    }
  }
}
```

The host checks the connection identity, chat, turn, and outstanding call before
accepting a result. Unknown, duplicate, stale, and wrong-owner responses are
rejected. `chat/toolCallContentChanged` is accepted from the same owner for
partial UI output; the final result, not the partial output, goes back to the
agent. Client results cannot request a second result-confirmation gate.

## Agent integration

- **Copilot:** each ACP `session/new` / `session/load` receives an
  `ahp-client-tools` MCP stdio server. Its `tools/list` exposes the registered
  schemas; `tools/call` delegates to AHP. The adapter checks the catalog once per
  second after MCP initialization and sends `notifications/tools/list_changed`
  when registrations or connected executors change. Copilot's own MCP and
  permission policies still apply.
- **Zot:** an explicit, private extension is loaded into each bridge-managed
  host. `ahp_list_client_tools` discovers current names, descriptions, and input
  schemas. `ahp_call_client_tool` executes one by its discovered `name` and
  `arguments`. This discovery/dispatch pair supports registrations made after
  Zot startup without restarting a conversation or rewriting the user's
  extension/MCP configuration. Client tools are **not** individually installed
  as native Zot tools.

Agent-facing names are stable `client_<name>_<hash>` aliases, bounded to 64
characters, preventing name collisions between different executors. The AHP
execution request retains the original tool name.

Text, images, structured results, and failure status are returned to the
agent. Other AHP content references are retained as JSON text where they cannot
be represented directly; the bridge does not fetch arbitrary referenced URIs.

## Lifetime and limits

- Calls require exactly one active chat in the session; ambiguous multi-chat
  execution fails rather than routing a result to the wrong turn.
- Calls time out after 55 seconds. Turn termination, registration replacement,
  removal, disconnect, disposal, and shutdown settle outstanding calls as
  failures. MCP cancellation propagates to the broker. Execution is never
  retried automatically. A failed completion cannot undo an external side effect.
- Disconnect removes registrations immediately. Reconnect and server restoration
  require the client to register again; tools and outstanding invocations are
  not persisted or replayed as new execution attempts. Clients must deduplicate
  execution by tool-call ID when consuming AHP replay/snapshots.
- The private broker listens only on loopback with a random, session-scoped
  capability URL. Do not expose or log that URL. The agent and its subprocesses
  are trusted local processes, not sandboxed tenants.
- Externally owned Zot hosts cannot be injected with the extension; client tool
  registrations for them are rejected. `--no-tools` and agent-specific policies
  may intentionally disable access to tools.
- Embedders must set `ahphost.Options.ClientToolsExecutable` to a built
  `zot-ahp` executable. The CLI defaults to its own executable.

Tests cover ownership, session isolation, completion, withdrawal, timeout,
turn termination, both adapter protocols, and an ACP agent invoking the real
MCP helper. An optional smoke test exercises an installed Zot continuous worker
against a local scripted provider:

```sh
ZOT_AHP_TEST_ZOT=/path/to/zot go test ./internal/ahphost -run TestRealZotCallsClientTool -v
```

### Live two-backend validation

The opt-in test below uses **real model calls** on an already running host
advertising both providers. It creates a disposable session for each backend,
registers `echo_nonce` after backend startup, checks its session-state entry,
executes it, verifies the model returns the tool's receipt and the pending
request clears, then unregisters and disposes the session. Existing sessions
and permission policies are unchanged. Interactive approval requirements fail
the test rather than being automatically approved.

```sh
ZOT_AHP_TEST_LIVE_URL=ws://127.0.0.1:8765/ahp-bridge \
ZOT_AHP_TEST_LIVE_SETTINGS="$HOME/.config/zot-ahp/settings.json" \
go test ./cmd/zot-ahp -run '^TestLiveClientTools$' -count=1 -v -timeout=6m
```

Use the host's actual listening address. The optional settings path supplies
the existing connection token without putting it in the command line or test
output. Without `ZOT_AHP_TEST_LIVE_URL`, this test skips. Each session has a
temporary working directory; no project tools, shell commands, or file writes
are requested from the models.
