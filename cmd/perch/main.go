// Command perch serves zot and Copilot sessions over the Agent Host Protocol.
// Arguments after -- are forwarded to bridge-managed zot continuous hosts.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dariopb/perch/internal/acpagent"
	"github.com/dariopb/perch/internal/agentrouter"
	"github.com/dariopb/perch/internal/ahphost"
	"github.com/dariopb/perch/internal/bridge"
	"github.com/dariopb/perch/internal/clienttools"
	"github.com/dariopb/perch/internal/copilotacp"
	"github.com/dariopb/perch/internal/copilotbridge"
	"github.com/dariopb/perch/internal/management"
	"github.com/dariopb/perch/internal/webhead"
	"github.com/dariopb/perch/internal/zotcontinuous"
	"github.com/dariopb/perch/internal/zotrpc"
	clientconfig "github.com/dariopb/perch/pkg/config"
	"github.com/dariopb/perch/pkg/observability"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/urfave/cli/v3"
)

var version = "0.1.0"

const ahpPath = "/ahp-bridge"

type settings struct {
	Listen string  `json:"listen"`
	Token  *string `json:"token"`
}

func settingsPath() (string, error) {
	for _, key := range []string{"PERCH_DIR", "ZOT_AHP_DIR"} {
		if dir := os.Getenv(key); dir != "" {
			if !filepath.IsAbs(dir) {
				return "", fmt.Errorf("%s must be an absolute path", key)
			}
			return filepath.Join(dir, "settings.json"), nil
		}
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return existingSettingsPath(dir)
}

func existingSettingsPath(dir string) (string, error) {
	current := filepath.Join(dir, "perch", "settings.json")
	if _, err := os.Stat(current); !errors.Is(err, os.ErrNotExist) {
		return current, err
	}
	legacy := filepath.Join(dir, "zot-ahp", "settings.json")
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		return legacy, err
	}
	return current, nil
}
func loadSettings(path string) (settings, error) {
	var s settings
	b, err := os.ReadFile(path)
	if err == nil {
		var saved struct {
			settings
			Host string `json:"host"`
			Port int    `json:"port"`
		}
		if err := json.Unmarshal(b, &saved); err != nil {
			return s, fmt.Errorf("%s: %w", path, err)
		}
		// Preserve the address and token of existing installations.
		if saved.Listen == "" {
			if saved.Host == "" {
				saved.Host = "127.0.0.1"
			}
			saved.Listen = net.JoinHostPort(saved.Host, strconv.Itoa(saved.Port))
		}
		return saved.settings, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return s, err
	}
	addr := ln.Addr().String()
	ln.Close()
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return s, err
	}
	tok := hex.EncodeToString(buf)
	s = settings{Listen: addr, Token: &tok}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return s, err
	}
	out, _ := json.MarshalIndent(s, "", "  ")
	return s, os.WriteFile(path, append(out, '\n'), 0o600)
}

type config struct {
	cwd, zot, endpoint, tokenFile, tlsCA, conversation, workspace string
	serverName, agentName                                         string
	noToken, debug                                                bool
	sequentialTools                                               bool
	zotArgs                                                       []string
	agents, copilotArgs                                           []string
	copilot, defaultAgent                                         string
	listen, logLevel, logFormat                                   string
	structuredStartup                                             bool
	ahpTokenFile                                                  string
	web                                                           webhead.Options
}

