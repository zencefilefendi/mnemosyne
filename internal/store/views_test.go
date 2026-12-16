package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/adapters"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// The SQL interface must say what the CLI says: v_actions against
// s.Actions over every harness and every stage combination.
func TestActionViewMatchesActions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	events := []struct{ harness, session, raw string }{
		// pi: success, failure, progress only
		{"pi", "p", `{"type":"tool_execution_start","toolCallId":"a","toolName":"bash","args":{"command":"ls"}}`},
		{"pi", "p", `{"type":"tool_execution_end","toolCallId":"a","toolName":"bash","isError":false,"durationMs":12.5,"result":{"details":{"exitCode":0}}}`},
		{"pi", "p", `{"type":"tool_execution_start","toolCallId":"b","toolName":"bash","args":{"command":"false"}}`},
		{"pi", "p", `{"type":"tool_execution_end","toolCallId":"b","toolName":"bash","isError":true,"result":{"details":{"exitCode":1}}}`},
		{"pi", "p", `{"type":"tool_execution_update","toolCallId":"c","toolName":"bash","args":{"command":"sleep 9"}}`},
		// omp: proposal then denied approval; result followed by an ending
		{"omp", "o", `{"type":"tool_call","toolCallId":"d","toolName":"bash","input":{"command":"rm -rf /"}}`},
		{"omp", "o", `{"type":"tool_approval_resolved","toolCallId":"d","toolName":"bash","approved":false}`},
		{"omp", "o", `{"type":"tool_call","toolCallId":"e","toolName":"read","input":{"path":"x"}}`},
		{"omp", "o", `{"type":"tool_result","toolCallId":"e","toolName":"read","isError":false}`},
		{"omp", "o", `{"type":"tool_execution_end","toolCallId":"e","toolName":"read","isError":true}`},
		// claude: proposal only, and a failure
		{"claude", "c", `{"hook_event_name":"PreToolUse","session_id":"cc","tool_use_id":"f","tool_name":"Bash","tool_input":{"command":"pwd"}}`},
		{"claude", "c", `{"hook_event_name":"PreToolUse","session_id":"cc","tool_use_id":"g","tool_name":"Bash","tool_input":{"command":"x"}}`},
		{"claude", "c", `{"hook_event_name":"PostToolUseFailure","session_id":"cc","tool_use_id":"g","tool_name":"Bash","tool_input":{"command":"x"},"error":"boom"}`},
		// gemini (ordinal IDs) and opencode
		{"gemini", "g", `{"hook_event_name":"BeforeTool","session_id":"gg","tool_name":"read_file","tool_input":{"p":1}}`},
		{"gemini", "g", `{"hook_event_name":"AfterTool","session_id":"gg","tool_name":"read_file","tool_input":{"p":1},"tool_response":{"error":{"message":"no"}}}`},
		{"opencode", "x", `{"type":"tool.execute.before","sessionID":"oo","tool":"bash","callID":"h","args":{"command":"ls"}}`},
		{"opencode", "x", `{"type":"tool.execute.after","sessionID":"oo","tool":"bash","callID":"h","args":{"command":"ls"},"output":"ok","metadata":{"exit":0}}`},
	}
	for i, e := range events {
		in, err := adapters.Normalize(e.harness, e.session, []byte(e.raw))
		if err != nil {
			t.Fatal(err)
		}
		in.AdapterVersion = "1"
		if _, err := s.Record(ctx, in); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
	want, err := s.Actions(ctx, model.ActionQuery{Limit: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id, state, tool_name, tool_call_id, tool_error, exit_code, reported_duration_ms FROM v_actions ORDER BY sequence")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	format := func(id, state, tool, call string, toolError *bool, exit *int, duration *float64) string {
		show := func(v any) string {
			switch p := v.(type) {
			case *bool:
				if p != nil {
					return fmt.Sprint(*p)
				}
			case *int:
				if p != nil {
					return fmt.Sprint(*p)
				}
			case *float64:
				if p != nil {
					return fmt.Sprint(*p)
				}
			}
			return "unknown"
		}
		return fmt.Sprintf("%s %s %s %s err=%s exit=%s dur=%s", id, state, tool, call, show(toolError), show(exit), show(duration))
	}
	var got []string
	for rows.Next() {
		var id, state, tool, call string
		var toolError sql.NullBool
		var exit sql.NullInt64
		var duration sql.NullFloat64
		if err := rows.Scan(&id, &state, &tool, &call, &toolError, &exit, &duration); err != nil {
			t.Fatal(err)
		}
		var te *bool
		var ex *int
		var du *float64
		if toolError.Valid {
			te = &toolError.Bool
		}
		if exit.Valid {
			v := int(exit.Int64)
			ex = &v
		}
		if duration.Valid {
			du = &duration.Float64
		}
		got = append(got, format(id, state, tool, call, te, ex, du))
	}
	if len(got) != len(want) || len(want) < 8 {
		t.Fatalf("view has %d actions, CLI %d", len(got), len(want))
	}
	states := map[string]bool{}
	for i, a := range want {
		w := format(a.ID, a.State, a.ToolName, a.ToolCallID, a.ToolError, a.ExitCode, a.ReportedDurationMS)
		if got[i] != w {
			t.Errorf("action %d:\n view %s\n  cli %s", i, got[i], w)
		}
		states[a.State] = true
	}
	for _, st := range []string{"result_observed", "started", "denied", "proposed"} {
		if !states[st] {
			t.Fatalf("fixture does not exercise state %q", st)
		}
	}
	for _, v := range []string{"v_events", "v_usage", "v_sessions"} {
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM "+v).Scan(&n); err != nil {
			t.Fatalf("%s: %v", v, err)
		}
	}
	// A stale definition (an older build's) is replaced by the next writer.
	if _, err := s.db.ExecContext(ctx, "DROP VIEW v_actions; CREATE VIEW v_actions AS SELECT 1 AS id"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	var n int
	if err := s2.db.QueryRowContext(ctx, "SELECT count(*) FROM v_actions").Scan(&n); err != nil || n != len(want) {
		t.Fatalf("stale view not replaced: %d %v", n, err)
	}
}

// Views are parsed by every SQLite that opens the database, so they may use
// no syntax newer than what an analyst's sqlite3 is likely to have.
func TestViewsUseOnlyPortableSyntax(t *testing.T) {
	for _, v := range views {
		upper := strings.ToUpper(v.sql)
		for _, newer := range []string{"MATERIALIZED", " -> ", "->>", "RETURNING", "UNIXEPOCH(", "STRICT"} {
			if strings.Contains(upper, newer) {
				t.Errorf("%s uses %q", v.name, newer)
			}
		}
	}
}

// A fresh project answers SQL before anything is recorded or written.
func TestViewsExistRightAfterInit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, v := range views {
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM "+v.name).Scan(&n); err != nil {
			t.Fatalf("%s after init: %v", v.name, err)
		}
	}
}
