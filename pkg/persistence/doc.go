// Package persistence stores the effective startup configuration, host registry,
// upstream credentials, and shared theme in one YAML file. It deliberately does
// not store connection status, protocol state, sessions, operations, or drafts.
//
// WARNING: inline upstream credentials are plaintext. Files must be regular,
// owned by the current user, owner-readable, and have no permissions outside
// 0600. Existing insecure files and final-component symlinks are rejected, never
// chmodded. POSIX ownership/permission semantics are required; other platforms
// fail closed until an ACL-aware implementation is provided.
// Token-file references are preserved until the corresponding secret changes.
// HTTP authentication is persisted only as its configured file reference.
//
// New accepts already loaded and validated options; it does not load settings,
// reread token files, or write anything. It reads an existing configuration only
// to establish a SHA-256 concurrency fingerprint. Call Save to persist the full
// initial configuration. A missing file is created on the first successful write.
//
// One File serializes all its adapters' transactions. Each write checks the
// original file identity and fingerprint, failing closed on external changes.
// This is optimistic conflict detection, NOT a cross-process lock: simultaneous
// writers can race between the final check and rename. Use only one writer per
// path and keep its parent directory trusted. Changes between config.Load and
// New cannot be detected. Parent-directory symlinks are not rejected.
//
// Writes use a same-directory 0600 temporary file, fsync, close, and rename.
// Rename is the commit point; directory fsync is attempted afterward. A failure
// of that final sync cannot safely undo a committed rename, so it does not turn
// a committed transaction into an error (power-loss durability is then unknown).
package persistence
