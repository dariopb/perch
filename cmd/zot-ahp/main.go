// Command zot-ahp serves zot sessions over the Agent Host Protocol.
// Arguments after -- are forwarded to bridge-managed zot continuous hosts.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/dariopb/zot-ahp/internal/ahphost"
	"github.com/dariopb/zot-ahp/internal/bridge"
	"github.com/dariopb/zot-ahp/internal/management"
	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"github.com/urfave/cli/v3"
)

var version = "0.1.0"

type settings struct {
	Host  string  `json:"host"`
	Port  int     `json:"port"`
	Token *string `json:"token"`
}

func settingsPath() (string, error) {
	if dir := os.Getenv("ZOT_AHP_DIR"); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", errors.New("ZOT_AHP_DIR must be an absolute path")
		}
		return filepath.Join(dir, "settings.json"), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "zot-ahp", "settings.json"), nil
}
func loadSettings(path string) (settings, error) {
	var s settings
	b, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(b, &s); err != nil {
			return s, fmt.Errorf("%s: %w", path, err)
		}
		return s, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return s, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return s, err
	}
	tok := hex.EncodeToString(buf)
	s = settings{Host: "127.0.0.1", Port: port, Token: &tok}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return s, err
	}
	out, _ := json.MarshalIndent(s, "", "  ")
	return s, os.WriteFile(path, append(out, '\n'), 0o600)
}

