package model

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	ErrInvalid  = errors.New("invalid input")
)

func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func Now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

type Project struct {
	ID        string `json:"id"`
	Root      string `json:"root"`
	Database  string `json:"database"`
	CreatedAt string `json:"created_at"`
}

type Session struct {
	ID               string `json:"id"`
	Harness          string `json:"harness"`
	SourceSessionID  string `json:"source_session_id,omitempty"`
	HarnessVersion   string `json:"harness_version,omitempty"`
	AdapterVersion   string `json:"adapter_version"`
	WorkingDirectory string `json:"working_directory"`
	StartedAt        string `json:"started_at"`
	EndedAt          string `json:"ended_at,omitempty"`
	ExitCode         *int   `json:"exit_code,omitempty"`
	EventCount       int64  `json:"event_count"`
}

// Input describes one observation. Payload contains the original JSON bytes;
// source IDs and timestamps are absent unless the producer actually supplied them.
type Input struct {
	SessionID        string          `json:"session_id"`
	Harness          string          `json:"harness"`
	SourceSessionID  string          `json:"source_session_id,omitempty"`
	HarnessVersion   string          `json:"harness_version,omitempty"`
	AdapterVersion   string          `json:"adapter_version"`
	Type             string          `json:"type"`
	SourceEventID    string          `json:"source_event_id,omitempty"`
	SourceTimestamp  string          `json:"source_timestamp,omitempty"`
	AgentID          string          `json:"agent_id,omitempty"`
	ParentAgentID    string          `json:"parent_agent_id,omitempty"`
	TurnID           string          `json:"turn_id,omitempty"`
	ToolCallID       string          `json:"tool_call_id,omitempty"`
	ToolName         string          `json:"tool_name,omitempty"`
	WorkingDirectory string          `json:"working_directory,omitempty"`
	Payload          json.RawMessage `json:"payload"`
	// ReceivedAt overrides the recorder receipt time with the moment a spooled
	// observation was durably received; empty means now. SpoolName commits a
	// spool receipt in the event's transaction, making delivery exactly-once.
	ReceivedAt string `json:"-"`
	SpoolName  string `json:"-"`
}

type Event struct {
	Sequence        int64  `json:"sequence"`
	ID              string `json:"id"`
	ReceivedAt      string `json:"received_at"`
	ProjectionIssue string `json:"projection_issue,omitempty"`
	Input
}

type Receipt struct {
	ID        string `json:"id"`
	Sequence  int64  `json:"sequence"`
	Duplicate bool   `json:"duplicate"`
}
