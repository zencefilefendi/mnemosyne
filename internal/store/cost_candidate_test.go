package store

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// The prefilter may only skip what the projection rejects: incremental
// materialization (prefiltered) must equal a full rebuild (unfiltered SQL).
func TestCostPrefilterMatchesTheProjection(t *testing.T) {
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
	events := []struct{ harness, typ, payload string }{
		{"claude", "PreToolUse", `{"hook_event_name":"PreToolUse","tool_input":{"command":"ls"}}`},
		{"claude", "PostToolUse", `{"hook_event_name":"PostToolUse","tool_input":{"a":1,"a":2}}`}, // duplicate key: raw-only row
		{"claude", "assistant_usage", `{"type":"assistant_usage","message_id":"m","model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":1}}`},
		{"claude", "Stop", `{"hook_event_name":"Stop","nested":{"x":{"k":1,"k":2}}}`},
		{"codex", "PreToolUse", `{"hook_event_name":"PreToolUse","tool_input":{}}`},
		{"codex", "Stop", `{"hook_event_name":"Stop","\u0075sage":{"input_tokens":1}}`}, // escaped usage key
		{"codex", "Stop", `{"hook_event_name":"Stop","usage":{"input_tokens":3}}`},
		{"codex", "turn.started", `{"type":"turn.started"}`},
		{"codex", "turn.completed", `{"type":"turn.completed","usage":{"input_tokens":5,"cached_input_tokens":1,"output_tokens":2}}`},
		{"pi", "tool_execution_start", `{"type":"tool_execution_start"}`},
		{"pi", "message_end", `{"type":"message_end","message":{"role":"assistant","usage":{"input":1}}}`},
		{"pi", "message_end", `{"type":"message_end","message":{"role":"user"}}`},
		{"omp", "turn_start", `{"type":"turn_start","usage":{"input_tokens":1}}`},
		{"omp", "tool_call", `{"type":"tool_call"}`},
		{"gemini", "BeforeTool", `{"hook_event_name":"BeforeTool","tool_name":"t","tool_input":{}}`},
		{"gemini", "gemini_usage", `{"type":"gemini_usage","message_id":"g","tokens":{"input":1,"output":1}}`},
		{"opencode", "tool.execute.before", `{"type":"tool.execute.before","sessionID":"o","tool":"bash","callID":"c"}`},
		{"opencode", "assistant.usage", `{"type":"assistant.usage","messageID":"a","tokens":{"input":1,"output":1}}`},
		{"custom", "anything", `{"type":"anything","usage":{"input_tokens":1}}`},
		{"custom", "plain", `{"type":"plain"}`},
		// Valid for Go, too deep for SQLite's JSON parser: a raw-only row.
		{"omp", "tool_execution_start", `{"args":` + strings.Repeat("[", 1050) + `0` + strings.Repeat("]", 1050) + `}`},
	}
	for i, e := range events {
		if _, err := s.Record(ctx, model.Input{SessionID: fmt.Sprint(e.harness, "-", i%3), Harness: e.harness, AdapterVersion: "1",
			Type: e.typ, Payload: []byte(e.payload)}); err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
	}
	dump := func(tx interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	}) []string {
		rows, err := tx.QueryContext(ctx, "SELECT sequence, generation, coalesce(fields,'<null>') FROM cost_observations ORDER BY sequence")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var seq, gen int64
			var fields string
			rows.Scan(&seq, &gen, &fields)
			out = append(out, fmt.Sprint(seq, "|", gen, "|", fields))
		}
		return out
	}
	incremental := dump(s.db)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := rebuildCostObservations(ctx, tx); err != nil {
		t.Fatal(err)
	}
	rebuilt := dump(tx)
	if !reflect.DeepEqual(incremental, rebuilt) {
		t.Fatalf("prefiltered rows differ from the projection's:\n incremental %v\n rebuilt     %v", incremental, rebuilt)
	}
	if len(rebuilt) < 8 {
		t.Fatalf("fixture yields too few cost rows to mean anything: %v", rebuilt)
	}
}

// The Go duplicate-key detector must agree with SQLite's json_tree check.
func FuzzDuplicateKeys(f *testing.F) {
	for _, seed := range []string{`{}`, `{"a":1,"a":2}`, `{"a":{"b":1},"b":2}`, `{"a":[{"x":1},{"x":2}]}`, `[{"k":1,"k":1}]`,
		`{"a":{"c":1,"c":2}}`, `{"\u0061":1,"a":2}`, `{"a":"b","b":"a"}`, `1`, `"s"`, `[[],{}]`} {
		f.Add(seed)
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { db.Close() })
	f.Fuzz(func(t *testing.T, doc string) {
		var valid bool
		if err := db.QueryRow("SELECT json_valid(?)", doc).Scan(&valid); err != nil || !valid {
			return
		}
		var dup bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM json_tree(?) WHERE typeof(key) = 'text' GROUP BY parent,key HAVING count(*) > 1)`, doc).Scan(&dup); err != nil {
			return
		}
		if got := duplicateKeys([]byte(doc)); got != dup && !got {
			// Reporting a duplicate SQLite does not see only costs a query;
			// missing one SQLite sees would drop a raw-only cost row.
			t.Fatalf("%q: duplicateKeys=%v, SQLite=%v", doc, got, dup)
		}
	})
}
