package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/redact"
)

// Schema 4 adds tamper evidence and a redaction ledger.
//
// event_chain links every event to its predecessor: hash = SHA-256(domain ||
// previous hash || length-prefixed immutable event fields). Changing,
// deleting or inserting an event breaks every later link, and the head hash
// can be anchored outside the database (a signed scope, a ticket, a commit).
// The chain detects modification; it cannot stop someone with write access
// from rebuilding it, which is why the head must be anchored elsewhere.
//
// event_redactions records which detector removed what from each event, by
// fingerprint only, so redactions are auditable and reuse is queryable.
const schemaV4 = `
CREATE TABLE event_chain (
 sequence INTEGER PRIMARY KEY REFERENCES events(sequence),
 hash BLOB NOT NULL CHECK (length(hash) = 32)
);
CREATE TABLE event_redactions (
 sequence INTEGER NOT NULL REFERENCES events(sequence),
 detector TEXT NOT NULL,
 fingerprint TEXT NOT NULL
);
CREATE INDEX event_redactions_sequence ON event_redactions(sequence);
CREATE INDEX event_redactions_fingerprint ON event_redactions(fingerprint);
`

const chainDomain = "mnemosyne-event-chain-v1"

// chainGenesis binds a chain to its project, so chains cannot be spliced.
func chainGenesis(projectID string) []byte {
	sum := sha256.Sum256([]byte(chainDomain + "\x00genesis\x00" + projectID))
	return sum[:]
}

func chainLink(previous []byte, e model.Event) []byte {
	h := sha256.New()
	h.Write([]byte(chainDomain))
	h.Write(previous)
	var n [8]byte
	field := func(b []byte) {
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	binary.BigEndian.PutUint64(n[:], uint64(e.Sequence))
	field(n[:])
	for _, s := range []string{e.ID, e.ReceivedAt, e.SessionID, e.Harness, e.SourceSessionID, e.HarnessVersion, e.AdapterVersion,
		e.Type, e.SourceEventID, e.SourceTimestamp, e.AgentID, e.ParentAgentID, e.TurnID, e.ToolCallID, e.ToolName, e.WorkingDirectory} {
		field([]byte(s))
	}
	field(e.Payload)
	return h.Sum(nil)
}

const chainEventColumns = `sequence, id, received_at, session_id, harness, source_session_id, harness_version, adapter_version, type, source_event_id, source_timestamp, agent_id, parent_agent_id, turn_id, tool_call_id, tool_name, working_directory, payload`

func scanChainEvent(row scanner) (model.Event, error) {
	var e model.Event
	err := row.Scan(&e.Sequence, &e.ID, &e.ReceivedAt, &e.SessionID, &e.Harness, &e.SourceSessionID, &e.HarnessVersion, &e.AdapterVersion,
		&e.Type, &e.SourceEventID, &e.SourceTimestamp, &e.AgentID, &e.ParentAgentID, &e.TurnID, &e.ToolCallID, &e.ToolName, &e.WorkingDirectory, &e.Payload)
	return e, err
}

func chainHead(ctx context.Context, tx *sql.Tx) ([]byte, error) {
	var head []byte
	err := tx.QueryRowContext(ctx, "SELECT hash FROM event_chain ORDER BY sequence DESC LIMIT 1").Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		var project string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM project WHERE singleton = 1").Scan(&project); err != nil {
			return nil, fmt.Errorf("read project identity: %w", err)
		}
		return chainGenesis(project), nil
	}
	return head, err
}

