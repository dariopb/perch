# Session Files & Changes

In the selected session, expand **Advanced turn options** beneath the composer. Choose **File explorer…** or **Review changes…** to open a native, closable popup. These options are collapsed by default and are not in the sidebar. Drafts are not modified.

## Files

Files appear as single-line rows (long names are ellipsized; hover exposes the full path). Click the filename to open a read-only preview inside the explorer. The independent checkbox on the right selects the file for download without opening it. Text/source files, raster images and audio can be previewed; other formats retain a Download file action. Opening files uses the same session-root containment, authentication and 4 MiB read bound as downloads; it never executes file content.

Browse only working directories advertised by the selected session in a regular nested folder tree. Expand/collapse folders in place; folders load lazily on first expansion and retain their children and selection when collapsed. Folder/file icons, alphabetical/natural ordering, keyboard arrows, a selection count, Clear selection and Refresh controls support browsing without replacing the whole directory view. Selection persists across folders within a root; changing roots clears it. Refresh retains expansion and selection. Download one file directly or multiple selected files as a ZIP. Limits: 32 files, 4 MiB per file, 16 MiB total, 2048 entries per directory; the browser also bounds expanded nodes and nesting. Directories cannot be downloaded recursively.

The server constructs file URIs from relative paths, asks the configured AHP host to resolve the advertised root and selected path, and rejects canonical symlink escapes. No local client filesystem reads or arbitrary browser-supplied URI forwarding are performed. Safe opening against symlink replacement races remains the upstream host's responsibility. Paths and content travel in private POST bodies, not URLs or diagnostic logs. Downloads are attachment-only with safe filenames, `no-store` and `nosniff`.

## Changes

Only static changesets advertised by the selected session are supported (not per-turn URI templates, ranges, or chat-only catalogs). Before/after content comes exclusively from the observed changeset's content references. UTF-8 text is displayed literally, including HTML; binary content is identified rather than rendered as active content.

Accept/reject is offered only for the exact currently advertised idle operation and changeset/resource scope. Host descriptions and mandatory confirmation prompts are displayed as text. Every invocation also requires an explicit confirmation checkbox. Reject can restore/delete host files; accept keeps edits and is **not a Git commit**. The session must be ready and idle, and known ongoing file edits block invocation.

Commands use `changeset.invoke` through the existing idempotency and operation architecture. Both `session.read` and `changeset.invoke` authorization are required. A fingerprint of the sanitized state, catalog URI, host generation and configuration epoch fences stale reviews; file targets and optional nonces are derived from observed state. Capability validation is repeated immediately before delivery under the configuration lock. No automatic invocation retries or optimistic removals occur.

RPC success means accepted, not completed. Operations remain pending until authoritative removal of the reviewed file(s), fail on host error state, and become unknown on timeout/disconnection. **Refresh changes** reconciles the dialog; Activity tracks the outcome. Avoid blind retries after unknown delivery.

HTTP routes (all scoped under `/api/v1/hosts/:host/sessions/:session`):

- `POST /files/list` — `{root, path}`
- `POST /files/content` — `{root, path}`; bounded read-only file preview
- `POST /files/download` — `{root, paths}`; binary response
- `POST /changes` — `{changeset, revision:""}`
- `POST /changes/content` — `{changeset, file, side, revision}`
- `POST /changes/invoke` — `{changeset, file?, revision, operation, confirmed:true}`; tracked operation response

Cookie requests require existing CSRF protection, including read-only POSTs. SDK state access uses the optional `ChangesetBackend` interface; embedders without it fail visibly rather than forwarding arbitrary RPCs.

Tests use synthetic SDK state and temporary fixture files only. Real Firefox covers collapsed Advanced turn options discovery, separate explorer/review popups, lazy tree expansion/collapse and keyboard reopening, sibling/selection preservation, single/selected-ZIP bytes, root escape rejection, literal before/after review, host confirmation, fixture-only rejection, authoritative removal, narrow dialog layout, draft/focus preservation. Ordinary Go/JS tests cover path bounds, authorization, CSRF, typed subscriptions, nonce changes, idempotency, failed and unknown outcomes. No live session is mutated.
