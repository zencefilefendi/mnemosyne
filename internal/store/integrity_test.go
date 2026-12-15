package store

import (
	"context"
	"database/sql"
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
		"modified metadata": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("UPDATE events SET received_at = '2020-01-01T00:00:00Z' WHERE sequence = ?", r[1].Sequence)
			return err
		},
		"deleted with its link": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("DELETE FROM event_chain WHERE sequence = ?; DELETE FROM events WHERE sequence = ?", r[2].Sequence, r[2].Sequence)
			return err
		},
		"deleted event only": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("DELETE FROM events WHERE sequence = ?", r[3].Sequence)
			return err
		},
		"inserted outside recorder": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec(`INSERT INTO events (id,received_at,session_id,harness,source_session_id,harness_version,adapter_version,type,source_event_id,source_timestamp,agent_id,parent_agent_id,turn_id,tool_call_id,tool_name,working_directory,payload)
 VALUES ('forged','2026-01-01T00:00:00Z','exec','claude','','','1','PreToolUse','','','','','','','','',CAST('{}' AS BLOB))`)
			return err
		},
		"last event removed": func(db *sql.DB, r []model.Receipt) error {
			_, err := db.Exec("DELETE FROM event_chain WHERE sequence = ?; DELETE FROM events WHERE sequence = ?", r[4].Sequence, r[4].Sequence)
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
			if err != nil || before.Break != "" || before.Events != 5 {
				t.Fatalf("intact chain: %+v %v", before, err)
			}
			if err := tamper(rawDB(t, root), receipts); err != nil {
				t.Fatal(err)
			}
			after, err := s.Verify(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// Removing the newest event leaves a valid shorter chain: only an
			// externally anchored head can reveal it.
			if name == "last event removed" {
				if after.Break != "" || after.Head == before.Head {
					t.Fatalf("truncation: %+v", after)
				}
				return
			}
			if after.Break == "" {
				t.Fatalf("tampering not detected: %+v", after)
			}
		})
	}
}

func TestMigrationSealsExistingEvents(t *testing.T) {
	ctx, root, s := integrityProject(t)
	for i := range 3 {
		record(t, ctx, s, `{"n":`+string(rune('0'+i))+`}`)
	}
	want, _ := s.Verify(ctx)
	s.Close()
	// Roll the database back to schema 3 and migrate again.
	db := rawDB(t, root)
	if _, err := db.Exec("DROP TABLE event_chain; DROP TABLE event_redactions; PRAGMA user_version = 3"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	s2, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got, err := s2.Verify(ctx)
	if err != nil || got.Break != "" || got.Events != 3 || got.Head != want.Head {
		t.Fatalf("sealed chain %+v, want head %s: %v", got, want.Head, err)
	}
}
