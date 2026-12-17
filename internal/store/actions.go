package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// The projection deliberately extracts only lifecycle metadata and input. Output
// and unrelated context never cross the database boundary in an action listing.
// Turn markers are included in the window, but never become actions themselves.
// JSON -> extracts JSON text rather than SQL scalars, retaining booleans, null,
// and numeric spelling without a lossy json_extract/json_quote round trip.
func actionLiveKeyed(scope string) string {
	return `WITH native AS (
 SELECT sequence, id, received_at, session_id, harness, source_session_id,
 source_timestamp, agent_id, parent_agent_id, turn_id, tool_call_id, tool_name, type,
 ` + projectionBodySQL + ` AS body,
 CASE WHEN harness IN ('omp','pi') THEN harness
 WHEN harness = 'claude' THEN 'claude_hook'
 WHEN harness = 'gemini' THEN 'gemini_hook'
 WHEN harness = 'opencode' THEN 'opencode'
 WHEN type IN ('PreToolUse','PermissionRequest','PostToolUse','codex_tool_outcome') THEN 'codex_hook'
 ELSE 'codex_stream' END AS channel,
 sum(CASE WHEN type = 'turn.started' THEN 1 ELSE 0 END) OVER (
 PARTITION BY session_id, harness, source_session_id, agent_id ORDER BY sequence) AS turn_generation
 FROM events
 WHERE ((harness IN ('omp','pi') AND type IN ('tool_call','tool_execution_start','tool_result',
 'tool_execution_end','tool_execution_update','tool_approval_requested','tool_approval_resolved'))
 OR (harness = 'codex' AND type IN ('PreToolUse','PermissionRequest','PostToolUse','codex_tool_outcome',
 'item.started','item.completed','turn.started'))
 OR (harness = 'claude' AND type IN ('PreToolUse','PermissionRequest','PostToolUse','PostToolUseFailure'))
 OR (harness = 'gemini' AND type IN ('BeforeTool','AfterTool'))
 OR (harness = 'opencode' AND type IN ('tool.execute.before','tool.execute.after','tool.error')))` + scope + `
), observations AS (
 SELECT *,
 CASE WHEN tool_call_id <> '' THEN tool_call_id
 WHEN channel IN ('omp','pi') AND json_type(body,'$.toolCallId') = 'text' THEN json_extract(body,'$.toolCallId')
 WHEN channel IN ('codex_hook','claude_hook') AND json_type(body,'$.tool_use_id') = 'text' THEN json_extract(body,'$.tool_use_id')
 WHEN channel = 'codex_stream' AND json_type(body,'$.item.id') = 'text' THEN json_extract(body,'$.item.id')
 ELSE '' END AS call_id,
 CASE WHEN tool_name <> '' THEN tool_name
 WHEN channel IN ('omp','pi') AND json_type(body,'$.toolName') = 'text' THEN json_extract(body,'$.toolName')
 WHEN channel IN ('codex_hook','claude_hook','gemini_hook') AND json_type(body,'$.tool_name') = 'text' THEN json_extract(body,'$.tool_name')
 WHEN channel = 'codex_stream' AND json_type(body,'$.item.tool_name') = 'text' THEN json_extract(body,'$.item.tool_name')
 WHEN channel = 'codex_stream' AND json_type(body,'$.item.tool') = 'text' THEN json_extract(body,'$.item.tool')
 WHEN channel = 'codex_stream' AND json_type(body,'$.item.type') = 'text' THEN json_extract(body,'$.item.type')
 ELSE '' END AS tool,
 CASE WHEN type IN ('tool_call','PreToolUse') THEN 'proposal'
 WHEN type IN ('tool_execution_start','item.started','BeforeTool','tool.execute.before') THEN 'start'
 WHEN type IN ('tool_result','tool_execution_end','PostToolUse','PostToolUseFailure','item.completed','AfterTool','tool.execute.after','tool.error','codex_tool_outcome') THEN 'result'
 WHEN type = 'tool_execution_update' THEN 'update' ELSE 'approval' END AS stage,
 CASE
 WHEN type IN ('tool_execution_start','tool_execution_update','tool.execute.before','tool.execute.after') THEN body -> '$.args'
 WHEN type = 'tool.error' THEN body -> '$.input'
 WHEN type IN ('tool_call','tool_result') THEN body -> '$.input'
 WHEN type IN ('PreToolUse','PermissionRequest','PostToolUse','PostToolUseFailure','BeforeTool','AfterTool','codex_tool_outcome') THEN body -> '$.tool_input'
 WHEN type IN ('item.started','item.completed') THEN CASE json_extract(body,'$.item.type')
 WHEN 'command_execution' THEN CASE WHEN json_type(body,'$.item.command') = 'text' THEN json_object('command',json_extract(body,'$.item.command')) END
 WHEN 'mcp_tool_call' THEN body -> '$.item.arguments'
 WHEN 'web_search' THEN CASE WHEN json_type(body,'$.item.action') IS NOT NULL THEN body -> '$.item.action'
 WHEN json_type(body,'$.item.query') IS NOT NULL THEN json_object('query',json(body -> '$.item.query')) END
 WHEN 'file_change' THEN CASE WHEN json_type(body,'$.item.changes') IS NOT NULL THEN json_object('changes',json(body -> '$.item.changes')) END
 WHEN 'collab_tool_call' THEN CASE WHEN json_type(body,'$.item.prompt') IS NOT NULL THEN json_object('prompt',json(body -> '$.item.prompt')) END
 END END AS input_json,
 CASE WHEN type IN ('tool_execution_start','item.started','BeforeTool','tool.execute.before') THEN 4
 WHEN type = 'tool_execution_update' THEN 3
 WHEN type IN ('tool_result','PostToolUse','PostToolUseFailure','item.completed','AfterTool','tool.execute.after','tool.error') THEN 2 ELSE 1 END AS input_priority,
 CASE WHEN channel = 'claude_hook' AND type = 'PostToolUseFailure' THEN 1
 WHEN channel = 'claude_hook' AND type = 'PostToolUse' THEN 0
 WHEN channel = 'opencode' AND type = 'tool.error' THEN 1
 WHEN channel = 'opencode' AND type = 'tool.execute.after' THEN 0
 WHEN channel = 'gemini_hook' AND type = 'AfterTool' THEN CASE WHEN json_type(body,'$.tool_response.error') = 'object' THEN 1 ELSE 0 END
 WHEN json_type(body,'$.isError') IN ('true','false') THEN json_extract(body,'$.isError')
 WHEN json_type(body,'$.result.isError') IN ('true','false') THEN json_extract(body,'$.result.isError')
 WHEN json_type(body,'$.tool_response.isError') IN ('true','false') THEN json_extract(body,'$.tool_response.isError')
 WHEN json_type(body,'$.item.result.isError') IN ('true','false') THEN json_extract(body,'$.item.result.isError') END AS tool_error,
 CASE WHEN json_type(body,'$.exit_code') = 'integer' THEN json_extract(body,'$.exit_code')
 WHEN json_type(body,'$.exitCode') = 'integer' THEN json_extract(body,'$.exitCode')
 WHEN json_type(body,'$.details.exitCode') = 'integer' THEN json_extract(body,'$.details.exitCode')
 WHEN json_type(body,'$.details.exit_code') = 'integer' THEN json_extract(body,'$.details.exit_code')
 WHEN json_type(body,'$.result.exitCode') = 'integer' THEN json_extract(body,'$.result.exitCode')
 WHEN json_type(body,'$.result.exit_code') = 'integer' THEN json_extract(body,'$.result.exit_code')
 WHEN json_type(body,'$.result.details.exitCode') = 'integer' THEN json_extract(body,'$.result.details.exitCode')
 WHEN json_type(body,'$.result.details.exit_code') = 'integer' THEN json_extract(body,'$.result.details.exit_code')
 WHEN json_type(body,'$.tool_response.exit_code') = 'integer' THEN json_extract(body,'$.tool_response.exit_code')
 WHEN json_type(body,'$.tool_response.exitCode') = 'integer' THEN json_extract(body,'$.tool_response.exitCode')
 WHEN json_type(body,'$.item.exit_code') = 'integer' THEN json_extract(body,'$.item.exit_code')
 WHEN channel = 'opencode' AND json_type(body,'$.metadata.exit') = 'integer' THEN json_extract(body,'$.metadata.exit') END AS exit_code,
 CASE WHEN channel = 'pi' AND json_type(body,'$.durationMs') IN ('integer','real') THEN json_extract(body,'$.durationMs')
 WHEN channel IN ('claude_hook','codex_hook') AND json_type(body,'$.duration_ms') IN ('integer','real') THEN json_extract(body,'$.duration_ms')
 WHEN channel = 'opencode' AND json_type(body,'$.time.end') IN ('integer','real') AND json_type(body,'$.time.start') IN ('integer','real')
 THEN json_extract(body,'$.time.end') - json_extract(body,'$.time.start')
 WHEN json_type(body,'$.details.wallTimeMs') IN ('integer','real') THEN json_extract(body,'$.details.wallTimeMs')
 WHEN json_type(body,'$.result.details.wallTimeMs') IN ('integer','real') THEN json_extract(body,'$.result.details.wallTimeMs') END AS duration_ms,
 CASE WHEN json_type(body,'$.approved') IN ('true','false') THEN json_extract(body,'$.approved') END AS approved
 FROM native
 WHERE body IS NOT NULL AND type <> 'turn.started' AND (channel <> 'codex_stream' OR
 json_extract(body,'$.item.type') IN ('command_execution','mcp_tool_call','web_search','file_change','collab_tool_call'))
), keyed AS (
 SELECT sequence, id, received_at, session_id, harness, source_session_id, source_timestamp,
 agent_id, parent_agent_id, channel, type, call_id, tool, stage, input_json, input_priority,
 tool_error,
 CASE WHEN typeof(exit_code) = 'integer' THEN exit_code END AS exit_code,
 CASE WHEN duration_ms BETWEEN 0 AND 1.7976931348623157e308 THEN duration_ms END AS duration_ms,
 approved,
 json_array(session_id,harness,channel,source_session_id,agent_id,
 CASE WHEN channel = 'codex_stream' THEN json_array(turn_generation,CASE WHEN turn_generation = 0 THEN turn_id ELSE '' END) ELSE '' END,
 call_id,CASE WHEN call_id = '' THEN sequence ELSE 0 END) AS identity
 FROM observations
)`
}

