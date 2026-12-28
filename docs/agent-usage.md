# Agent usage reporting contract

All agent adapters served by zot-ahp must use the same AHP locations and
semantics below. These rules apply to direct AHP clients, not just the optional
HTTP/browser client. `contextUsage` and the aggregate metadata keys are
zot-ahp extensions, **not fields standardized by AHP v1.1.0**.

## Context occupancy: session `_meta.contextUsage`

Publish the latest measurement on the owning AHP session using
`session/metaChanged`. It is also present in the session subscription snapshot:

```json
{
  "type": "session/metaChanged",
  "_meta": {
    "contextUsage": {
      "usedTokens": 42000,
      "maxTokens": 128000,
      "scope": "rootConversation",
      "measurement": "currentContext",
      "model": "selected-model-id"
    }
  }
}
```

The example shows the action payload; normal AHP channel/envelope rules still
apply. Preserve the session's other metadata when publishing a replacement map.

| Field | Contract |
| --- | --- |
| `usedTokens` | Required nonnegative integer. Latest root-conversation context occupancy, **not** cumulative input consumption. Zero is a valid measurement. |
| `maxTokens` | Optional positive integer. The applicable context limit for that measurement/model/configuration. Omit when unknown; never guess a limit or send zero as an unknown value. |
| `scope` | Required literal `rootConversation`. Excludes aggregate child-agent usage. |
| `measurement` | Required: `currentContext` for an explicit backend context measurement, or `lastModelRequest` when the last root request's prompt-token count is the available proxy. |
| `model` | Optional selected model ID associated with the measurement. Omit when unknown. |

Token integers must fit JavaScript's safe integer range, `0..9007199254740991`.
Use `internal/agentusage.ContextUsage` and its constants in new Go adapters.
Do not add backend-specific fields to this shared object.

Clients calculate `100 * usedTokens / maxTokens` only when both values are
known. Do not clamp the reported data or substitute the largest catalog tier:
an effective session limit can differ from a model's advertised maximum.
Counts can decrease after compaction. Display `lastModelRequest` as a
measurement proxy rather than presenting it as an exact live context count.

Session scope is deliberate: context updates can arrive while idle or before
any turn exists. Do not manufacture a turn or consumption event for them. The
measurement describes the session's root/default conversation, not whichever
subagent chat a client happens to be displaying. Sessions with independently
measured additional conversations need a separate scoped extension; do not
silently aggregate them into this object.

Retain the latest known measurement when a turn completes or a new turn starts.
Remove `contextUsage` from the replacement metadata map when a reset, unknown
root measurement, or model/context-configuration change invalidates it. Clients
must treat removal as unknown, not continue displaying an older alias. Missing
historical measurements remain unknown. Do not substitute child usage,
compaction-helper usage, or session consumption totals. A supported historical
root measurement may be restored with its original measurement semantics.

### Backend mappings

| Agent | Source | Measurement |
| --- | --- | --- |
| Zot | Latest known root request: uncached input + cache reads + cache writes; limit from the selected model/provider | `lastModelRequest` |
| Copilot | Root `session.usage_info.currentTokens` and `tokenLimit`; use the effective reported tier | `currentContext` |

Ignore child context reports when updating the parent. Deduplicate unchanged
measurements, and clear stale measurements on model changes. Zot's turn usage
does not supply a live context count between model requests. Copilot's runtime
context events need not coincide with its per-call usage events.

## Model-call tokens: `chat/usage`

Continue using the standard `ChatUsageAction` and `UsageInfo` fields:

```json
{
  "type": "chat/usage",
  "turnId": "turn-id",
  "usage": {
    "inputTokens": 42000,
    "outputTokens": 1200,
    "cacheReadTokens": 30000,
    "model": "model-used-for-request"
  }
}
```

Our bridge convention is that these native fields describe the **latest known
root model request**, not a turn total or lifetime counter. AHP's field names
alone do not specify this aggregation convention. Reports replace prior usage
state; clients must not sum successive snapshots.

Normalize input to include cached prompt tokens exactly once. Zot reports
uncached input, cache reads and cache writes separately; add them. Copilot's
`inputTokens` already includes cache activity; do not add it again.
`cacheReadTokens` is a subset of input, not additional input. Omit unknown
fields rather than fabricate zero. Root native fields must not be overwritten
by descendant-only or auxiliary-compaction consumption.

## Turn consumption: usage `_meta.turnTokenTotals`

Both adapters publish this optional, shared usage extension:

```json
{
  "turnTokenTotals": [
    {
      "model": "model-used-for-request",
      "inputTokens": 84000,
      "outputTokens": 2400,
      "cachedTokens": 60000
    }
  ]
}
```

Rows are cumulative within one user turn, grouped by model, including available
descendant and auxiliary model calls. `cachedTokens` is optional and is already
included in `inputTokens`. This is a shared client convention, not a normative
AHP field. Reset totals for a new turn, deduplicate replay/accounting IDs, and
replace child subtotal snapshots rather than adding them repeatedly. Clients
replace the entire array on each usage update; never add snapshots together.
Known partial totals are not proof that historical or descendant accounting is
complete. Do not reconstruct unavailable historical per-turn usage from a
session lifetime total.

Zot additionally publishes `_meta.directTurnTokenTotals` (without descendants)
and `_meta.zot` accounting/completeness details. Those remain optional
enhancements, not a context source or a prerequisite for generic token displays.
Billing units and USD cost are not interchangeable with token counts.

## Compatibility and new adapters

The existing Copilot session `_meta["copilot.context"]` and Zot usage
`_meta.zot.context` remain compatibility aliases. New clients and adapters must
use **session `_meta.contextUsage`** for context and must not require either
alias. Native token fields and existing aggregate extensions are unchanged.

When adding an agent, cover live and idle context publication, missing limits,
zero usage, model/reset invalidation, parent/child isolation, cached-input
semantics, duplicate accounting events and new-turn resets with fixture tests.
No live model calls or credentials are needed. Keep opaque backend payloads,
accounting identities and credentials out of the shared object.
