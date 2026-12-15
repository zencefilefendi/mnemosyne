package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/merkle"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Schema 5 replaces the linear event chain with an RFC 6962 Merkle log.
//
// Each event's leaf commits to its immutable fields and to SHA-256 of its
// payload, not the payload itself, so a payload can be erased (prune) while
// the log, its tree heads and every proof stay verifiable. Leaves are bound
// to the project, so logs cannot be spliced. merkle_frontier holds the
// compact range, keeping the tree head current in O(log n) per event.
//
// cost_observations holds each usage-bearing event's cost row, derived at
// ingest like action_observations, so cost reports never re-parse the log.
//
// action_search becomes deletable (contentless_delete) for prune.
const schemaV5 = `
ALTER TABLE events ADD COLUMN payload_sha256 BLOB;
ALTER TABLE events ADD COLUMN pruned_at TEXT NOT NULL DEFAULT '';
CREATE TABLE merkle_leaves (
 leaf_index INTEGER PRIMARY KEY CHECK (leaf_index >= 0),
 sequence INTEGER NOT NULL UNIQUE REFERENCES events(sequence),
 hash BLOB NOT NULL CHECK (length(hash) = 32)
);
CREATE TABLE merkle_frontier (
 position INTEGER PRIMARY KEY,
 hash BLOB NOT NULL CHECK (length(hash) = 32)
);
CREATE TABLE cost_observations (
 sequence INTEGER PRIMARY KEY REFERENCES events(sequence),
 session_id TEXT NOT NULL,
 generation INTEGER NOT NULL,
 fields
);
CREATE INDEX cost_observations_session ON cost_observations(session_id, sequence);
DROP TABLE IF EXISTS event_chain;
DROP TABLE action_search;
CREATE VIRTUAL TABLE action_search USING fts5(search_text, content='', contentless_delete=1, tokenize='trigram');
INSERT INTO action_search (rowid, search_text) SELECT sequence, search_text FROM action_observations WHERE search_text != '';
`

const leafDomain = "mnemosyne-event-v2"

// EventLeaf is the Merkle leaf of an event: a domain-separated, length-
// prefixed digest of the project, the event's immutable fields and the
// SHA-256 of its payload. Anyone holding those values can recompute it.
func EventLeaf(projectID string, e model.Event, payloadSHA256 []byte) merkle.Hash {
	h := sha256.New()
	var n [8]byte
	field := func(b []byte) {
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	field([]byte(leafDomain))
	field([]byte(projectID))
	binary.BigEndian.PutUint64(n[:], uint64(e.Sequence))
	field(n[:])
	for _, s := range []string{e.ID, e.ReceivedAt, e.SessionID, e.Harness, e.SourceSessionID, e.HarnessVersion, e.AdapterVersion,
		e.Type, e.SourceEventID, e.SourceTimestamp, e.AgentID, e.ParentAgentID, e.TurnID, e.ToolCallID, e.ToolName, e.WorkingDirectory} {
		field([]byte(s))
	}
	field(payloadSHA256)
	return merkle.LeafHash(h.Sum(nil))
}

func payloadDigest(payload []byte) []byte {
	sum := sha256.Sum256(payload)
	return sum[:]
}

const ledgerEventColumns = `e.sequence, e.id, e.received_at, e.session_id, e.harness, e.source_session_id, e.harness_version, e.adapter_version, e.type, e.source_event_id, e.source_timestamp, e.agent_id, e.parent_agent_id, e.turn_id, e.tool_call_id, e.tool_name, e.working_directory, e.payload, e.payload_sha256, e.pruned_at`

type ledgerEvent struct {
	model.Event
	sha    []byte
	pruned string
}

func scanLedgerEvent(row scanner) (ledgerEvent, error) {
	var e ledgerEvent
	err := row.Scan(&e.Sequence, &e.ID, &e.ReceivedAt, &e.SessionID, &e.Harness, &e.SourceSessionID, &e.HarnessVersion, &e.AdapterVersion,
		&e.Type, &e.SourceEventID, &e.SourceTimestamp, &e.AgentID, &e.ParentAgentID, &e.TurnID, &e.ToolCallID, &e.ToolName, &e.WorkingDirectory,
		&e.Payload, &e.sha, &e.pruned)
	return e, err
}

func projectIDTx(ctx context.Context, tx *sql.Tx) (string, error) {
	var id string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM project WHERE singleton = 1").Scan(&id); err != nil {
		return "", fmt.Errorf("read project identity: %w", err)
	}
	return id, nil
}

