package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/merkle"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func integrityProject(t *testing.T) (context.Context, string, *Store) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return ctx, root, s
}

func record(t *testing.T, ctx context.Context, s *Store, payload string) model.Receipt {
	t.Helper()
	r, err := s.Record(ctx, model.Input{SessionID: "exec", Harness: "claude", AdapterVersion: "1", Type: "PreToolUse", Payload: []byte(payload)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func secretToken() string { return strings.Join([]string{"gh", "p_", strings.Repeat("Qz7x", 9)}, "") }

func TestCapturedSecretsAreRedactedEverywhere(t *testing.T) {
	ctx, root, s := integrityProject(t)
	if info, err := os.Stat(filepath.Join(root, ".mnemo", "redaction.key")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("redaction key: %v %v", info, err)
	}
	secret := secretToken()
	payload := `{"tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"git push https://u:` + secret + `@github.com/o/r"}}`
	r := record(t, ctx, s, payload)
	record(t, ctx, s, `{"tool_name":"Bash","tool_use_id":"t2","tool_input":{"command":"echo `+secret+`"}}`)
	var stored string
	if err := s.db.QueryRowContext(ctx, "SELECT CAST(payload AS TEXT) FROM events WHERE sequence = ?", r.Sequence).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stored, secret) || !strings.Contains(stored, "[REDACTED:") {
		t.Fatalf("stored payload: %s", stored)
	}
	// Nothing derived from the payload holds the secret either.
	var leaks int
	s.db.QueryRowContext(ctx, "SELECT count(*) FROM action_observations WHERE instr(search_text, ?) > 0 OR instr(coalesce(input_json,''), ?) > 0", strings.ToLower(secret), secret).Scan(&leaks)
	if leaks != 0 {
		t.Fatal("secret reached the action index")
	}
	if actions, _ := s.Actions(ctx, model.ActionQuery{Search: secret[:12]}); len(actions) != 0 {
		t.Fatal("secret is searchable")
	}
	// The ledger links both uses of the same secret by fingerprint.
	var events, fingerprints int
	s.db.QueryRowContext(ctx, "SELECT count(DISTINCT sequence), count(DISTINCT fingerprint) FROM event_redactions WHERE detector = 'github_token'").Scan(&events, &fingerprints)
	if events != 2 || fingerprints != 1 {
		t.Fatalf("redaction ledger: events=%d fingerprints=%d", events, fingerprints)
	}
}

func TestPolicyCanDisableRedaction(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, ".mnemo", "policy.json"), []byte(`{"redaction":{"enabled":false}}`), 0600)
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	secret := secretToken()
	r := record(t, ctx, s, `{"x":"`+secret+`"}`)
	var stored string
	s.db.QueryRowContext(ctx, "SELECT CAST(payload AS TEXT) FROM events WHERE sequence = ?", r.Sequence).Scan(&stored)
	if !strings.Contains(stored, secret) {
		t.Fatal("explicit raw-capture policy ignored")
	}
	os.WriteFile(filepath.Join(root, ".mnemo", "policy.json"), []byte(`{"redaction":{"enabeld":true}}`), 0600)
	if _, err := Open(ctx, root, true); err == nil {
		t.Fatal("misspelled policy accepted: it could silently disable protection")
	}
}

func rawDB(t *testing.T, root string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(root, ".mnemo", "events.sqlite")+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestVerifyDetectsEveryKindOfTampering(t *testing.T) {
	for name, tamper := range map[string]func(*sql.DB, []model.Receipt) error{
		"modified payload": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("UPDATE events SET payload = CAST('{\"x\":\"innocent\"}' AS BLOB) WHERE sequence = ?", r[2].Sequence)
			return err
		},
		"modified payload and its digest": func(db *sql.DB, r []model.Receipt) error {
			sum := sha256.Sum256([]byte(`{"x":"innocent"}`))
			_, err := db.Exec("UPDATE events SET payload = CAST('{\"x\":\"innocent\"}' AS BLOB), payload_sha256 = ? WHERE sequence = ?", sum[:], r[2].Sequence)
			return err
		},
		"modified metadata": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("UPDATE events SET received_at = '2020-01-01T00:00:00Z' WHERE sequence = ?", r[1].Sequence)
			return err
		},
		"faked prune": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("UPDATE events SET pruned_at = 'x', payload_sha256 = zeroblob(32) WHERE sequence = ?", r[1].Sequence)
			return err
		},
		"deleted with its leaf": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("DELETE FROM merkle_leaves WHERE sequence = ?; DELETE FROM action_observations WHERE sequence = ?; DELETE FROM events WHERE sequence = ?", r[2].Sequence, r[2].Sequence, r[2].Sequence)
			return err
		},
		"deleted event only": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("DELETE FROM action_observations WHERE sequence = ?; DELETE FROM events WHERE sequence = ?", r[3].Sequence, r[3].Sequence)
			return err
		},
		"inserted outside recorder": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec(`INSERT INTO events (id,received_at,session_id,harness,source_session_id,harness_version,adapter_version,type,source_event_id,source_timestamp,agent_id,parent_agent_id,turn_id,tool_call_id,tool_name,working_directory,payload)
 VALUES ('forged','2026-01-01T00:00:00Z','exec','claude','','','1','PreToolUse','','','','','','','','',CAST('{}' AS BLOB))`)
			return err
		},
		"frontier rewritten": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("UPDATE merkle_frontier SET hash = zeroblob(32) WHERE position = 0")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, root, s := integrityProject(t)
			var receipts []model.Receipt
			for i := range 5 {
				receipts = append(receipts, record(t, ctx, s, `{"n":`+string(rune('0'+i))+`}`))
			}
			before, err := s.Verify(ctx)
			if err != nil || before.Break != "" || before.Events != 5 || before.TreeSize != 5 {
				t.Fatalf("intact log: %+v %v", before, err)
			}
			if err := tamper(rawDB(t, root), receipts); err != nil {
				t.Fatal(err)
			}
			after, err := s.Verify(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if after.Break == "" {
				t.Fatalf("tampering not detected: %+v", after)
			}
		})
	}
}

