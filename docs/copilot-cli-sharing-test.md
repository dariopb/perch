# Copilot CLI ACP/TUI sharing: targeted test

## Result

On installed **GitHub Copilot CLI 1.0.121-2**, opening a separate native TUI with
`copilot --session-id=<ACP-session-id>` **resumes saved history but does not join the ACP process's live conversation**.

The TUI warns that the session is already in use. Forcing “Resume anyway” allows
both processes to run, but their live conversation histories diverge.

This establishes behavior for the tested separate-process stdio workflow, not
all possible TCP, native AHP or future-version configurations.

## Test boundary

- Copilot CLI only: no SDK or runtime-control API.
- ACP over stdio; native TUI launched in a pseudo-terminal.
- Fresh disposable home, Copilot home/cache and working directory.
- Existing GitHub/Copilot credential/provider environment variables excluded.
- Both processes use the same local fake OpenAI-compatible HTTP endpoint and model ID `gpt-4.1`.
- Fake provider returns deterministic text without tool calls; no paid/model-cloud request is needed.
- Built-in MCPs, custom instructions, client telemetry and account session sync disabled.
- ACP capabilities explicitly mark the controller interactive and subscribe to foreground/session activity events.
- Processes stopped and disposable profiles removed after each run.

The harness used Python's installed `pexpect` for the TUI, pipes for ACP NDJSON,
and `ThreadingHTTPServer` for the fake provider. The executed scratch script is
`/tmp/zot-copilot-sharing-probe.py`; it is not a permanent repository test or CI dependency.

## Procedure and observations

1. Launch `copilot --acp --stdio` and initialize ACP v1.
2. Create a session with `session/new`.
3. Submit `ACP_SEED_PROBE`; receive streamed `FAKE_REPLY_ACP_SEED_PROBE` and `stopReason: end_turn`.
4. Keep the ACP process/session open. Launch a separate TUI with `--session-id=<id>`.
5. The TUI displays the saved ACP seed prompt/reply, asks to trust the disposable folder, and then reports:

   > Session in use
   >
   > This session was last active just now and appears to be in use by another CLI or application. Close the other session first, or resume anyway and risk conflicting changes.

6. Select folder trust and “Resume anyway” **only for this disposable test**. The TUI retains a conflict warning.
7. Submit `TUI_LIVE_PROBE` in the TUI. Its fake-provider request succeeds and the TUI renders `FAKE_REPLY_TUI_LIVE_PROBE`.
8. The still-connected ACP controller receives neither that prompt nor its reply in the observation window.
9. Submit `ACP_SECOND_PROBE` through ACP. It succeeds, but the TUI receives no live reply in its observation window.
10. Inspect the fake provider's actual request histories:

| Request source | Markers present in its model context |
|---|---|
| ACP seed | `ACP_SEED_PROBE` |
| TUI turn after forced resume | `ACP_SEED_PROBE`, `TUI_LIVE_PROBE` |
| Subsequent ACP turn | `ACP_SEED_PROBE`, `ACP_SECOND_PROBE` — **no TUI turn** |

Provider-context inspection confirms divergent state, not merely missed TUI
rendering or ACP notification subscription. The ACP process remained alive
throughout. TUI activity was observed for 15 seconds after submission; an
additional 6-second observation followed the subsequent completed ACP turn.

An initial run stopped at the session-in-use prompt. A second run explicitly
handled both confirmations and completed all three fake-provider turns.

## Bridge implication

Use ACP for Copilot integration without extra controller GitHub authentication,
but **do not print `copilot --session-id=<id>` as a live attachment command while
the bridge's ACP process is running**. It is a saved-history resume operation in
this workflow, with an explicit conflict risk if forced concurrently.

Multiple AHP clients can still share a session through our bridge's single ACP
controller. That is different from a separate native Copilot TUI joining it.