func loadFrontier(ctx context.Context, tx *sql.Tx) (merkle.Frontier, error) {
	var size uint64
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(leaf_index) + 1, 0) FROM merkle_leaves").Scan(&size); err != nil {
		return merkle.Frontier{}, fmt.Errorf("read tree size: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "SELECT hash FROM merkle_frontier ORDER BY position")
	if err != nil {
		return merkle.Frontier{}, fmt.Errorf("read frontier: %w", err)
	}
	f := merkle.Frontier{Size: size}
	for rows.Next() {
		var h []byte
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return merkle.Frontier{}, err
		}
		f.Nodes = append(f.Nodes, merkle.Hash(h))
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return merkle.Frontier{}, err
	}
	// One node per set bit of the size, or the frontier was tampered with.
	if len(f.Nodes) != bits.OnesCount64(size) {
		return merkle.Frontier{}, fmt.Errorf("merkle frontier does not match tree size %d: %w", size, model.ErrConflict)
	}
	return f, nil
}

func saveFrontier(ctx context.Context, tx *sql.Tx, f merkle.Frontier) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM merkle_frontier"); err != nil {
		return err
	}
	for i, node := range f.Nodes {
		if _, err := tx.ExecContext(ctx, "INSERT INTO merkle_frontier (position, hash) VALUES (?, ?)", i, node[:]); err != nil {
			return fmt.Errorf("write frontier: %w", err)
		}
	}
	return nil
}

// appendLeaf adds one event to the log, inside its transaction.
func appendLeaf(ctx context.Context, tx *sql.Tx, projectID string, e model.Event, payloadSHA []byte) error {
	f, err := loadFrontier(ctx, tx)
	if err != nil {
		return err
	}
	leaf := EventLeaf(projectID, e, payloadSHA)
	if _, err := tx.ExecContext(ctx, "INSERT INTO merkle_leaves (leaf_index, sequence, hash) VALUES (?, ?, ?)", f.Size, e.Sequence, leaf[:]); err != nil {
		return fmt.Errorf("append merkle leaf: %w", err)
	}
	f.Append(leaf)
	return saveFrontier(ctx, tx, f)
}

// backfillLedger hashes payloads and appends leaves for every event without
// a leaf, in sequence order: the migration from schema 4 and a fresh log.
func backfillLedger(ctx context.Context, tx *sql.Tx) error {
	projectID, err := projectIDTx(ctx, tx)
	if err != nil {
		return err
	}
	f, err := loadFrontier(ctx, tx)
	if err != nil {
		return err
	}
	var after int64
	for {
		rows, err := tx.QueryContext(ctx, "SELECT "+ledgerEventColumns+" FROM events e WHERE e.sequence > ? AND NOT EXISTS (SELECT 1 FROM merkle_leaves l WHERE l.sequence = e.sequence) ORDER BY e.sequence LIMIT 2000", after)
		if err != nil {
			return err
		}
		var batch []ledgerEvent
		for rows.Next() {
			e, err := scanLedgerEvent(rows)
			if err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, e)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		if len(batch) == 0 {
			return saveFrontier(ctx, tx, f)
		}
		for _, e := range batch {
			sha := e.sha
			if len(sha) == 0 {
				sha = payloadDigest(e.Payload)
				if _, err := tx.ExecContext(ctx, "UPDATE events SET payload_sha256 = ? WHERE sequence = ?", sha, e.Sequence); err != nil {
					return err
				}
			}
			leaf := EventLeaf(projectID, e.Event, sha)
			if _, err := tx.ExecContext(ctx, "INSERT INTO merkle_leaves (leaf_index, sequence, hash) VALUES (?, ?, ?)", f.Size, e.Sequence, leaf[:]); err != nil {
				return err
			}
			f.Append(leaf)
			after = e.Sequence
		}
	}
}

