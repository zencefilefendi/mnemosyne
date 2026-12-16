package store

import (
	"context"

	"errors"
	"fmt"
)

// The stable SQL interface for analysts (sqlite3, notebooks, BI tools):
// views whose columns may grow but are never removed or renamed. They are
// derived from the same projections the CLI uses, and every writer re-creates
// a view whose definition differs from this build's, so a view can never
// describe an older correlation than `mnemo actions` does.

// actionViewSQL applies scanAction's rules in SQL: state by the strongest
// observed stage (result > start or progress > denied approval > proposed),
// and terminal metadata from the ending observation, else the result.
// TestActionViewMatchesActions holds the two equal.
func actionViewSQL() string {
	return actionProjectionWith("", false) + `, base(id, sequence, session_id, harness, channel, source_session_id, agent_id, parent_agent_id,
 tool_call_id, tool_name, first, proposal, start, result, ending, approval, updating, input_json, input_event_id) AS (` + actionSelect(true) + `)
 SELECT id, sequence, session_id, harness, channel, source_session_id, agent_id, parent_agent_id, tool_call_id, tool_name,
 CASE WHEN result IS NOT NULL THEN 'result_observed'
 WHEN start IS NOT NULL OR updating IS NOT NULL THEN 'started'
 WHEN json_extract(approval,'$.approved') = 0 THEN 'denied'
 ELSE 'proposed' END AS state,
 coalesce(json_extract(ending,'$.tool_error'), json_extract(result,'$.tool_error')) AS tool_error,
 coalesce(json_extract(ending,'$.exit_code'), json_extract(result,'$.exit_code')) AS exit_code,
 coalesce(json_extract(ending,'$.duration_ms'), json_extract(result,'$.duration_ms')) AS reported_duration_ms,
 json_extract(first,'$.received_at') AS first_observed_at,
 json_extract(start,'$.received_at') AS started_at,
 json_extract(result,'$.received_at') AS result_at,
 input_json
 FROM base`
}

var views = []struct{ name, sql string }{
	{"v_actions", actionViewSQL()},
	// Event metadata only: payloads stay behind the CLI's bounded reads.
	{"v_events", `SELECT sequence, id, received_at, session_id, harness, source_session_id, agent_id, parent_agent_id,
 type, source_timestamp, turn_id, tool_call_id, tool_name, working_directory, pruned_at <> '' AS pruned FROM events`},
	// Allowlisted usage metadata per observation. Accounting (merging,
	// deduplication, pricing) is the CLI's: mnemo --json cost.
	{"v_usage", `SELECT sequence, event_id, received_at, session_id, harness, source_session_id, agent_id, parent_agent_id,
 turn_id, type, generation, fields FROM cost_observations`},
	{"v_sessions", `SELECT id, harness, source_session_id, working_directory, started_at, ended_at, exit_code, adapter_version FROM sessions`},
}

// ensureViews brings the views to this build's definitions. Only a writer
// calls it; unchanged views cost one read of sqlite_master.
func (s *Store) ensureViews(ctx context.Context) error {
	current := map[string]string{}
	rows, err := s.db.QueryContext(ctx, "SELECT name, sql FROM sqlite_master WHERE type = 'view' AND name LIKE 'v\\_%' ESCAPE '\\'")
	if err != nil {
		return fmt.Errorf("read views: %w", err)
	}
	for rows.Next() {
		var name, definition string
		if err := rows.Scan(&name, &definition); err != nil {
			rows.Close()
			return err
		}
		current[name] = definition
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var stale []int
	for i, v := range views {
		if current[v.name] != "CREATE VIEW "+v.name+" AS "+v.sql {
			stale = append(stale, i)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, i := range stale {
		v := views[i]
		if _, err := tx.ExecContext(ctx, "DROP VIEW IF EXISTS "+v.name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "CREATE VIEW "+v.name+" AS "+v.sql); err != nil {
			return fmt.Errorf("create %s: %w", v.name, err)
		}
	}
	return tx.Commit()
}
