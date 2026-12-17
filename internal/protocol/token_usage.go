package protocol

// TokenUsage contains provider-reported totals scoped to one proxy lease.
// Cache reads and writes are included in Input, reasoning in Output.
// Missing metadata is distinct from a confirmed zero. Pending is the durable
// marker for an outstanding token-limited request, including after a crash.
type TokenUsage struct {
	// Aggregate is used only for peers that supplied no breakdown.
	Aggregate  int64  `json:"aggregate,omitempty"`
	Sequence   uint64 `json:"sequence,omitempty"`
	InFlight   bool   `json:"in_flight,omitempty"`
	Legacy     bool   `json:"legacy,omitempty"`
	Requests   int64  `json:"requests,omitempty"`
	Input      int64  `json:"input,omitempty"`
	Cached     int64  `json:"cached,omitempty"`
	CacheWrite int64  `json:"cache_write,omitempty"`
	Output     int64  `json:"output,omitempty"`
	Reasoning  int64  `json:"reasoning,omitempty"`
	Incomplete int64  `json:"incomplete,omitempty"`
	Pending    bool   `json:"pending,omitempty"`
}

func (u TokenUsage) Total() int64 {
	return u.Aggregate + u.Input + u.Output
}

func (u *TokenUsage) Add(v TokenUsage) {
	u.Sequence++
	u.InFlight = false
	u.Requests += v.Requests
	u.Input += v.Input
	u.Cached += v.Cached
	u.CacheWrite += v.CacheWrite
	u.Output += v.Output
	u.Reasoning += v.Reasoning
	u.Incomplete += v.Incomplete
	u.Pending = false
}
