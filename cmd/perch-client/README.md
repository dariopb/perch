# Standalone HTTP client

```sh
go run ./cmd/perch-client serve --help
go run ./cmd/perch-client serve \
  --host local=ws://127.0.0.1:9000 \
  --host-token-file local=/private/upstream-token
```

No browser is opened. Open the loopback listener yourself. The default listener
is `127.0.0.1:8080`; the default mount prefix is `/`. Effective options, hosts,
upstream credentials, and shared UI settings persist in `./config.yaml` after
successful listener/TLS setup. The file is atomically saved with mode `0600`.
Treat it as a secret; do not commit it. `--state-dir` remains reserved and fails
explicitly, so configuration and state cannot diverge across two files.

## Configuration

Precedence is **explicit flags > environment > YAML file > defaults** (legacy
JSON is still accepted). The default is `config.yaml` in the current working
directory; override it with `--config` or `AHP_CLIENT_CONFIG`. A missing default
is created only after successful startup; a missing explicitly selected file is
an error. Startup saves effective overrides to the same file for the next run.
Other non-secret variables use the flag name uppercased with hyphens replaced by
underscores, prefixed with
`AHP_CLIENT_`, e.g. `AHP_CLIENT_REQUEST_TIMEOUT=30s`. Repeated environment options
are JSON arrays:

```sh
AHP_CLIENT_HOST='["local=ws://127.0.0.1:9000"]'
AHP_CLIENT_HOST_TOKEN_FILE='["local=/private/upstream-token"]'
```

YAML uses exact camelCase JSON names, string durations, and structured hosts:

```yaml
listen: 127.0.0.1:8080
basePath: /client
requestTimeout: 30s
settings:
  theme: system # system, light, or dark
hosts:
  - id: local
    endpoint: ws://127.0.0.1:9000
    enabled: false # omission means true
    tokenFile: /private/upstream-token
```

YAML also accepts `hosts[].token` for inline upstream tokens, but only in an
owned regular `0600` file (never a symlink). JSON retains its legacy rejection
of inline tokens. HTTP bootstrap credentials always use `authTokenFile`; their
bytes are never saved in configuration. UI settings and host API changes are
saved to the same YAML file. Shared settings do not include drafts or history.

Unknown/duplicate fields, nulls, aliases/anchors, explicit YAML tags, trailing
documents, duplicate host IDs, and invalid URLs are rejected. YAML is UTF-8;
input is limited to 1 MiB and 64 nesting levels. A higher-precedence `host` list
replaces the lower-precedence list. Token-file references override by host ID
and must refer to a final host.
URLs must not carry credentials, including userinfo or credential query fields;
use token files or private YAML upstream tokens instead. The HTTP bootstrap token
can also be supplied with `--auth-token` or `AHP_CLIENT_AUTH_TOKEN`. A direct
token is never saved or printed by the server; supply it on each run. Prefer a
file on shared machines because arguments can appear in process listings and
shell history. Regular token files must be owner-readable with no permission
bits outside `0600` (e.g. `0400` or `0600`); symlinks are rejected. Exactly one
trailing LF or CRLF is removed, not arbitrary whitespace.

## Listener security

Loopback can run without a token, protected by the HTTP adapter's same-origin
checks; `--allow-unauthenticated` makes that intent explicit. It never permits
unauthenticated non-loopback access. Non-loopback listeners require both
an HTTP bootstrap token and `--tls-cert`/`--tls-key`. A deliberately plaintext trusted
network deployment may use `--allow-insecure-listen` instead of TLS; it still
requires authentication and emits a warning. The CLI does not infer trusted
reverse-proxy configuration or accept forwarded headers as a TLS substitute.

Non-loopback `ws://` upstreams, including RFC1918 addresses, require
`--allow-insecure-upstream`; `wss://` does not. HTTP and upstream tokens are
separate credentials.

## Logging, tracing, lifecycle

`--log-format=json|text` and `--log-level=debug|info|warn|error` configure the
injected service logger. Tracing defaults to `none`; `stdout` and `otlp` require
explicit selection via flags/config or `AHP_CLIENT_TRACE_EXPORTER`. Exporter
settings alone never enable telemetry. `--trace-sample-ratio` accepts `[0,1]`.
`--otel-endpoint` is a full OTLP HTTP traces URL. When no application endpoint is
provided, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` wins over the generic
`OTEL_EXPORTER_OTLP_ENDPOINT` base URL (which adds `/v1/traces`). Standard OTLP
headers, TLS, timeout and OTel resource environment settings are supported only
when exporting is enabled. Do not put credentials in telemetry URLs or resource
attributes; use standard OTLP headers. No global logger/provider is installed.

SIGINT/SIGTERM rejects new HTTP requests, closes service subscriptions and host
connections, drains Echo, then flushes the exporter with a deadline. It does not
send upstream cancel/dispose commands. Request timeout does not limit SSE
lifetimes. Network/parser/exporter errors are not printed verbatim.

Build version: `go build -ldflags '-X main.version=VERSION' ./cmd/perch-client`.
