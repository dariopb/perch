package zotrpc

// Accounting is authoritative cumulative usage of the selected conversation,
// not a turn total or a sum of descendants' independent context windows.
// CostUSD is a known subtotal. Unknown attempts must never imply zero spend.
type Accounting struct {
	Scope         string  `json:"scope"`
	Input         int64   `json:"inputTokens"`
	UncachedInput int64   `json:"uncachedInputTokens"`
	Output        int64   `json:"outputTokens"`
	CacheRead     int64   `json:"cacheReadTokens"`
	CacheWrite    int64   `json:"cacheWriteTokens"`
	CostUSD       float64 `json:"knownCostUSD"`
	Known         int     `json:"knownAttempts"`
	Unknown       int     `json:"unknownAttempts"`
	CostComplete  bool    `json:"costComplete"`
}
