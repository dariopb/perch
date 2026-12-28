# Copilot CLI backend and multi-agent AHP host: research

Research date: 2026-11-29. This is a design note, not an implementation.

Follow-up [CLI-only ACP/TUI test](copilot-cli-sharing-test.md): on installed Copilot 1.0.121-2, a separate TUI resumes saved ACP history, warns that the session is in use, and does not synchronize live turns even after forced resume. The original probe descriptions below record their narrower scope at the time of research.

**Current decision:** implement **ACP over stdio**, as requested, for straightforward per-session working-directory selection. The [README](../README.md#copilot-cli-via-acp) documents the implemented two-agent router, startup flags, approvals, cancellation and restoration. Native AHP remains a validated fixed-workspace alternative for future work; its successful default-directory test did not establish arbitrary client-supplied directory support.

## Conclusions

- The documented Copilot integration protocol is **ACP (Agent Client Protocol)**, presumably what the request calls “AHC”. AHP is **Agent Host Protocol**. They are different layers.
- **AHP supports multiple agent types behind one host/listener.** Publish both `zot` and `copilot` in root `agents`, and route session creation by `provider`.
- Keep the existing zot continuous integration; add a Copilot ACP backend behind a shared frontend provider/session router. Multiple frontend AHP listeners are not required.
- Launch one bridge-owned `copilot --acp --stdio` subprocess per session and pass its absolute cwd through `session/new`/`session/load`. Copilot uses existing CLI credentials; no separate controller login is required.
- Multiple AHP clients can share a Copilot session through this bridge. **A separate native TUI launched with `--session-id` does not live-share the running stdio ACP session on the tested CLI version**; forcing resume causes divergent live histories. See the [targeted test](copilot-cli-sharing-test.md).
- Copilot native AHP now has successful CLI-only [validation](copilot-native-ahp-validation.md), including bidirectional native TUI sharing. Shared GitHub-token authentication works without SDK/runtime control, tunnels or a new login. Ordinary CLI hosting still authenticates the downstream client; the bridge can handle that privately.

## Evidence: AHP already supports this

Microsoft's [AHP/ACP architecture guide][1] explicitly diagrams one AHP host talking to multiple different ACP agents. It says the host publishes available agents and models in root state, and describes AHP as coordination above ACP, not a replacement for ACP.

This is also present in the exact dependency this repository uses, not just a newer website specification:

- `go.mod`: `github.com/microsoft/agent-host-protocol/clients/go v1.1.0`.
- `ahptypes.RootState.Agents`: `[]AgentInfo`.
- `ahptypes.AgentInfo.Provider`: agent/backend identity; its comment even uses `copilot` as an example.
- `ahptypes.CreateSessionParams.Provider`: optional agent provider selection.
- `internal/ahphost/host.go`: `New(opts, agents []ahptypes.AgentInfo)` already accepts a catalogue of agents.

For example, advertise root agent entries with `provider: "zot"` and `provider: "copilot"`. A client chooses the backend with `createSession.params.provider`; individual sessions retain their owning backend.

Do not confuse the AHP provider identity with an LLM vendor. `zot` versus `copilot` selects the agent harness; Anthropic versus OpenAI is a separate backend-specific model/vendor distinction.

Multiple agent types does not imply agent-to-agent collaboration or switching an existing conversation between harnesses. AHP coordinates clients; orchestration between agents is a separate feature.

## Evidence: Copilot ACP interface

GitHub's [ACP server reference][2] documents:

```sh
copilot --acp --stdio       # bridge launches a child process
copilot --acp --port 3000   # bridge connects to a TCP server
```

Both carry newline-delimited JSON-RPC messages, not AHP WebSocket traffic. Stdio is the default and recommended editor integration. TCP defaults to loopback and accepts connections, but accepting multiple connections is not itself a guarantee of shared live session state. The documented stdio server exits when its input closes; the bridge should still implement bounded shutdown and process cleanup.

ACP support was [announced on 2026-01-28][3]. The server reference still labels it public preview, so negotiate capabilities and pin/test supported CLI versions.

### Local verification

The installed binary reports **GitHub Copilot CLI 1.0.121-2**. An actual `initialize` request to `copilot --acp --stdio` succeeded and returned:

```json
{
  "protocolVersion": 1,
  "agentCapabilities": {
    "auth": { "logout": {} },
    "loadSession": true,
    "mcpCapabilities": { "http": true, "sse": true },
    "promptCapabilities": {
      "image": true,
      "audio": false,
      "embeddedContext": true
    },
    "sessionCapabilities": { "close": {}, "list": {} }
  },
  "agentInfo": { "name": "Copilot", "title": "Copilot", "version": "1.0.121-2" }
}
```

Authentication advertises `copilot-login`, with terminal authentication through `copilot login`. For a first implementation, use existing CLI credentials, like zot does; do not invent AHP OAuth resources. The reference also documents BYOK without GitHub login.

The probe only initialized and shut down: **no session was created, no prompt submitted, and no model call made**. Session creation, streaming, approvals, load, TCP and TUI sharing have not been exercised locally. The live changelog includes releases dated later than the research date; the installed version is an observation, not a claim about the generally available version on that date.

### Translation work

| AHP-side operation/state | Copilot ACP-side operation/event |
|---|---|
| Create session | `initialize`, then `session/new` with absolute `cwd` and `mcpServers` |
| Restore saved session | `session/load`, only when `loadSession` is advertised |
| Submit turn | `session/prompt` with content blocks |
| Assistant text | `session/update`: `agent_message_chunk` -> AHP response part/delta |
| Reasoning text | `agent_thought_chunk`, where emitted -> reasoning response part |
| Tool progress | `tool_call` / `tool_call_update` -> AHP tool lifecycle, content and diffs |
| Approval | Agent-to-client `session/request_permission` -> AHP confirmation flow -> selected ACP option ID |
| Cancel turn | `session/cancel`; still drain updates and settle the outstanding prompt |
| Model/config picker | Consume advertised session config/model metadata; use supported config/model setters |
| Session title/commands/plan | Map supported metadata, available-command and plan updates |
| End of turn | Prompt response and its stop reason; distinguish errors, cancellation and normal completion |

ACP is bidirectional JSON-RPC: the agent sends requests as well as notifications. A transport that only reads text chunks is insufficient. Keep the read loop running while a prompt or permission response is outstanding. Advertise filesystem, terminal or elicitation capabilities only when the bridge implements them safely.

Approvals must preserve the advertised ACP options rather than granting tools unconditionally. Multiple AHP clients must resolve a pending request at most once; cancellation/disposal must unblock pending approvals. Do not launch with `--yolo` just to avoid implementing permissions.

Tool filtering and initial effort can be launch-time defaults applying to every session created/loaded by an ACP server. The current CLI also exposes session config controls; read the advertised controls and supported values rather than reusing zot's reasoning enum or assuming every model supports the same settings.

### Copilot-specific activity semantics

Installed `copilot help acp` documents useful extensions:

- Person-driven integrations should explicitly set `clientCapabilities._meta["github.com/copilot"].interactive = true`. Other clients default to automation unless recognized; unattended drivers should use false.
- Subscribe under the same metadata namespace with `events: ["assistant.turn_start", "assistant.idle", "session.idle"]`.
- Events arrive as `github.com/copilot/sessionEvent`; `agentId`, when present, identifies subagent activity.
- `assistant.idle` means foreground settlement. `session.idle` means the whole session is quiescent. An ACP prompt can remain pending while attached background work runs, even after the foreground answer streams.
- Later background completion or Autopilot can restart foreground activity. Do not substitute individual model-turn completion or usage checkpoints for session settlement.

This closely resembles the distinction the current zot backend makes between foreground activity and background descendants. Preserve it rather than mapping every first idle indication to permanent turn/session completion. Extension event support in a chosen Go SDK must be checked explicitly.

## Persistence and native TUI attachment

[Copilot issue #1767][4] was closed as completed. A maintainer's 2026-04-07 comment says v1.0.19 added disk-backed cross-process `session/list` and `session/load`, with detection of sessions already in use. The comment explicitly distinguishes **sequential resume** from **real-time co-editing**, which was not supported there at that time.

Installed session help documents `~/.copilot/session-state/<session-id>/` (or under `COPILOT_HOME`) and `copilot --resume <id>`. These establish persistence/resume, not simultaneous live attachment. Installed ACP help also discusses loading a session another connection still has open; this deserves a current-version test, but does not establish cross-process TUI/ACP live synchronization.

Recommended persistence design:

- Store a discriminator (`agent: zot|copilot`) and backend session ID alongside the stable AHP ID, cwd, title and timestamps. Existing records without a discriminator migrate to zot.
- Restore Copilot via ACP load and translate historical updates as history/snapshots, not new live turns.
- Never automatically import every personal Copilot session discovered by `session/list`; restore only bridge-associated records unless explicit import is requested.
- Use separate backend storage namespaces. Existing zot orphan cleanup and store deletion must never run against Copilot's state directories.
- Initially use normal Copilot home/credentials. An isolated `COPILOT_HOME` also changes configuration/auth discovery, not just conversation storage; it needs an explicit credential/config policy.
- Define disposal versus permanent deletion separately. Closing a session/connection must not silently delete the user's saved CLI history.

For initial delivery, advertise Copilot native TUI access as sequential resume, when safely closed, rather than printing a zot-style live attachment command.

Native AHP is an alternative: see the follow-up [native AHP authentication and federation research](copilot-native-ahp-research.md). Anonymous admission is available through SDK/runtime-controlled hosting, and native listener startup plus AHP 1.1.0 root access were verified locally. The installed CLI recognizes `--host-ahp`, not historical `--ahp-host`; ordinary CLI hosting still requires GitHub resource authentication even with its connection token disabled. Native TUI attachment and session execution through the anonymous host remain untested. A combined native-AHP gateway needs state/replay/URI translation; it is not interchangeable with an ACP transport adapter.

## Recommended repository architecture

```text
VS Code / other AHP clients
             |
     one authenticated WebSocket listener (+ existing /api)
             |
       ahphost.Host
             |
       provider/session router
          /             \
   zot backend      Copilot ACP backend
       |                   |
 zot continuous     copilot --acp --stdio
```

The existing host core is agent-agnostic, but the current backend is not:

- `internal/bridge/bridge.go` hard-codes `Provider = "zot"`, rejects other providers in `CreateSession`, and installs itself with `host.SetBackend(b)` in `New`.
- `internal/bridge/transport.go` has an `agentClient` interface, but it uses `zotrpc` types. Several paths assert `*zotcontinuous.Client`, including history and attachments. Merely implementing that interface cannot provide full Copilot support.
- The CLI probes and registers only zot and configures all backend options as zot options.
- Management interfaces expose `bridge.ManagedSession`; configuration, attachment commands and persistence currently assume zot.

Prefer a **router implementing `ahphost.Backend`**, with the existing zot bridge and a separate Copilot bridge behind it, rather than forcing Copilot to imitate zot's continuous protocol.

1. Separate backend construction from registration: allow constructing zot without replacing the router via `SetBackend`.
2. Route creation/config resolution by provider and later actions, completions, disposal and history by owning session/chat. Include child chats and resource/changeset ownership where applicable.
3. Aggregate catalogues and management snapshots. Count shared-host connections once. Reject unknown providers and duplicate global session URIs across backends.
4. Preserve a documented default provider (zot) when a client omits provider. Namespace generated IDs/storage to prevent collisions; do not change client-supplied URIs silently.
5. Add `internal/copilotacp` for transport/capability negotiation and a Copilot mapper/backend. Keep blocking ACP work outside the host mutex, as `ahphost.Backend` requires.
6. Make management DTOs backend-neutral. Add agent identity without confusing it with existing model vendor/config fields. Return unsupported errors for backend-specific features instead of pretending parity.
7. Configure both agent types explicitly, with independent executable/args/endpoint options. Current flags after `--` remain zot-only; add separate Copilot arguments rather than forwarding the same flags to both.
8. Allow one configured backend to be unavailable without preventing the other from working; report availability and fail the corresponding session creation clearly.

One process per Copilot session is the simplest initial ownership/configuration boundary and resembles managed zot sessions. It is an implementation choice, not a protocol requirement. Shared ACP hosting can be introduced later after testing multi-session concurrency and failure isolation.

## Delivery and validation plan

1. Router refactor, keeping all existing zot behavior/tests intact. Add mixed-provider catalogue, creation, ownership and rejection tests.
2. Scripted fake ACP agent: initialize/new, streaming, bidirectional permission requests, cancellation, disconnect, malformed messages and tool diffs.
3. Real Copilot smoke test in a disposable working directory/profile: create, prompt, tool approval, model/config changes and restart/load. Require explicit credentials/consent for model-using tests.
4. Validate two simultaneous AHP clients observing the same Copilot session, plus concurrent independent zot and Copilot sessions on the same listener.
5. Add history/usage/images/plan/subagent mapping incrementally, based on negotiated capabilities. Avoid claiming parity with zot's paginated history and durable descendants until tested.
6. Separately test native TUI/ACP live sharing, current native AHP hosting, external TCP lifecycle and authentication. Those should not block basic two-agent AHP support unless live native TUI attachment is mandatory.

A candidate Go transport library is [coder/acp-go-sdk][6]. Its current `go.mod` requires Go 1.21, compatible with this repository's Go 1.22 declaration. Evaluate and pin an SDK version; protocol schema versions and SDK versions differ, and Copilot-specific notifications may require extra handling. No dependency was added during research.

**Separate AHP listeners/instances are optional isolation boundaries**, useful for distinct users, credentials, trust policies or deployments. They are not required to distinguish zot from Copilot. If using multiple bridge processes, give them separate settings/session directories as well as ports; the existing managed-session directory lock prevents sharing that registry concurrently.

## Sources

[1]: https://github.com/microsoft/agent-host-protocol/blob/main/docs/guide/ahp-and-acp.md
[2]: https://docs.github.com/en/copilot/reference/copilot-cli-reference/acp-server
[3]: https://blog.github.com/changelog/2026-01-28-acp-support-in-copilot-cli-is-now-in-public-preview/
[4]: https://github.com/github/copilot-cli/issues/1767
[5]: https://github.com/github/copilot-cli/blob/main/changelog.md
[6]: https://github.com/coder/acp-go-sdk

Local evidence: pinned AHP v1.1.0 generated Go types; current repository source; `copilot --version`, `copilot help acp`, `copilot help sessions`, `copilot help commands`; actual ACP initialize response. Local CLI help/handshake is version-specific, not a substitute for testing all supported releases.