// appendChain links one newly inserted event, inside its transaction.
func appendChain(ctx context.Context, tx *sql.Tx, sequence int64) error {
	previous, err := chainHead(ctx, tx)
	if err != nil {
		return fmt.Errorf("read chain head: %w", err)
	}
	e, err := scanChainEvent(tx.QueryRowContext(ctx, "SELECT "+chainEventColumns+" FROM events WHERE sequence = ?", sequence))
	if err != nil {
		return fmt.Errorf("read event for chain: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO event_chain (sequence, hash) VALUES (?, ?)", sequence, chainLink(previous, e)); err != nil {
		return fmt.Errorf("extend event chain: %w", err)
	}
	return nil
}

// sealExistingEvents chains events recorded before schema 4, in order.
func sealExistingEvents(ctx context.Context, tx *sql.Tx) error {
	previous, err := chainHead(ctx, tx)
	if err != nil {
		return err
	}
	var after int64
	for {
		rows, err := tx.QueryContext(ctx, "SELECT "+chainEventColumns+" FROM events WHERE sequence > ? ORDER BY sequence LIMIT 2000", after)
		if err != nil {
			return err
		}
		var batch []model.Event
		for rows.Next() {
			e, err := scanChainEvent(rows)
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
			return nil
		}
		for _, e := range batch {
			previous = chainLink(previous, e)
			if _, err := tx.ExecContext(ctx, "INSERT INTO event_chain (sequence, hash) VALUES (?, ?)", e.Sequence, previous); err != nil {
				return err
			}
			after = e.Sequence
		}
	}
}

// Verification is the result of recomputing the chain.
type Verification struct {
	Events int64  `json:"events"`
	Head   string `json:"head"`
	// Break describes the first inconsistency; empty means intact.
	Break         string `json:"break,omitempty"`
	BreakSequence int64  `json:"break_sequence,omitempty"`
}

// Verify recomputes every link from the genesis. It reads only.
func (s *Store) Verify(ctx context.Context) (Verification, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Verification{}, err
	}
	defer tx.Rollback()
	var project string
	if err := tx.QueryRowContext(ctx, "SELECT id FROM project WHERE singleton = 1").Scan(&project); err != nil {
		return Verification{}, fmt.Errorf("read project identity: %w", err)
	}
	v := Verification{}
	previous := chainGenesis(project)
	fail := func(sequence int64, reason string) (Verification, error) {
		v.Break, v.BreakSequence, v.Head = reason, sequence, hex.EncodeToString(previous)
		return v, nil
	}
	// A full outer walk: every event needs a link and every link an event.
	rows, err := tx.QueryContext(ctx, `SELECT coalesce(e.sequence, c.sequence), e.sequence IS NULL, c.hash FROM events e LEFT JOIN event_chain c ON c.sequence = e.sequence
 UNION ALL SELECT c.sequence, 1, c.hash FROM event_chain c WHERE NOT EXISTS (SELECT 1 FROM events e WHERE e.sequence = c.sequence)
 ORDER BY 1`)
	if err != nil {
		return Verification{}, err
	}
	type link struct {
		sequence int64
		orphan   bool
		hash     []byte
	}
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.sequence, &l.orphan, &l.hash); err != nil {
			rows.Close()
			return Verification{}, err
		}
		links = append(links, l)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return Verification{}, err
	}
	stmt, err := tx.PrepareContext(ctx, "SELECT "+chainEventColumns+" FROM events WHERE sequence = ?")
	if err != nil {
		return Verification{}, err
	}
	defer stmt.Close()
	for _, l := range links {
		if l.orphan {
			return fail(l.sequence, "event deleted: its chain link remains")
		}
		if l.hash == nil {
			return fail(l.sequence, "event has no chain link: inserted outside the recorder")
		}
		e, err := scanChainEvent(stmt.QueryRowContext(ctx, l.sequence))
		if err != nil {
			return Verification{}, err
		}
		expected := chainLink(previous, e)
		if string(expected) != string(l.hash) {
			return fail(l.sequence, "chain broken: this event, or one before it, was modified, removed or inserted")
		}
		previous = expected
		v.Events++
	}
	v.Head = hex.EncodeToString(previous)
	return v, nil
}

// Policy is the project's capture policy, from .mnemo/policy.json.
type Policy struct {
	Redaction struct {
		// Enabled defaults to true when the file or field is absent.
		Enabled           *bool    `json:"enabled,omitempty"`
		DisabledDetectors []string `json:"disabled_detectors,omitempty"`
	} `json:"redaction"`
}

// loadRedactor reads the project key and policy. Writers create a missing
// key; a policy that disables redaction yields nil.
func loadRedactor(root string, create bool) (*redact.Redactor, error) {
	dir := filepath.Join(root, ".mnemo")
	var policy Policy
	if data, err := os.ReadFile(filepath.Join(dir, "policy.json")); err == nil {
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&policy); err != nil {
			return nil, fmt.Errorf("read .mnemo/policy.json: %w: %w", model.ErrInvalid, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if policy.Redaction.Enabled != nil && !*policy.Redaction.Enabled {
		return nil, nil
	}
	path := filepath.Join(dir, "redaction.key")
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && create {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if errors.Is(err, os.ErrExist) {
			key, err = os.ReadFile(path) // Another writer created it first.
		} else if err == nil {
			_, err = f.Write(key)
			err = errors.Join(err, f.Sync(), f.Close())
		}
		if err != nil {
			return nil, fmt.Errorf("create redaction key: %w", err)
		}
	} else if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // Readers never redact.
		}
		return nil, fmt.Errorf("read redaction key: %w", err)
	}
	return redact.New(key, policy.Redaction.DisabledDetectors)
}

// ChainHead returns the newest linked sequence and its hash (hex). An empty
// chain returns sequence 0 and the project genesis.
func (s *Store) ChainHead(ctx context.Context) (int64, string, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback()
	var sequence int64
	err = tx.QueryRowContext(ctx, "SELECT sequence FROM event_chain ORDER BY sequence DESC LIMIT 1").Scan(&sequence)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, "", err
	}
	head, err := chainHead(ctx, tx)
	if err != nil {
		return 0, "", err
	}
	return sequence, hex.EncodeToString(head), nil
}

// ChainHashAt returns the stored link hash after sequence, if it exists.
// Sequence 0 is the genesis.
func (s *Store) ChainHashAt(ctx context.Context, sequence int64) (string, bool, error) {
	if sequence == 0 {
		p, err := s.Project(ctx)
		if err != nil {
			return "", false, err
		}
		return hex.EncodeToString(chainGenesis(p.ID)), true, nil
	}
	var hash []byte
	err := s.db.QueryRowContext(ctx, "SELECT hash FROM event_chain WHERE sequence = ?", sequence).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return hex.EncodeToString(hash), err == nil, err
}
