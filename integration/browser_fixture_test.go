package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/dariopb/perch/pkg/model"
	"github.com/dariopb/perch/pkg/service"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

const (
	browserSessionURI = "ahp-session:/browser-fixture"
	browserChatURI    = "ahp-chat:/browser-fixture"
	browserTitle      = "Browser fixture session"
	browserQuestion   = "Immutable fixture question"
	browserAnswer     = "Immutable fixture answer"
	browserDraft      = "PRIVATE browser draft: never transmit this"
)

// fixtureModelState is constructed once from official SDK types. Every read and
// callback gets a detached copy; reconnect changes generations, never turns.
type fixtureModelState struct {
	Root    *ahptypes.RootState
	Catalog []ahptypes.SessionSummary
	Session *ahptypes.SessionState
	Chat    *ahptypes.ChatState
}

func browserModelState() fixtureModelState {
	chatURI := ahptypes.URI(browserChatURI)
	return fixtureModelState{
		Root:    &ahptypes.RootState{Agents: []ahptypes.AgentInfo{{Provider: "fixture", DisplayName: "Browser fixture"}}},
		Catalog: []ahptypes.SessionSummary{{Resource: browserSessionURI, Title: browserTitle, Status: ahptypes.SessionStatusIdle}},
		Session: &ahptypes.SessionState{Title: browserTitle, Lifecycle: ahptypes.SessionLifecycleReady, Status: ahptypes.SessionStatusIdle, Chats: []ahptypes.ChatSummary{{Resource: chatURI, Title: "Fixture chat"}}, DefaultChat: &chatURI},
		Chat: &ahptypes.ChatState{Resource: chatURI, Title: "Fixture chat", Status: ahptypes.SessionStatusIdle, Turns: []ahptypes.Turn{{
			Id: "fixture-complete-turn", State: ahptypes.TurnStateComplete,
			Message:       ahptypes.Message{Text: browserQuestion, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}},
			ResponseParts: []ahptypes.ResponsePart{{Value: &ahptypes.MarkdownResponsePart{Kind: ahptypes.ResponsePartKindMarkdown, Id: "fixture-markdown", Content: browserAnswer}}},
		}}},
	}
}

func browserClone[T any](value T) T {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	var copy T
	if err := json.Unmarshal(raw, &copy); err != nil {
		panic(err)
	}
	return copy
}

// This backend has no transport, socket, or external connection code. Unexpected
// RPCs fail and are retained for assertion even if the UI handles their error.
type browserBackend struct {
	mu                                                      sync.Mutex
	state                                                   fixtureModelState
	workers                                                 map[string]*ahptypes.ChatState
	generation                                              uint64
	connects, disconnects, roots, catalogs, sessions, chats int
	unexpected                                              []string
}

var _ service.Backend = (*browserBackend)(nil)

func (b *browserBackend) reject(message string) error {
	b.mu.Lock()
	b.unexpected = append(b.unexpected, message)
	b.mu.Unlock()
	return fmt.Errorf("browser fixture: unexpected %s", message)
}

func (b *browserBackend) Connect(ctx context.Context, h model.Host, token string, cb func(service.Update)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.ID != "webtest" || h.Endpoint != "ws://example.invalid/ahp" || token != "" {
		return b.reject("host configuration")
	}
	b.mu.Lock()
	b.generation++
	generation := b.generation
	b.connects++
	state := browserClone(b.state)
	b.mu.Unlock()
	cb(service.Update{Kind: "connection", HostID: h.ID, Generation: generation, Revision: 1, Status: "connected", Protocol: "1.1.0"})
	// Like a newly connected backend, advertise root/catalog only. Session and
	// chat snapshots must be recovered through the browser's selected GETs,
	// not pushed here in a way that could hide missing UI resubscription.
	for _, item := range []struct {
		kind, uri string
		state     any
	}{
		{"root", "", state.Root}, {"catalog", "", state.Catalog},
	} {
		raw, err := json.Marshal(item.state)
		if err != nil {
			return err
		}
		cb(service.Update{Kind: item.kind, HostID: h.ID, URI: item.uri, Generation: generation, Revision: 1, State: raw})
	}
	return nil
}
func (b *browserBackend) Disconnect(_ context.Context, id string) error {
	if id != "webtest" {
		return b.reject("disconnect host")
	}
	b.mu.Lock()
	b.disconnects++
	b.mu.Unlock()
	return nil
}
func (b *browserBackend) Shutdown(context.Context) error { return nil }
func (b *browserBackend) Root(_ context.Context, id string) (*ahptypes.RootState, error) {
	if id != "webtest" {
		return nil, b.reject("root host")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.roots++
	return browserClone(b.state.Root), nil
}
func (b *browserBackend) Sessions(_ context.Context, id string) ([]ahptypes.SessionSummary, error) {
	if id != "webtest" {
		return nil, b.reject("catalog host")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.catalogs++
	return browserClone(b.state.Catalog), nil
}
func (b *browserBackend) Session(_ context.Context, id, uri string) (*ahptypes.SessionState, error) {
	if id != "webtest" || uri != browserSessionURI {
		return nil, b.reject("session resource")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sessions++
	return browserClone(b.state.Session), nil
}
func (b *browserBackend) Chat(_ context.Context, id, uri string) (*ahptypes.ChatState, error) {
	if id != "webtest" || uri != browserChatURI && b.workers[uri] == nil {
		return nil, b.reject("chat resource")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.chats++
	if worker := b.workers[uri]; worker != nil {
		return browserClone(worker), nil
	}
	return browserClone(b.state.Chat), nil
}
func (b *browserBackend) Request(_ context.Context, _, method string, _, _ any) error {
	return b.reject("Request " + method)
}
func (b *browserBackend) Dispatch(_ context.Context, _, uri string, _ ahptypes.StateAction) (service.DispatchResult, error) {
	return service.DispatchResult{}, b.reject("Dispatch " + uri)
}
