# Copilot CLI native AHP: implementation go/no-go validation

**Subsequent implementation choice:** the user selected [ACP over stdio](../README.md#copilot-cli-via-acp) for per-session directory selection. Native AHP is not implemented; the results below establish feasibility of the fixed-workspace alternative for future work.

## Decision

**Go ahead with a CLI-only native AHP backend for Copilot.** The previously open authentication, session-creation, workspace-selection and native TUI live-sharing questions now have successful local tests.

This is a go-ahead for implementation, **not a claim that the existing bridge already supports Copilot or that production integration is complete**.

Validated boundary: installed Copilot CLI **1.0.121-2**, direct loopback WebSocket, explicitly authorized reuse of the existing saved GitHub credential, no Copilot SDK/runtime-control calls, no tunnels or Mission Control registration.

## Working launch and session creation

```sh
copilot --host-ahp \
  --host-ahp-listen 127.0.0.1:0 \
  --host-directory /absolute/workspace \
  --host-allow-session-creation
```

The process was also launched **with its cwd set to that same workspace**. Keep this invariant in the initial managed backend.

The host's randomly generated listener token is captured from its startup URL. The AHP client uses it to establish WebSocket access, then authenticates with a connection-bound sealed copy of the same GitHub token as the host.

Create the session using the host default workspace:

```json
{
  "method": "createSession",
  "params": {
    "channel": "ahp-session:/<fresh-id>",
    "provider": "copilot"
  }
}
```

**Omit `workingDirectories` for this tested route.** The resulting session's `workingDirectories` was exactly `file:///absolute/workspace`, and runtime metadata also reported that cwd. Session creation and disposal succeeded.

Explicitly supplying the same directory still triggered a separate native permission check. Narrow `--add-dir` and saved-folder-trust experiments did not remove that rejection. The underlying policy for arbitrary client-supplied directories is not established. We did not disable all path/tool permissions to make this work.

Implementation implication: start a managed CLI host in the requested workspace, then create against its default directory. One host per session or workspace is a valid initial ownership boundary. Do not claim arbitrary-directory routing through one external host until separately validated.

## Authentication and owner policy

These were established in [the shared-token test](copilot-cli-shared-token-test.md):

- The existing saved Copilot credential starts the native CLI host.
- The same credential authenticates a separate local AHP client, with no separate login/account.
- `--host-allow-session-creation` removes the host-owner creation-policy rejection.
- With that flag but without resource authentication, creation returns `-32007` for the GitHub API resource.
- Listener and GitHub resource tokens are separate credentials; the bridge can handle both privately.

The policy flag was discovered in generated CLI completion. It is absent from ordinary help on the tested binary; pin/test CLI compatibility rather than assuming these hidden flags are stable across versions.

## Successful live native AHP smoke test

A Python WebSocket client created a session, subscribed to session/chat/root channels and dispatched normal AHP `chat/turnStarted` actions. Three minimal echo turns ran in the final successful test:

1. AHP client submits `NATIVE_OK_AHP_SEED`.
2. Attached native TUI submits `NATIVE_OK_TUI_LIVE`.
3. AHP client submits `NATIVE_OK_AHP_LIVE` while the TUI is attached.

| Check | Result |
|---|---|
| Native CLI startup and shared-token authentication | Pass |
| Create session using host default cwd | Pass |
| Verify exact session/runtime workspace | Pass |
| Stream assistant response and finish turn over AHP | Pass |
| Native TUI displays the existing AHP conversation | Pass |
| TUI response streams live to independent AHP client | Pass |
| AHP response renders live in native TUI | Pass |
| Second independently authenticated AHP client receives the same response stream | Pass |
| Shared snapshot contains both clients' turns without duplication | Pass |
| Stop and restart CLI host using the same isolated profile/workspace | Pass |
| Stable session remains in catalogue after restart | Pass |
| Re-subscribe and recover prior assistant history | Pass |
| Explicit session disposal | Pass |

The final shared chat contained exactly three turns. A separate terminal emulator reconstructed the TUI's cursor-driven output, verifying rendered replies rather than merely matching an echoed user prompt. AHP response checks concatenate streaming deltas, since marker text can be split across notifications.

An early raw-output check misleadingly reported missing live updates because terminal repainting and fragmented deltas broke simple substring matching. Reconstructed rendering, concatenated streams and shared snapshots all passed in the final test.

## Native TUI attachment recipe

Start the native TUI against the same host URL:

```sh
copilot --ahp='<host WebSocket URL including listener token>' \
  --ahp-authenticate github
```

Then select the existing session inside the TUI:

```text
/ahp sessions
/ahp attach <session-id>
```

This was tested with the same explicitly supplied GitHub credential for the host, TUI and independent client. The disposable working-directory trust prompt was accepted only for the test workspace.

**Do not use `--session-id` as proof of remote AHP attachment.** In the initial test invocation it did not select the existing remote AHP session; `/ahp attach <id>` did. Starting the TUI may create an extra empty remote session before attaching, which the implementation should account for or investigate before advertising a one-step attachment command.

No “Resume anyway” conflict warning was needed for native AHP sharing. The earlier separate-process ACP resume test is a different workflow and still does not provide live synchronization.

## Official Go AHP client interoperability

A second smoke test used the repository's actual dependencies:

- `github.com/microsoft/agent-host-protocol/clients/go v1.1.0`
- `ahpws.Connect`, `ahp.Connect`, `Initialize`, typed `Subscribe` and command requests.
- Existing `golang.org/x/crypto/nacl/box.SealAnonymous` for credential encryption.

It successfully:

1. Connected to the CLI host using its listener URL.
2. Negotiated **AHP 1.0.0** using `ahptypes.SupportedProtocolVersions()`.
3. Decoded native root state and encryption metadata.
4. Sealed/authenticated the same GitHub credential in Go.
5. Created a default-workspace session.
6. Decoded typed session and chat snapshots.
7. Disposed that session and shut down the client.

The library's package version `v1.1.0` is not its negotiated wire version. Python clients offering wire `1.1.0` negotiated that version; the existing Go client negotiated `1.0.0`, which the native host supports. There is no demonstrated dependency-upgrade requirement merely to connect/create/authenticate.

This Go smoke did not execute a model turn or validate every reducer against native live actions. Those belong in integration tests.

## Model configuration limitation and actual usage

The native host's advertised catalogue was the authenticated Copilot catalogue. Our configured fake OpenAI-compatible environment provider did **not** handle native AHP turns in these tests. A fabricated local model ID and the no-longer-advertised `gpt-4.1` were rejected as unavailable; an advertised **`claude-haiku-4.5`** completed successfully.

Consequently, live sharing/history checks used **real, minimal Haiku echo prompts**, not a fake/no-cost provider. Across diagnostic reruns, ten harmless model turns completed; actual billing/utility-model usage was not independently measured. The final successful live-sharing run used three turns. Earlier authentication/creation-only and Go interoperability tests made no model prompts.

Do not promise that arbitrary BYOK/provider environment settings or CLI default-model flags carry through this hosting path without additional tests. Consume the actual advertised catalogue and use AHP model selection. Standard authenticated Copilot model access is proven.

All profiles/workspaces were disposable. Existing personal session stores/settings were not modified. Saved-token use was explicitly authorized; plaintext credentials were not embedded in scripts, output, URLs or reports. Test processes were stopped and temporary profiles removed. Development-only helpers/dependencies remain under `/tmp`, without credentials.

## Implementation work still required

The proof establishes backend feasibility. Before shipping:

- Implement native AHP client transport and private credential acquisition/sealing in the bridge.
- Register both agents and route by provider/session ownership.
- Translate/namespace downstream sessions, chats, resource URIs and sequence numbers into the bridge's frontend state/replay domain.
- Reconcile downstream acceptance/rejection and echoes without double-applying optimistic actions.
- Preserve updates from the native TUI and other downstream clients.
- Add real Go-client streaming/reducer tests, tool approval/rejection, cancellation, disconnect/reconnect, restored model configuration and resource/attachment tests.
- Test token renewal, multi-account credential selection and unsupported CLI versions.
- Validate same-workspace concurrency and owned-process cleanup.

Cancellation and tool approvals were **not** exercised in this validation. Native TUI sharing, normal response streaming and history restoration were.

## Test artifacts

- `/tmp/zot-copilot-cli-ahp-shared-token-probe.py`: native CLI startup/authentication/creation diagnostics, with explicit environment switches for diagnostic variants.
- `/tmp/zot-copilot-native-ahp-validation.py`: live AHP/TUI/shared-state/restart validation. Uses `PROBE_REAL_MODEL=1` for continuation with real model calls.
- `/tmp/zot-native-ahp-go-validation.go` and its compiled binary: official Go AHP client/NaCl interoperability smoke test.
- `/tmp/zot-ahp-terminal-validation-deps`: isolated `pyte` terminal emulator dependency, not a project or user-Python installation.

These are scratch validation artifacts, not permanent CI tests or implementation code. See [CLI connection requirements](copilot-cli-local-ahp-requirements.md) and [shared-token/creation-policy findings](copilot-cli-shared-token-test.md) for source references and earlier diagnostic scope.
