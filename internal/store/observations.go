package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Schema 2 materializes each tool event's action observation at ingest. The
// row depends only on its own event and on earlier turn markers in the same
// partition, so an append-only log can maintain it incrementally; queries
// then correlate only the identities they return instead of re-deriving the
// whole log. Untyped columns keep SQLite values exactly as the projection
// produced them (integer versus real, JSON text versus NULL).
const schemaV2 = `
CREATE TABLE action_observations (
 sequence INTEGER PRIMARY KEY REFERENCES events(sequence),
 id TEXT NOT NULL,
 received_at TEXT NOT NULL,
 session_id TEXT NOT NULL,
 harness TEXT NOT NULL,
 source_session_id TEXT NOT NULL,
 source_timestamp TEXT NOT NULL,
 agent_id TEXT NOT NULL,
 parent_agent_id TEXT NOT NULL,
 channel TEXT NOT NULL,
 type TEXT NOT NULL,
 call_id TEXT NOT NULL,
 tool TEXT NOT NULL,
 stage TEXT NOT NULL,
 input_json,
 input_priority INTEGER NOT NULL,
 tool_error,
 exit_code,
 duration_ms,
 approved,
 identity TEXT NOT NULL,
 anchor INTEGER NOT NULL CHECK (anchor IN (0, 1)),
 search_text TEXT NOT NULL
);
CREATE INDEX action_observations_identity ON action_observations(identity, sequence);
CREATE INDEX action_observations_event ON action_observations(id);
CREATE INDEX action_observations_session ON action_observations(session_id, sequence);
CREATE INDEX action_observations_anchors ON action_observations(sequence) WHERE anchor = 1;
CREATE INDEX events_turn_starts ON events(session_id, harness, source_session_id, agent_id, sequence) WHERE type = 'turn.started';
CREATE VIRTUAL TABLE action_search USING fts5(search_text, content='', tokenize='trigram');
`

