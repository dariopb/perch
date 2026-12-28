// Package model defines the browser-facing API and host-scoped identities.
package model

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }
func Err(code, message string) error {
	return &Error{Code: code, Message: message}
}
func ErrorCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return "internal"
}
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("model: secure random source unavailable")
	}
	return hex.EncodeToString(b[:])
}

var hostPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func ValidHostID(id string) bool { return hostPattern.MatchString(id) }
func Handle(uri string) string   { return base64.RawURLEncoding.EncodeToString([]byte(uri)) }
func URI(handle, kind string) (string, error) {
	if len(handle) > 5462 {
		return "", Err("invalid_request", "Invalid resource handle")
	}
	b, err := base64.RawURLEncoding.DecodeString(handle)
	prefix := kind + ":/"
	if err != nil || len(b) > 4096 || !utf8.Valid(b) || !strings.HasPrefix(string(b), prefix) || len(b) <= len(prefix) || strings.ContainsAny(string(b), "\x00\r\n") || Handle(string(b)) != handle {
		return "", Err("invalid_request", "Invalid resource handle")
	}
	return string(b), nil
}

// Settings contains shared UI preferences, never drafts, tokens or history.
type Settings struct {
	Theme string `json:"theme" yaml:"theme"`
}

type Host struct {
	ID            string `json:"id"`
	Label         string `json:"label"`
	Endpoint      string `json:"endpoint"`
	HasCredential bool   `json:"hasCredential"`
	Enabled       bool   `json:"enabled"`
	Status        string `json:"status"`
	Generation    uint64 `json:"generation"`
	ErrorCode     string `json:"errorCode,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
}

type HostInput struct {
	ID              string  `json:"id"`
	Label           string  `json:"label"`
	Endpoint        string  `json:"endpoint"`
	Token           *string `json:"token,omitempty"`
	ClearCredential bool    `json:"clearCredential,omitempty"`
	Enabled         *bool   `json:"enabled,omitempty"`
}

type Catalog struct {
	HostID   string           `json:"hostId"`
	Sessions []SessionSummary `json:"sessions"`
	Stale    bool             `json:"stale"`
}

type SessionSummary struct {
	Provider         string                 `json:"provider,omitempty"`
	Handle           string                 `json:"handle"`
	URI              string                 `json:"uri"`
	Title            string                 `json:"title"`
	Status           ahptypes.SessionStatus `json:"status"`
	ModifiedAt       string                 `json:"modifiedAt"`
	WorkingDirectory string                 `json:"workingDirectory,omitempty"`
}

type Session struct {
	Provider           string                       `json:"provider,omitempty"`
	HostID             string                       `json:"hostId"`
	Handle             string                       `json:"handle"`
	URI                string                       `json:"uri"`
	Title              string                       `json:"title"`
	Status             ahptypes.SessionStatus       `json:"status"`
	Lifecycle          ahptypes.SessionLifecycle    `json:"lifecycle"`
	Changesets         []ahptypes.Changeset         `json:"changesets,omitempty"`
	WorkingDirectories []string                     `json:"workingDirectories,omitempty"`
	Chats              []ChatSummary                `json:"chats"`
	DefaultChat        string                       `json:"defaultChat,omitempty"`
	Config             *ahptypes.SessionConfigState `json:"config,omitempty"`
	ModelState         *SessionModelState           `json:"modelState,omitempty"`
	ContextUsage       *ContextUsage                `json:"contextUsage,omitempty"`
	Revision           uint64                       `json:"revision"`
	Stale              bool                         `json:"stale"`
}

// SessionModelInfo is a deliberately narrow model catalog projection. Provider
// metadata, accounting and other session _meta never cross this boundary.
type SessionModelInfo struct {
	ID           string                 `json:"id"`
	Provider     string                 `json:"provider"`
	Name         string                 `json:"name"`
	ConfigSchema *ahptypes.ConfigSchema `json:"configSchema,omitempty"`
}

type SessionModelState struct {
	CanSelectPerTurn bool               `json:"canSelectPerTurn,omitempty"`
	CanConfigure     bool               `json:"canConfigure"`
	Model            *SessionModelInfo  `json:"model,omitempty"`
	Reasoning        *string            `json:"reasoning,omitempty"`
	Permissions      *SessionSetting    `json:"permissions,omitempty"`
	Models           []SessionModelInfo `json:"models"`
}

type SessionSetting struct {
	Value  string                        `json:"value"`
	Schema ahptypes.ConfigPropertySchema `json:"schema"`
}

// ToolContent is bounded inline data read from a referenced tool result.
type ToolContent struct {
	Label       string `json:"label,omitempty"`
	Type        string `json:"type"`
	ContentType string `json:"contentType"`
	Data        string `json:"data"`
}

type ChatSummary struct {
	Handle string `json:"handle"`
	URI    string `json:"uri"`
	Title  string `json:"title"`
}

type Chat struct {
	HostID          string                    `json:"hostId"`
	Session         string                    `json:"session"`
	Handle          string                    `json:"handle"`
	URI             string                    `json:"uri"`
	Title           string                    `json:"title"`
	Turns           []ahptypes.Turn           `json:"turns"`
	TurnsNextCursor *string                   `json:"turnsNextCursor,omitempty"`
	ActiveTurn      *ahptypes.ActiveTurn      `json:"activeTurn,omitempty"`
	QueuedMessages  []ahptypes.PendingMessage `json:"queuedMessages,omitempty"`
	SteeringMessage *ahptypes.PendingMessage  `json:"steeringMessage,omitempty"`
	Revision        uint64                    `json:"revision"`
	Stale           bool                      `json:"stale"`
	UsageByTurn     map[string]TokenUsage     `json:"usageByTurn,omitempty"`
}

type ContextUsage struct {
	UsedTokens  int64  `json:"usedTokens"`
	MaxTokens   int64  `json:"maxTokens"`
	Measurement string `json:"measurement,omitempty"`
}

type TokenUsage struct {
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	Scope        string `json:"scope"`
}

type Operation struct {
	ID         string    `json:"id"`
	Principal  string    `json:"-"`
	Kind       string    `json:"kind"`
	HostID     string    `json:"hostId"`
	Session    string    `json:"session,omitempty"`
	Chat       string    `json:"chat,omitempty"`
	Target     string    `json:"target,omitempty"`
	State      string    `json:"state"`
	ErrorCode  string    `json:"errorCode,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
	Generation uint64    `json:"-"`
	ClientID   string    `json:"-"`
	ClientSeq  int64     `json:"-"`
}