// actionKeyedColumns are the materialized observation columns, in keyed order.
const actionKeyedColumns = `sequence, id, received_at, session_id, harness, source_session_id, source_timestamp,
 agent_id, parent_agent_id, channel, type, call_id, tool, stage, input_json, input_priority,
 tool_error, exit_code, duration_ms, approved, identity`

// actionProjection correlates stored observations. Filters apply to the
// action_observations table (session_id, agent_id, sequence, identity) and
// must only remove whole identities or bound sequence, as live scopes did.
// Event metadata is read from events, the single source of truth; the
// observation row supplies only what was derived from the payload.
func actionProjection(filter string) string { return actionProjectionWith(filter, true) }

// actionProjectionWith(filter, false) is for stored views: an older SQLite
// parses every view when it opens a database, and MATERIALIZED (3.35+) would
// make the whole database unreadable to it. Views trade speed for that.
func actionProjectionWith(filter string, materialized bool) string {
	// MATERIALIZED: the live projection's window functions forced this; without
	// it SQLite inlines keyed into each of the seven stage joins (measured 15x
	// slower at 1k events, quadratic beyond).
	hint := "MATERIALIZED "
	if !materialized {
		hint = ""
	}
	return `WITH keyed AS ` + hint + `(
 SELECT o.sequence, o.id, e.received_at, o.session_id, o.harness, o.source_session_id, e.source_timestamp,
 o.agent_id, o.parent_agent_id, o.channel, o.type, o.call_id, o.tool, o.stage, o.input_json, o.input_priority,
 o.tool_error, o.exit_code, o.duration_ms, o.approved, o.identity
 FROM action_observations o JOIN events e ON e.sequence = o.sequence WHERE 1 = 1` + filter + `
)` + actionTailSQL
}