const observationInsert = `INSERT INTO action_observations (` + actionKeyedColumns + `, anchor, search_text)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// materializeObservation derives the observation of one committed event, if
// it is one. The live projection is scoped to the event and the turn markers
// before it in its partition, which is all the turn window can see.
// The event by primary key plus earlier turn markers by partial index:
// a range over the partition would make ingest quadratic in session size.
var observeSQL = actionLiveKeyed(` AND sequence IN (SELECT ? UNION ALL SELECT sequence FROM events WHERE type = 'turn.started'
 AND session_id = ? AND harness = ? AND source_session_id = ? AND agent_id = ? AND sequence < ?)`) +
	" SELECT " + actionKeyedColumns + " FROM keyed WHERE sequence = ?"

// prepareWriterStatements prepares hot ingest statements once, at open:
// re-parsing the large observation CTE for every event was a third of
// import time (profiled). It must run before any transaction, because the
// store has one connection and a transaction holds it.
func (s *Store) prepareWriterStatements(ctx context.Context) error {
	s.stmtMu.Lock()
	defer s.stmtMu.Unlock()
	s.stmts = map[string]*sql.Stmt{}
	for _, query := range []string{observeSQL, costObserveSQL, costInsertSQL} {
		prepared, err := s.db.PrepareContext(ctx, query)
		if err != nil {
			return fmt.Errorf("prepare ingest statement: %w", err)
		}
		s.stmts[query] = prepared
	}
	return nil
}

// stmt binds a statement prepared at open to tx; unknown queries are
// prepared on the transaction itself, which never needs a second connection.
func (s *Store) stmt(ctx context.Context, tx *sql.Tx, query string) (*sql.Stmt, error) {
	s.stmtMu.Lock()
	prepared := s.stmts[query]
	s.stmtMu.Unlock()
	if prepared == nil {
		return tx.PrepareContext(ctx, query)
	}
	return tx.StmtContext(ctx, prepared), nil
}

func (s *Store) materializeObservation(ctx context.Context, tx *sql.Tx, sequence int64, in model.Input) error {
	observe, err := s.stmt(ctx, tx, observeSQL)
	if err != nil {
		return fmt.Errorf("prepare action observation: %w", err)
	}
	values := make([]any, 21)
	pointers := make([]any, len(values))
	for i := range values {
		pointers[i] = &values[i]
	}
	err = observe.QueryRowContext(ctx, sequence, in.SessionID, in.Harness, in.SourceSessionID, in.AgentID, sequence, sequence).Scan(pointers...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("derive action observation: %w", err)
	}
	identity, _ := values[20].(string)
	anchor := 1
	var existing int
	switch err := tx.QueryRowContext(ctx, "SELECT 1 FROM action_observations WHERE identity = ? LIMIT 1", identity).Scan(&existing); {
	case err == nil:
		anchor = 0
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("find action anchor: %w", err)
	}
	search := searchText(values[14])
	if _, err := tx.ExecContext(ctx, observationInsert, append(values, anchor, search)...); err != nil {
		return fmt.Errorf("store action observation: %w", err)
	}
	if search != "" {
		if _, err := tx.ExecContext(ctx, "INSERT INTO action_search (rowid, search_text) VALUES (?, ?)", sequence, search); err != nil {
			return fmt.Errorf("index action input: %w", err)
		}
	}
	return nil
}

// searchText is a superset index of actionInputMatches: every scalar value of
// the input, Unicode-lowercased exactly as the matcher folds them. A needle
// that matches one value is a substring of this text; the matcher still
// decides, so a match across the separator is harmless.
func searchText(input any) string {
	var raw []byte
	switch v := input.(type) {
	case string:
		raw = []byte(v)
	case []byte:
		raw = v
	default:
		return ""
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return ""
	}
	var parts []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case string:
			parts = append(parts, strings.ToLower(v))
		case json.Number:
			parts = append(parts, string(v))
		case bool:
			parts = append(parts, fmt.Sprint(v))
		case []any:
			for _, child := range v {
				walk(child)
			}
		case map[string]any:
			// Sorted keys: derived rows must be byte-identical however built.
			keys := make([]string, 0, len(v))
			for key := range v {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				walk(v[key])
			}
		}
	}
	walk(value)
	return strings.Join(parts, "\x1f")
}

// rebuildObservations derives every observation in one pass. It must produce
// exactly what incremental materialization would have; a test holds both to it.
func rebuildObservations(ctx context.Context, tx *sql.Tx) error {
	// A contentless FTS5 table refuses DELETE; 'delete-all' is its reset.
	for _, statement := range []string{"DELETE FROM action_observations", "INSERT INTO action_search (action_search) VALUES ('delete-all')"} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("clear action observations: %w", err)
		}
	}
	insert := `INSERT INTO action_observations (` + actionKeyedColumns + `, anchor, search_text) ` +
		actionLiveKeyed("") + ` SELECT ` + actionKeyedColumns + `,
 CASE WHEN row_number() OVER (PARTITION BY identity ORDER BY sequence) = 1 THEN 1 ELSE 0 END, ''
 FROM keyed ORDER BY sequence`
	if _, err := tx.ExecContext(ctx, insert); err != nil {
		return fmt.Errorf("derive action observations: %w", err)
	}
	// Search text needs Go's Unicode folding; fill it in bounded batches.
	var after int64
	for {
		rows, err := tx.QueryContext(ctx, "SELECT sequence, input_json FROM action_observations WHERE sequence > ? AND input_json IS NOT NULL ORDER BY sequence LIMIT 2000", after)
		if err != nil {
			return fmt.Errorf("read action inputs: %w", err)
		}
		type pending struct {
			sequence int64
			text     string
		}
		var batch []pending
		for rows.Next() {
			var sequence int64
			var input any
			if err := rows.Scan(&sequence, &input); err != nil {
				rows.Close()
				return fmt.Errorf("read action input: %w", err)
			}
			batch = append(batch, pending{sequence, searchText(input)})
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return fmt.Errorf("finish action inputs: %w", err)
		}
		if len(batch) == 0 {
			return nil
		}
		for _, p := range batch {
			after = p.sequence
			if p.text == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, "UPDATE action_observations SET search_text = ? WHERE sequence = ?", p.text, p.sequence); err != nil {
				return fmt.Errorf("store action search text: %w", err)
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO action_search (rowid, search_text) VALUES (?, ?)", p.sequence, p.text); err != nil {
				return fmt.Errorf("index action input: %w", err)
			}
		}
	}
}

// Schema 3 records which spool files have been committed, in the same
// transaction as their event, so a drainer that crashes between commit and
// unlinking the file never ingests it twice.
const schemaV3 = `
CREATE TABLE spool_receipts (
 name TEXT PRIMARY KEY,
 sequence INTEGER NOT NULL REFERENCES events(sequence)
);
`

// migrations[v] upgrades schema v to v+1 inside the migration transaction.
var migrations = map[int]func(context.Context, *sql.Tx) error{
	1: func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, schemaV2); err != nil {
			return err
		}
		return rebuildObservations(ctx, tx)
	},
	2: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, schemaV3)
		return err
	},
	// Schema 4's chain is created empty here; schema 5 replaces it.
	3: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, schemaV4)
		return err
	},
	// Merkle log, cost observations, deletable search (ledger.go).
	4: migrateToLedger,
	// Self-contained cost rows (cost_observations.go).
	5: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, schemaV6)
		return err
	},
	// Codex usage now comes from its rollout: usage-less hook events are no
	// longer cost rows (a hook that does carry usage still is, and is flagged).
	6: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM cost_observations WHERE harness = 'codex'
 AND type NOT IN ('turn.started','turn.completed','turn.failed','turn.aborted','codex_usage')
 AND json_extract(fields,'$.native_usage_type') IS NULL`)
		return err
	},
	// Partial indexes whose predicate column the write path binds as a
	// parameter ("harness = ?", "type = ?") make SQLite re-prepare those
	// statements on every execution: whether the index applies depends on
	// the bound value. Full indexes serve the same lookups without that
	// dependence. They lead with a selective column: an index led by
	// harness or type is chosen for "harness = ?" alone and scans every
	// event of that harness.
	7: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS events_turn_starts;
