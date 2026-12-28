# Connecting to Copilot CLI native AHP locally

Follow-up research restricted to **Copilot CLI hosting and direct local AHP**.
No SDK/runtime-control calls, GitHub tunnels, Mission Control registration or VS Code host process are proposed here.

Follow-up [shared-token test](copilot-cli-shared-token-test.md) verifies reuse of the existing credential. Subsequent [native AHP validation](copilot-native-ahp-validation.md) verifies CLI creation with `--host-allow-session-creation` using the host default workspace, live TUI sharing, restart/history and Go-client interoperability. The original unauthenticated experiments and next-test plan below retain their historical scope.

## Findings

1. Native Copilot CLI AHP supports a direct local WebSocket listener; tunnels are not required.
2. The CLI hosting path requires a GitHub host identity even with a BYOK/local model.
3. Its listener token and GitHub resource authentication are independent requirements. Disabling the former does not remove the latter.
4. A custom bridge can implement the downstream authentication itself; it does not need a Copilot SDK, a VS Code window or necessarily a new interactive OAuth login for every connection.
5. Existing backend credentials can supply that identity without asking frontend AHP clients to sign in; reuse of the same saved token was [verified locally](copilot-cli-shared-token-test.md). That still authenticates the bridge to Copilot; it is not anonymous controller access.
6. No documented CLI-only anonymous native-AHP mode was found. The earlier anonymous runtime-control experiment is not evidence for CLI anonymous hosting.

## CLI hosting and lifecycle

The official repository's [CLI hosting section][1] describes:

```sh
copilot --host-ahp \
  --host-ahp-listen 127.0.0.1:PORT \
  --host-directory /absolute/workspace
```

The installed CLI **1.0.121-2** recognizes these arguments. Port zero is accepted for the free-port configuration used in the local probes. Historical `--ahp-host` is rejected by this binary.

- The listener runs in the owning CLI process, with normal hooks, managed policy and authentication.
- The default listener connection token is generated randomly.
- `--host-ahp-token <value>` selects a fixed nonempty listener token.
- `--host-ahp-disable-token` disables the listener token; documentation says it cannot be combined with the explicit-token option.
- Startup prints a WebSocket endpoint, including URL-encoded `tkn` when enabled. Treat that URL as a credential and redact it from logs.
- `/ahp start`, `/ahp status`, `/ahp stop` manage hosting alongside an interactive CLI session.
- The listener ends with its owner. Durable session catalogues survive host shutdown; only one host may own a given home/compute catalogue concurrently.
- Hosting a listener does not automatically publish every existing CLI session. Session publication/attachment is a distinct operation.

The native attachment client has `--ahp` and `--ahp-authenticate github`. The installed parser also accepts `--ahp --host <ws-url> --ahp-authenticate github`; this research did not validate that complete attachment command against an authenticated host. These hidden/version-specific arguments should not be presented as stable public CLI API without a pinned-version smoke test.

## Direct local authentication flow for our bridge

The generic [AHP authentication specification][2] separates authentication discovery from transport establishment. Copilot adds credential encryption/connection binding, implemented in public VS Code client source [3][4].

Conceptually:

1. Start or select a trusted local CLI host and capture its URL/listener token.
2. Connect directly over WebSocket, supplying its listener token when required.
3. Send AHP `initialize`, negotiate the wire version and subscribe to root state.
4. Read `agents[].protectedResources` and the Copilot encryption keys/handshake challenge. Do not hard-code scopes/resource URLs from generic examples.
5. Obtain a GitHub credential acceptable to the advertised resource and host identity/authorization policy.
6. Encrypt and bind that credential as advertised, then send the AHP `authenticate` command.
7. Create/attach sessions and subscribe to their state. Handle authentication expiry and renewed handshakes.

The GitHub credential is **not** the random WebSocket listener token. Possession of a listener URL alone is not documented as granting session admission.

### Encryption is required even for the direct listener

The CLI hosting document says direct listeners require sealed, connection-bound authentication. The public client code reads:

- Initialize `_meta["copilot.encryptionRequired"]`.
- Initialize `_meta["copilot.authChallenge"]`.
- Root `_meta["copilot.encryptionKeys"]`, including key ID, public key, algorithm and purpose.

Supported algorithms in the inspected client are `hpke-x25519-hkdf-sha256-aes256gcm` and `x25519-sealedbox`. It prefers HPKE when available. The sealing code encodes this plaintext before encryption:

```json
{
  "cty": "text",
  "value": "<GitHub token>",
  "ctx": {
    "purpose": "auth-token",
    "resource": "<advertised protected resource>",
    "connection": {
      "challenge": "<current handshake challenge>",
      "nonce": "<fresh 16-byte hex nonce>",
      "issuedAt": 1234567890
    }
  }
}
```

The resulting token string is `copilot-sealed.v1.<keyId>.<base64url ciphertext>`, delivered as `authenticate.params.token`, with the matching resource and root channel. The public client validates key identity against a SHA-256-derived key ID. Never send a plaintext token where encryption is advertised as mandatory, or reuse a sealed envelope across handshakes.

These are Copilot-specific metadata conventions, not an AHP-wide requirement. Mission Control recipient discovery/relay trust is separate and is not necessary for a directly launched private listener. Our bridge would still need to trust the local endpoint before sending credentials; loopback alone does not authenticate an arbitrary existing process.

