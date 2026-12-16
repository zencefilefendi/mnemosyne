package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/redact"
)

const eventColumns = `sequence, id, received_at, session_id, harness, source_session_id, harness_version, adapter_version, type, source_event_id, source_timestamp, agent_id, parent_agent_id, turn_id, tool_call_id, tool_name, working_directory, payload, coalesce((` + projectionIssueSQL + `),'')`

func scanEvent(row scanner) (model.Event, error) {
	var event model.Event
	err := row.Scan(&event.Sequence, &event.ID, &event.ReceivedAt, &event.SessionID, &event.Harness, &event.SourceSessionID, &event.HarnessVersion, &event.AdapterVersion, &event.Type, &event.SourceEventID, &event.SourceTimestamp, &event.AgentID, &event.ParentAgentID, &event.TurnID, &event.ToolCallID, &event.ToolName, &event.WorkingDirectory, &event.Payload, &event.ProjectionIssue)
	return event, err
}

func validateInput(in model.Input, standalone bool) error {
	if (!standalone && strings.TrimSpace(in.SessionID) == "") || strings.TrimSpace(in.Harness) == "" || strings.TrimSpace(in.AdapterVersion) == "" || strings.TrimSpace(in.Type) == "" {
		return fmt.Errorf("session ID, harness, adapter version, and event type are required: %w", model.ErrInvalid)
	}
	if !json.Valid(in.Payload) {
		return fmt.Errorf("event payload must be valid JSON: %w", model.ErrInvalid)
	}
	if in.SourceTimestamp != "" && !validTimestamp(in.SourceTimestamp) {
		return fmt.Errorf("invalid source event timestamp: %w", model.ErrInvalid)
	}
	return nil
}

func (s *Store) Record(ctx context.Context, in model.Input) (model.Receipt, error) {
	return s.record(ctx, in, nil)
}

// SourceLifecycle describes only standalone source transitions.
type SourceLifecycle struct {
	Rotate bool
	End    bool
}

// RecordSource commits a standalone observation, any mapping rotation, and
// optional source shutdown together. Launched captures use Record instead.
func (s *Store) RecordSource(ctx context.Context, in model.Input, lifecycle SourceLifecycle) (model.Receipt, error) {
	if in.SessionID != "" {
		return model.Receipt{}, fmt.Errorf("standalone event has explicit execution ID: %w", model.ErrInvalid)
	}
	return s.record(ctx, in, &lifecycle)
}