const actionTailSQL = `, grouped AS (
 SELECT identity, min(sequence) AS anchor,
 min(CASE WHEN stage = 'proposal' THEN sequence END) AS proposal,
 min(CASE WHEN stage = 'start' THEN sequence END) AS start,
 min(CASE WHEN stage = 'result' THEN sequence END) AS result,
 min(CASE WHEN type IN ('tool_execution_end','codex_tool_outcome') THEN sequence END) AS ending,
 max(CASE WHEN stage = 'approval' THEN sequence END) AS approval,
 max(CASE WHEN stage = 'update' THEN sequence END) AS updating
 FROM keyed GROUP BY identity
), inputs AS (
 SELECT identity, sequence, input_json,
 row_number() OVER (PARTITION BY identity ORDER BY input_priority DESC, sequence) AS preference
 FROM keyed WHERE input_json IS NOT NULL
)`

// A bounded observation contains no producer payload, context, or result body.
type actionObservation struct {
	model.Evidence
	ToolError  *bool    `json:"tool_error"`
	ExitCode   *int     `json:"exit_code"`
	DurationMS *float64 `json:"duration_ms"`
	Approved   *bool    `json:"approved"`
}

type projectedAction struct {
	model.Action
	input    json.RawMessage
	inputID  string
	proposal *actionObservation
	start    *actionObservation
	result   *actionObservation
	ending   *actionObservation
	approval *actionObservation
	update   *actionObservation
}