// verifyLegacyChain checks a schema-4 linear chain before the migration
// replaces it: carrying tampered history into a fresh log would launder it.
func verifyLegacyChain(ctx context.Context, tx *sql.Tx) error {
	var links int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM event_chain").Scan(&links); err != nil || links == 0 {
		return err
	}
	projectID, err := projectIDTx(ctx, tx)
	if err != nil {
		return err
	}
	previous := legacyChainGenesis(projectID)
	rows, err := tx.QueryContext(ctx, "SELECT "+legacyChainEventColumns+", c.hash FROM events JOIN event_chain c USING (sequence) ORDER BY sequence")
	if err != nil {
		return err
	}
	defer rows.Close()
	var checked int64
	for rows.Next() {
		var e model.Event
		var hash []byte
		if err := rows.Scan(&e.Sequence, &e.ID, &e.ReceivedAt, &e.SessionID, &e.Harness, &e.SourceSessionID, &e.HarnessVersion, &e.AdapterVersion,
			&e.Type, &e.SourceEventID, &e.SourceTimestamp, &e.AgentID, &e.ParentAgentID, &e.TurnID, &e.ToolCallID, &e.ToolName, &e.WorkingDirectory, &e.Payload, &hash); err != nil {
			return err
		}
		previous = legacyChainLink(previous, e)
		if !bytes.Equal(previous, hash) {
			return fmt.Errorf("schema 4 event chain is broken at sequence %d; refusing to migrate tampered history (set MNEMO_MIGRATE_FORCE=1 to override): %w", e.Sequence, model.ErrConflict)
		}
		checked++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if checked != links {
		return fmt.Errorf("schema 4 event chain has %d links for %d chained events: %w", links, checked, model.ErrConflict)
	}
	return nil
}

func migrateToLedger(ctx context.Context, tx *sql.Tx) error {
	var chain int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name = 'event_chain'").Scan(&chain); err != nil {
		return err
	}
	if chain == 1 && os.Getenv("MNEMO_MIGRATE_FORCE") != "1" {
		if err := verifyLegacyChain(ctx, tx); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, schemaV5); err != nil {
		return err
	}
	if err := backfillLedger(ctx, tx); err != nil {
		return fmt.Errorf("build merkle log: %w", err)
	}
	return rebuildCostObservations(ctx, tx)
}

// TreeHead is a log's size and root.
type TreeHead struct {
	Size uint64      `json:"tree_size"`
	Root merkle.Hash `json:"-"`
}

// RootHex renders the root for people and JSON.
func (t TreeHead) RootHex() string { return hex.EncodeToString(t.Root[:]) }

// Head returns the current tree head from the frontier, in O(log n).
func (s *Store) Head(ctx context.Context) (TreeHead, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return TreeHead{}, err
	}
	defer tx.Rollback()
	f, err := loadFrontier(ctx, tx)
	if err != nil {
		return TreeHead{}, err
	}
	return TreeHead{Size: f.Size, Root: f.Root()}, nil
}

// Leaves returns the stored leaf hashes in log order.
func (s *Store) Leaves(ctx context.Context) ([]merkle.Hash, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT leaf_index, hash FROM merkle_leaves ORDER BY leaf_index")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []merkle.Hash
	for rows.Next() {
		var index uint64
		var h []byte
		if err := rows.Scan(&index, &h); err != nil {
			return nil, err
		}
		if index != uint64(len(out)) || len(h) != 32 {
			return nil, fmt.Errorf("merkle leaves are not contiguous at %d: %w", index, model.ErrConflict)
		}
		out = append(out, merkle.Hash(h))
	}
	return out, rows.Err()
}

// LeafEvent is an event as committed to the log, for proofs.
type LeafEvent struct {
	LeafIndex     uint64      `json:"leaf_index"`
	Event         model.Event `json:"event"`
	PayloadSHA256 string      `json:"payload_sha256"`
	Pruned        bool        `json:"pruned"`
}

// EventLeafByID looks up an event's leaf position and committed fields.
func (s *Store) EventLeafByID(ctx context.Context, id string) (LeafEvent, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+ledgerEventColumns+", l.leaf_index FROM events e JOIN merkle_leaves l ON l.sequence = e.sequence WHERE e.id = ?", id)
	var e ledgerEvent
	var index uint64
	err := row.Scan(&e.Sequence, &e.ID, &e.ReceivedAt, &e.SessionID, &e.Harness, &e.SourceSessionID, &e.HarnessVersion, &e.AdapterVersion,
		&e.Type, &e.SourceEventID, &e.SourceTimestamp, &e.AgentID, &e.ParentAgentID, &e.TurnID, &e.ToolCallID, &e.ToolName, &e.WorkingDirectory,
		&e.Payload, &e.sha, &e.pruned, &index)
	if errors.Is(err, sql.ErrNoRows) {
		return LeafEvent{}, fmt.Errorf("event %s: %w", id, model.ErrNotFound)
	}
	if err != nil {
		return LeafEvent{}, err
	}
	e.Event.Payload = nil // proofs carry the payload digest, never the payload
	return LeafEvent{LeafIndex: index, Event: e.Event, PayloadSHA256: hex.EncodeToString(e.sha), Pruned: e.pruned != ""}, nil
}

