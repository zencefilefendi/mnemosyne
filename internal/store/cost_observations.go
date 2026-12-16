package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// costStoredSQL reads materialized cost rows. They are self-contained
// (schema 6): joining each to its event, a wide row with the payload, was
// half of a project cost report.
func costStoredSQL(scope string) string {
	return `SELECT c.sequence, c.event_id, c.received_at, c.session_id, c.harness, c.source_session_id, c.source_timestamp,
 c.agent_id, c.parent_agent_id, c.turn_id, c.type, c.generation, c.fields
 FROM cost_observations c
 WHERE c.sequence <= ?` + scope + ` ORDER BY c.sequence`
}

// schemaV6 copies each cost row's event identity into the row.
const schemaV6 = `
ALTER TABLE cost_observations ADD COLUMN event_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cost_observations ADD COLUMN received_at TEXT NOT NULL DEFAULT '';
ALTER TABLE cost_observations ADD COLUMN harness TEXT NOT NULL DEFAULT '';
ALTER TABLE cost_observations ADD COLUMN source_session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cost_observations ADD COLUMN source_timestamp TEXT NOT NULL DEFAULT '';
ALTER TABLE cost_observations ADD COLUMN agent_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cost_observations ADD COLUMN parent_agent_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cost_observations ADD COLUMN turn_id TEXT NOT NULL DEFAULT '';
ALTER TABLE cost_observations ADD COLUMN type TEXT NOT NULL DEFAULT '';
` + costIdentityFill + geminiCallsIndex

// costIdentityFill sets every cost row's identity from its event.
const costIdentityFill = `UPDATE cost_observations SET (event_id, received_at, harness, source_session_id, source_timestamp,
 agent_id, parent_agent_id, turn_id, type) = (SELECT e.id, e.received_at, e.harness, e.source_session_id, e.source_timestamp,
 e.agent_id, e.parent_agent_id, e.turn_id, e.type FROM events e WHERE e.sequence = cost_observations.sequence);`

const costInsertSQL = `INSERT INTO cost_observations (sequence, session_id, generation, fields, event_id, received_at, harness,
 source_session_id, source_timestamp, agent_id, parent_agent_id, turn_id, type)
 SELECT e.sequence, ?, ?, ?, e.id, e.received_at, e.harness, e.source_session_id, e.source_timestamp, e.agent_id,
 e.parent_agent_id, e.turn_id, e.type FROM events e WHERE e.sequence = ?`

// costObserveSQL derives one event's cost row. Its windows see exactly what
// they need: the event, the earlier turn markers of its partition (turn
// generation), and the first event of its session and harness.
var costObserveSQL = `SELECT session_id, generation, fields FROM (` + costProjection(` AND sequence IN (
 SELECT ? UNION ALL
 SELECT sequence FROM events WHERE type = 'turn.started' AND session_id = ? AND harness = ? AND source_session_id = ? AND agent_id = ? AND sequence < ?
 UNION ALL SELECT min(sequence) FROM events WHERE session_id = ? AND harness = ?)`) + `) WHERE sequence = ?`

func (s *Store) materializeCost(ctx context.Context, tx *sql.Tx, sequence int64, in model.Input) error {
	if !costCandidate(in) {
		return nil
	}
	observe, err := s.stmt(ctx, tx, costObserveSQL)
	if err != nil {
		return fmt.Errorf("prepare cost observation: %w", err)
	}
	var session string
	var generation int64
	var fields any
	err = observe.QueryRowContext(ctx, sequence, sequence, in.SessionID, in.Harness, in.SourceSessionID, in.AgentID, sequence, in.SessionID, in.Harness, sequence).
		Scan(&session, &generation, &fields)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // not a cost-bearing event
	}
	if err != nil {
		return fmt.Errorf("derive cost observation: %w", err)
	}
	insert, err := s.stmt(ctx, tx, costInsertSQL)
	if err != nil {
		return fmt.Errorf("prepare cost row: %w", err)
	}
	if _, err := insert.ExecContext(ctx, session, generation, fields, sequence); err != nil {
		return fmt.Errorf("store cost observation: %w", err)
	}
	return nil
}

// rebuildCostObservations derives every cost row in one pass; a test holds
// it equal to incremental materialization.
func rebuildCostObservations(ctx context.Context, tx *sql.Tx) error {
	if err := deriveCostRows(ctx, tx); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, costIdentityFill)
	return err
}

// deriveCostRows is the schema 5 rebuild: projected fields only (the v4 to
// v5 migration runs it before schema 6 adds the identity columns).
func deriveCostRows(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM cost_observations"); err != nil {
		return err
	}
	var through int64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence), 0) FROM events").Scan(&through); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO cost_observations (sequence, session_id, generation, fields)
 SELECT sequence, session_id, generation, fields FROM (`+costProjection("")+`)`, through)
	return err
}