DROP INDEX IF EXISTS events_gemini_calls;
CREATE INDEX events_turn_starts ON events(session_id, harness, source_session_id, agent_id, type, sequence);
CREATE INDEX events_gemini_calls ON events(source_session_id, type, tool_call_id);`)
		return err
	},
}

// migrate upgrades an older schema in place after writing a standalone backup next to
// the database. Concurrent openers serialize on the immediate transaction and
// re-check the version, so exactly one of them performs the upgrade.
func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version == schemaVersion {
		return nil
	}
	if version < 1 || version > schemaVersion {
		return fmt.Errorf("unsupported database schema version %d: %w", version, model.ErrInvalid)
	}
	dir := filepath.Join(s.root, ".mnemo", "backups")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create backup directory: %w", err)
	}
	backup := filepath.Join(dir, fmt.Sprintf("events-schema%d-", version)+time.Now().UTC().Format("20060102T150405.000000000Z")+".sqlite")
	if err := s.Backup(ctx, backup); err != nil {
		return fmt.Errorf("back up before migration: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("re-read schema version: %w", err)
	}
	if version == schemaVersion {
		os.Remove(backup) // Another process migrated while this one backed up.
		return nil
	}
	for ; version < schemaVersion; version++ {
		if err := migrations[version](ctx, tx); err != nil {
			return fmt.Errorf("migrate schema %d to %d: %w", version, version+1, err)
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("set schema version: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}