// Removing the newest events and rewriting the frontier consistently leaves
// a valid smaller log: only a signed tree head reveals it (cli tests).
func TestConsistentTruncationNeedsASignedHead(t *testing.T) {
	ctx, root, s := integrityProject(t)
	for i := range 4 {
		record(t, ctx, s, `{"n":`+string(rune('0'+i))+`}`)
	}
	before, _ := s.Verify(ctx)
	db := rawDB(t, root)
	if _, err := db.Exec("DELETE FROM merkle_leaves WHERE leaf_index = 3; DELETE FROM action_observations WHERE sequence = (SELECT max(sequence) FROM events); DELETE FROM events WHERE sequence = (SELECT max(sequence) FROM events)"); err != nil {
		t.Fatal(err)
	}
	tx, _ := db.Begin()
	var f merkle.Frontier
	rows, _ := tx.Query("SELECT hash FROM merkle_leaves ORDER BY leaf_index")
	for rows.Next() {
		var h []byte
		rows.Scan(&h)
		f.Append(merkle.Hash(h))
	}
	rows.Close()
	if err := saveFrontier(context.Background(), tx, f); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	after, err := s.Verify(ctx)
	if err != nil || after.Break != "" || after.Events != 3 || after.Root == before.Root {
		t.Fatalf("consistently truncated log: %+v %v", after, err)
	}
}

func TestPruneErasesContentButKeepsTheLogVerifiable(t *testing.T) {
	ctx, root, s := integrityProject(t)
	secret := "very-private-command-output"
	r := record(t, ctx, s, `{"tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"echo `+secret+`"}}`)
	record(t, ctx, s, `{"tool_name":"Bash","tool_use_id":"t2","tool_input":{"command":"echo keep"}}`)
	before, _ := s.Verify(ctx)
	head, _ := s.Head(ctx)
	if dry, err := s.Prune(ctx, PruneSelection{SessionID: "exec", DryRun: true}); err != nil || dry.Events != 2 {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	if res, err := s.Prune(ctx, PruneSelection{Before: time.Now().Add(time.Hour), SessionID: "exec"}); err != nil || res.Events != 2 {
		t.Fatalf("prune: %+v %v", res, err)
	}
	after, err := s.Verify(ctx)
	if err != nil || after.Break != "" || after.Pruned != 2 || after.Root != before.Root {
		t.Fatalf("log after prune: %+v (before %+v) %v", after, before, err)
	}
	if h, _ := s.Head(ctx); h.Root != head.Root {
		t.Fatal("prune changed the tree head")
	}
	if actions, _ := s.Actions(ctx, model.ActionQuery{Search: "private-command"}); len(actions) != 0 {
		t.Fatal("pruned input still searchable")
	}
	s.Close()
	data, _ := os.ReadFile(filepath.Join(root, ".mnemo", "events.sqlite"))
	wal, _ := os.ReadFile(filepath.Join(root, ".mnemo", "events.sqlite-wal"))
	if strings.Contains(string(data)+string(wal), secret) {
		t.Fatal("erased content still present in the database files")
	}
	s2, _ := Open(ctx, root, true)
	defer s2.Close()
	ev, err := s2.EventLeafByID(ctx, r.ID)
	if err != nil || !ev.Pruned || ev.PayloadSHA256 == "" {
		t.Fatalf("pruned event leaf: %+v %v", ev, err)
	}
	if _, err := s2.Prune(ctx, PruneSelection{}); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("prune without a selection must be refused")
	}
}