// Split only at the explicit separator; positional bridge arguments are errors.
func splitArgs(args []string) ([]string, []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}
func command(zotArgs []string, serve func(context.Context, config) error) *cli.Command {
	defaults := clientconfig.Defaults()
	return &cli.Command{
		Name: "perch", Usage: "Expose zot continuous and Copilot ACP sessions over the Agent Host Protocol", Version: version,
		DisableSliceFlagSeparator: true,
		UsageText:                 "perch [flags] [-- zot flags...] | perch acp [flags]",
		Commands:                  []*cli.Command{acpagent.Command(version)},
		OnUsageError: func(context.Context, *cli.Command, error, bool) error {
			return errors.New("invalid arguments; see --help")
		},
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "server-name", Value: "perch", Usage: "Agent host name advertised in AHP serverInfo"},
			&cli.StringFlag{Name: "agent-name", Value: "zot", Usage: "Agent display name advertised to AHP clients"},
			&cli.StringFlag{Name: "listen", Usage: "HTTP/AHP listener address (defaults to the saved address)"},
			&cli.BoolFlag{Name: "no-token", Usage: "Disable AHP connection authentication for this run"},
			&cli.StringFlag{Name: "ahp-token-file", Usage: "Use a private token file instead of the saved AHP token"},
			&cli.BoolFlag{Name: "web-ui", Usage: "Enable the authenticated browser UI and REST API at /ui"},
			&cli.StringFlag{Name: "auth-token-file", Usage: "Private file containing the browser login token"},
			&cli.StringFlag{Name: "auth-token", Usage: "Browser login token (not saved; prefer a file on shared machines)"},
			&cli.BoolFlag{Name: "allow-insecure-listen", Usage: "Allow a non-loopback plaintext web UI listener on a trusted network"},
			&cli.BoolFlag{Name: "allow-insecure-upstream", Usage: "Allow the web UI to dial a non-loopback plaintext AHP address"},
			&cli.StringFlag{Name: "log-level", Value: defaults.LogLevel, Usage: "Web UI logging level: debug, info, warn, or error"},
			&cli.StringFlag{Name: "log-format", Value: defaults.LogFormat, Usage: "Web UI logging format: json or text"},
			&cli.StringFlag{Name: "cwd", Usage: "Working directory (for external hosts, must match their local project)"},
			&cli.StringFlag{Name: "zot", Value: "zot", Usage: "Zot executable for managed hosts and printed TUI commands"},
			&cli.StringSliceFlag{Name: "agents", Value: []string{"zot"}, Usage: "Enabled agents: zot,copilot (comma-separated)"},
			&cli.StringFlag{Name: "default-agent", Usage: "Default agent for new sessions (zot when enabled, otherwise the first enabled agent)"},
			&cli.StringFlag{Name: "copilot", Value: "copilot", Usage: "Copilot CLI executable for managed ACP sessions"},
			&cli.StringSliceFlag{Name: "copilot-arg", Usage: "One Copilot CLI argument; repeat as needed (e.g. --copilot-arg=--model=gpt-5.3-codex)"},
			&cli.BoolFlag{Name: "debug", Usage: "Log AHP messages and actions (may contain sensitive data)"},
			&cli.BoolFlag{Name: "sequential-tools", Usage: "Run managed tool rounds sequentially instead of the parallel default (all tools, including subagents)"},
			&cli.StringFlag{Name: "endpoint", Usage: "Attach to an existing continuous Unix socket or host:port; never stop its host"},
			&cli.StringFlag{Name: "endpoint-token-file", Usage: "Private file containing the external host token (one token, not the server role map)"},
			&cli.StringFlag{Name: "endpoint-tls-ca", Usage: "CA bundle for TLS 1.3 to an external TCP host"},
			&cli.StringFlag{Name: "conversation", Usage: "Existing external conversation ID; otherwise open a workspace root"},
			&cli.StringFlag{Name: "workspace", Usage: "External workspace root to open (default: ahp-<session-id>)"},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.Args().Len() != 0 {
				return errors.New("unexpected positional arguments; put zot flags after --")
			}
			cfg := config{serverName: cmd.String("server-name"), agentName: cmd.String("agent-name"), noToken: cmd.Bool("no-token"), cwd: cmd.String("cwd"), zot: cmd.String("zot"), debug: cmd.Bool("debug"), sequentialTools: cmd.Bool("sequential-tools"), endpoint: cmd.String("endpoint"), tokenFile: cmd.String("endpoint-token-file"), tlsCA: cmd.String("endpoint-tls-ca"), conversation: cmd.String("conversation"), workspace: cmd.String("workspace"), zotArgs: zotArgs}
			cfg.copilotArgs = cmd.StringSlice("copilot-arg")
			for _, value := range cmd.StringSlice("agents") {
				cfg.agents = append(cfg.agents, strings.Split(value, ",")...)
			}
			cfg.copilot, cfg.defaultAgent = cmd.String("copilot"), cmd.String("default-agent")
			cfg.ahpTokenFile = cmd.String("ahp-token-file")
			if cfg.noToken && cfg.ahpTokenFile != "" {
				return errors.New("--no-token and --ahp-token-file are mutually exclusive")
			}
			cfg.listen, cfg.logLevel, cfg.logFormat = cmd.String("listen"), cmd.String("log-level"), cmd.String("log-format")
			cfg.structuredStartup = cmd.IsSet("log-format") && cfg.logFormat == "json"
			if cmd.IsSet("listen") && cfg.listen == "" {
				return errors.New("--listen requires an address")
			}
			cfg.web = webhead.Options{
				Enabled: cmd.Bool("web-ui"), AuthToken: cmd.String("auth-token"), AuthTokenFile: cmd.String("auth-token-file"),
				AllowInsecureListen: cmd.Bool("allow-insecure-listen"), AllowInsecureUpstream: cmd.Bool("allow-insecure-upstream"),
			}
			if cmd.IsSet("auth-token") && cfg.web.AuthToken == "" {
				return errors.New("--auth-token must not be empty")
			}
			if err := cfg.validate(); err != nil {
				return err
			}
			return serve(ctx, cfg)
		},
	}
}
func (c config) hasAgent(provider string) bool {
	if len(c.agents) == 0 {
		return provider == "zot"
	}
	for _, p := range c.agents {
		if p == provider {
			return true
		}
	}
	return false
}
func (c config) defaultProvider() string {
	if c.defaultAgent != "" {
		return c.defaultAgent
	}
	if c.hasAgent("zot") {
		return "zot"
	}
	return c.agents[0]
}
func (c config) validate() error {
	if err := c.web.Validate(c.noToken); err != nil {
		return err
	}
	if c.listen != "" {
		if _, _, err := clientconfig.ParseListen(c.listen); err != nil {
			return err
		}
	}
	if err := clientconfig.ValidateLogging(c.logLevel, c.logFormat); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, p := range c.agents {
		if (p != "zot" && p != "copilot") || seen[p] {
			return fmt.Errorf("invalid or repeated agent: %s", p)
		}
		seen[p] = true
	}
	if !c.hasAgent(c.defaultProvider()) {
		return errors.New("default-agent must be enabled by --agents")
	}
	if !c.hasAgent("zot") && (c.endpoint != "" || c.sequentialTools || len(c.zotArgs) != 0) {
		return errors.New("zot endpoint, scheduling and forwarded arguments require the zot agent")
	}
	if len(c.copilotArgs) > 0 && !c.hasAgent("copilot") {
		return errors.New("copilot arguments require --agents copilot or --agents zot,copilot")
	}
	if err := copilotacp.ValidateArgs(c.copilotArgs); err != nil {
		return err
	}
	if strings.TrimSpace(c.serverName) == "" || strings.TrimSpace(c.agentName) == "" {
		return errors.New("server-name and agent-name must not be empty or whitespace")
	}
	if c.endpoint == "" && (c.tokenFile != "" || c.tlsCA != "" || c.conversation != "" || c.workspace != "") {
		return errors.New("endpoint credentials and conversation/workspace selectors require --endpoint")
	}
	if c.conversation != "" && c.workspace != "" {
		return errors.New("--conversation and --workspace are mutually exclusive")
	}
	if c.endpoint != "" && c.sequentialTools {
		return errors.New("--sequential-tools configures managed sessions only; an external host retains its scheduling policy")
	}
	if c.endpoint != "" && len(c.zotArgs) != 0 {
		return errors.New("zot flags after -- configure managed hosts only; an external host is configured separately")
	}
	// Store, listener and lifetime flags belong to the bridge, not forwarded zot.
	for _, arg := range c.zotArgs {
		name := strings.SplitN(arg, "=", 2)[0]
		switch name {
		case "--store", "--socket", "--listen", "--web", "--token-file", "--backend", "--continuous", "--cwd", "--session", "--continue", "--resume":
			return fmt.Errorf("%s is owned by the bridge or incompatible with continuous mode", name)
		}
	}
	return nil
}
func readEndpointToken(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("endpoint token file must be a private regular file (mode 0600)")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(data))
	if len(fields) != 1 {
		return "", errors.New("endpoint token file must contain exactly one token, not a token/role map")
	}
	return fields[0], nil
}