A Go bridge can implement this using AHP WebSocket/JSON-RPC plus cryptographic primitives; no Copilot SDK is required merely to authenticate. The existing `golang.org/x/crypto` dependency has anonymous NaCl box sealing primitives suitable for evaluating the advertised sealed-box option. Actual cross-language wire interoperability still needs testing.

## Credential acquisition does not necessarily mean another user login

Installed `copilot login --help` documents stored CLI credentials and these environment variables, in order:

1. `COPILOT_GITHUB_TOKEN`
2. `GH_TOKEN`
3. `GITHUB_TOKEN`

It lists supported CLI credential types: fine-grained PATs with Copilot Requests permission, Copilot CLI OAuth tokens and GitHub CLI OAuth tokens; classic PATs are not supported by CLI login. Those are CLI login requirements, **not a verified exhaustive token/scope list for direct AHP admission**. Read the advertised resource metadata and test acceptance rather than assuming every model credential is sufficient.

For this bridge, an explicit server-side credential source could avoid a frontend OAuth flow: for example, a supplied environment variable or private token file shared with the launched CLI. Do not silently extract credentials from a user's keychain/config, and never put GitHub tokens into URLs, process arguments, frontend state or management responses.

This clarifies an earlier overstatement: **native AHP requiring authentication does not automatically mean each frontend client must perform an additional interactive GitHub login**. The bridge can be the authenticated downstream client. What native CLI AHP does not offer in the evidence found is a socket-only anonymous controller connection.

## CLI-only local experiments

The probe launched the actual `copilot --host-ahp` CLI, not `--server` or `host.start` RPC. It used disposable homes/workspaces and excluded existing GitHub/Copilot credential environment variables. A fake local OpenAI-compatible provider/model was configured to separate inference configuration from host identity.

| Configuration | Result |
|---|---|
| Default random listener token | CLI exits 1 before publishing a listener |
| `--host-ahp-disable-token` | Same failure |
| Disabled token plus `COPILOT_OFFLINE=true` | Same failure |

Exact error in all three cases:

```text
Failed to start server: Error: Request host.start failed with message:
in-process AHP host startup failed: host authentication credentials unavailable
```

The internal error names `host.start`, but the experiment made no runtime-control call: this is what the CLI itself printed during startup.

The fake provider received **zero POST/model requests**. Profiles were removed and processes reaped. The scratch harness is `/tmp/zot-copilot-cli-ahp-local-probe.py`.

This validates a GitHub **host-startup credential prerequisite** independently of model access. Because startup failed before a listener appeared, this experiment did **not** observe protected-resource metadata, wrong-listener-token rejection, encrypted authentication or session admission on an ordinary authenticated CLI host. Those remain documented/source-based requirements, not successful local tests. The earlier anonymous runtime-controlled host's handshake cannot substitute for this missing test.

## What is and is not required

| Requirement | Direct local CLI AHP |
|---|---|
| GitHub tunnel / dev tunnel / SSH | Not required |
| Mission Control registration | Not required |
| VS Code host process | Not required |
| Copilot SDK/runtime-control integration | Not required |
| Local Copilot CLI native AHP host | Required |
| GitHub host credential for ordinary CLI startup | Required in tested version |
| WebSocket listener token | Required by default, explicitly disableable |
| Downstream resource identity/authentication | Documented as required independently of listener token |
| Model credentials | Separate concern; BYOK does not remove host identity prerequisite |
| New interactive frontend OAuth flow | Not inherently required if the bridge has an acceptable backend credential |
| Socket-only anonymous admission via CLI flags | No documented/verified route found |

## Next validation, if native AHP is still desired

Use an explicitly provided valid GitHub credential, without model prompts, to start an isolated CLI host. Then verify: negotiated version; actual protected resources/scopes; listener-token-only session denial; encrypted authentication using the same intended backend identity; session create/attach; and native TUI sharing.

That is the missing decisive test for whether the bridge can transparently reuse the user's already-configured identity. It can be done CLI-only and without tunnels, but it requires permission to use a real GitHub credential and may make identity-validation network calls. No real user credential was used in this follow-up.

## Sources

[1]: https://github.com/github/copilot-sdk/blob/0057fcf340feaf44d5340f9ddbef7d66459dd178/docs/runtime-supervised-host.md#cli-hosting-commands
[2]: https://github.com/microsoft/agent-host-protocol/blob/main/docs/specification/authentication.md
[3]: https://github.com/microsoft/vscode/blob/main/src/vs/platform/agentHost/common/meta/copilotd/authenticationEncryption.ts
[4]: https://github.com/microsoft/vscode/blob/main/src/vs/platform/agentHost/common/agentHostCredentialSealing.ts

Additional local evidence: `copilot --version`, argument-parser checks, `copilot login --help`, `copilot help environment`, and actual CLI-only startup probes. The hosting document is in the SDK repository but its CLI section documents the executable path, not a requirement to integrate that SDK.

Version caveat: live repository sources include commits later than the harness's declared date; observations are specific to installed 1.0.121-2 and the inspected source revisions. The Copilot host implementation repository referenced by public VS Code metadata was not publicly accessible during research. Do not infer complete authorization policy or compatibility with all releases from the generic AHP specification.
