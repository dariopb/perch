# Native Copilot AHP behind this bridge: proxying and authentication

Research date: 2026-11-29. Follow-up to [ACP research](copilot-acp-research.md).
This is research only; no bridge implementation or dependency changes.

Follow-up [CLI-only local connection requirements](copilot-cli-local-ahp-requirements.md) verifies that ordinary CLI hosting fails before opening a listener without host authentication credentials, including with a local model and its listener token disabled. It also details the direct encrypted AHP authentication flow and distinguishes backend credential reuse from a new frontend login.

**Current CLI-only result:** [native AHP validation](copilot-native-ahp-validation.md) gives the implementation go-ahead without SDK/runtime control. Existing-token authentication, default-workspace creation, bidirectional TUI sharing, restart/history and Go-client interoperability were verified. The SDK anonymous-host discussion below is earlier research, not the selected route.

The subsequent implementation uses **ACP over stdio**, as requested, because arbitrary client-supplied directories were not established for native hosting. See the [README](../README.md#copilot-cli-via-acp); native AHP remains future work.

## Bottom line

**The bridge can remain the public head while Copilot runs a private native AHP host.**
For a combined zot/Copilot catalogue, this is an **AHP federation gateway**, not merely a transparent WebSocket proxy.

**The ordinary CLI hosting path still requires GitHub resource authentication, even when its connection token is disabled.** However, **SDK/runtime-controlled native AHP hosting explicitly supports anonymous (`none`) admission**, independently of its connection token. This is a supported configuration path, not bypassing a required check in a GitHub-authenticated host.

The installed CLI/runtime was successfully exercised with anonymous admission and no connection token: native host startup, AHP initialize and root subscription all succeeded. No login, session or model prompt was requested in these probes. Model access remains separately credentialed unless a credential-free local provider is used.

## Architecture: what does “head” mean?

```text
VS Code / other AHP clients
              |
       public bridge listener
       existing bridge auth policy
              |
     aggregate root + session router
          /                \
  zot integration      downstream AHP client
                              |
                 private Copilot AHP listener
                              |
                       Copilot runtime
```

A transparent proxy can terminate a frontend connection and relay traffic to a single downstream server, leaving that server's state, sequence numbers and catalogue intact. This is suitable for a Copilot-only endpoint, but does not merge zot sessions into the same AHP host.

For one combined public host, our bridge needs to:

- Advertise/merge root agents and sessions, with `zot` and `copilot` identities.
- Route commands/actions/subscriptions and resources to their owning backend.
- Maintain stable frontend URIs and map downstream identities where needed.
- Maintain its own frontend sequence/replay domain; downstream `serverSeq` cannot be mixed directly with zot's sequence numbers.
- Mirror downstream snapshots/actions and reconcile downstream rejections without applying optimistic actions twice.
- Resnapshot/reconcile on downstream reconnect and avoid echoing a forwarded action as a second turn.
- Keep host startup/control and backend credentials internal. Do not expose Copilot admission challenges/resources to frontend clients when the private host uses anonymous admission.

The bridge is the public coordination/policy head; **Copilot still owns authoritative execution and conversation state**. Native TUI activity against the same downstream host must flow into the bridge's projection. Do not independently execute a turn in both layers.

Our current host reduces client actions before calling its backend. Native AHP forwarding therefore needs careful pending/accept/reject handling, not just forwarding frames after reduction. We have not established whether every downstream action can use our current admission path without refactoring.

## Authentication is three different things

| Layer | Purpose | Can frontend GitHub login be avoided? |
|---|---|---|
| WebSocket connection token | Possession of the listener secret | Yes; keep a private bridge-managed token, or explicitly disable the private gate |
| AHP admission/resource authorization | Who may create/attach/use hosted sessions | Yes with SDK `authentication.mode = "none"`; ordinary CLI hosting retains GitHub admission |
| Inference/provider credentials | Paying for/accessing Copilot or BYOK models | Not removed by anonymous AHP hosting; configured separately in the backend |

A fourth concern is **GitHub Mission Control/remote registration**. It is optional for local hosting and requires GitHub authentication. Do not enable `githubEnvironment`, tunnels or remote account registration for this design.

The desired user experience is achievable: frontend clients use only the bridge's existing connection policy, with no extra GitHub identity flow or tunnel. If “no authentication” also means no backend model credential, that requires a local/no-key provider; native AHP does not make GitHub Copilot inference anonymous.

## Ordinary CLI hosting is not enough

The official SDK repository's [runtime-supervised host documentation][1] describes current CLI hosting as:

```sh
copilot --host-ahp --host-ahp-listen 127.0.0.1:PORT
copilot --host-ahp --host-ahp-disable-token
```

It explicitly says **GitHub authentication and resource authorization remain required in both modes**. Likewise, `/ahp start` supplies a local endpoint and connection token, but the token alone does not bypass resource authorization.

`--host-ahp-disable-token` only disables the WebSocket connection gate. It is not an anonymous-admission flag. A proxy placed in front of this mode cannot legitimately eliminate the downstream requirement just by dropping auth metadata. The alternative would be satisfying downstream authentication with backend credentials, which adds encrypted/connection-bound auth handling and is not the desired minimal path.

Local parser checks against installed CLI **1.0.121-2**:

- `--host-ahp`, `--host-ahp-disable-token`, `--server --stdio`, and `--ahp` are recognized.
- Historical `--ahp-host` is rejected; it appears in older changelog entries but is not the current executable's hosting flag.
- A guessed `--host-ahp-authentication none` is rejected.
- `--ahp-authenticate none` is rejected; that attachment-client flag accepts only `github`.

Parser checks establish accepted arguments, not successful hosting/session execution in those modes.

## SDK/runtime hosting supports the needed configuration

The same official [hosting documentation][1] and [Go implementation][2] distinguish the admission modes:

- `github`: GitHub resource identity.
- `custom`: application-owned validator and stable identity, with expiry/cancellation handling.
- `none`: explicit anonymous admission.

Anonymous/custom modes are direct-only; `githubEnvironment` requires `github` admission. Local WebSocket defaults are loopback and a generated connection token. `localServer.requireConnectionToken = false` disables only the connection gate and cannot be combined with a supplied token.

Conceptually, using SDK APIs:

```go
host, err := client.StartAhpHost(ctx, &copilot.AhpHostOptions{
    Authentication: copilot.AhpHostAuthentication{Mode: "none"},
    LocalServer: &rpc.HostLocalServerOptions{
        // Default: loopback, free port, private generated token.
    },
    AllowCreatingNewSessions: copilot.Bool(true),
})
```

This illustrates the inspected current SDK API, not code compiled in this repository. For production, prefer a generated private token even though anonymous admission is selected. Only the bridge needs to know that token. A loopback listener alone is reachable by other local processes; anonymous/tokenless local hosting is appropriate only within a deliberately trusted boundary.

SDK create/resume factories can attach server-side inference configuration, hooks and permissions. The [official Go E2E test][3] covers `none` and `custom` modes with GitHub token variables cleared, logged-in-user use disabled, a fake BYOK endpoint, and cold resume. In anonymous mode, the test checks that no protected resources are advertised; inference receives only its own API key, not admission/listener credentials. This is source evidence, not a test suite we ran.

Host control uses ordinary SDK JSON-RPC (`host.start`, `host.dispose`) on a runtime connection. AHP traffic uses a separate WebSocket listener. We can use an appropriate pinned SDK or implement the small runtime-control subset, but raw RPC is experimental/version-specific and callbacks add complexity if application-owned session factories are needed.

## Actual local probes

Two disposable-profile probes ran against `/home/dario/.local/bin/copilot`, version **1.0.121-2**:

1. Launched `copilot --server --stdio --no-auto-update` with temporary `COPILOT_HOME`, HOME and working directory; cleared GitHub token environment variables.
2. Sent Content-Length-framed SDK JSON-RPC. `ping` succeeded and reported SDK protocol version **4**.
3. Sent:

```json
{
  "method": "host.start",
  "params": {
    "hostId": "<fresh UUID>",
    "authentication": { "mode": "none" },
    "localServer": {
      "hostname": "127.0.0.1",
      "port": 0,
      "requireConnectionToken": false
    },
    "workspace": "<temporary directory>",
    "allowCreatingNewSessions": false
  }
}
```

4. Runtime returned a native `ws://127.0.0.1:<allocated-port>/` endpoint with no token.
5. Connected using Python's installed `websockets` library, without a connection token or GitHub authentication.
6. Sent AHP `initialize`, offering `1.1.0`, `1.0.0`, `0.9.0`. It negotiated **1.1.0**, returned a root snapshot advertising `provider: "copilot"`, and no agent `protectedResources` entry. A subsequent root `subscribe` also succeeded.
7. Called `host.dispose`; it succeeded. Closed the runtime connection, waited for process exit and removed the temporary profiles.

The initialize response still included Copilot encryption keys and auth-challenge metadata. Their presence is not proof that anonymous session admission requires GitHub credentials; the host's selected admission policy and protected-resource requirements are separate. Do not assume all optional encrypted MCP/resource flows vanish with `none` admission.

**Scope:** these tests prove anonymous native listener startup and root protocol access on this binary, not successful session creation, model execution, native TUI attachment, token-enabled hosting or full Go-client interoperability. Session creation was intentionally disabled; no model call or personal conversation modification occurred. System keychain/network access was not independently instrumented, so clearing environment/profile is not a blanket claim that the process never read any OS credential service.

## Recommendation

Native AHP is now a credible candidate, not just a changelog hint:

1. Start/supervise a native Copilot host through SDK/runtime control, with `authentication: { mode: "none" }` and local transport only.
2. Retain a private generated downstream connection token in production; the bridge handles it automatically.
3. Keep frontend bridge authentication unchanged; do not add GitHub login or Mission Control registration to frontend connections.
4. Configure inference independently on the backend. Prove host-owned/default configuration behavior or use explicit factories before promising reuse of normal CLI provider configuration.
5. Prototype the Go AHP client against the anonymous host: session creation with a fake/local provider, streaming, approvals, cancellation, history/restart and native TUI sharing.
6. Then implement federation/state reconciliation with the existing zot backend.

If native TUI live sharing is the main requirement, this path deserves priority over ACP. But native AHP federation has more synchronization complexity than an ACP event mapper. Anonymous admission solves the authentication architecture; it does not by itself solve federation or prove the TUI will accept anonymous hosts without frontend login.

## Sources and version caveats

[1]: https://github.com/github/copilot-sdk/blob/0057fcf340feaf44d5340f9ddbef7d66459dd178/docs/runtime-supervised-host.md
[2]: https://github.com/github/copilot-sdk/blob/main/go/host.go
[3]: https://github.com/github/copilot-sdk/blob/main/go/internal/e2e/host_authentication_e2e_test.go
[4]: https://github.com/github/copilot-sdk/blob/main/go/host_authentication_test.go
[5]: https://github.com/github/copilot-sdk/blob/main/java/sdk/src/generated/java/com/microsoft/copilot/generated/rpc/HostLocalServerOptions.java

Primary sources are the public official SDK repository, rather than third-party summaries. The inspected hosting document's latest commit was `0057fcf340feaf44d5340f9ddbef7d66459dd178`, timestamped **2026-12-01**, later than the declared research date. Live repository/runtime data is therefore treated as observed version-specific evidence, not a statement of general release availability on 2026-11-29. Local handshake behavior supersedes the document's older description of AHP 1.0/0.9 negotiation for this installed binary. Pin a compatible published SDK/runtime before implementation.