func observationSQL(alias string) string {
	// SQLite's default JSON real formatting loses significant digits; preserve
	// the producer's float64 value through the observation JSON round trip.
	return `CASE WHEN ` + alias + `.id IS NOT NULL THEN json_object('id',` + alias + `.id,'sequence',` + alias + `.sequence,'type',` + alias + `.type,'received_at',` + alias + `.received_at,'source_timestamp',` + alias + `.source_timestamp,'tool_error',CASE ` + alias + `.tool_error WHEN 0 THEN json('false') WHEN 1 THEN json('true') END,'exit_code',` + alias + `.exit_code,'duration_ms',json(CASE WHEN ` + alias + `.duration_ms IS NULL THEN 'null' ELSE printf('%!.17g',` + alias + `.duration_ms) END),'approved',CASE ` + alias + `.approved WHEN 0 THEN json('false') WHEN 1 THEN json('true') END) END`
}

func actionSelect(includeInput bool) string {
	input, joins := "NULL,''", ""
	if includeInput {
		input = "i.input_json,coalesce(ie.id,'')"
		joins = `
 LEFT JOIN inputs i ON i.identity = g.identity AND i.preference = 1
 LEFT JOIN keyed ie ON ie.sequence = i.sequence`
	}
	return ` SELECT a.id,a.sequence,a.session_id,a.harness,a.channel,a.source_session_id,a.agent_id,a.parent_agent_id,a.call_id,
 coalesce(nullif(st.tool,''),nullif(p.tool,''),nullif(r.tool,''),a.tool),
 ` + observationSQL("a") + `,` + observationSQL("p") + `,` + observationSQL("st") + `,` + observationSQL("r") + `,` + observationSQL("en") + `,` + observationSQL("ap") + `,` + observationSQL("up") + `,` + input + `
 FROM grouped g JOIN keyed a ON a.sequence = g.anchor
 LEFT JOIN keyed p ON p.sequence = g.proposal
 LEFT JOIN keyed st ON st.sequence = g.start
 LEFT JOIN keyed r ON r.sequence = g.result
 LEFT JOIN keyed en ON en.sequence = g.ending
 LEFT JOIN keyed ap ON ap.sequence = g.approval
 LEFT JOIN keyed up ON up.sequence = g.updating` + joins
}

var actionSelectSQL = actionSelect(true)

