package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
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
	var parallelTools *bool
	if b.opts.Endpoint == "" {
		value := !b.opts.SequentialTools
		parallelTools = &value
	}
	messageDir := b.messageDirectory(id, store)
	if b.opts.AttachmentDir != "" {
		if err := privateDir(b.opts.AttachmentDir); err != nil {
			return nil, err
		}
	}

	c, err := zotcontinuous.Open(ctx, zotcontinuous.Options{Zot: opts, Endpoint: b.opts.Endpoint, Token: b.opts.EndpointToken, TLSCA: b.opts.EndpointTLSCA, Conversation: conversation, Workspace: workspace, Store: store, ParallelTools: parallelTools, MessageStoreDir: messageDir})
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (b *Bridge) messageDirectory(id, store string) string {
	if b.opts.AttachmentDir == "" {
		return ""
	}
	scope := store
	if validStorageID(filepath.Base(store)) {
		scope = "managed-store:" + filepath.Base(store)
	}
	// External sockets may rotate; conversation/submission/request identities,
	// not the current endpoint path, bind their metadata within this profile.
	if b.opts.Endpoint != "" {
		scope = "external-conversations"
	}
	if scope == "" {
		scope = "managed:" + id
	}
	sum := sha256.Sum256([]byte(scope))
	return filepath.Join(b.opts.AttachmentDir, hex.EncodeToString(sum[:]))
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
		b.logf("session %s: showing a recent complete-turn history window; older history is available through fetchTurns", s.uri)
	}
	for _, ev := range c.History() {
		switch ev.Type {
		case "user_message":
			if s.mapper == nil {
				b.remoteMessageEventLocked(s, ev)
			}
		case "done":
			if s.mapper != nil {
				for _, a := range s.mapper.finish() {
					b.host.DispatchLocked(s.chat, a)
				}
				s.mapper = nil
			}
		case "accounting":
			b.onEventLocked(s, ev)
		case "history_reset":
			// Historical resets are filtered by the client's history projection.
		default:
			if s.mapper != nil {
				for _, a := range s.mapper.handle(ev) {
					b.host.DispatchLocked(s.chat, a)
				}
				if ev.Type == "usage" {
					b.captureContextUsageLocked(s)
				}
			}
		}
	}
	initial := c.Initial()
	b.publishModelStateLocked(s)
	b.setHistoryWindowLocked(s, b.host.ChatLocked(s.chat), initial.Conversation.ID, initial.HistoryBefore, initial.HistoryFloor, initial.More)
	b.publishLocked(s)
}
func (b *Bridge) remoteTurnLocked(s *session, text string) {
	b.remoteMessageEventLocked(s, zotrpc.Event{Type: "user_message", Message: text})
}
func (b *Bridge) remoteMessageEventLocked(s *session, ev zotrpc.Event) {
	if s.mapper != nil || s.draining {
		return
	}
	msg, err := messageFromEvent(ev)
	if err != nil || b.registerMessageResourcesLocked(ev) != nil {
		b.logf("session %s: structured message recovery failed", s.uri)
		return
	}
	id := ev.MessageTurnID
	if id == "" && ev.ID != "" {
		sum := sha256.Sum256([]byte(ev.MessageConversationID + "\x00" + ev.ID))
		id = "remote-" + hex.EncodeToString(sum[:])
	}
	if id == "" {
		id = fmt.Sprintf("remote-%d-%d", time.Now().UnixMilli(), b.turnSeq.Add(1))
	}
	chat := b.host.ChatLocked(s.chat)
	for _, turn := range chat.Turns {
		if turn.Id == id {
			return
		}
	}
	b.host.DispatchLocked(s.chat, act(&ahptypes.ChatTurnStartedAction{TurnId: id, StartedAt: now(), Message: msg}))
	s.mapper = newTurnMapper(id, time.Now(), s.cwd, s.model)
	b.setContextWindowLocked(s)
	b.autoTitleLocked(s, msg.Text)
	b.publishLocked(s)
}