func (s *Store) record(ctx context.Context, in model.Input, source *SourceLifecycle) (model.Receipt, error) {
	if err := s.requireWritable(); err != nil {
		return model.Receipt{}, err
	}
	in, findings, err := s.prepare(in, source != nil)
	if err != nil {
		return model.Receipt{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Receipt{}, fmt.Errorf("begin event capture: %w", err)
	}
	defer tx.Rollback()
	if source != nil {
		in.SessionID, err = resolveSourceID(ctx, tx, in.Harness, in.SourceSessionID, source.Rotate, in.WorkingDirectory, in.ReceivedAt)
		if err != nil {
			return model.Receipt{}, err
		}
	}
	receipt, err := s.recordEvent(ctx, tx, in, findings)
	if err != nil {
		return model.Receipt{}, err
	}
	if source != nil && source.End {
		at := in.ReceivedAt
		if at == "" {
			at = model.Now()
		}
		if err := endSessionAt(ctx, tx, in.SessionID, nil, at); err != nil {
			return model.Receipt{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.Receipt{}, fmt.Errorf("commit captured event: %w", err)
	}
	return receipt, nil
}

func (s *Store) recordEvent(ctx context.Context, tx *sql.Tx, in model.Input, findings []redact.Finding) (model.Receipt, error) {
	var harness, sourceID string
	err := tx.QueryRowContext(ctx, "SELECT harness, source_session_id FROM sessions WHERE id = ?", in.SessionID).Scan(&harness, &sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		session := model.Session{
			ID: in.SessionID, Harness: in.Harness, SourceSessionID: in.SourceSessionID,
			HarnessVersion: in.HarnessVersion, AdapterVersion: in.AdapterVersion,
			WorkingDirectory: in.WorkingDirectory, StartedAt: in.ReceivedAt,
		}
		if err := insertSession(ctx, tx, session); err != nil {
			return model.Receipt{}, err
		}
	} else if err != nil {
		return model.Receipt{}, fmt.Errorf("look up event capture session: %w", err)
	} else {
		if harness != in.Harness {
			return model.Receipt{}, fmt.Errorf("event harness conflicts with capture session: %w", model.ErrConflict)
		}
		if sourceID == "" && in.SourceSessionID != "" {
			if _, err := tx.ExecContext(ctx, "UPDATE sessions SET source_session_id = ? WHERE id = ?", in.SourceSessionID, in.SessionID); err != nil {
				return model.Receipt{}, fmt.Errorf("set initial source session: %w", err)
			}
		}
	}
	if in.SourceEventID != "" {
		existing, err := scanEvent(tx.QueryRowContext(ctx, sourceIdentitySQL, in.SessionID, in.Harness, in.SourceSessionID, in.AgentID, in.Type, in.SourceEventID))
		if err == nil {
			// Compare committed digests: a pruned payload is gone, but a
			// redelivered identical event must still be a duplicate.
			var committed []byte
			if err := tx.QueryRowContext(ctx, "SELECT payload_sha256 FROM events WHERE id = ?", existing.ID).Scan(&committed); err != nil {
				return model.Receipt{}, fmt.Errorf("read committed payload digest: %w", err)
			}
			if !bytes.Equal(committed, payloadDigest(in.Payload)) {
				return model.Receipt{}, fmt.Errorf("source event identity has different payload bytes: %w", model.ErrConflict)
			}
			if existing.HarnessVersion != in.HarnessVersion || existing.AdapterVersion != in.AdapterVersion || existing.SourceTimestamp != in.SourceTimestamp || existing.ParentAgentID != in.ParentAgentID || existing.TurnID != in.TurnID || existing.ToolCallID != in.ToolCallID || existing.ToolName != in.ToolName || existing.WorkingDirectory != in.WorkingDirectory {
				return model.Receipt{}, fmt.Errorf("source event identity has different envelope evidence: %w", model.ErrConflict)
			}
			return model.Receipt{ID: existing.ID, Sequence: existing.Sequence, Duplicate: true}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return model.Receipt{}, fmt.Errorf("look up source event identity: %w", err)
		}
	}
	if in.Harness == "gemini" && in.ToolCallID == "" && (in.Type == "BeforeTool" || in.Type == "AfterTool") {
		id, err := geminiCallID(ctx, tx, in.SourceSessionID, in.Type, in.ToolName, in.Payload)
		if err != nil {
			return model.Receipt{}, err
		}
		in.ToolCallID = id
	}
	if (in.Harness == "claude" || in.Harness == "codex") && in.Type == "PermissionRequest" && in.ToolCallID == "" && in.ToolName != "" {
		id, err := approvalCallID(ctx, tx, in)
		if err != nil {
			return model.Receipt{}, err
		}
		in.ToolCallID = id
	}
	receipt := model.Receipt{ID: model.NewID()}
	receivedAt := model.Now()
	if in.ReceivedAt != "" {
		receivedAt = in.ReceivedAt
	}
	payloadSHA := payloadDigest(in.Payload)
	result, err := tx.ExecContext(ctx, `INSERT INTO events (id, received_at, session_id, harness, source_session_id, harness_version, adapter_version, type, source_event_id, source_timestamp, agent_id, parent_agent_id, turn_id, tool_call_id, tool_name, working_directory, payload, payload_sha256) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, receipt.ID, receivedAt, in.SessionID, in.Harness, in.SourceSessionID, in.HarnessVersion, in.AdapterVersion, in.Type, in.SourceEventID, in.SourceTimestamp, in.AgentID, in.ParentAgentID, in.TurnID, in.ToolCallID, in.ToolName, in.WorkingDirectory, []byte(in.Payload), payloadSHA)
	if err != nil {
		return model.Receipt{}, fmt.Errorf("insert captured event: %w", err)
	}
	receipt.Sequence, err = result.LastInsertId()
	if err != nil {
		return model.Receipt{}, fmt.Errorf("read captured event sequence: %w", err)
	}
	// Same transaction: an event is never visible without its observation.
	if err := s.materializeObservation(ctx, tx, receipt.Sequence, in); err != nil {
		return model.Receipt{}, err
	}
	if err := s.materializeCost(ctx, tx, receipt.Sequence, in); err != nil {
		return model.Receipt{}, err
	}
	if in.SpoolName != "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO spool_receipts (name, sequence) VALUES (?, ?)", in.SpoolName, receipt.Sequence); err != nil {
			return model.Receipt{}, fmt.Errorf("record spool receipt: %w", err)
		}
	}
	for _, f := range findings {
		if _, err := tx.ExecContext(ctx, "INSERT INTO event_redactions (sequence, detector, fingerprint) VALUES (?, ?, ?)", receipt.Sequence, f.Detector, f.Fingerprint); err != nil {
			return model.Receipt{}, fmt.Errorf("record redaction: %w", err)
		}
	}
	// Last: the leaf commits to the event row exactly as inserted.
	committed := model.Event{Sequence: receipt.Sequence, ID: receipt.ID, ReceivedAt: receivedAt, Input: in}
	if err := appendLeaf(ctx, tx, s.projectID, committed, payloadSHA); err != nil {
		return model.Receipt{}, err
	}
	return receipt, nil
}

// Events reads sequence-ordered evidence after the exclusive cursor and through
// the inclusive boundary. A zero through leaves the read unbounded.
func (s *Store) Events(ctx context.Context, sessionID string, after, through int64, limit int) ([]model.Event, error) {
	if after < 0 || through < 0 || limit < 0 {
		return nil, fmt.Errorf("event cursor, boundary, and limit must not be negative: %w", model.ErrInvalid)
	}
	query := "SELECT " + eventColumns + " FROM events WHERE sequence > ?"
	args := []any{after}
	if through > 0 {
		query += " AND sequence <= ?"
		args = append(args, through)
	}
	if sessionID != "" {
		query += " AND session_id = ?"
		args = append(args, sessionID)
	}
	query += " ORDER BY sequence"
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list captured events: %w", err)
	}
	defer rows.Close()
	events := make([]model.Event, 0)
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("read captured event: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("finish captured events: %w", err)
	}
	return events, nil
}

// KnownSourceEvents reports which source event IDs of one type are already
// stored for a source session under any execution: a source conversation can
// span several executions (resume, rotation), and provider response IDs must
// still be recorded once. The lookup follows the source identity index.
func (s *Store) KnownSourceEvents(ctx context.Context, harness, sourceSession, agent, typ string, ids []string) (map[string]bool, error) {
	known := map[string]bool{}
	if len(ids) == 0 {
		return known, nil
	}
	sessions, err := s.db.QueryContext(ctx, "SELECT id FROM sessions WHERE harness = ? AND source_session_id = ?", harness, sourceSession)
	if err != nil {
		return nil, fmt.Errorf("find source executions: %w", err)
	}
	var executions []string
	for sessions.Next() {
		var id string
		if err := sessions.Scan(&id); err != nil {
			sessions.Close()
			return nil, fmt.Errorf("read source execution: %w", err)
		}
		executions = append(executions, id)
	}
	if err := errors.Join(sessions.Err(), sessions.Close()); err != nil {
		return nil, fmt.Errorf("finish source executions: %w", err)
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	for _, execution := range executions {
		rows, err := s.db.QueryContext(ctx, "SELECT source_event_id FROM events WHERE session_id = ? AND harness = ? AND source_session_id = ? AND agent_id = ? AND type = ? AND source_event_id != ''",
			execution, harness, sourceSession, agent, typ)
		if err != nil {
			return nil, fmt.Errorf("find stored source events: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("read stored source event: %w", err)
			}
			if wanted[id] {
				known[id] = true
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("finish stored source events: %w", err)
		}
	}
	return known, nil
}

// SpoolCommitted reports whether a spool file's event is already stored.
func (s *Store) SpoolCommitted(ctx context.Context, name string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, "SELECT 1 FROM spool_receipts WHERE name = ?", name).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look up spool receipt: %w", err)
	}
	return true, nil
}

// prepare validates and redacts one input. Redaction happens before anything
// is stored or indexed; deterministic output keeps duplicates comparable.
func (s *Store) prepare(in model.Input, standalone bool) (model.Input, []redact.Finding, error) {
	if err := validateInput(in, standalone); err != nil {
		return in, nil, err
	}
	if in.ReceivedAt != "" && !validTimestamp(in.ReceivedAt) {
		return in, nil, fmt.Errorf("invalid receipt time: %w", model.ErrInvalid)
	}
	var findings []redact.Finding
	if s.redactor != nil {
		if payload, found, err := s.redactor.JSON(in.Payload); err == nil {
			in.Payload, findings = payload, found
		}
	}
	return in, findings, nil
}

// ImportResult describes one imported conversation.
type ImportResult struct {
	SessionID  string `json:"session_id,omitempty"`
	Status     string `json:"status"` // imported, unchanged, live_captured
	Recorded   int    `json:"recorded"`
	Duplicates int    `json:"duplicates"`
}

// ImportSession records a reconstructed conversation in one transaction.
// A conversation already captured live is left alone (its hook events carry
// no source IDs, so mixing would double count); one imported before is
// extended, with every event deduplicated by its source ID.
func (s *Store) ImportSession(ctx context.Context, harness, adapterVersion, sourceSession, cwd, first, last string, inputs []model.Input, end bool) (ImportResult, error) {
	if err := s.requireWritable(); err != nil {
		return ImportResult{}, err
	}
	if sourceSession == "" || first == "" {
		return ImportResult{}, fmt.Errorf("import requires a source session and events: %w", model.ErrInvalid)
	}
	// Re-imports skip known events before the costly redaction pass.
	known := map[string]bool{}
	var existing string
	if err := s.db.QueryRowContext(ctx, "SELECT id FROM sessions WHERE harness = ? AND source_session_id = ? AND adapter_version = ? LIMIT 1", harness, sourceSession, adapterVersion).Scan(&existing); err == nil {
		rows, err := s.db.QueryContext(ctx, "SELECT agent_id, type, source_event_id FROM events WHERE session_id = ? AND source_event_id != ''", existing)
		if err != nil {
			return ImportResult{}, err
		}
		for rows.Next() {
			var agent, typ, id string
			if err := rows.Scan(&agent, &typ, &id); err != nil {
				rows.Close()
				return ImportResult{}, err
			}
			known[agent+"\x00"+typ+"\x00"+id] = true
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return ImportResult{}, err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return ImportResult{}, err
	}
	var prepared []model.Input
	var findings [][]redact.Finding
	skipped := 0
	for i, in := range inputs {
		if known[in.AgentID+"\x00"+in.Type+"\x00"+in.SourceEventID] {
			skipped++
			continue
		}
		in.SessionID = "pending" // replaced below; validation needs a value
		p, f, err := s.prepare(in, false)
		if err != nil {
			return ImportResult{}, fmt.Errorf("event %d: %w", i, err)
		}
		prepared, findings = append(prepared, p), append(findings, f)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ImportResult{}, err
	}
	defer tx.Rollback()
	result := ImportResult{Status: "imported", Duplicates: skipped}
	rows, err := tx.QueryContext(ctx, "SELECT id, adapter_version FROM sessions WHERE harness = ? AND source_session_id = ?", harness, sourceSession)
	if err != nil {
		return ImportResult{}, err
	}
	for rows.Next() {
		var id, version string
		if err := rows.Scan(&id, &version); err != nil {
			rows.Close()
			return ImportResult{}, err
		}
		if version != adapterVersion {
			result.Status = "live_captured"
		} else if result.SessionID == "" {
			result.SessionID = id
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return ImportResult{}, err
	}
	if result.Status == "live_captured" {
		return ImportResult{Status: "live_captured"}, nil
	}
	if result.SessionID == "" {
		result.SessionID = model.NewID()
		if err := insertSession(ctx, tx, model.Session{ID: result.SessionID, Harness: harness, SourceSessionID: sourceSession,
			AdapterVersion: adapterVersion, WorkingDirectory: cwd, StartedAt: first}); err != nil {
			return ImportResult{}, err
		}
	}
	for i, in := range prepared {
		in.SessionID = result.SessionID
		receipt, err := s.recordEvent(ctx, tx, in, findings[i])
		if err != nil {
			return ImportResult{}, fmt.Errorf("import event %d: %w", i, err)
		}
		if receipt.Duplicate {
			result.Duplicates++
		} else {
			result.Recorded++
		}
	}
	if end && last != "" {
		if err := endSessionAt(ctx, tx, result.SessionID, nil, last); err != nil {
			return ImportResult{}, err
		}
	}
	if result.Recorded == 0 {
		result.Status = "unchanged"
	}
	return result, tx.Commit()
}

// sourceIdentitySQL finds an event by its source identity. The trailing
// "source_event_id != ”" repeats the unique index's predicate: SQLite cannot
// infer it from "= ?", and without it the lookup scanned the whole execution,
// making every insert O(execution size).
var sourceIdentitySQL = "SELECT " + eventColumns + " FROM events WHERE session_id = ? AND harness = ? AND source_session_id = ? AND agent_id = ? AND type = ? AND source_event_id = ? AND source_event_id != ''"