// Command.Kind is an application operation, never an arbitrary RPC method.
type Command struct {
	Principal      string
	IdempotencyKey string
	Kind           string
	HostID         string
	Session        string
	Chat           string
	Target         string
	Body           json.RawMessage
}

type CreateSession struct {
	Title              string                     `json:"title"`
	Provider           *string                    `json:"provider,omitempty"`
	WorkingDirectories []string                   `json:"workingDirectories,omitempty"`
	Config             map[string]json.RawMessage `json:"config,omitempty"`
}

type SessionPatch struct {
	Title     *string                    `json:"title,omitempty"`
	Archived  *bool                      `json:"archived,omitempty"`
	Config    map[string]json.RawMessage `json:"config,omitempty"`
	Inference *InferenceConfig           `json:"inference,omitempty"`
}

// InferenceConfig changes model/reasoning, or a separate permission policy,
// on a known bridge session.
type InferenceConfig struct {
	Model       *string `json:"model,omitempty"`
	Reasoning   *string `json:"reasoning,omitempty"`
	Permissions *string `json:"permissions,omitempty"`
}

const MaxAttachmentBytes = 512 << 10
const MaxAttachments = 4

type Attachment struct {
	Label       string `json:"label"`
	ContentType string `json:"contentType"`
	Data        string `json:"data"`
}

type TurnModel struct {
	ID string `json:"id"`
}

type Message struct {
	Model       *TurnModel   `json:"model,omitempty"`
	Text        string       `json:"text"`
	Mode        string       `json:"mode"`
	Attachments []Attachment `json:"attachments,omitempty"`
}

type Confirmation struct {
	Approved bool   `json:"approved"`
	TurnID   string `json:"turnId"`
}

type Answers struct {
	Answers map[string]ahptypes.ChatInputAnswer `json:"answers"`
}

type HistoryRequest struct {
	Cursor string `json:"cursor"`
}

type Completion struct {
	Text   string `json:"text"`
	Offset int64  `json:"offset"`
}

type ResolveConfig struct {
	Provider         *string                    `json:"provider,omitempty"`
	WorkingDirectory *string                    `json:"workingDirectory,omitempty"`
	Config           map[string]json.RawMessage `json:"config,omitempty"`
}