func run(ctx context.Context, cfg config) error {
	return runWithOutput(ctx, cfg, os.Stderr)
}

func runWithOutput(ctx context.Context, cfg config, stderr io.Writer) error {
	logger := log.New(stderr, "perch: ", log.LstdFlags)
	cwd := cfg.cwd
	if cwd == "" {
		var err error
		cwd, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return err
	}
	endpoint := cfg.endpoint
	if endpoint != "" && !strings.Contains(endpoint, ":") {
		endpoint, err = filepath.Abs(endpoint)
		if err != nil {
			return err
		}
	}
	tokenFile, tlsCA := cfg.tokenFile, cfg.tlsCA
	if tokenFile != "" {
		tokenFile, err = filepath.Abs(tokenFile)
		if err != nil {
			return err
		}
	}
	if tlsCA != "" {
		tlsCA, err = filepath.Abs(tlsCA)
		if err != nil {
			return err
		}
	}
	endpointToken, err := readEndpointToken(tokenFile)
	if err != nil {
		return err
	}
	path, err := settingsPath()
	if err != nil {
		return err
	}
	st, err := loadSettings(path)
	if err != nil {
		return err
	}
	addr := st.Listen
	if cfg.listen != "" {
		addr = cfg.listen
	}
	token := ""
	if st.Token != nil && !cfg.noToken {
		token = *st.Token
	}
	if cfg.ahpTokenFile != "" {
		token, err = clientconfig.ReadTokenFile(cfg.ahpTokenFile)
		if err != nil {
			return err
		}
	}
	var browserToken string
	if cfg.web.Enabled {
		if err := cfg.web.ValidateListen(addr); err != nil {
			return err
		}
		browserToken, err = cfg.web.ReadToken(token)
		if err != nil {
			return err
		}
		cfg.web.Logger = observability.NewLogger(stderr, cfg.logLevel, cfg.logFormat)
	}
	// Keep durable sessions alongside settings, including when PERCH_DIR
	// overrides the application's private directory. External hosts are untouched.
	sessionsDir := ""
	if endpoint == "" || cfg.hasAgent("copilot") {
		sessionsDir = filepath.Join(filepath.Dir(path), "sessions")
		unlock, err := lockSessions(sessionsDir)
		if err != nil {
			return err
		}
		defer unlock() // Runs after bridge shutdown.
	}
	zopts := zotrpc.Options{Binary: cfg.zot, CWD: cwd, Args: cfg.zotArgs}
	var state zotrpc.State
	var models []zotrpc.Model
	var probeErr error
	if cfg.hasAgent("zot") {
		probeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		state, models, probeErr = zotcontinuous.Probe(probeCtx, zotcontinuous.Options{Zot: zopts, Endpoint: endpoint, Token: endpointToken, TLSCA: tlsCA, Conversation: cfg.conversation})
		cancel()
	}
	if ctx.Err() != nil {
		return nil
	}
	if probeErr != nil {
		if endpoint != "" {
			return fmt.Errorf("connect to external zot host: %w", probeErr)
		}
		logger.Printf("warning: could not query managed zot host: %v", probeErr)
	} else if cfg.hasAgent("zot") {
		logger.Printf("zot provider %q, model %q, %d models available", state.Provider, state.Model, len(models))
	}
	h := ahphost.New(ahphost.Options{ServerName: cfg.serverName, ServerVersion: version, DefaultDirectory: ahphost.PathToFileURI(cwd), Resources: &ahphost.LocalFiles{}, Logf: logger.Printf, Debug: cfg.debug}, nil)
	h.Do(func() {
		if cfg.hasAgent("zot") {
			h.RootLocked().Agents = append(h.RootLocked().Agents, bridge.AgentInfo(state, models))
		}
		if cfg.hasAgent("copilot") {
			h.RootLocked().Agents = append(h.RootLocked().Agents, copilotbridge.AgentInfo())
		}
	})
	reasoning := state.Reasoning
	if reasoning == "" {
		reasoning = "off"
	}
	backends := map[string]agentrouter.Backend{}
	if cfg.hasAgent("zot") {
		backends["zot"] = bridge.New(h, bridge.Options{AgentName: cfg.agentName, SessionsDir: sessionsDir, AttachmentDir: filepath.Join(filepath.Dir(path), "attachments"), Zot: zopts, SequentialTools: cfg.sequentialTools, Endpoint: endpoint, EndpointToken: endpointToken, EndpointTokenFile: tokenFile, EndpointTLSCA: tlsCA, Conversation: cfg.conversation, Workspace: cfg.workspace, DefaultCWD: cwd, DefaultModel: state.Model, DefaultReasoning: reasoning, Logf: logger.Printf})
	}
	var copilotBackend *copilotbridge.Bridge
	if cfg.hasAgent("copilot") {
		copilotBackend = copilotbridge.New(h, copilotbridge.Options{ACP: copilotacp.Options{Binary: cfg.copilot, Args: cfg.copilotArgs}, DefaultCWD: cwd, SessionsDir: filepath.Join(sessionsDir, "copilot"), Logf: logger.Printf})
		backends["copilot"] = copilotBackend
	}
	b := agentrouter.New(h, backends, cfg.defaultProvider())
	defer b.Shutdown()
	srv := &ahphost.WebSocketServer{Host: h, Token: token}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	defer ln.Close()
	handler := management.New(b, srv, token)
	var ui webhead.Head
	if cfg.web.Enabled {
		ui, err = webhead.New(ln.Addr(), token, browserToken, cfg.web)
		if err != nil {
			return err
		}
		handler = webhead.Mount(handler, ui)
	}
	httpServer := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	defer httpServer.Close()
	if ui != nil {
		defer func() {
			if err := ui.Close(); err != nil {
				cfg.web.Logger.Warn("web UI shutdown failed")
			}
		}()
	}
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(ln) }()
	url := "ws://" + ln.Addr().String() + ahpPath
	if token != "" && cfg.ahpTokenFile == "" {
		url += "?tkn=" + token
	}
	fmt.Fprintf(stderr, "perch listening on %s\n", url)
	fmt.Fprintf(stderr, "Management API: http://%s/api (same connection token; Bearer authentication recommended)\n", ln.Addr().String())
	if cfg.ahpTokenFile == "" {
		fmt.Fprintln(stderr, "In VS Code: Chat: Open Agents Window -> Agents: Add Remote Agent Host... -> paste the URL above.")
	}
	if endpoint == "" {
		logger.Printf("managed mode: persistent sessions in %s; managed sessions own their agent processes", sessionsDir)
	} else {
		logger.Printf("external mode: attaching to %s; bridge shutdown only detaches", endpoint)
	}
	restored, err := b.RestoreSessions()
	if err != nil {
		return fmt.Errorf("restore sessions (saved data retained): %w", err)
	}
	if restored == 0 && cfg.defaultProvider() == "zot" {
		// The startup probe is temporary and cannot be used as a TUI endpoint.
		var createErr error
		h.Do(func() {
			createErr = b.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI("initial")})
		})
		if createErr != nil {
			return fmt.Errorf("create initial session: %w", createErr)
		}
		logger.Printf("initial session: open it in VS Code to share the TUI conversation; run the attachment command on this machine")
	} else if restored > 0 {
		if cfg.hasAgent("zot") {
			logger.Printf("restored %d sessions; open them in VS Code or run their printed zot TUI attachment commands", restored)
		} else {
			logger.Printf("restored %d sessions; open them in the AHP client", restored)
		}
	}
	// ACP advertises its models after session/new, not initialize. Keep one
	// normal persistent Copilot session available when enabling the backend.
	if copilotBackend != nil {
		var createErr error
		h.Do(func() {
			for _, s := range b.ListSessions() {
				if s.Provider == "copilot" {
					return
				}
			}
			id := "copilot-initial"
			for n := 2; h.SessionLocked(ahphost.SessionURI(id)) != nil || copilotBackend.HasSavedSessionLocked(id); n++ {
				id = fmt.Sprintf("copilot-initial-%d", n)
			}
			provider := "copilot"
			createErr = b.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI(id), Provider: &provider})
		})
		if createErr != nil {
			return fmt.Errorf("create Copilot startup session: %w", createErr)
		}
		if restored == 0 && cfg.defaultProvider() == "copilot" {
			logger.Printf("initial session: open it in the AHP client (Copilot ACP; no live native TUI attachment)")
		}
	}
	if ui != nil {
		ui.Start(ctx)
		fmt.Fprintf(stderr, "Web UI: %s (use the browser login token)\n", ui.URL())
	}
	if token == "" && !ln.Addr().(*net.TCPAddr).IP.IsLoopback() {
		logger.Printf("warning: listening on %s without a token; anyone who can reach it can run enabled agents as you", ln.Addr())
	}
	logReady(ctx, stderr, cfg, ln.Addr().String())
	select {
	case <-ctx.Done():
	case err := <-serveErrors:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve HTTP: %w", err)
		}
	}
	logger.Printf("shutting down")
	return nil
}
func main() {
	if len(os.Args) == 4 && os.Args[1] == "--internal-client-tools" {
		if err := clienttools.Run(context.Background(), os.Args[2], os.Args[3], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	args, zotArgs := splitArgs(os.Args)
	if err := command(zotArgs, run).Run(ctx, args); err != nil {
		fmt.Fprintln(os.Stderr, "perch:", err)
		os.Exit(1)
	}
}