func scanAction(row scanner) (projectedAction, error) {
	var a projectedAction
	var refs [7]sql.NullString
	var input sql.NullString
	err := row.Scan(&a.ID, &a.Sequence, &a.SessionID, &a.Harness, &a.Channel, &a.SourceSessionID, &a.AgentID, &a.ParentAgentID, &a.ToolCallID, &a.ToolName,
		&refs[0], &refs[1], &refs[2], &refs[3], &refs[4], &refs[5], &refs[6], &input, &a.inputID)
	if err != nil {
		return a, err
	}
	observations := [7]*actionObservation{}
	for n, ref := range refs {
		if !ref.Valid {
			continue
		}
		var observation actionObservation
		if err := json.Unmarshal([]byte(ref.String), &observation); err != nil {
			return a, fmt.Errorf("decode action observation: %w", err)
		}
		observations[n] = &observation
	}
	a.FirstObserved = observations[0].Evidence
	a.proposal, a.start, a.result, a.ending, a.approval, a.update = observations[1], observations[2], observations[3], observations[4], observations[5], observations[6]
	a.State = "proposed"
	if a.proposal != nil {
		ref := a.proposal.Evidence
		a.Proposed = &ref
	}
	if a.approval != nil && a.approval.Approved != nil && !*a.approval.Approved {
		a.State = "denied"
	}
	if a.update != nil {
		// Progress proves execution was observed, but not its start time.
		a.State = "started"
	}
	if a.start != nil {
		ref := a.start.Evidence
		a.Started = &ref
		a.State = "started"
	}
	if a.result != nil {
		ref := a.result.Evidence
		a.Result = &ref
		a.State = "result_observed"
	}
	// Prefer terminal metadata, without inventing success or an exit status.
	for _, ref := range []*actionObservation{a.result, a.ending} {
		if ref == nil {
			continue
		}
		if ref.ToolError != nil {
			a.ToolError = ref.ToolError
		}
		if ref.ExitCode != nil {
			a.ExitCode = ref.ExitCode
		}
		if ref.DurationMS != nil {
			a.ReportedDurationMS = ref.DurationMS
		}
	}
	if a.start != nil && a.result != nil {
		start, e1 := time.Parse(time.RFC3339Nano, a.start.ReceivedAt)
		end, e2 := time.Parse(time.RFC3339Nano, a.result.ReceivedAt)
		if e1 == nil && e2 == nil && !end.Before(start) {
			value := end.Sub(start).Nanoseconds()
			a.ObservationIntervalNS = &value
		}
	}
	a.Evidence = []model.Evidence{a.FirstObserved}
	for _, ref := range []*actionObservation{a.proposal, a.start, a.result, a.ending, a.approval, a.update} {
		if ref == nil {
			continue
		}
		found := false
		for _, existing := range a.Evidence {
			if existing.ID == ref.ID {
				found = true
				break
			}
		}
		if !found {
			a.Evidence = append(a.Evidence, ref.Evidence)
		}
	}
	if input.Valid {
		a.input = json.RawMessage(input.String)
	}
	a.Preview = actionPreview(a.input)
	return a, nil
}

func actionPreview(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var command struct {
		Command string `json:"command"`
	}
	text := string(input)
	if json.Unmarshal(input, &command) == nil && command.Command != "" {
		text = command.Command
	}
	var out strings.Builder
	count := 0
	for _, r := range text {
		if count == 160 {
			break
		}
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			r = ' '
		}
		out.WriteRune(r)
		count++
	}
	return out.String()
}

// rareSearchMatches is where a search switches from materializing its
// full-text matches to testing anchors in order.
var rareSearchMatches = 2000

