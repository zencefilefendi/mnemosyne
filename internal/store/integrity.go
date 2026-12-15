package store

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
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

// The schema-4 linear chain survives only to be verified once by the
// migration to the Merkle log (ledger.go).
func legacyChainGenesis(projectID string) []byte {
	sum := sha256.Sum256([]byte(chainDomain + "\x00genesis\x00" + projectID))
	return sum[:]
}

func legacyChainLink(previous []byte, e model.Event) []byte {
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

const legacyChainEventColumns = `sequence, id, received_at, session_id, harness, source_session_id, harness_version, adapter_version, type, source_event_id, source_timestamp, agent_id, parent_agent_id, turn_id, tool_call_id, tool_name, working_directory, payload`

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
