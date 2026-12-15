package model

import "encoding/json"

// ActionQuery filters derived actions. Search is literal case-insensitive input
// substring matching; Command matches the full recorded shell command exactly.
// ThroughSequence is inclusive; zero leaves the projection unbounded.
type ActionQuery struct {
	SessionID       string
	AgentID         string
	ToolName        string
	Search          string
	Command         string
	After           int64
	ThroughSequence int64
	Limit           int
}

type Evidence struct {
	ID              string `json:"id"`
	Sequence        int64  `json:"sequence"`
	Type            string `json:"type"`
	ReceivedAt      string `json:"received_at"`
	SourceTimestamp string `json:"source_timestamp,omitempty"`
}

// Action is a bounded projection of related source events, not another record.
// ID is the first observed contributing event ID; Sequence is its stable cursor.
type Action struct {
	ID                    string     `json:"id"`
	Sequence              int64      `json:"sequence"`
	SessionID             string     `json:"session_id"`
	Harness               string     `json:"harness"`
	Channel               string     `json:"channel"`
	SourceSessionID       string     `json:"source_session_id,omitempty"`
	AgentID               string     `json:"agent_id,omitempty"`
	ParentAgentID         string     `json:"parent_agent_id,omitempty"`
	ToolCallID            string     `json:"tool_call_id,omitempty"`
	ToolName              string     `json:"tool_name"`
	Preview               string     `json:"preview"`
	State                 string     `json:"state"`
	FirstObserved         Evidence   `json:"first_observed"`
	Proposed              *Evidence  `json:"proposed,omitempty"`
	Started               *Evidence  `json:"started,omitempty"`
	Result                *Evidence  `json:"result,omitempty"`
	ExitCode              *int       `json:"exit_code,omitempty"`
	ToolError             *bool      `json:"tool_error,omitempty"`
	ObservationIntervalNS *int64     `json:"observation_interval_ns,omitempty"`
	ReportedDurationMS    *float64   `json:"reported_duration_ms,omitempty"`
	Evidence              []Evidence `json:"evidence"`
}

// ActionOptions controls detail payloads and the inclusive observation boundary.
// A zero ThroughSequence reads all currently recorded observations.
type ActionOptions struct {
	IncludeInput    bool
	IncludeOutput   bool
	OutputLimit     int
	ThroughSequence int64
}

type ActionOutput struct {
	EventID       string `json:"event_id"`
	Text          string `json:"text"`
	Format        string `json:"format"`
	Partial       bool   `json:"partial"`
	Truncated     bool   `json:"truncated"`
	CapturedBytes int    `json:"captured_bytes"`
	LimitBytes    int    `json:"limit_bytes"`
}

type ActionDetail struct {
	Action
	InputEventID          string          `json:"input_event_id,omitempty"`
	Input                 json.RawMessage `json:"input,omitempty"`
	RequestedInputEventID string          `json:"requested_input_event_id,omitempty"`
	RequestedInput        json.RawMessage `json:"requested_input,omitempty"`
	Output                *ActionOutput   `json:"output,omitempty"`
}