func (s *Store) Actions(ctx context.Context, q model.ActionQuery) ([]model.Action, error) {
	if q.After < 0 || q.ThroughSequence < 0 || q.Limit < 0 || q.Limit > 10000 {
		return nil, fmt.Errorf("action cursor, boundary, or limit: %w", model.ErrInvalid)
	}
	if q.Limit == 0 {
		q.Limit = 50
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin action snapshot: %w", err)
	}
	defer tx.Rollback()
	if q.SessionID != "" {
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id = ?", q.SessionID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("action session: %w", model.ErrNotFound)
		}
		if err != nil {
			return nil, fmt.Errorf("look up action session: %w", err)
		}
	}
	// Session and agent are identity partitions, so candidates are chosen per
	// identity first: anchors (first observations) in sequence order, narrowed
	// by indexed supersets of the exact filters. Only those identities are then
	// correlated, with the original exact filters applied unchanged.
	filter := ""
	filterArgs := make([]any, 0, 3)
	for _, f := range []struct{ column, value string }{{"session_id", q.SessionID}, {"agent_id", q.AgentID}} {
		if f.value != "" {
			filter += " AND c." + f.column + " = ?"
			filterArgs = append(filterArgs, f.value)
		}
	}
	bound := ""
	var boundArgs []any
	if q.ThroughSequence > 0 {
		bound = " AND x.sequence <= ?"
		boundArgs = []any{q.ThroughSequence}
	}
	narrow := ""
	var narrowArgs []any
	if q.ToolName != "" {
		narrow += " AND EXISTS (SELECT 1 FROM action_observations x WHERE x.identity = c.identity AND x.tool = ?" + bound + ")"
		narrowArgs = append(append(narrowArgs, q.ToolName), boundArgs...)
	}
	// Indexed text prefilter: the effective input is one of the identity's
	// observation inputs, and search_text holds each of their folded values.
	for _, needle := range []string{strings.ToLower(q.Search), strings.ToLower(q.Command)} {
		if needle == "" {
			continue
		}
		phrase := `"` + strings.ReplaceAll(needle, `"`, `""`) + `"`
		rare := false
		if utf8.RuneCountInString(needle) >= 3 {
			// The plan depends on selectivity. A rare needle's matches are
			// few: materialize them once (uncorrelated). A common needle has
			// so many that materializing them all dominates (595 ms at 1M
			// events): walk anchors in order and test each instead, which
			// stops as soon as a page is full. Both are supersets of the
			// exact filters applied afterwards.
			var probed int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM (SELECT rowid FROM action_search WHERE action_search MATCH ? LIMIT ?)", phrase, rareSearchMatches).Scan(&probed); err != nil {
				return nil, fmt.Errorf("probe action search: %w", err)
			}
			rare = probed < rareSearchMatches
		}
		if rare {
			narrow += " AND c.identity IN (SELECT x.identity FROM action_observations x WHERE x.sequence IN (SELECT rowid FROM action_search WHERE action_search MATCH ?)" + bound + ")"
			narrowArgs = append(append(narrowArgs, phrase), boundArgs...)
		} else {
			narrow += " AND EXISTS (SELECT 1 FROM action_observations x WHERE x.identity = c.identity" + bound + " AND instr(x.search_text, ?) > 0)"
			narrowArgs = append(append(narrowArgs, boundArgs...), needle)
		}
	}
	batch := q.Limit
	if q.Search != "" || q.Command != "" || q.ToolName != "" {
		batch = max(q.Limit, 256) // Exact filters may still reject candidates.
	}
	candidateSQL := "SELECT c.identity, c.sequence FROM action_observations c WHERE c.anchor = 1 AND c.sequence > ?"
	if q.ThroughSequence > 0 {
		candidateSQL += " AND c.sequence <= ?"
	}
	candidateSQL += filter + narrow + " ORDER BY c.sequence LIMIT ?"
	scope := " AND o.identity IN (SELECT value FROM json_each(?))"
	if q.ThroughSequence > 0 {
		scope += " AND o.sequence <= ?"
	}
	query := actionProjection(scope) + actionSelectSQL + " WHERE 1 = 1"
	exact := []any{}
	if q.ToolName != "" {
		query += " AND coalesce(nullif(st.tool,''),nullif(p.tool,''),nullif(r.tool,''),a.tool) = ?"
		exact = append(exact, q.ToolName)
	}
	if q.Command != "" {
		query += ` AND json_type(i.input_json,'$.command') = 'text' AND json_extract(i.input_json,'$.command') = ?`
		exact = append(exact, q.Command)
	}
	query += " ORDER BY a.sequence"
	actions := make([]model.Action, 0)
	after := q.After
	for len(actions) < q.Limit {
		args := []any{after}
		if q.ThroughSequence > 0 {
			args = append(args, q.ThroughSequence)
		}
		args = append(append(append(args, filterArgs...), narrowArgs...), batch)
		rows, err := tx.QueryContext(ctx, candidateSQL, args...)
		if err != nil {
			return nil, fmt.Errorf("select action candidates: %w", err)
		}
		identities := []string{}
		for rows.Next() {
			var identity string
			if err := rows.Scan(&identity, &after); err != nil {
				rows.Close()
				return nil, fmt.Errorf("read action candidate: %w", err)
			}
			identities = append(identities, identity)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("finish action candidates: %w", err)
		}
		if len(identities) == 0 {
			break
		}
		encoded, _ := json.Marshal(identities)
		args = []any{string(encoded)}
		if q.ThroughSequence > 0 {
			args = append(args, q.ThroughSequence)
		}
		// Searching streams only the selected canonical inputs. Go's Unicode
		// folding is not SQLite's ASCII-only lower(); wildcard characters have
		// no special interpretation.
		if err := func() error {
			rows, err := tx.QueryContext(ctx, query, append(args, exact...)...)
			if err != nil {
				return fmt.Errorf("project actions: %w", err)
			}
			defer rows.Close()
			for rows.Next() && len(actions) < q.Limit {
				action, err := scanAction(rows)
				if err != nil {
					return fmt.Errorf("read action: %w", err)
				}
				if q.Search != "" && !actionInputMatches(action.input, q.Search) {
					continue
				}
				actions = append(actions, action.Action)
			}
			if err := rows.Err(); err != nil {
				return fmt.Errorf("finish actions: %w", err)
			}
			return nil
		}(); err != nil {
			return nil, err
		}
		if len(identities) < batch {
			break
		}
	}
	return actions, nil
}

