package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/analysis"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// AnalysisActions returns correlated actions with their effective input for
// the given executions (all when empty), bounded by through (0 = now), in one
// read snapshot. Failed means an explicit tool error or nonzero exit;
// Succeeded means an explicit non-error result. Unknown is neither.
// The returned watermark is the evidence boundary actually read.
func (s *Store) AnalysisActions(ctx context.Context, sessionIDs []string, through int64) ([]analysis.Action, int64, error) {
	if through < 0 {
		return nil, 0, fmt.Errorf("analysis boundary: %w", model.ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	if through == 0 {
		if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(sequence), 0) FROM events").Scan(&through); err != nil {
			return nil, 0, err
		}
	}
	if len(sessionIDs) == 0 {
		rows, err := tx.QueryContext(ctx, "SELECT DISTINCT session_id FROM action_observations ORDER BY session_id")
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, 0, err
			}
			sessionIDs = append(sessionIDs, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, 0, err
		}
	}
	filter := " AND o.session_id = ? AND o.sequence <= ?"
	query := actionProjection(filter) + actionSelectSQL + " ORDER BY a.sequence"
	var out []analysis.Action
	// One prepared statement per query for the whole pass: parsing the
	// projection costs more than running it for a typical session.
	actionsStmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, 0, fmt.Errorf("prepare analysis actions: %w", err)
	}
	defer actionsStmt.Close()
	var outputStmt *sql.Stmt
	defer func() {
		if outputStmt != nil {
			outputStmt.Close()
		}
	}()
	for _, session := range sessionIDs {
		type failure struct {
			index  int
			events []*actionObservation
		}
		var failures []failure
		rows, err := actionsStmt.QueryContext(ctx, session, through)
		if err != nil {
			return nil, 0, fmt.Errorf("project analysis actions: %w", err)
		}
		for rows.Next() {
			a, err := scanAction(rows)
			if err != nil {
				rows.Close()
				return nil, 0, err
			}
			failed := (a.ToolError != nil && *a.ToolError) || (a.ExitCode != nil && *a.ExitCode != 0)
			succeeded := !failed && a.Result != nil && ((a.ToolError != nil && !*a.ToolError) || (a.ExitCode != nil && *a.ExitCode == 0))
			out = append(out, analysis.Action{ID: a.ID, Sequence: a.Sequence, SessionID: a.SessionID, AgentID: a.AgentID,
				Tool: a.ToolName, Input: a.input, Failed: failed, Succeeded: succeeded, ReceivedAt: a.FirstObserved.ReceivedAt})
			if failed {
				failures = append(failures, failure{index: len(out) - 1, events: []*actionObservation{a.ending, a.result}})
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, 0, err
		}
		// Error text for failures only, bounded, read after the cursor closes,
		// through one prepared statement.
		if len(failures) > 0 && outputStmt == nil {
			if outputStmt, err = tx.PrepareContext(ctx, actionOutputSQL); err != nil {
				return nil, 0, fmt.Errorf("prepare action output: %w", err)
			}
		}
		for _, f := range failures {
			for _, ev := range f.events {
				if ev == nil {
					continue
				}
				output, err := scanActionOutput(outputStmt.QueryRowContext(ctx, ev.ID, 2048), ev.ID, 2048, false)
				if err != nil {
					return nil, 0, err
				}
				if output != nil && strings.TrimSpace(output.Text) != "" {
					out[f.index].ErrorText = output.Text
					break
				}
			}
		}
	}
	return out, through, nil
}
