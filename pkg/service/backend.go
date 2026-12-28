// Package service is the application boundary, usable independently of HTTP.
package service

import (
	"context"
	"encoding/json"
	"github.com/dariopb/perch/pkg/model"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"go.opentelemetry.io/otel/trace"
	"log/slog"
	"time"
)

// Update is emitted after state commits. State is immutable serialized state,
// not a reference to a reducer's mutable object. Kind is connection, root,
// catalog, session, chat, action, or invalidated. Never includes endpoint/token.
type Update struct {
	Kind       string
	HostID     string
	URI        string
	Status     string
	ErrorCode  string
	Protocol   string
	Generation uint64
	ClientID   string
	Revision   uint64
	State      json.RawMessage
	Snapshot   bool // Authoritative replacement, not newly occurring activity.
	Envelope   *ahptypes.ActionEnvelope
}
type DispatchResult struct {
	Generation uint64
	ClientID   string
	ClientSeq  int64
}

// Backend owns host connection lifetimes and authoritative protocol state.
// Connect receives a service-lifetime context, not a request context.
type Backend interface {
	Connect(context.Context, model.Host, string, func(Update)) error
	Disconnect(context.Context, string) error
	Shutdown(context.Context) error
	Root(context.Context, string) (*ahptypes.RootState, error)
	Sessions(context.Context, string) ([]ahptypes.SessionSummary, error)
	Session(context.Context, string, string) (*ahptypes.SessionState, error)
	Chat(context.Context, string, string) (*ahptypes.ChatState, error)
	Request(context.Context, string, string, any, any) error
	Dispatch(context.Context, string, string, ahptypes.StateAction) (DispatchResult, error)
}

// InferenceBackend optionally provides the bridge's authenticated management
// API. Discovery must be read-only; configuration must not send model turns.
type InferenceBackend interface {
	InferenceSupported(context.Context, string, string) (bool, error)
	ConfigureInference(context.Context, string, string, model.InferenceConfig) error
}

type SecretStore interface {
	Get(context.Context, string) (string, error)
	Set(context.Context, string, string) error
	Delete(context.Context, string) error
}
type Registry interface {
	List(context.Context) ([]model.Host, error)
	Put(context.Context, model.Host) error
	Delete(context.Context, string) error
}

// AtomicHostStore is optionally implemented by Registry for combined durable
// host+credential transactions. Registry and Secrets must be adapters of the
// same store when this interface is used. The store owns the entire transaction:
// SaveHost replaces the complete host and credential (empty means clear), and
// RemoveHost removes both. On error neither may change. The service serializes
// host mutations and calls these methods instead of Registry.Put/Delete and
// Secrets.Set/Delete, publishing local state only after a successful commit.
// Secrets.Get is still used to read credentials. Stores without this interface
// retain the separate-write, best-effort rollback behavior.
type AtomicHostStore interface {
	SaveHost(context.Context, model.Host, string) error
	RemoveHost(context.Context, string) error
}

type Options struct {
	Backend               Backend
	Registry              Registry
	Secrets               SecretStore
	Logger                *slog.Logger
	TracerProvider        trace.TracerProvider
	AllowInsecureUpstream bool
	RequestTimeout        time.Duration
	OperationTimeout      time.Duration
	MaxHosts              int
}
