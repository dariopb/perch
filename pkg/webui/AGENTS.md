# Multiple agents on one host

A host may advertise several AHP agents (for example Zot and GitHub Copilot). The client remains an AHP/HTTP adapter: it does not host Copilot natively, start a second controller, use a Copilot SDK, or store Copilot CLI credentials.

## New sessions

**+ New session** and a host card's **+ Session** open the same host-pinned dialog. It displays the clicked host and discovers its public agent catalogue through `GET /api/v1/hosts/:host/agents`. The **Agent** dropdown uses only advertised provider IDs/names:

- One advertised agent is selected automatically.
- Several agents require an explicit selection; no guessed default backend.
- Directory capability hints reflect the selected agent. Multiple working directories require its advertised capability; omitted directories use the backend's configured default.
- Copilot's startup configuration belongs to its CLI on the bridge host. The client submits an empty startup configuration, shows that no extra login is needed, and permits one working directory.
- **Resolve provider configuration** uses the selected provider and first directory. Empty advertised schemas disable the JSON configuration field.

Discovery, resolution and submission retain the original host even if sidebar selection changes. Closed dialogs ignore delayed discovery/resolution. Submission rereads the catalogue, checks connection generation and directory capability, and the service independently validates the current provider, configuration and directories before typed `createSession` delivery. Existing idempotency and operation outcome tracking remain in use.

## Session identity and models

Session/catalog DTOs preserve the authoritative `provider`; session cards and the conversation subtitle identify their agent. Root model catalogues remain host- and provider-scoped, with extension metadata and credentials removed.

Zot's existing running model/reasoning display and authenticated management configuration remain unchanged. Copilot's current model comes from the documented `copilot.model` metadata; model choices come from its advertised root models. Its optional `copilot.reasoning` metadata contains `{value,schema}` with current-session reasoning choices and labels. These are attached only to the current model, never copied to all models or borrowed from another session/provider. Without this metadata, reasoning remains unavailable.

Copilot **Reasoning → Apply** uses the authenticated management writer with a reasoning-only patch, without sending a prompt. It requires both advertised reasoning controls and a detected management route. Labels change only after authoritative state updates; active sessions and managed-policy rejections fail visibly. Model/provider or combined model-and-reasoning management changes remain unsupported because ACP has no atomic setter for them. A staged next-message model does not change the current-session reasoning choices.

**Advanced turn options → Permissions** is session-wide, not a message override.
Copilot's `copilot.permissions` metadata uses the same `{value,schema}` shape;
only its advertised choices and current value enter the public model-state DTO.
Apply requires acknowledgement and sends a separate permissions-only management
patch with no prompt, after route detection and enum validation. Reasoning support
is not required. Generic mutable permission-policy session schemas use AHP config
patches instead; missing support never turns into local auto-approval or a guessed
`/yolo` command. Zot currently has no advertised mutable permission policy.

For Copilot, **Model → Apply** stores a local per-chat model override. It sends no prompt and performs no management request. On explicit message/queued-follow-up submission, the client includes:

```json
{"text":"message", "mode":"send", "model":{"id":"an-advertised-model-id"}}
```

The server derives the provider from the selected authoritative session and accepts only a currently advertised model of that agent. Caller-supplied provider/config/metadata inside `model` are rejected. The local override is isolated by host/session/chat, retained with drafts, and can be removed by selecting **Use session / CLI default**. Unavailable choices fail visibly rather than being silently switched. Copilot steering is unsupported; ordinary sends, cancellation and queued follow-ups retain their existing paths.

Streaming, tools, approvals and restored history continue through the standard AHP projections and action architecture. Tests use SDK fixtures only: real Firefox covers multi-agent discovery, explicit creation routing/directory selection, Copilot model display, local-only picker Apply, isolated drafts/models across sessions, and typed per-turn delivery. No live session, CLI credentials or model credits are used by these tests.

Context usage is a separate, numeric-only projection of backend-independent
session `_meta.contextUsage` metadata. The compact percentage beside reasoning uses its reported `usedTokens/maxTokens`,
never a model catalog's largest tier or a staged model. Per-turn input/output
consumption is projected separately from whitelisted `turnTokenTotals`; native
usage counters without totals are labeled **Last request**. Raw usage metadata,
billing details and accounting identities remain private. Unknown historical
consumption is not displayed as zero.

The same session DTO and indicator apply to Zot, Copilot, and future agents.
Validate scope `rootConversation` and measurement `currentContext` or
`lastModelRequest`; project only counts and the measurement discriminator.
Details identify the last-model-request proxy when appropriate. Session
freshness marks measurements stale, and missing limits remain unknown.
Do not fall back to `copilot.context` or turn `zot.context`: these legacy aliases
must not resurrect a measurement invalidated at the canonical location.

Embedders without the optional `Agents` service method return an unsupported discovery response instead of guessing an agent. The main application service implements it without changing the mandatory backend interface.
