package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/report"
)

// SessionReport projects metadata only from one SQLite read transaction. Mutable
// session end metadata has no event sequence and is deliberately not historical
// evidence: only bounded capture.ended/capture.failed observations establish end.
func (s *Store) SessionReport(ctx context.Context, q report.Query) (report.Snapshot, error) {
	if strings.TrimSpace(q.SessionID) == "" || q.ThroughSequence < 0 {
		return report.Snapshot{}, fmt.Errorf("session report selection: %w", model.ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return report.Snapshot{}, fmt.Errorf("begin session report: %w", err)
	}
	defer tx.Rollback()
	usage := cost.Snapshot{Records: []cost.Record{}}
	if q.IncludeUsage {
		usage, err = costSnapshotTx(ctx, tx, cost.Selection{SessionIDs: []string{q.SessionID}, ThroughSequence: q.ThroughSequence})
	} else {
		watermark := "SELECT coalesce(max(sequence),0) FROM events"
		var args []any
		if q.ThroughSequence > 0 {
			watermark += " WHERE sequence <= ?"
			args = append(args, q.ThroughSequence)
		}
		err = tx.QueryRowContext(ctx, watermark, args...).Scan(&usage.ThroughSequence)
	}
	if err != nil {
		return report.Snapshot{}, fmt.Errorf("read report snapshot: %w", err)
	}
	out := report.Snapshot{ProjectionVersion: report.Version, ThroughSequence: usage.ThroughSequence,
		Tools: []report.Tool{}, Agents: []report.Agent{}, Observations: []report.Observation{}, Unsupported: []report.EventCount{},
		Entries: []report.Entry{}, UsageRecords: usage.Records}
	out.Execution, err = scanSession(tx.QueryRowContext(ctx, `SELECT s.id,s.harness,s.source_session_id,s.harness_version,s.adapter_version,s.working_directory,'','',NULL,
		(SELECT count(*) FROM events e WHERE e.session_id = s.id AND e.sequence <= ?) FROM sessions s WHERE s.id = ?`, out.ThroughSequence, q.SessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return report.Snapshot{}, fmt.Errorf("session report: %w", model.ErrNotFound)
	}
	if err != nil {
		return report.Snapshot{}, fmt.Errorf("read report execution: %w", err)
	}
	builder := reportBuilder{out: &out, agents: map[string]*report.Agent{}, parentEvidence: map[string]map[string]model.Evidence{}, tools: map[string]*report.Tool{}, observations: map[string]*report.Observation{}, unsupported: map[string]int64{}}
	if err := builder.events(ctx, tx, q.SessionID, q.IncludeEntries); err != nil {
		return report.Snapshot{}, err
	}
	if err := builder.actions(ctx, tx, q); err != nil {
		return report.Snapshot{}, err
	}
	builder.finish()
	if err := tx.Commit(); err != nil {
		return report.Snapshot{}, fmt.Errorf("finish session report: %w", err)
	}
	return out, nil
}

type reportBuilder struct {
	out            *report.Snapshot
	agents         map[string]*report.Agent
	parentEvidence map[string]map[string]model.Evidence
	tools          map[string]*report.Tool
	observations   map[string]*report.Observation
	unsupported    map[string]int64
	captureStart   *model.Evidence
	captureEnd     *model.Evidence
}

func reportAgentKey(source, agent string) string { return costKey(source, agent) }

func (b *reportBuilder) observation(kind string, evidence model.Evidence, state, eventType string) {
	f := b.observations[kind]
	if f == nil {
		f = &report.Observation{Kind: kind, Evidence: []model.Evidence{}, ActionState: state, EventType: eventType}
		b.observations[kind] = f
	}
	f.Count++
	if f.EventType != eventType {
		f.EventType = ""
	}
	// Keep the earliest bounded sample even when aggregates are visited by key.
	f.Evidence = append(f.Evidence, evidence)
	sort.Slice(f.Evidence, func(i, j int) bool { return f.Evidence[i].Sequence < f.Evidence[j].Sequence })
	if len(f.Evidence) > 5 {
		f.Evidence = f.Evidence[:5]
	}
}

// This projection returns only indexed identities and explicitly typed scalar
// metadata. No payload, message, input, output, header or error text is scanned.
const reportEventsSQL = `WITH native AS (
 SELECT sequence,id,received_at,source_timestamp,harness,source_session_id,agent_id,parent_agent_id,turn_id,type,
 ` + projectionBodySQL + ` AS body
 FROM events WHERE session_id = ? AND sequence <= ?
) SELECT sequence,id,received_at,source_timestamp,harness,source_session_id,agent_id,parent_agent_id,turn_id,type,
 CASE WHEN body IS NULL THEN 'raw_only' WHEN json_type(body,'$.item.type') = 'text' THEN CASE json_extract(body,'$.item.type')
 WHEN 'command_execution' THEN 'action' WHEN 'mcp_tool_call' THEN 'action' WHEN 'web_search' THEN 'action'
 WHEN 'file_change' THEN 'action' WHEN 'collab_tool_call' THEN 'action'
 WHEN 'agent_message' THEN 'content' WHEN 'reasoning' THEN 'content' WHEN 'todo_list' THEN 'content' ELSE 'unknown' END ELSE 'unknown' END,
 CASE WHEN type = 'capture.ended' AND json_type(body,'$.exit_code') = 'integer'
 AND typeof(json_extract(body,'$.exit_code')) = 'integer' THEN json_extract(body,'$.exit_code') END,
 CASE WHEN type = 'capture.ended' AND json_type(body,'$.capture_error') = 'true' THEN 1 ELSE 0 END,
 CASE WHEN harness IN ('omp','pi') AND type = 'message_end' AND json_extract(body,'$.message.role') = 'assistant'
 AND json_extract(body,'$.message.stopReason') = 'aborted' THEN 1 ELSE 0 END
 FROM native ORDER BY sequence`

func (b *reportBuilder) events(ctx context.Context, tx *sql.Tx, session string, entries bool) error {
	rows, err := tx.QueryContext(ctx, reportEventsSQL, session, b.out.ThroughSequence)
	if err != nil {
		return fmt.Errorf("project report events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e report.Entry
		var harness, item string
		var exit sql.NullInt64
		var captureError, interrupted bool
		if err := rows.Scan(&e.Sequence, &e.ID, &e.ReceivedAt, &e.SourceTimestamp, &harness, &e.SourceSessionID, &e.AgentID, &e.ParentAgentID, &e.TurnID, &e.Type, &item, &exit, &captureError, &interrupted); err != nil {
			return fmt.Errorf("read report event: %w", err)
		}
		if b.out.FirstObserved == nil {
			first := e.Evidence
			b.out.FirstObserved = &first
		}
		last := e.Evidence
		b.out.LastObserved = &last
		key := reportAgentKey(e.SourceSessionID, e.AgentID)
		a := b.agents[key]
		if a == nil {
			a = &report.Agent{SourceSessionID: e.SourceSessionID, ID: e.AgentID, ParentIDs: []string{}, FirstObserved: e.Evidence}
			b.agents[key] = a
		}
		a.Events++
		a.LastObserved = e.Evidence
		if e.ParentAgentID != "" {
			found := false
			for _, parent := range a.ParentIDs {
				if parent == e.ParentAgentID {
					found = true
					break
				}
			}
			if !found {
				a.ParentIDs = append(a.ParentIDs, e.ParentAgentID)
				if b.parentEvidence[key] == nil {
					b.parentEvidence[key] = map[string]model.Evidence{}
				}
				b.parentEvidence[key][e.ParentAgentID] = e.Evidence
			}
		}
		if item == "raw_only" {
			b.unsupported["unprojectable_payload"]++
			continue
		}
		kind, known := reportEventKind(harness, e.Type, item)
		if interrupted {
			kind = "interruption"
		}
		if !known {
			b.unsupported[e.Type]++
		}
		if kind == "" {
			continue
		}
		e.Kind = kind
		switch e.Type {
		case "capture.started":
			if b.captureStart == nil {
				ref := e.Evidence
				b.captureStart = &ref
				b.out.Execution.StartedAt = e.ReceivedAt
			}
		case "capture.ended", "capture.failed":
			if b.captureEnd == nil {
				ref := e.Evidence
				b.captureEnd = &ref
				b.out.Execution.EndedAt = e.ReceivedAt
				if exit.Valid {
					value := int(exit.Int64)
					b.out.Execution.ExitCode = &value
				}
			}
			if e.Type == "capture.failed" || captureError {
				b.observation("capture_failure", e.Evidence, "", e.Type)
			}
		}
		if exit.Valid {
			value := int(exit.Int64)
			e.ExitCode = &value
		}
		switch kind {
		case "retry.started", "retry.ended":
			b.observation(kind, e.Evidence, "", e.Type)
		case "compaction.before", "compaction.started", "compaction.ended":
			b.observation(kind, e.Evidence, "", e.Type)
		case "interruption":
			b.observation("interruption", e.Evidence, "", e.Type)
		}
		if entries {
			b.out.Entries = append(b.out.Entries, e)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("finish report events: %w", err)
	}
	return rows.Close()
}

// Known content surfaces are intentionally omitted, not called unsupported.
// Session/agent lifecycle does not imply the launched process has ended.
func reportEventKind(harness, typ, item string) (string, bool) {
	switch typ {
	case "capture.started", "capture.ended", "capture.failed":
		return typ, true
	}
	if harness == "omp" || harness == "pi" {
		switch typ {
		case "session_start":
			return "session.started", true
		case "session_shutdown":
			return "session.shutdown", true
		case "session_stop":
			return "session.stopped", true
		case "session_before_switch", "session_switch", "session_before_branch", "session_branch", "session_before_tree", "session_tree":
			return typ, true
		case "before_agent_start":
			return "agent.before_start", true
		case "before_subagent_spawn":
			return "agent.before_spawn", true
		case "agent_start":
			return "agent.started", true
		case "agent_end":
			return "agent.ended", true
		case "turn_start":
			return "turn.started", true
		case "turn_end":
			return "turn.ended", true
		case "auto_retry_start":
			return "retry.started", true
		case "auto_retry_end":
			return "retry.ended", true
		case "session_before_compact":
			return "compaction.before", true
		case "session.compacting", "auto_compaction_start":
			return "compaction.started", true
		case "session_compact", "auto_compaction_end":
			return "compaction.ended", true
		case "tool_call", "tool_result", "tool_execution_start", "tool_execution_update", "tool_execution_end", "tool_approval_requested", "tool_approval_resolved",
			"context", "before_provider_request", "after_provider_response", "message_start", "message_update", "message_end", "input", "user_bash", "user_python":
			return "", true
		}
	}
	if harness == "claude" {
		switch typ {
		case "SessionStart":
			return "session.started", true
		case "SessionEnd":
			return "session.ended", true
		case "SubagentStart":
			return "agent.started", true
		case "SubagentStop":
			return "agent.ended", true
		case "UserPromptSubmit":
			return "turn.started", true
		case "Stop":
			return "turn.ended", true
		case "PreCompact":
			return "compaction.before", true
		case "PreToolUse", "PermissionRequest", "PostToolUse", "PostToolUseFailure", "Notification", "assistant_usage":
			return "", true
		}
	}
	if harness == "opencode" {
		switch typ {
		case "session.created":
			return "session.started", true
		case "session.deleted":
			return "session.ended", true
		case "chat.message":
			return "turn.started", true
		case "session.idle":
			return "turn.ended", true
		case "session.error":
			return "turn.failed", true
		case "session.compacted":
			return "compaction.ended", true
		case "tool.execute.before", "tool.execute.after", "tool.error", "assistant.usage":
			return "", true
		}
	}
	if harness == "gemini" {
		switch typ {
		case "SessionStart":
			return "session.started", true
		case "SessionEnd":
			return "session.ended", true
		case "BeforeAgent":
			return "turn.started", true
		case "AfterAgent":
			return "turn.ended", true
		case "PreCompress":
			return "compaction.before", true
		case "BeforeTool", "AfterTool", "gemini_usage":
			return "", true
		}
	}
	if harness == "codex" {
		switch typ {
		case "SessionStart", "thread.started":
			return "session.started", true
		case "SessionEnd":
			return "session.ended", true
		case "SubagentStart":
			return "agent.started", true
		case "SubagentStop", "Stop":
			return "agent.ended", true
		case "turn.started":
			return "turn.started", true
		case "turn.completed":
			return "turn.ended", true
		case "turn.failed":
			return "turn.failed", true
		case "turn.aborted", "Interrupt":
			return "interruption", true
		case "PreCompact":
			return "compaction.before", true
		case "PostCompact":
			return "compaction.ended", true
		case "item.started", "item.completed", "item.updated":
			return "", item != "unknown"
		case "PreToolUse", "PermissionRequest", "PostToolUse", "UserPromptSubmit", "PreModelRequest", "PostModelRequest", "error", "codex_usage":
			return "", true
		}
	}
	return "", false
}

func countReportAction(c *report.ActionCounts, a projectedAction) {
	c.Total++
	if a.Proposed != nil {
		c.Proposed++
	}
	if a.State == "denied" {
		c.Denied++
	}
	if a.Started != nil || a.update != nil {
		c.Started++
	}
	if a.Result != nil {
		c.ResultObserved++
	}
	if reportActionError(a) {
		c.ExplicitErrors++
	}
	if a.State == "started" {
		c.Unresolved++
	}
}

func reportActionError(a projectedAction) bool {
	return (a.ToolError != nil && *a.ToolError) || (a.ExitCode != nil && *a.ExitCode != 0)
}

func (b *reportBuilder) actions(ctx context.Context, tx *sql.Tx, q report.Query) error {
	projection := actionProjection(" AND o.session_id = ? AND o.sequence <= ?")
	// Aggregate scanning never needs input. Explicit previews below use only the
	// input carried by that individual stage, never a later effective input.
	selection := actionSelect(false)
	rows, err := tx.QueryContext(ctx, projection+selection+" ORDER BY a.sequence", q.SessionID, b.out.ThroughSequence)
	if err != nil {
		return fmt.Errorf("project report actions: %w", err)
	}
	for rows.Next() {
		a, err := scanAction(rows)
		if err != nil {
			rows.Close()
			return fmt.Errorf("read report action: %w", err)
		}
		countReportAction(&b.out.Actions, a)
		t := b.tools[a.ToolName]
		if t == nil {
			t = &report.Tool{Name: a.ToolName}
			b.tools[a.ToolName] = t
		}
		countReportAction(&t.ActionCounts, a)
		if agent := b.agents[reportAgentKey(a.SourceSessionID, a.AgentID)]; agent != nil {
			countReportAction(&agent.ActionCounts, a)
		}
		if reportActionError(a) {
			ref := a.FirstObserved
			for _, observation := range []*actionObservation{a.result, a.ending} {
				if observation != nil && ((observation.ToolError != nil && *observation.ToolError) || (observation.ExitCode != nil && *observation.ExitCode != 0)) {
					ref = observation.Evidence
					break
				}
			}
			b.observation("explicit_tool_error", ref, "result_observed", "")
		}
		if a.State == "started" {
			b.observation("unresolved_execution", a.FirstObserved, "started", "")
		}
		if a.Result != nil && a.Started == nil {
			b.observation("action_start_missing", *a.Result, "", "")
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("finish report actions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !q.IncludeEntries {
		return nil
	}
	// keyed includes every observation, not just the canonical stage selected by
	// grouped. Repeated stage events remain separate timeline evidence while the
	// aggregate still counts exactly one correlated action.
	input := "NULL"
	if q.IncludePreviews {
		input = "k.input_json"
	}
	rows, err = tx.QueryContext(ctx, projection+` SELECT k.sequence,k.id,k.received_at,k.source_timestamp,k.source_session_id,k.agent_id,k.parent_agent_id,ev.turn_id,k.type,k.tool,k.stage,a.id,k.tool_error,k.exit_code,k.approved,`+input+`
	 FROM keyed k JOIN grouped g ON g.identity = k.identity JOIN keyed a ON a.sequence = g.anchor JOIN events ev ON ev.sequence = k.sequence ORDER BY k.sequence`, q.SessionID, b.out.ThroughSequence)
	if err != nil {
		return fmt.Errorf("project action timeline: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e report.Entry
		var stage string
		var toolError, approved sql.NullBool
		var exit sql.NullInt64
		var input sql.NullString
		if err := rows.Scan(&e.Sequence, &e.ID, &e.ReceivedAt, &e.SourceTimestamp, &e.SourceSessionID, &e.AgentID, &e.ParentAgentID, &e.TurnID, &e.Type, &e.ToolName, &stage, &e.ActionID, &toolError, &exit, &approved, &input); err != nil {
			return fmt.Errorf("read action timeline: %w", err)
		}
		switch stage {
		case "proposal":
			e.Kind = "action.proposed"
		case "start":
			e.Kind = "action.started"
		case "result":
			e.Kind = "action.result"
		case "update":
			e.Kind = "action.updated"
		case "approval":
			e.Kind = "action.approval_requested"
			if approved.Valid {
				e.Kind = "action.approved"
				if !approved.Bool {
					e.Kind = "action.denied"
				}
			}
		}
		if toolError.Valid {
			value := toolError.Bool
			e.ToolError = &value
		}
		if exit.Valid {
			value := int(exit.Int64)
			e.ExitCode = &value
		}
		if input.Valid {
			e.Preview = actionPreview([]byte(input.String))
		}
		b.out.Entries = append(b.out.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("finish action timeline: %w", err)
	}
	return rows.Close()
}

func (b *reportBuilder) finish() {
	if b.captureStart != nil && b.captureEnd == nil {
		b.observation("capture_end_missing", *b.captureStart, "", "capture.started")
	}
	if b.captureEnd != nil && b.captureStart == nil {
		b.observation("capture_start_missing", *b.captureEnd, "", b.captureEnd.Type)
	}
	agents := make([]*report.Agent, 0, len(b.agents))
	for _, agent := range b.agents {
		agents = append(agents, agent)
	}
	sort.Slice(agents, func(i, j int) bool { return agents[i].FirstObserved.Sequence < agents[j].FirstObserved.Sequence })
	for _, agent := range agents {
		sort.Strings(agent.ParentIDs)
		agent.ParentObserved = len(agent.ParentIDs) > 0
		parents := make([]model.Evidence, 0, len(agent.ParentIDs))
		var missing *model.Evidence
		for _, parent := range agent.ParentIDs {
			ref := b.parentEvidence[reportAgentKey(agent.SourceSessionID, agent.ID)][parent]
			parents = append(parents, ref)
			if b.agents[reportAgentKey(agent.SourceSessionID, parent)] == nil {
				agent.ParentObserved = false
				if missing == nil || ref.Sequence < missing.Sequence {
					value := ref
					missing = &value
				}
			}
		}
		sort.Slice(parents, func(i, j int) bool { return parents[i].Sequence < parents[j].Sequence })
		if len(parents) > 1 {
			b.observation("agent_parent_conflict", parents[1], "", "")
		}
		if missing != nil {
			b.observation("agent_parent_missing", *missing, "", "")
		}
		b.out.Agents = append(b.out.Agents, *agent)
	}
	sort.Slice(b.out.Agents, func(i, j int) bool {
		a, c := b.out.Agents[i], b.out.Agents[j]
		if a.SourceSessionID != c.SourceSessionID {
			return a.SourceSessionID < c.SourceSessionID
		}
		return a.ID < c.ID
	})
	for _, tool := range b.tools {
		b.out.Tools = append(b.out.Tools, *tool)
	}
	sort.Slice(b.out.Tools, func(i, j int) bool { return b.out.Tools[i].Name < b.out.Tools[j].Name })
	for _, observation := range b.observations {
		sort.Slice(observation.Evidence, func(i, j int) bool { return observation.Evidence[i].Sequence < observation.Evidence[j].Sequence })
		b.out.Observations = append(b.out.Observations, *observation)
	}
	sort.Slice(b.out.Observations, func(i, j int) bool { return b.out.Observations[i].Kind < b.out.Observations[j].Kind })
	for typ, count := range b.unsupported {
		b.out.Unsupported = append(b.out.Unsupported, report.EventCount{Type: typ, Count: count})
	}
	sort.Slice(b.out.Unsupported, func(i, j int) bool { return b.out.Unsupported[i].Type < b.out.Unsupported[j].Type })
	sort.Slice(b.out.Entries, func(i, j int) bool { return b.out.Entries[i].Sequence < b.out.Entries[j].Sequence })
}
