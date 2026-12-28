# Copilot CLI native AHP: shared GitHub token test

## Result

**The same saved GitHub token successfully starts the native Copilot CLI AHP host and authenticates a separate local AHP client.**

Tested with installed Copilot CLI **1.0.121-2**, direct loopback WebSocket, and AHP **1.1.0**. No Copilot SDK, runtime-control API, GitHub tunnel, Mission Control registration or new interactive login was used.

This removes the need for a separate frontend login: the bridge can authenticate downstream with the user's explicitly authorized existing backend credential. It does not eliminate authentication on the wire.

**Later validation:** [native AHP go/no-go report](copilot-native-ahp-validation.md) verifies successful creation using the host default workspace, live native TUI sharing, streaming, restart/history and the existing Go client's typed authentication/session support. The earlier policy and explicit-directory failures below describe diagnostic variants, not blockers to that tested route.

## Procedure

With the user's explicit permission:

1. Read the selected saved Copilot GitHub credential into test-process memory. No token value was printed or written into the harness.
2. Start `copilot --host-ahp --host-ahp-listen 127.0.0.1:0 --host-directory <temporary-directory>` with that same token supplied as `COPILOT_GITHUB_TOKEN`.
3. Use an isolated temporary HOME/Copilot home/cache and a fake local model endpoint; disable account sync, built-in MCPs, custom instructions and client telemetry.
4. Capture the generated listener URL/token internally and connect the independent Python AHP client.
5. Initialize AHP and subscribe to root state. The host advertises required GitHub API authentication:
   - Resource: `https://api.github.com`
   - Authorization server: `https://github.com/login/oauth`
   - Advertised scopes: `repo`, `read:user`, `user:email`
6. Seal the **same GitHub token** using the host's advertised `x25519-sealedbox` recipient key and current connection challenge, fresh nonce and issuance time.
7. Send AHP `authenticate` with the advertised resource and sealed token.
8. Inspect catalogue and session-creation behavior, then stop the host and remove the temporary profile.

The scratch harness is `/tmp/zot-copilot-cli-ahp-shared-token-probe.py`. It uses the installed `libsodium` library for anonymous box sealing and Python `websockets`; it is not repository implementation code.

## Observations

| Operation | Result |
|---|---|
| CLI host startup with existing token | Success |
| Connect using generated listener token | Success |
| AHP initialize | Negotiated `1.1.0` |
| List sessions before GitHub resource authentication | Success, empty catalogue |
| Authenticate using the same GitHub token | **Success: `result: {}`** |
| List sessions after authentication | Success, empty catalogue |
| Create session before authentication | Host-owner policy denial |
| Create session after authentication | Same host-owner policy denial |

Exact creation error:

```json
{
  "code": -32009,
  "message": "permission denied: Creating new sessions remotely is disabled by the host owner."
}
```

This is **not** an authentication rejection. The default CLI host's new-session creation policy is a separate gate. Because that gate rejects creation both before and after authentication, this test does not establish the exact authentication failure that creation would return with its owner policy enabled. Empty-catalogue access is allowed before resource authentication.

The test was repeated with the same result. The fake model endpoint received **zero model requests**. No model prompts, personal-session modifications or new login were performed. The real GitHub credential was used only for the requested host/client authentication test; host identity validation can involve GitHub network requests.

## Follow-up: CLI creation policy flag found and tested

The installed CLI's generated `copilot completion bash` lists **`--host-allow-session-creation`**, despite its absence from normal `--help`. This is a host command-line policy flag, not a token role/scope. Completion also lists the user setting `ahpEnvironment.allowCreatingNewSessions`; the persistent-setting route was not tested.

The harness was rerun with `PROBE_ALLOW_SESSION_CREATION=1`, which adds `--host-allow-session-creation` to the CLI host invocation. Results:

- The earlier “Creating new sessions remotely is disabled” rejection disappeared.
- Before resource authentication, `createSession` now returned **`-32007`, authentication required for `https://api.github.com`**.
- Authentication with the same existing GitHub token succeeded again.
- After authentication, creation progressed to a separate **`-32009`, permission denied for the temporary working directory**. Full session creation is therefore not yet verified; workspace/project admission remains to be resolved.
- No model requests were made.

This establishes the CLI policy switch and the independent GitHub authentication gate without changing token roles or using SDK/runtime control.

## Bridge implications

- A CLI-only native AHP backend can reuse an explicitly authorized existing GitHub credential; no separate bridge account or frontend OAuth flow is inherently necessary.
- The bridge must still handle the generated listener token and Copilot's encrypted, connection-bound AHP `authenticate` flow.
- Do not silently read personal credentials in production. Prefer explicit credential-source configuration and never expose tokens in AHP state, HTTP management responses, URLs or logs.
- Authentication and the CLI creation-policy flag are now locally verified. Launch with **`--host-allow-session-creation`** to permit external creation attempts. **Workspace/project admission remains unresolved**, so full creation has not yet succeeded.
- This test does not verify prompts, native TUI live sharing, restart restoration or multi-agent AHP federation.

See [local CLI AHP requirements](copilot-cli-local-ahp-requirements.md) for the protocol and source references. The tested credential/scopes establish this account/version combination, not universal acceptance of every PAT or token type.
