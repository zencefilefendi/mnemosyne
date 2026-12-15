package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// costStoredSQL reads materialized cost rows in the column order the cost
// projection produced; event metadata comes from events.
func costStoredSQL(scope string) string {
	return `SELECT e.sequence, e.id, e.received_at, e.session_id, e.harness, e.source_session_id, e.source_timestamp,
 e.agent_id, e.parent_agent_id, e.turn_id, e.type, c.generation, c.fields
 FROM cost_observations c JOIN events e ON e.sequence = c.sequence
 WHERE c.sequence <= ?` + scope + ` ORDER BY c.sequence`
}

// costObserveSQL derives one event's cost row. Its windows see exactly what
// they need: the event, the earlier turn markers of its partition (turn
// generation), and the first event of its session and harness.
var costObserveSQL = `SELECT session_id, generation, fields FROM (` + costProjection(` AND sequence IN (
 SELECT ? UNION ALL
 SELECT sequence FROM events WHERE type = 'turn.started' AND session_id = ? AND harness = ? AND source_session_id = ? AND agent_id = ? AND sequence < ?
 UNION ALL SELECT min(sequence) FROM events WHERE session_id = ? AND harness = ?)`) + `) WHERE sequence = ?`

func (s *Store) materializeCost(ctx context.Context, tx *sql.Tx, sequence int64, in model.Input) error {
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
	if _, err := tx.ExecContext(ctx, "INSERT INTO cost_observations (sequence, session_id, generation, fields) VALUES (?, ?, ?, ?)", sequence, session, generation, fields); err != nil {
		return fmt.Errorf("store cost observation: %w", err)
	}
	return nil
}

// rebuildCostObservations derives every cost row in one pass; a test holds
// it equal to incremental materialization.
func rebuildCostObservations(ctx context.Context, tx *sql.Tx) error {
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