func actionInputMatches(input json.RawMessage, search string) bool {
	if len(input) == 0 {
		return false
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return false
	}
	needle := strings.ToLower(search)
	var matches func(any) bool
	matches = func(v any) bool {
		switch v := v.(type) {
		case string:
			return strings.Contains(strings.ToLower(v), needle)
		case json.Number:
			return strings.Contains(string(v), needle)
		case bool:
			return strings.Contains(fmt.Sprint(v), needle)
		case []any:
			for _, child := range v {
				if matches(child) {
					return true
				}
			}
		case map[string]any:
			for _, child := range v {
				if matches(child) {
					return true
				}
			}
		}
		return false
	}
	return matches(value)
}

func (s *Store) Action(ctx context.Context, id string, opts model.ActionOptions) (model.ActionDetail, error) {
	if strings.TrimSpace(id) == "" {
		return model.ActionDetail{}, fmt.Errorf("action ID: %w", model.ErrInvalid)
	}
	if opts.ThroughSequence < 0 {
		return model.ActionDetail{}, fmt.Errorf("action boundary: %w", model.ErrInvalid)
	}
	if opts.IncludeOutput && (opts.OutputLimit < 0 || opts.OutputLimit > 1048576) {
		return model.ActionDetail{}, fmt.Errorf("action output limit: %w", model.ErrInvalid)
	}
	if opts.OutputLimit == 0 {
		opts.OutputLimit = 8192
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return model.ActionDetail{}, fmt.Errorf("begin action snapshot: %w", err)
	}
	defer tx.Rollback()
	// Resolve the event's full window partition first. Retain every turn and
	// channel within it so an arbitrary event ID cannot become a new anchor.
	var sessionID, harness, sourceSessionID, agentID string
	err = tx.QueryRowContext(ctx, "SELECT session_id,harness,source_session_id,agent_id FROM events WHERE id = ?", id).Scan(&sessionID, &harness, &sourceSessionID, &agentID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ActionDetail{}, fmt.Errorf("action: %w", model.ErrNotFound)
	}
	if err != nil {
		return model.ActionDetail{}, fmt.Errorf("look up action scope: %w", err)
	}
	scope := " AND o.session_id = ? AND o.harness = ? AND o.source_session_id = ? AND o.agent_id = ?"
	args := make([]any, 0, 6)
	args = append(args, sessionID, harness, sourceSessionID, agentID)
	if opts.ThroughSequence > 0 {
		scope += " AND o.sequence <= ?"
		args = append(args, opts.ThroughSequence)
	}
	args = append(args, id)
	a, err := scanAction(tx.QueryRowContext(ctx, actionProjection(scope)+actionSelectSQL+" WHERE a.id = ?", args...))
	if errors.Is(err, sql.ErrNoRows) {
		return model.ActionDetail{}, fmt.Errorf("action: %w", model.ErrNotFound)
	}
	if err != nil {
		return model.ActionDetail{}, fmt.Errorf("read action: %w", err)
	}
	detail := model.ActionDetail{Action: a.Action}
	if opts.IncludeInput {
		detail.Input, detail.InputEventID = a.input, a.inputID
		if a.proposal != nil && a.proposal.ID != a.inputID {
			var requested sql.NullString
			if err := tx.QueryRowContext(ctx, actionProposalInputSQL, a.proposal.ID).Scan(&requested); err != nil {
				return model.ActionDetail{}, fmt.Errorf("read requested action input: %w", err)
			}
			if requested.Valid && !sameActionInput(json.RawMessage(requested.String), a.input) {
				detail.RequestedInput, detail.RequestedInputEventID = json.RawMessage(requested.String), a.proposal.ID
			}
		}
	}
	if opts.IncludeOutput {
		// The raw end result can differ from a transformed tool_result. Prefer
		// that explicit original output; an update is only a last-resort partial.
		candidates := []*actionObservation{a.ending, a.result}
		if a.result == nil {
			candidates = append(candidates, a.update)
		}
		for _, candidate := range candidates {
			if candidate == nil {
				continue
			}
			out, err := actionOutput(ctx, tx, candidate.ID, opts.OutputLimit, candidate == a.update)
			if err != nil {
				return model.ActionDetail{}, err
			}
			if out != nil {
				detail.Output = out
				break
			}
		}
	}
	return detail, nil
}