// Verification is the result of recomputing the log from the events.
type Verification struct {
	Events   int64  `json:"events"`
	Pruned   int64  `json:"pruned"`
	TreeSize uint64 `json:"tree_size"`
	Root     string `json:"root"`
	// Break describes the first inconsistency; empty means intact.
	Break         string `json:"break,omitempty"`
	BreakSequence int64  `json:"break_sequence,omitempty"`
}

// Verify recomputes every payload digest (unless pruned), every leaf and the
// root, and checks them against the stored leaves and frontier. Read-only.
func (s *Store) Verify(ctx context.Context) (Verification, error) {
	v, _, err := s.verifyLedger(ctx)
	return v, err
}

// VerifiedLeaves verifies the log and returns its recomputed leaves.
func (s *Store) VerifiedLeaves(ctx context.Context) (Verification, []merkle.Hash, error) {
	return s.verifyLedger(ctx)
}

func (s *Store) verifyLedger(ctx context.Context) (Verification, []merkle.Hash, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Verification{}, nil, err
	}
	defer tx.Rollback()
	projectID, err := projectIDTx(ctx, tx)
	if err != nil {
		return Verification{}, nil, err
	}
	v := Verification{}
	var leaves []merkle.Hash
	fail := func(sequence int64, reason string) (Verification, []merkle.Hash, error) {
		v.Break, v.BreakSequence = reason, sequence
		root := merkle.Root(leaves)
		v.TreeSize, v.Root = uint64(len(leaves)), hex.EncodeToString(root[:])
		return v, leaves, nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT "+ledgerEventColumns+", l.leaf_index, l.hash FROM events e LEFT JOIN merkle_leaves l ON l.sequence = e.sequence ORDER BY e.sequence")
	if err != nil {
		return Verification{}, nil, err
	}
	for rows.Next() {
		var e ledgerEvent
		var index sql.NullInt64
		var stored []byte
		if err := rows.Scan(&e.Sequence, &e.ID, &e.ReceivedAt, &e.SessionID, &e.Harness, &e.SourceSessionID, &e.HarnessVersion, &e.AdapterVersion,
			&e.Type, &e.SourceEventID, &e.SourceTimestamp, &e.AgentID, &e.ParentAgentID, &e.TurnID, &e.ToolCallID, &e.ToolName, &e.WorkingDirectory,
			&e.Payload, &e.sha, &e.pruned, &index, &stored); err != nil {
			rows.Close()
			return Verification{}, nil, err
		}
		if !index.Valid {
			rows.Close()
			return fail(e.Sequence, "event has no leaf: inserted outside the recorder")
		}
		if index.Int64 != int64(len(leaves)) {
			rows.Close()
			return fail(e.Sequence, "leaf order broken: an event was removed or reordered")
		}
		if e.pruned == "" && !bytes.Equal(payloadDigest(e.Payload), e.sha) {
			rows.Close()
			return fail(e.Sequence, "payload modified: it no longer matches its committed digest")
		}
		leaf := EventLeaf(projectID, e.Event, e.sha)
		if !bytes.Equal(leaf[:], stored) {
			rows.Close()
			return fail(e.Sequence, "event modified: its fields no longer match their leaf")
		}
		leaves = append(leaves, leaf)
		v.Events++
		if e.pruned != "" {
			v.Pruned++
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return Verification{}, nil, err
	}
	var stored int64
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM merkle_leaves").Scan(&stored); err != nil {
		return Verification{}, nil, err
	}
	if stored != int64(len(leaves)) {
		var orphan int64
		tx.QueryRowContext(ctx, "SELECT min(sequence) FROM merkle_leaves l WHERE NOT EXISTS (SELECT 1 FROM events e WHERE e.sequence = l.sequence)").Scan(&orphan)
		return fail(orphan, "event deleted: its leaf remains")
	}
	f, err := loadFrontier(ctx, tx)
	if err != nil {
		return fail(0, err.Error())
	}
	root := merkle.Root(leaves)
	if f.Size != uint64(len(leaves)) || f.Root() != root {
		return fail(0, "tree head inconsistent with the leaves")
	}
	v.TreeSize, v.Root = uint64(len(leaves)), hex.EncodeToString(root[:])
	return v, leaves, nil
}

// PrunedPayload replaces an erased payload. It is valid JSON, so every
// projection keeps working; the committed digest still proves what it was.
const PrunedPayload = `{"pruned":true}`