type config struct {
	host, cwd, zot, endpoint, tokenFile, tlsCA, conversation, workspace string
	serverName, agentName                                               string
	port                                                                int
	noToken, debug                                                      bool
	sequentialTools                                                     bool
	zotArgs                                                             []string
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
	return &cli.Command{
		Name: "zot-ahp", Usage: "Expose zot continuous sessions over the Agent Host Protocol", Version: version,
		UsageText: "zot-ahp [flags] [-- zot flags...]",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "server-name", Value: "zot-ahp", Usage: "Agent host name advertised in AHP serverInfo"},
			&cli.StringFlag{Name: "agent-name", Value: "zot", Usage: "Agent display name advertised to AHP clients"},
			&cli.StringFlag{Name: "host", Usage: "AHP listener interface (default from settings: 127.0.0.1)"},
			&cli.IntFlag{Name: "port", Usage: "AHP listener port (default from settings)"},
			&cli.BoolFlag{Name: "no-token", Usage: "Disable AHP connection authentication for this run"},
			&cli.StringFlag{Name: "cwd", Usage: "Working directory (for external hosts, must match their local project)"},
			&cli.StringFlag{Name: "zot", Value: "zot", Usage: "Zot executable for managed hosts and printed TUI commands"},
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
			cfg := config{serverName: cmd.String("server-name"), agentName: cmd.String("agent-name"), host: cmd.String("host"), port: cmd.Int("port"), noToken: cmd.Bool("no-token"), cwd: cmd.String("cwd"), zot: cmd.String("zot"), debug: cmd.Bool("debug"), sequentialTools: cmd.Bool("sequential-tools"), endpoint: cmd.String("endpoint"), tokenFile: cmd.String("endpoint-token-file"), tlsCA: cmd.String("endpoint-tls-ca"), conversation: cmd.String("conversation"), workspace: cmd.String("workspace"), zotArgs: zotArgs}
			if err := cfg.validate(); err != nil {
				return err
			}
			return serve(ctx, cfg)
		},
	}
}
func (c config) validate() error {
	if strings.TrimSpace(c.serverName) == "" || strings.TrimSpace(c.agentName) == "" {
		return errors.New("server-name and agent-name must not be empty or whitespace")
	}
	if c.port < 0 || c.port > 65535 {
		return errors.New("port must be between 0 and 65535")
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
	logger := log.New(os.Stderr, "zot-ahp: ", log.LstdFlags)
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
	if cfg.host != "" {
		st.Host = cfg.host
	}
	if st.Host == "" {
		st.Host = "127.0.0.1"
	}
	if cfg.port != 0 {
		st.Port = cfg.port
	}
	token := ""
	if st.Token != nil && !cfg.noToken {
		token = *st.Token
	}
	// Keep durable sessions alongside settings, including when ZOT_AHP_DIR
	// overrides the application's private directory. External hosts are untouched.
	sessionsDir := ""
	if endpoint == "" {
		sessionsDir = filepath.Join(filepath.Dir(path), "sessions")
		unlock, err := lockSessions(sessionsDir)
		if err != nil {
			return err
		}
		defer unlock() // Runs after bridge shutdown.
	}
	zopts := zotrpc.Options{Binary: cfg.zot, CWD: cwd, Args: cfg.zotArgs}
	probeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	state, models, probeErr := zotcontinuous.Probe(probeCtx, zotcontinuous.Options{Zot: zopts, Endpoint: endpoint, Token: endpointToken, TLSCA: tlsCA, Conversation: cfg.conversation})
	cancel()
	if ctx.Err() != nil {
		return nil
	}
	if probeErr != nil {
		if endpoint != "" {
			return fmt.Errorf("connect to external zot host: %w", probeErr)
		}
		logger.Printf("warning: could not query managed zot host: %v", probeErr)
	} else {
		logger.Printf("zot provider %q, model %q, %d models available", state.Provider, state.Model, len(models))
	}
	h := ahphost.New(ahphost.Options{ServerName: cfg.serverName, ServerVersion: version, DefaultDirectory: ahphost.PathToFileURI(cwd), Resources: &ahphost.LocalFiles{}, Logf: logger.Printf, Debug: cfg.debug}, nil)
	h.Do(func() { h.RootLocked().Agents = append(h.RootLocked().Agents, bridge.AgentInfo(state, models)) })
	reasoning := state.Reasoning
	if reasoning == "" {
		reasoning = "off"
	}
	b := bridge.New(h, bridge.Options{AgentName: cfg.agentName, SessionsDir: sessionsDir, AttachmentDir: filepath.Join(filepath.Dir(path), "attachments"), Zot: zopts, SequentialTools: cfg.sequentialTools, Endpoint: endpoint, EndpointToken: endpointToken, EndpointTokenFile: tokenFile, EndpointTLSCA: tlsCA, Conversation: cfg.conversation, Workspace: cfg.workspace, DefaultCWD: cwd, DefaultModel: state.Model, DefaultReasoning: reasoning, Logf: logger.Printf})
	defer b.Shutdown()
	srv := &ahphost.WebSocketServer{Host: h, Token: token}
	addr := net.JoinHostPort(st.Host, strconv.Itoa(st.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	defer ln.Close()
	httpServer := &http.Server{Handler: management.New(b, srv, token), ReadHeaderTimeout: 10 * time.Second}
	defer httpServer.Close()
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(ln) }()
	url := "ws://" + ln.Addr().String() + "/ahp-bridge"
	if token != "" {
		url += "?tkn=" + token
	}
	fmt.Fprintf(os.Stderr, "zot-ahp listening on %s\n", url)
	fmt.Fprintf(os.Stderr, "Management API: http://%s/api (same connection token; Bearer authentication recommended)\n", ln.Addr().String())
	fmt.Fprintln(os.Stderr, "In VS Code: Chat: Open Agents Window → Agents: Add Remote Agent Host... → paste the URL above.")
	if endpoint == "" {
		logger.Printf("managed mode: persistent sessions in %s; each session owns its continuous host", sessionsDir)
	} else {
		logger.Printf("external mode: attaching to %s; bridge shutdown only detaches", endpoint)
	}
	restored, err := b.RestoreSessions()
	if err != nil {
		return fmt.Errorf("restore sessions (saved data retained): %w", err)
	}
	if restored == 0 {
		// The startup probe is temporary and cannot be used as a TUI endpoint.
		var createErr error
		h.Do(func() {
			createErr = b.CreateSession(ahptypes.CreateSessionParams{Channel: ahphost.SessionURI("initial")})
		})
		if createErr != nil {
			return fmt.Errorf("create initial session: %w", createErr)
		}
		logger.Printf("initial session: open it in VS Code to share the TUI conversation; run the attachment command on this machine")
	} else {
		logger.Printf("restored %d sessions; open them in VS Code or run their printed TUI attachment commands", restored)
	}
	if token == "" && st.Host != "127.0.0.1" && st.Host != "localhost" && st.Host != "::1" {
		logger.Printf("warning: listening on %s without a token; anyone who can reach it can run zot as you", st.Host)
	}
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
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	args, zotArgs := splitArgs(os.Args)
	if err := command(zotArgs, run).Run(ctx, args); err != nil {
		fmt.Fprintln(os.Stderr, "zot-ahp:", err)
		os.Exit(1)
	}
}
