// Package report defines read-only, evidence-backed session projections.
package report

import (
	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

const Version = "2"

type Query struct {
	SessionID       string
	ThroughSequence int64
	IncludePreviews bool
	IncludeUsage    bool
	// IncludeEntries builds the per-event timeline. Aggregates never need it,
	// and on a long execution it is most of the report's work.
	IncludeEntries bool
}

type Entry struct {
	model.Evidence
	Kind            string `json:"kind"`
	SourceSessionID string `json:"source_session_id,omitempty"`
	AgentID         string `json:"agent_id,omitempty"`
	ParentAgentID   string `json:"parent_agent_id,omitempty"`
	TurnID          string `json:"turn_id,omitempty"`
	ActionID        string `json:"action_id,omitempty"`
	ToolName        string `json:"tool_name,omitempty"`
	Preview         string `json:"preview,omitempty"`
	ExitCode        *int   `json:"exit_code,omitempty"`
	ToolError       *bool  `json:"tool_error,omitempty"`
}

type ActionCounts struct {
	Total          int `json:"total"`
	Proposed       int `json:"proposed"`
	Denied         int `json:"denied"`
	Started        int `json:"started"`
	ResultObserved int `json:"result_observed"`
	ExplicitErrors int `json:"explicit_errors"`
	Unresolved     int `json:"unresolved"`
}

type Tool struct {
	Name string `json:"name"`
	ActionCounts
}

type Agent struct {
	SourceSessionID string   `json:"source_session_id,omitempty"`
	ID              string   `json:"id"`
	ParentIDs       []string `json:"parent_ids"`
	ParentObserved  bool     `json:"parent_observed"`
	Events          int64    `json:"events"`
	ActionCounts
	FirstObserved model.Evidence `json:"first_observed"`
	LastObserved  model.Evidence `json:"last_observed"`
}

type Observation struct {
	Kind  string `json:"kind"`
	Count int    `json:"count"`
	// Sample evidence is bounded; selectors identify the complete drill-down scope.
	Evidence    []model.Evidence `json:"evidence"`
	ActionState string           `json:"action_state,omitempty"`
	EventType   string           `json:"event_type,omitempty"`
}

type EventCount struct {
	Type  string `json:"type"`
	Count int64  `json:"count"`
}

type Snapshot struct {
	ProjectionVersion string          `json:"projection_version"`
	ThroughSequence   int64           `json:"through_sequence"`
	Execution         model.Session   `json:"execution"`
	FirstObserved     *model.Evidence `json:"first_observed,omitempty"`
	LastObserved      *model.Evidence `json:"last_observed,omitempty"`
	Actions           ActionCounts    `json:"actions"`
	Tools             []Tool          `json:"tools"`
	Agents            []Agent         `json:"agents"`
	Observations      []Observation   `json:"observations"`
	Unsupported       []EventCount    `json:"unsupported_event_types"`
	Entries           []Entry         `json:"-"`
	UsageRecords      []cost.Record   `json:"-"`
}

type Summary struct {
	Snapshot
	Usage          cost.Report `json:"usage"`
	ActionPreviews []Entry     `json:"action_previews,omitempty"`
}

type Timeline struct {
	ProjectionVersion string  `json:"projection_version"`
	SessionID         string  `json:"session_id"`
	ThroughSequence   int64   `json:"through_sequence"`
	Entries           []Entry `json:"entries"`
	HasMore           bool    `json:"has_more"`
	NextAfter         int64   `json:"next_after"`
}