// PruneSelection chooses events whose payloads to erase.
type PruneSelection struct {
	Before    time.Time // received before this instant (zero: no age bound)
	SessionID string    // only this execution (empty: any)
	DryRun    bool
}

// PruneResult reports an erasure.
type PruneResult struct {
	Events   int      `json:"events"`
	Sessions int      `json:"sessions"`
	Backups  []string `json:"backups_with_old_payloads"`
	DryRun   bool     `json:"dry_run"`
}

// Prune erases payloads and everything derived from their content (action
// inputs, search text, full-text rows) while keeping digests, leaves, cost
// rows and the redaction ledger, so the log, tree heads and proofs stay
// valid. secure_delete overwrites freed content and the WAL is truncated,
// so erased bytes do not linger in the database files.
func (s *Store) Prune(ctx context.Context, sel PruneSelection) (PruneResult, error) {
	if !sel.DryRun {
		if err := s.requireWritable(); err != nil {
			return PruneResult{}, err
		}
	}
	if sel.Before.IsZero() && sel.SessionID == "" {
		return PruneResult{}, fmt.Errorf("prune needs an age or a session: %w", model.ErrInvalid)
	}
	query := "SELECT sequence, received_at, session_id FROM events WHERE pruned_at = ''"
	var args []any
	if sel.SessionID != "" {
		query += " AND session_id = ?"
		args = append(args, sel.SessionID)
	}
	rows, err := s.db.QueryContext(ctx, query+" ORDER BY sequence", args...)
	if err != nil {
		return PruneResult{}, err
	}
	var targets []int64
	sessions := map[string]bool{}
	for rows.Next() {
		var sequence int64
		var received, session string
		if err := rows.Scan(&sequence, &received, &session); err != nil {
			rows.Close()
			return PruneResult{}, err
		}
		// Times compare as instants: RFC 3339 strings with differing
		// fractional digits do not sort chronologically.
		if !sel.Before.IsZero() {
			at, err := time.Parse(time.RFC3339Nano, received)
			if err != nil || !at.Before(sel.Before) {
				continue
			}
		}
		targets = append(targets, sequence)
		sessions[session] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return PruneResult{}, err
	}
	result := PruneResult{Events: len(targets), Sessions: len(sessions), DryRun: sel.DryRun}
	result.Backups, _ = filepath.Glob(filepath.Join(s.root, ".mnemo", "backups", "*.sqlite"))
	if sel.DryRun || len(targets) == 0 {
		return result, nil
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA secure_delete = ON"); err != nil {
		return PruneResult{}, err
	}
	defer s.db.ExecContext(context.Background(), "PRAGMA secure_delete = OFF")
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PruneResult{}, err
	}
	defer tx.Rollback()
	now := model.Now()
	for _, sequence := range targets {
		if _, err := tx.ExecContext(ctx, "UPDATE events SET payload = CAST(? AS BLOB), pruned_at = ? WHERE sequence = ?", PrunedPayload, now, sequence); err != nil {
			return PruneResult{}, fmt.Errorf("prune event %d: %w", sequence, err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE action_observations SET input_json = NULL, search_text = '' WHERE sequence = ?", sequence); err != nil {
			return PruneResult{}, fmt.Errorf("prune action input %d: %w", sequence, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM action_search WHERE rowid = ?", sequence); err != nil {
			return PruneResult{}, fmt.Errorf("prune search row %d: %w", sequence, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return PruneResult{}, err
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return result, fmt.Errorf("truncate WAL after prune: %w", err)
	}
	return result, nil
}

// RebuildLedgerForTesting recomputes missing digests, leaves and the
// frontier, exactly as an attacker with write access could. Tests use it to
// show that only a signed tree head detects such a rebuild.
func RebuildLedgerForTesting(ctx context.Context, root string) error {
	s, err := Open(ctx, root, true)
	if err != nil {
		return err
	}
	defer s.Close()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := backfillLedger(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// HeadAt is the tree head over the events with sequence <= through: leaves
// are appended in commit order, so they form a prefix of the log.
func (s *Store) HeadAt(ctx context.Context, through int64) (TreeHead, error) {
	var size uint64
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM merkle_leaves WHERE sequence <= ?", through).Scan(&size); err != nil {
		return TreeHead{}, err
	}
	leaves, err := s.Leaves(ctx)
	if err != nil {
		return TreeHead{}, err
	}
	if size > uint64(len(leaves)) {
		return TreeHead{}, fmt.Errorf("tree prefix larger than the log: %w", model.ErrConflict)
	}
	return TreeHead{Size: size, Root: merkle.Root(leaves[:size])}, nil
}