func TestIncrementalLedgerAndCostEqualRebuild(t *testing.T) {
	ctx, _, s := integrityProject(t)
	for _, in := range append(observationFixture,
		model.Input{SessionID: "u1", Harness: "claude", Type: "assistant_usage", SourceEventID: "msg_1",
			Payload: []byte(`{"type":"assistant_usage","message_id":"msg_1","model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"service_tier":"standard"}}`)},
		model.Input{SessionID: "u2", Harness: "omp", Type: "message_end",
			Payload: []byte(`{"type":"message_end","message":{"role":"assistant","provider":"openai","model":"gpt-4.1-mini","serviceTier":"default","responseId":"r1","usage":{"input":1,"output":2,"cacheRead":0,"cacheWrite":0}}}`)},
		model.Input{SessionID: "u3", Harness: "custom", Type: "custom.thing", Payload: []byte(`{"usage":{"input_tokens":3}}`)},
	) {
		in.AdapterVersion = "1"
		if _, err := s.Record(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	dump := func(q string) []string {
		rows, err := s.db.QueryContext(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var a, b, c any
			rows.Scan(&a, &b, &c)
			out = append(out, fmt.Sprintf("%v|%v|%v", a, b, c))
		}
		return out
	}
	leavesQ := "SELECT leaf_index, sequence, hex(hash) FROM merkle_leaves ORDER BY leaf_index"
	frontierQ := "SELECT position, hex(hash), 0 FROM merkle_frontier ORDER BY position"
	costQ := "SELECT sequence, generation, fields || event_id || received_at || harness || source_session_id || source_timestamp || agent_id || parent_agent_id || turn_id || type FROM cost_observations ORDER BY sequence"
	leaves, frontier, costs := dump(leavesQ), dump(frontierQ), dump(costQ)
	if len(costs) < 3 {
		t.Fatalf("too few cost rows: %v", costs)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"DELETE FROM merkle_leaves", "DELETE FROM merkle_frontier"} {
		tx.ExecContext(ctx, q)
	}
	if err := backfillLedger(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := rebuildCostObservations(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := dump(leavesQ); !reflect.DeepEqual(got, leaves) {
		t.Fatalf("leaves differ:\n%v\n%v", got, leaves)
	}
	if got := dump(frontierQ); !reflect.DeepEqual(got, frontier) {
		t.Fatalf("frontier differs:\n%v\n%v", got, frontier)
	}
	if got := dump(costQ); !reflect.DeepEqual(got, costs) {
		t.Fatalf("cost rows differ:\n%v\n%v", got, costs)
	}
}

// A schema-4 database with a linear chain migrates to the Merkle log; a
// tampered chain is refused rather than laundered into a fresh log.
func TestSchema4ChainIsVerifiedBeforeMigration(t *testing.T) {
	for _, tampered := range []bool{false, true} {
		ctx := context.Background()
		root := t.TempDir()
		os.Mkdir(filepath.Join(root, ".mnemo"), 0700)
		path := filepath.Join(root, ".mnemo", "events.sqlite")
		os.WriteFile(path, nil, 0600)
		db, err := connect(ctx, path, true)
		if err != nil {
			t.Fatal(err)
		}
		tx, _ := db.BeginTx(ctx, nil)
		tx.ExecContext(ctx, schema)
		tx.ExecContext(ctx, "INSERT INTO project VALUES (1, 'p4', '2026-01-01T00:00:00Z')")
		for v := 1; v < 4; v++ {
			if err := migrations[v](ctx, tx); err != nil {
				t.Fatal(err)
			}
		}
		tx.ExecContext(ctx, "INSERT INTO sessions (id,harness,source_session_id,harness_version,adapter_version,working_directory,started_at) VALUES ('e','omp','','','1','/','2026-01-01T00:00:00Z')")
		previous := legacyChainGenesis("p4")
		for i := 1; i <= 3; i++ {
			e := model.Event{Sequence: int64(i), ID: fmt.Sprint("ev", i), ReceivedAt: "2026-01-01T00:00:00Z", Input: model.Input{SessionID: "e", Harness: "omp", AdapterVersion: "1", Type: "x", Payload: []byte(fmt.Sprintf(`{"n":%d}`, i))}}
			tx.ExecContext(ctx, `INSERT INTO events (sequence,id,received_at,session_id,harness,source_session_id,harness_version,adapter_version,type,source_event_id,source_timestamp,agent_id,parent_agent_id,turn_id,tool_call_id,tool_name,working_directory,payload) VALUES (?,?,?,?,?,'','',?,?,'','','','','','','','',?)`,
				e.Sequence, e.ID, e.ReceivedAt, e.SessionID, e.Harness, e.AdapterVersion, e.Type, e.Payload)
			previous = legacyChainLink(previous, e)
			tx.ExecContext(ctx, "INSERT INTO event_chain (sequence, hash) VALUES (?, ?)", i, previous)
		}
		if tampered {
			tx.ExecContext(ctx, "UPDATE events SET payload = CAST('{\"n\":9}' AS BLOB) WHERE sequence = 2")
		}
		tx.ExecContext(ctx, "PRAGMA user_version = 4")
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		db.Exec("PRAGMA journal_mode = WAL")
		db.Close()
		s, err := Open(ctx, root, true)
		if tampered {
			if !errors.Is(err, model.ErrConflict) || !strings.Contains(err.Error(), "refusing to migrate tampered history") {
				t.Fatalf("tampered chain migrated: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		v, err := s.Verify(ctx)
		if err != nil || v.Break != "" || v.Events != 3 || v.TreeSize != 3 {
			t.Fatalf("migrated log: %+v %v", v, err)
		}
		s.Close()
	}
}
