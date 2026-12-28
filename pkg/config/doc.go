// Package config provides standalone server configuration without CLI imports.
//
// # Sources
//
// Load uses flags (explicit overrides) > environment > YAML/legacy JSON file > defaults.
// A nil environment callback disables all environment lookup; pass os.LookupEnv
// to use the process environment. YAML accepts inline upstream tokens only in a
// regular, owner-owned 0600 file; symlinks are rejected. JSON retains its legacy
// rejection of inline upstream tokens. HTTP bootstrap tokens use AuthTokenFile
// or a runtime-only auth-token override (also AHP_CLIENT_AUTH_TOKEN).
// Credential-bearing endpoint URLs are rejected, including userinfo and known
// secret query parameters (token, tkn, access_token, api_key, etc.). Non-secret
// queries are preserved. Errors do not echo supplied values or file paths.
//
// YAML and JSON keys use the Options/Host JSON tags, e.g. basePath, dialTimeout,
// allowInsecureUpstream, otelEndpoint, and hosts with id, endpoint, tokenFile,
// label, enabled (omission means true), and YAML-only token. Settings supports
// theme: system (default), light, or dark. Durations are strings, e.g. "10s".
// Unknown/duplicate fields, null values, aliases, anchors, explicit tags, and
// trailing documents are rejected. YAML must be UTF-8. The file size limit is
// 1 MiB and nesting is limited to 64 levels. StateDir remains reserved and
// nonempty values are rejected: persistence uses the configuration file itself.
// ConfigPath is runtime metadata, never accepted from or included in JSON.
// Defaults and Load("") never select or create a file; the CLI resolves its
// default ./config.yaml or an explicit path, then supplies ConfigPath to serve.
//
// Override keys are flag kebab-case, e.g. "base-path", "dial-timeout".
// Scalar values accept their Go field type or its string representation;
// durations accept time.Duration or a duration string. Repeated "host" and
// "host-token-file" values accept []string, using ID=endpoint and ID=file.
// "host" replaces the complete lower-precedence host list (including labels and
// file references). "host-token-file" overrides file references per ID and must
// reference a host in the final list. Duplicate IDs within a source are errors.
//
// Environment variables use AHP_CLIENT_ plus uppercase underscore flag names,
// e.g. AHP_CLIENT_DIAL_TIMEOUT=10s. Repeated values are JSON arrays, e.g.
// AHP_CLIENT_HOST='["local=ws://127.0.0.1:9000"]' and
// AHP_CLIENT_HOST_TOKEN_FILE='["local=/private/token"]'. An empty array clears
// the host list. Explicit empty scalar strings are not treated as absent.
// OTEL_EXPORTER_OTLP_TRACES_ENDPOINT (then OTEL_EXPORTER_OTLP_ENDPOINT) is an
// endpoint fallback only when the selected exporter is otlp; it never enables
// exporting, and cannot override an AHP-specific endpoint or explicit flag.
//
// # Listener policy
//
// Defaults use 127.0.0.1:8080, no filesystem path, and no telemetry. Literal
// loopback IPs and localhost may run without authentication. AllowUnauthenticated
// defaults to false and is an explicit local-development intent flag; it never
// exempts a non-loopback listener. Non-loopback listeners always need a valid
// auth token and TLS, unless AllowInsecureListen explicitly permits
// plaintext (authentication remains mandatory). Only literal IPs, localhost,
// or wildcard hosts are accepted for listeners; loopback is never inferred by
// DNS. Non-loopback ws upstreams require AllowInsecureUpstream. TLS files are
// validated as a certificate/key pair. Relative file paths are relative to the
// caller's working directory; configuration never changes it.
package config
