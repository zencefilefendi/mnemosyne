package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// A mix of every channel, including Codex stream items that reuse IDs across
// turns, calls without IDs, rewrites, approvals and non-tool events.
var observationFixture = []model.Input{
	{SessionID: "e1", Harness: "omp", Type: "tool_call", Payload: []byte(`{"type":"tool_call","toolCallId":"c1","toolName":"bash","input":{"command":"ÇAY İç","n":1.50}}`)},
	{SessionID: "e1", Harness: "omp", Type: "tool_execution_start", Payload: []byte(`{"type":"tool_execution_start","toolCallId":"c1","toolName":"bash","args":{"command":"rewritten"}}`)},
	{SessionID: "e1", Harness: "omp", Type: "tool_approval_resolved", Payload: []byte(`{"type":"tool_approval_resolved","toolCallId":"c1","approved":true}`)},
	{SessionID: "e1", Harness: "omp", Type: "message_end", Payload: []byte(`{"type":"message_end","message":{"role":"assistant"}}`)},
	{SessionID: "e1", Harness: "omp", Type: "tool_execution_end", Payload: []byte(`{"type":"tool_execution_end","toolCallId":"c1","result":{"details":{"exitCode":3,"wallTimeMs":12}},"isError":true}`)},
	{SessionID: "e4", Harness: "pi", Type: "tool_execution_start", AgentID: "sub", Payload: []byte(`{"type":"tool_execution_start","toolName":"read","args":{"path":"/x"}}`)},
	{SessionID: "e2", Harness: "codex", Type: "turn.started", Payload: []byte(`{"type":"turn.started"}`)},
	{SessionID: "e2", Harness: "codex", Type: "item.started", Payload: []byte(`{"type":"item.started","item":{"id":"item_0","type":"command_execution","command":"ls"}}`)},
	{SessionID: "e2", Harness: "codex", Type: "item.completed", Payload: []byte(`{"type":"item.completed","item":{"id":"item_0","type":"command_execution","command":"ls","exit_code":0}}`)},
	{SessionID: "e2", Harness: "codex", Type: "turn.started", Payload: []byte(`{"type":"turn.started"}`)},
	{SessionID: "e2", Harness: "codex", Type: "item.started", Payload: []byte(`{"type":"item.started","item":{"id":"item_0","type":"command_execution","command":"pwd"}}`)},
	{SessionID: "e2", Harness: "codex", Type: "item.started", Payload: []byte(`{"type":"item.started","item":{"id":"m","type":"agent_message"}}`)},
	{SessionID: "e3", Harness: "claude", Type: "PreToolUse", ToolCallID: "t1", ToolName: "Bash", Payload: []byte(`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"go test"}}`)},
	{SessionID: "e3", Harness: "claude", Type: "PostToolUseFailure", ToolCallID: "t1", ToolName: "Bash", Payload: []byte(`{"hook_event_name":"PostToolUseFailure","tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"go test"},"error":"x","duration_ms":7}`)},
	{SessionID: "e3", Harness: "claude", Type: "Stop", Payload: []byte(`{"hook_event_name":"Stop"}`)},
	{SessionID: "e1", Harness: "omp", Type: "tool_call", Payload: []byte(`{"type":"tool_call","toolCallId":"c1","toolName":"bash","input":{"command":"late duplicate id"}}`)},
}

func dumpObservations(t *testing.T, ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT "+actionKeyedColumns+", anchor, search_text FROM action_observations ORDER BY sequence")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		values := make([]any, 23)
		pointers := make([]any, len(values))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%#v", values))
	}
	fts, err := db.QueryContext(ctx, "SELECT rowid FROM action_search ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	defer fts.Close()
	for fts.Next() {
		var rowid int64
		fts.Scan(&rowid)
		out = append(out, fmt.Sprint("fts:", rowid))
	}
	return out
}

func TestIncrementalObservationsEqualRebuild(t *testing.T) {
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
	for _, in := range observationFixture {
		in.AdapterVersion = "1"
		if _, err := s.Record(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	incremental := dumpObservations(t, ctx, s.db)
	if len(incremental) < 10 {
		t.Fatalf("fixture produced too few observations: %v", incremental)
	}
	if !strings.Contains(strings.Join(incremental, "\n"), "çay i̇ç") && !strings.Contains(strings.Join(incremental, "\n"), "çay") {
		t.Fatalf("search text not Unicode-folded: %v", incremental)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := rebuildObservations(ctx, tx); err != nil {
		t.Fatal(err)
	}
	rebuilt := dumpObservations(t, ctx, tx)
	if !reflect.DeepEqual(incremental, rebuilt) {
		t.Fatalf("incremental and rebuilt observations differ:\nincremental:\n%s\nrebuilt:\n%s", strings.Join(incremental, "\n"), strings.Join(rebuilt, "\n"))
	}
}

// A database written by schema 1 is upgraded by the first writer, with a
// standalone backup, and readers refuse it until then instead of guessing.
func TestSchema1MigratesWithBackup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, ".mnemo")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "events.sqlite")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	db, err := connect(ctx, path, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, schema+"INSERT INTO project VALUES (1,'p','2026-01-01T00:00:00Z'); PRAGMA user_version = 1; PRAGMA journal_mode = WAL;"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO sessions (id,harness,source_session_id,harness_version,adapter_version,working_directory,started_at) VALUES ('e3','claude','','','1','/','2026-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	for i, in := range observationFixture[12:14] {
		if _, err := db.ExecContext(ctx, `INSERT INTO events (id,received_at,session_id,harness,source_session_id,harness_version,adapter_version,type,source_event_id,source_timestamp,agent_id,parent_agent_id,turn_id,tool_call_id,tool_name,working_directory,payload)
VALUES (?, '2026-01-01T00:00:00Z', ?, ?, '', '', '1', ?, '', '', '', '', '', ?, ?, '', ?)`, fmt.Sprint("ev", i), in.SessionID, in.Harness, in.Type, in.ToolCallID, in.ToolName, in.Payload); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	if _, err := Open(ctx, root, false); !errors.Is(err, model.ErrConflict) || !strings.Contains(err.Error(), "mnemo migrate") {
		t.Fatalf("reader on schema 1: %v", err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("version %d: %v", version, err)
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "backups", "events-schema1-*.sqlite"))
	if len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
	if info, err := os.Stat(backups[0]); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("backup not private: %v %v", info, err)
	}
	actions, err := s.Actions(ctx, model.ActionQuery{Search: "go tes"})
	if err != nil || len(actions) != 1 || actions[0].ToolError == nil || !*actions[0].ToolError {
		t.Fatalf("migrated actions: %+v %v", actions, err)
	}
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	// Reopening is a no-op: no second backup.
	s2, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	s2.Close()
	if again, _ := filepath.Glob(filepath.Join(dir, "backups", "*.sqlite")); len(again) != 1 {
		t.Fatalf("migration repeated: %v", again)
	}
}