func sameActionInput(left, right json.RawMessage) bool {
	var a, b any
	leftDecoder := json.NewDecoder(bytes.NewReader(left))
	leftDecoder.UseNumber()
	rightDecoder := json.NewDecoder(bytes.NewReader(right))
	rightDecoder.UseNumber()
	if leftDecoder.Decode(&a) != nil || rightDecoder.Decode(&b) != nil {
		return bytes.Equal(left, right)
	}
	return reflect.DeepEqual(a, b)
}

// Only --input needs proposal arguments in addition to the effective input.
// Keep these potentially large values out of every observation's metadata.
const actionProposalInputSQL = `WITH source AS (
 SELECT type, ` + projectionBodySQL + ` AS body
 FROM events WHERE id = ?
) SELECT CASE
 WHEN type = 'tool_call' THEN body -> '$.input'
 WHEN type = 'PreToolUse' THEN body -> '$.tool_input'
 END FROM source`

// Output is rendered inside SQLite before transferring a bounded byte prefix.
// Only named output fields are eligible; no search through arbitrary payloads.
const actionOutputSQL = `WITH source AS (
 SELECT type, ` + projectionBodySQL + ` AS body
 FROM events WHERE id = ?
), value AS (
 SELECT CASE type
 WHEN 'tool_execution_end' THEN body -> '$.result'
 WHEN 'tool_result' THEN body -> '$.content'
 WHEN 'tool_execution_update' THEN body -> '$.partialResult'
 WHEN 'PostToolUse' THEN body -> '$.tool_response'
 WHEN 'PostToolUseFailure' THEN body -> '$.error'
 WHEN 'tool.execute.after' THEN body -> '$.output'
 WHEN 'tool.error' THEN body -> '$.error'
 WHEN 'AfterTool' THEN CASE WHEN json_type(body,'$.tool_response.error.message') = 'text'
 THEN body -> '$.tool_response.error.message' ELSE body -> '$.tool_response.llmContent' END
 WHEN 'item.completed' THEN CASE
 WHEN json_type(body,'$.item.aggregated_output') IS NOT NULL THEN body -> '$.item.aggregated_output'
 WHEN json_type(body,'$.item.result') IS NOT NULL THEN body -> '$.item.result'
 WHEN json_type(body,'$.item.results') IS NOT NULL THEN body -> '$.item.results'
 WHEN json_type(body,'$.item.output') IS NOT NULL THEN body -> '$.item.output' END
 END AS raw FROM source
), content AS (
 SELECT CASE WHEN json_type(raw,'$.content') IS NOT NULL THEN raw -> '$.content' ELSE raw END AS raw FROM value
), rendered AS (
 SELECT CASE WHEN json_type(raw) = 'text' THEN json_extract(raw,'$')
 WHEN json_type(raw) = 'array' AND NOT EXISTS (
 SELECT 1 FROM json_each(raw) WHERE CASE WHEN type = 'object' THEN json_type(value,'$.text') END IS NOT 'text') THEN
 coalesce((SELECT group_concat(json_extract(value,'$.text'),char(10)) FROM json_each(raw)),'')
 ELSE raw END AS text,
 CASE WHEN json_type(raw) = 'text' OR (json_type(raw) = 'array' AND NOT EXISTS (
 SELECT 1 FROM json_each(raw) WHERE CASE WHEN type = 'object' THEN json_type(value,'$.text') END IS NOT 'text')) THEN 'text' ELSE 'json' END AS format
 FROM content WHERE raw IS NOT NULL
) SELECT substr(CAST(text AS BLOB),1,?),length(CAST(text AS BLOB)),format FROM rendered`

func actionOutput(ctx context.Context, tx *sql.Tx, id string, limit int, partial bool) (*model.ActionOutput, error) {
	return scanActionOutput(tx.QueryRowContext(ctx, actionOutputSQL, id, limit), id, limit, partial)
}

// scanActionOutput reads one actionOutputSQL row. Callers that read many
// outputs prepare the statement once: parsing it costs milliseconds, more
// than running it.
func scanActionOutput(row *sql.Row, id string, limit int, partial bool) (*model.ActionOutput, error) {
	var prefix []byte
	var size int
	var format string
	err := row.Scan(&prefix, &size, &format)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read action output: %w", err)
	}
	for len(prefix) > 0 && !utf8.Valid(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	return &model.ActionOutput{EventID: id, Text: string(prefix), Format: format, Partial: partial, Truncated: size > len(prefix), CapturedBytes: size, LimitBytes: limit}, nil
}
