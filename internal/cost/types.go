// Package cost derives auditable model-usage estimates from captured evidence.
package cost

import "github.com/zencefilefendi/mnemosyne/internal/model"

// 3: Claude Code assistant_usage records and TTL-split cache writes.
const AccountingVersion = "3"

// Tokens are non-overlapping billable categories. Nil means unknown, not zero.
// Reasoning is informational and must not be added to Output.
// CacheWrite holds writes at the provider's default cache lifetime (Anthropic:
// 5 minutes). CacheWrite1h is set only when a producer reports 1-hour writes
// separately; they are priced at their own rate, never folded into CacheWrite.
type Tokens struct {
	Input        *int64 `json:"input"`
	CacheRead    *int64 `json:"cache_read"`
	CacheWrite   *int64 `json:"cache_write"`
	CacheWrite1h *int64 `json:"cache_write_1h,omitempty"`
	Output       *int64 `json:"output"`
	Reasoning    *int64 `json:"reasoning,omitempty"`
}

// Record represents a reconciled response, an aggregate turn, or an unresolved
// provider observation. It deliberately contains no prompts or credentials.
type Record struct {
	ID              string `json:"id"`
	SessionID       string `json:"session_id"`
	Harness         string `json:"harness"`
	SourceSessionID string `json:"source_session_id,omitempty"`
	AgentID         string `json:"agent_id,omitempty"`
	ParentAgentID   string `json:"parent_agent_id,omitempty"`
	Provider        string `json:"provider,omitempty"`
	RequestedModel  string `json:"requested_model,omitempty"`
	Model           string `json:"model,omitempty"`
	ServiceTier     string `json:"service_tier,omitempty"`
	ResponseID      string `json:"response_id,omitempty"`
	ObservedAt      string `json:"observed_at"`
	// Scope is response, turn, request_observation, or raw_only; turn usage must not be
	// presented as a count of individual provider requests.
	Scope    string  `json:"scope"`
	State    string  `json:"state"`
	Identity string  `json:"identity"`
	Usage    *Tokens `json:"usage,omitempty"`
	// Reported cost is exact producer JSON, with no inferred currency/authority.
	ReportedCost string           `json:"reported_cost,omitempty"`
	Issues       []string         `json:"issues"`
	Evidence     []model.Evidence `json:"evidence"`
}

type Ledger struct {
	SessionID         string   `json:"session_id"`
	ThroughSequence   int64    `json:"through_sequence"`
	AccountingVersion string   `json:"accounting_version"`
	Records           []Record `json:"records"`
	// Unsupported counts potentially relevant events the normalizer cannot
	// interpret. It is not an estimate of missing requests.
	Unsupported int64 `json:"unsupported_observations"`
}

// Rate contains decimal currency units per million tokens. Nil means unpriced.
type Rate struct {
	ID             string `json:"id"`
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	ServiceTier    string `json:"service_tier"`
	Currency       string `json:"currency"`
	EffectiveFrom  string `json:"effective_from"`
	EffectiveUntil string `json:"effective_until,omitempty"`
	// Context bounds are inclusive over Input + CacheRead + CacheWrite.
	// Zero minimum and nil maximum describe a context-independent rate.
	ContextMin  int64   `json:"context_min_tokens,omitempty"`
	ContextMax  *int64  `json:"context_max_tokens,omitempty"`
	Source      string  `json:"source"`
	RetrievedAt string  `json:"retrieved_at"`
	Input       *string `json:"input_per_million"`
	CacheRead   *string `json:"cache_read_per_million"`
	CacheWrite  *string `json:"cache_write_per_million"`
	// CacheWrite1h prices 1-hour cache writes; nil leaves them unpriced.
	CacheWrite1h *string `json:"cache_write_1h_per_million,omitempty"`
	Output       *string `json:"output_per_million"`
}

type Catalog struct {
	Version string `json:"version"`
	Rates   []Rate `json:"rates"`
	Hash    string `json:"hash"`
	// AsOf is derived from the latest rate retrieval, not accepted as input.
	AsOf string `json:"as_of,omitempty"`
	// Document preserves the exact validated input for immutable scope replay.
	Document string `json:"-"`
}

type Amount struct {
	Currency string `json:"currency"`
	Value    string `json:"value"`
}

type Estimate struct {
	Status      string   `json:"status"` // priced, partial, unpriced, or conflict
	RateID      string   `json:"rate_id,omitempty"`
	Amount      *Amount  `json:"amount,omitempty"`
	Issues      []string `json:"issues"`
	Assumptions []string `json:"assumptions"`
}
