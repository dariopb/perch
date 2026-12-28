// Package agentusage defines backend-independent usage extensions for AHP.
// The wire contract is documented in docs/agent-usage.md.
package agentusage

const (
	ContextKey       = "contextUsage"
	RootConversation = "rootConversation"
	CurrentContext   = "currentContext"
	LastModelRequest = "lastModelRequest"
)

// ContextUsage is the session's latest root-conversation context measurement,
// not cumulative consumption. A missing MaxTokens means the limit is unknown.
type ContextUsage struct {
	UsedTokens  int64  `json:"usedTokens"`
	MaxTokens   int64  `json:"maxTokens,omitempty"`
	Scope       string `json:"scope"`
	Measurement string `json:"measurement"`
	Model       string `json:"model,omitempty"`
}
