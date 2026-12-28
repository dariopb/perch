// Command perch-client runs the standalone HTTP host, persisting
// effective configuration, hosts and UI settings in one private YAML file.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/dariopb/perch/pkg/config"
	"github.com/urfave/cli/v3"
)

// Set at build time with -ldflags '-X main.version=...'.
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := newCommand(os.Stdout, os.Stderr, os.LookupEnv, serve).Run(ctx, os.Args); err != nil {
		// Never print parser, network, TLS or exporter errors: these may contain credentials.
		fmt.Fprintln(os.Stderr, publicError(err))
		os.Exit(1)
	}
}

type safeError string

func (e safeError) Error() string { return string(e) }
func publicError(err error) string {
	var safe safeError
	if errors.As(err, &safe) {
		return safe.Error()
	}
	return "perch-client: command failed; check arguments and server configuration"
}

type serveFunc func(context.Context, config.Options, io.Writer, io.Writer) error

func newCommand(out, errOut io.Writer, env func(string) (string, bool), run serveFunc) *cli.Command {
	usageError := func(context.Context, *cli.Command, error, bool) error {
		return safeError("perch-client: invalid arguments; see serve --help")
	}
	cmd := &cli.Command{
		Name: "perch-client", Version: version,
		Usage:  "Serve a local Agent Host Protocol browser client",
		Writer: out, ErrWriter: errOut,
		DisableSliceFlagSeparator: true,
		OnUsageError:              usageError,
		ExitErrHandler:            func(context.Context, *cli.Command, error) {},
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.Args().Len() != 0 {
				return safeError("perch-client: unknown command; see --help")
			}
			return cli.ShowRootCommandHelp(c)
		},
	}
	defaults := config.Defaults()
	flags := []cli.Flag{
		&cli.StringFlag{Name: "config", Usage: "Strict YAML configuration file (default ./config.yaml; AHP_CLIENT_CONFIG); legacy JSON accepted"},
		&cli.StringFlag{Name: "listen", Value: defaults.Listen, Usage: "Listener address"},
		&cli.StringFlag{Name: "base-path", Value: defaults.BasePath, Usage: "HTTP mount prefix"},
		&cli.StringSliceFlag{Name: "host", Usage: "Repeat ID=ws(s)://endpoint; no credentials"},
		&cli.StringSliceFlag{Name: "host-token-file", Usage: "Repeat ID=/private/file for upstream tokens"},
		&cli.StringFlag{Name: "state-dir", Usage: "Reserved and rejected; state is saved in --config"},
		&cli.StringFlag{Name: "auth-token-file", Usage: "Private file containing HTTP bootstrap token"},
		&cli.StringFlag{Name: "auth-token", Usage: "HTTP bootstrap token (not saved; prefer a file on shared machines)"},
		&cli.StringFlag{Name: "tls-cert", Usage: "TLS certificate PEM file"},
		&cli.StringFlag{Name: "tls-key", Usage: "TLS private key PEM file"},
		&cli.BoolFlag{Name: "allow-insecure-upstream", Usage: "Allow non-loopback plaintext ws upstreams"},
		&cli.BoolFlag{Name: "allow-insecure-listen", Usage: "Explicit trusted-network plaintext override (authentication still required)"},
		&cli.BoolFlag{Name: "allow-unauthenticated", Usage: "Explicit unauthenticated loopback listener (never public)"},
		&cli.DurationFlag{Name: "dial-timeout", Value: defaults.DialTimeout, Usage: "Upstream connection timeout"},
		&cli.DurationFlag{Name: "request-timeout", Value: defaults.RequestTimeout, Usage: "Ordinary operation timeout, not SSE lifetime"},
		&cli.DurationFlag{Name: "shutdown-timeout", Value: defaults.ShutdownTimeout, Usage: "Graceful shutdown deadline"},
		&cli.StringFlag{Name: "log-level", Value: defaults.LogLevel, Usage: "debug, info, warn, or error"},
		&cli.StringFlag{Name: "log-format", Value: defaults.LogFormat, Usage: "json or text"},
		&cli.StringFlag{Name: "trace-exporter", Value: defaults.TraceExporter, Usage: "none, stdout, or otlp; opt-in only"},
		&cli.Float64Flag{Name: "trace-sample-ratio", Value: defaults.TraceSampleRatio, Usage: "Trace sampling ratio in [0,1]"},
		&cli.StringFlag{Name: "otel-endpoint", Usage: "Explicit OTLP HTTP endpoint (standard OTel env fallback only when enabled)"},
	}
	cmd.Commands = []*cli.Command{{
		Name: "serve", Usage: "Run the HTTP server without opening a browser",
		Description: "Precedence: flags > AHP_CLIENT_ environment > YAML config > defaults.\nRepeatable environment values are JSON arrays. Effective options, hosts, upstream tokens\nand UI settings are saved to the private config file after successful listener setup.\nLoopback may run without authentication with same-origin protections. Public listeners\nrequire an auth token and TLS, unless --allow-insecure-listen is explicitly selected.",
		Flags:       flags, OnUsageError: usageError, DisableSliceFlagSeparator: true,
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.Args().Len() != 0 {
				return safeError("perch-client: serve accepts no positional arguments")
			}
			path := c.String("config")
			explicit := c.IsSet("config")
			if !explicit && env != nil {
				path, explicit = env("AHP_CLIENT_CONFIG")
			}
			if explicit && path == "" {
				return safeError("config: invalid configuration path")
			}
			if !explicit {
				path = "config.yaml"
			}
			path, err := filepath.Abs(path)
			if err != nil {
				return safeError("config: cannot resolve configuration path")
			}
			loadPath := path
			if !explicit {
				if _, err := os.Lstat(path); os.IsNotExist(err) {
					loadPath = ""
				}
			}
			overrides := flagOverrides(c)
			opts, err := config.Load(loadPath, env, overrides)
			if err != nil {
				return safeError(err.Error())
			} // config errors are deliberately sanitized.
			opts.ConfigPath = path
			return run(ctx, opts, errOut, out)
		},
	}}
	return cmd
}

func flagOverrides(c *cli.Command) map[string]any {
	values := map[string]any{}
	for _, key := range []string{"listen", "base-path", "state-dir", "auth-token", "auth-token-file", "tls-cert", "tls-key", "log-level", "log-format", "trace-exporter", "otel-endpoint"} {
		if c.IsSet(key) {
			values[key] = c.String(key)
		}
	}
	for _, key := range []string{"allow-insecure-upstream", "allow-insecure-listen", "allow-unauthenticated"} {
		if c.IsSet(key) {
			values[key] = c.Bool(key)
		}
	}
	for _, key := range []string{"dial-timeout", "request-timeout", "shutdown-timeout"} {
		if c.IsSet(key) {
			values[key] = c.Duration(key)
		}
	}
	for _, key := range []string{"host", "host-token-file"} {
		if c.IsSet(key) {
			values[key] = c.StringSlice(key)
		}
	}
	if c.IsSet("trace-sample-ratio") {
		values["trace-sample-ratio"] = c.Float64("trace-sample-ratio")
	}
	return values
}
