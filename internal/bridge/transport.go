package bridge

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/dariopb/zot-ahp/internal/zotcontinuous"
	"github.com/dariopb/zot-ahp/internal/zotrpc"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// agentClient separates connection ownership from subprocess ownership.
type agentClient interface {
	Hello(context.Context, string) error
	GetState(context.Context) (zotrpc.State, error)
	GetModels(context.Context) ([]zotrpc.Model, error)
	Prompt(context.Context, string, []zotrpc.Image) error
	Abort(context.Context) error
	SetModel(context.Context, string) error
	SetReasoning(context.Context, string) error
	Events() <-chan zotrpc.Event
	Done() <-chan struct{}
	Err() error
	Close()
}

func (b *Bridge) openAgent(ctx context.Context, opts zotrpc.Options, id, store, conversation string) (agentClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.opts.LegacyRPC {
		c, err := zotrpc.Start(opts)
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	workspace := b.opts.Workspace
	if workspace == "" {
		workspace = "ahp-" + id
	}
	if conversation == "" {
		conversation = b.opts.Conversation
	}
	if store != "" {
		if err := privateDir(store); err != nil {
			return nil, err
		}
	}
	c, err := zotcontinuous.Open(ctx, zotcontinuous.Options{Zot: opts, Endpoint: b.opts.Endpoint, Token: b.opts.EndpointToken, TLSCA: b.opts.EndpointTLSCA, Conversation: conversation, Workspace: workspace, Store: store})
	if err != nil {
		return nil, err
	}
	return c, nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
func (b *Bridge) attachCommand(cwd, endpoint, conversation string) string {
	bin := b.opts.Zot.Binary
	if bin == "" {
		bin = "zot"
	}
	cmd := shellQuote(bin) + " --continuous " + shellQuote(endpoint) + " --continuous-conversation " + shellQuote(conversation) + " --cwd " + shellQuote(cwd)
	if b.opts.EndpointTokenFile != "" {
		cmd += " --continuous-token-file " + shellQuote(b.opts.EndpointTokenFile)
	}
	if b.opts.EndpointTLSCA != "" {
		cmd += " --continuous-tls-ca " + shellQuote(b.opts.EndpointTLSCA)
	}
	return cmd
}

// Replay a bounded host history page through the same AHP reducers as live
// output, without starting prompts or rescanning for every historical turn.
func (b *Bridge) loadHistoryLocked(s *session, c *zotcontinuous.Client) {
	if c.Initial().More {
		b.logf("session %s: showing the newest 1000 continuous history entries", s.uri)
	}
	for _, ev := range c.History() {
		switch ev.Type {
		case "user_message":
			if s.mapper == nil {
				b.remoteTurnLocked(s, ev.Message)
			}
		case "done":
			if s.mapper != nil {
				for _, a := range s.mapper.finish() {
					b.host.DispatchLocked(s.chat, a)
				}
				s.mapper = nil
			}
		case "history_reset":
			// Historical resets are filtered by the client's history projection.
		default:
			if s.mapper != nil {
				for _, a := range s.mapper.handle(ev) {
					b.host.DispatchLocked(s.chat, a)
				}
			}
		}
	}
	b.publishLocked(s)
}
func (b *Bridge) remoteTurnLocked(s *session, text string) {
	if s.mapper != nil || s.draining {
		return
	}
	id := fmt.Sprintf("remote-%d-%d", time.Now().UnixMilli(), b.turnSeq.Add(1))
	msg := ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}
	b.host.DispatchLocked(s.chat, act(&ahptypes.ChatTurnStartedAction{TurnId: id, StartedAt: now(), Message: msg}))
	s.mapper = newTurnMapper(id, time.Now(), s.cwd, s.model)
	b.autoTitleLocked(s, text)
	b.publishLocked(s)
}
