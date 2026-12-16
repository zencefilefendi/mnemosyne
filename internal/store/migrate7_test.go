package store

import (
	"context"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Schema 7 drops the usage-less Codex hook rows schema 6 derived, and keeps
// rows that carry usage.
func TestSchema7DropsUsagelessCodexHookRows(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"hook_event_name":"Stop","session_id":"x"}`, `{"type":"turn.completed","usage":{"input_tokens":5,"cached_input_tokens":0,"output_tokens":1}}`} {
		if _, err := s.Record(ctx, model.Input{SessionID: "e", Harness: "codex", AdapterVersion: "1", Type: map[bool]string{true: "Stop", false: "turn.completed"}[raw[2] == 'h'], Payload: []byte(raw)}); err != nil {
			t.Fatal(err)
		}
	}
	// What schema 6 derived for the hook event, then the version it had.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO cost_observations (sequence, session_id, generation, fields, event_id, received_at, harness, type)
 SELECT sequence, session_id, 0, '{"role":""}', id, received_at, harness, type FROM events WHERE type = 'Stop'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA user_version = 6"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var hooks, turns int
	s.db.QueryRowContext(ctx, "SELECT count(*) FROM cost_observations WHERE type = 'Stop'").Scan(&hooks)
	s.db.QueryRowContext(ctx, "SELECT count(*) FROM cost_observations WHERE type = 'turn.completed'").Scan(&turns)
	if hooks != 0 || turns != 1 {
		t.Fatalf("after migration: hook rows %d, turn rows %d", hooks, turns)
	}
}
