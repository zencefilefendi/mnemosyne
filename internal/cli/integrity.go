package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
	"github.com/zencefilefendi/mnemosyne/internal/merkle"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/store"
	"github.com/zencefilefendi/mnemosyne/internal/witness"
)

func hexHash(s string) (merkle.Hash, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		return merkle.Hash{}, fmt.Errorf("malformed hash %q: %w", s, model.ErrInvalid)
	}
	return merkle.Hash(b), nil
}

func hexHashes(path []merkle.Hash) []string {
	out := make([]string, len(path))
	for i, h := range path {
		out[i] = hex.EncodeToString(h[:])
	}
	return out
}

func parseHashes(in []string) ([]merkle.Hash, error) {
	out := make([]merkle.Hash, len(in))
	for i, s := range in {
		h, err := hexHash(s)
		if err != nil {
			return nil, err
		}
		out[i] = h
	}
	return out, nil
}

func hexPublic(s string) (ed25519.PublicKey, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("malformed public key")
	}
	return ed25519.PublicKey(b), nil
}

func trustedKey() ed25519.PublicKey {
	if key, err := checkpoint.LoadKey(false); err == nil {
		return key.Public().(ed25519.PublicKey)
	}
	return nil
}

// verifiedLog opens the log read-only and refuses to continue if it does not
// verify: nothing is signed or proven from a tampered log.
func (a *App) verifiedLog(ctx context.Context) (*store.Store, model.Project, []merkle.Hash, error) {
	s, err := a.open(ctx, false)
	if err != nil {
		return nil, model.Project{}, nil, err
	}
	p, err := s.Project(ctx)
	if err != nil {
		s.Close()
		return nil, model.Project{}, nil, err
	}
	v, leaves, err := s.VerifiedLeaves(ctx)
	if err != nil {
		s.Close()
		return nil, model.Project{}, nil, err
	}
	if v.Break != "" {
		s.Close()
		return nil, model.Project{}, nil, fmt.Errorf("log does not verify (sequence %d: %s): %w", v.BreakSequence, v.Break, model.ErrConflict)
	}
	return s, p, leaves, nil
}

func signHead(projectID string, leaves []merkle.Hash) (checkpoint.Checkpoint, error) {
	key, err := checkpoint.LoadKey(true)
	if err != nil {
		return checkpoint.Checkpoint{}, err
	}
	root := merkle.Root(leaves)
	return checkpoint.Sign(key, projectID, uint64(len(leaves)), hex.EncodeToString(root[:]), time.Now()), nil
}

func (a *App) checkpoint(ctx context.Context, args []string) error {
	f := a.flags("checkpoint")
	witnessed := f.Bool("witness", false, "also publish the signed tree head's digest to a Rekor transparency log")
	logURL := f.String("log", witness.DefaultLog, "Rekor log for --witness")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usage("checkpoint takes no positional arguments")
	}
	s, p, leaves, err := a.verifiedLog(ctx)
	if err != nil {
		if errors.Is(err, model.ErrConflict) {
			return fmt.Errorf("refusing to sign: %w", err)
		}
		return err
	}
	defer s.Close()
	c, err := signHead(p.ID, leaves)
	if err != nil {
		return err
	}
	path, err := checkpoint.Save(p.Root, c)
	if err != nil {
		return err
	}
	public, _ := hexPublic(c.PublicKey)
	text := fmt.Sprintf("Signed tree head: size %d\nRoot: %s\nSigner: %s\nFile: %s\n", c.TreeSize, c.Root, checkpoint.Fingerprint(public), terminalText(path, false))
	if !*witnessed {
		return a.print(c, text+"Keep a copy where this project's owner cannot rewrite it, or publish it with --witness; later logs can be proven to extend it.\n")
	}
	key, err := checkpoint.LoadKey(false)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	receipt, err := witness.Submit(ctx, client, *logURL, key, c)
	if err != nil {
		return fmt.Errorf("checkpoint saved at %s, but witnessing failed: %w", path, err)
	}
	receiptPath, err := witness.Save(path, receipt)
	if err != nil {
		return err
	}
	text += fmt.Sprintf("Witnessed: %s entry %d (uuid %s) at %s\nReceipt: %s\nOnly a SHA-512 digest, the public key and a signature were published.\n",
		terminalText(receipt.Log, false), receipt.LogIndex, terminalText(receipt.UUID, false), receipt.Time().Format(time.RFC3339), terminalText(receiptPath, false))
	return a.print(map[string]any{"checkpoint": c, "path": path, "witness": receipt, "receipt_path": receiptPath}, text)
}

type checkpointResult struct {
	Path     string         `json:"path"`
	TreeSize uint64         `json:"tree_size"`
	Signer   string         `json:"signer"`
	Problem  string         `json:"problem,omitempty"`
	Witness  *witnessResult `json:"witness,omitempty"`
}

type witnessResult struct {
	Log               string `json:"log"`
	LogIndex          int64  `json:"log_index"`
	IntegratedTime    string `json:"integrated_time"`
	TimestampVerified bool   `json:"timestamp_verified"`
	Problem           string `json:"problem,omitempty"`
}

type verifyResult struct {
	store.Verification
	Checkpoints   []checkpointResult `json:"checkpoints"`
	Superseded    []string           `json:"superseded_checkpoints,omitempty"`
	SignerTrusted bool               `json:"signer_checked_against_local_key"`
}

// checkHead validates a signed tree head against the recomputed leaves.
func checkHead(c checkpoint.Checkpoint, projectID string, leaves []merkle.Hash, trusted ed25519.PublicKey) string {
	if err := c.Check(trusted); err != nil {
		return "invalid signature: " + err.Error()
	}
	if c.ProjectID != projectID {
		return "tree head belongs to another project"
	}
	if c.TreeSize > uint64(len(leaves)) {
		return "log is smaller than the signed tree head: events were truncated"
	}
	root := merkle.Root(leaves[:c.TreeSize])
	if hex.EncodeToString(root[:]) != c.Root {
		return "log differs from the signed tree head: history was rewritten"
	}
	return ""
}

func (a *App) verify(ctx context.Context, args []string) (int, error) {
	f := a.flags("verify")
	logKeyPath := f.String("rekor-key", "", "PEM public key of the Rekor log: also verify witness receipts' signed entry timestamps")
	if err := parse(f, args); err != nil {
		return 0, err
	}
	if f.NArg() != 0 {
		return 0, usage("verify takes no positional arguments")
	}
	var logKey []byte
	if *logKeyPath != "" {
		var err error
		if logKey, err = os.ReadFile(*logKeyPath); err != nil {
			return 0, err
		}
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return 0, err
	}
	defer s.Close()
	p, err := s.Project(ctx)
	if err != nil {
		return 0, err
	}
	v, leaves, err := s.VerifiedLeaves(ctx)
	if err != nil {
		return 0, err
	}
	out := verifyResult{Verification: v, Checkpoints: []checkpointResult{}}
	trusted := trustedKey()
	out.SignerTrusted = trusted != nil
	heads, paths, superseded, err := checkpoint.LoadAll(p.Root)
	if err != nil {
		return 0, err
	}
	out.Superseded = superseded
	broken := v.Break != ""
	for i, c := range heads {
		r := checkpointResult{Path: paths[i], TreeSize: c.TreeSize}
		if pub, err := hexPublic(c.PublicKey); err == nil {
			r.Signer = checkpoint.Fingerprint(pub)
		}
		if v.Break == "" {
			r.Problem = checkHead(c, p.ID, leaves, trusted)
		} else {
			r.Problem = "not checked: the log itself does not verify"
		}
		receipt, witnessed, err := witness.Load(paths[i])
		if err != nil {
			r.Witness = &witnessResult{Problem: err.Error()}
		} else if witnessed {
			w := &witnessResult{Log: receipt.Log, LogIndex: receipt.LogIndex, IntegratedTime: receipt.Time().Format(time.RFC3339)}
			if err := receipt.Check(c); err != nil {
				w.Problem = err.Error()
			} else if logKey != nil {
				if err := receipt.CheckTimestamp(logKey); err != nil {
					w.Problem = err.Error()
				} else {
					w.TimestampVerified = true
				}
			}
			r.Witness = w
		}
		broken = broken || r.Problem != "" || (r.Witness != nil && r.Witness.Problem != "")
		out.Checkpoints = append(out.Checkpoints, r)
	}
	var b strings.Builder
	if v.Break != "" {
		fmt.Fprintf(&b, "TAMPERED at sequence %d: %s\nVerified %d events before the break.\n", v.BreakSequence, v.Break, v.Events)
	} else {
		fmt.Fprintf(&b, "Merkle log intact: %d events (%d pruned)\nTree head: size %d, root %s\n", v.Events, v.Pruned, v.TreeSize, v.Root)
	}
	for _, r := range out.Checkpoints {
		status := "ok"
		if r.Problem != "" {
			status = "TAMPERED: " + r.Problem
		}
		fmt.Fprintf(&b, "Signed tree head size %d by %s: %s\n", r.TreeSize, r.Signer, status)
		if w := r.Witness; w != nil {
			switch {
			case w.Problem != "":
				fmt.Fprintf(&b, "  witness receipt INVALID: %s\n", w.Problem)
			case w.TimestampVerified:
				fmt.Fprintf(&b, "  witnessed by %s, entry %d, %s (log signature verified)\n", terminalText(w.Log, false), w.LogIndex, w.IntegratedTime)
			default:
				fmt.Fprintf(&b, "  witnessed by %s, entry %d, %s (pass --rekor-key to verify the log's signature)\n", terminalText(w.Log, false), w.LogIndex, w.IntegratedTime)
			}
		}
	}
	if len(superseded) > 0 {
		fmt.Fprintf(&b, "%d checkpoints from the pre-release linear chain are superseded; run mnemo checkpoint.\n", len(superseded))
	}
	if len(out.Checkpoints) == 0 {
		b.WriteString("No signed tree heads: truncation or a rebuilt log cannot be detected. Run mnemo checkpoint.\n")
	} else if !out.SignerTrusted {
		b.WriteString("No local signing key: signatures were checked for consistency, not against a trusted signer.\n")
	}
	if err := a.print(out, b.String()); err != nil {
		return 0, err
	}
	if broken {
		return 0, fmt.Errorf("integrity check failed: %w", model.ErrConflict)
	}
	return 0, nil
}

// proofDocument is self-contained: a verifier needs neither the database
// nor the payload, only this file (and, to trust the signer, its key).
type proofDocument struct {
	Version         int                    `json:"version"`
	Kind            string                 `json:"kind"` // inclusion or consistency
	TreeHead        checkpoint.Checkpoint  `json:"tree_head"`
	LeafIndex       uint64                 `json:"leaf_index,omitempty"`
	Event           *store.LeafEvent       `json:"event,omitempty"`
	AuditPath       []string               `json:"audit_path,omitempty"`
	OldTreeHead     *checkpoint.Checkpoint `json:"old_tree_head,omitempty"`
	ConsistencyPath []string               `json:"consistency_path,omitempty"`
}

func readCheckpoint(path string) (checkpoint.Checkpoint, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return checkpoint.Checkpoint{}, err
	}
	c, err := checkpoint.Parse(data)
	if err != nil {
		return checkpoint.Checkpoint{}, fmt.Errorf("%s: %w: %w", path, model.ErrInvalid, err)
	}
	return c, nil
}

func (a *App) prove(ctx context.Context, args []string) error {
	f := a.flags("prove")
	against := f.String("checkpoint", "", "prove inclusion against this signed tree head instead of a new one")
	consistency := f.String("consistency", "", "prove the current log extends this signed tree head")
	if err := parse(f, args); err != nil {
		return err
	}
	if (*consistency == "") == (f.NArg() != 1) || (*consistency != "" && *against != "") {
		return usage("prove EVENT_ID [--checkpoint FILE] | prove --consistency FILE")
	}
	s, p, leaves, err := a.verifiedLog(ctx)
	if err != nil {
		return err
	}
	defer s.Close()
	doc := proofDocument{Version: 1}
	if *consistency != "" {
		old, err := readCheckpoint(*consistency)
		if err != nil {
			return err
		}
		if problem := checkHead(old, p.ID, leaves, nil); problem != "" {
			return fmt.Errorf("cannot prove consistency: %s: %w", problem, model.ErrConflict)
		}
		head, err := signHead(p.ID, leaves)
		if err != nil {
			return err
		}
		path, err := merkle.ConsistencyProof(leaves, old.TreeSize)
		if err != nil {
			return err
		}
		doc.Kind, doc.TreeHead, doc.OldTreeHead, doc.ConsistencyPath = "consistency", head, &old, hexHashes(path)
	} else {
		event, err := s.EventLeafByID(ctx, f.Arg(0))
		if err != nil {
			return err
		}
		head, err := signHead(p.ID, leaves)
		if err != nil {
			return err
		}
		if *against != "" {
			if head, err = readCheckpoint(*against); err != nil {
				return err
			}
			if problem := checkHead(head, p.ID, leaves, nil); problem != "" {
				return fmt.Errorf("cannot prove against that tree head: %s: %w", problem, model.ErrConflict)
			}
			if event.LeafIndex >= head.TreeSize {
				return fmt.Errorf("event is newer than that tree head (leaf %d, size %d): %w", event.LeafIndex, head.TreeSize, model.ErrInvalid)
			}
		}
		path, err := merkle.InclusionProof(leaves[:head.TreeSize], event.LeafIndex)
		if err != nil {
			return err
		}
		doc.Kind, doc.TreeHead, doc.LeafIndex, doc.Event, doc.AuditPath = "inclusion", head, event.LeafIndex, &event, hexHashes(path)
	}
	encoder := json.NewEncoder(a.out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(doc)
}

func (a *App) verifyProof(ctx context.Context, args []string) error {
	f := a.flags("verify-proof")
	payloadPath := f.String("payload", "", "also check this file is the event's exact payload")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 1 {
		return usage("verify-proof FILE [--payload FILE]")
	}
	data, err := os.ReadFile(f.Arg(0))
	if err != nil {
		return err
	}
	var doc proofDocument
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&doc); err != nil || doc.Version != 1 {
		return fmt.Errorf("not a mnemosyne proof: %w", model.ErrInvalid)
	}
	trusted := trustedKey()
	if err := doc.TreeHead.Check(trusted); err != nil {
		return fmt.Errorf("tree head signature: %v: %w", err, model.ErrConflict)
	}
	newRoot, err := hexHash(doc.TreeHead.Root)
	if err != nil {
		return err
	}
	var b strings.Builder
	switch doc.Kind {
	case "inclusion":
		if doc.Event == nil {
			return fmt.Errorf("inclusion proof without an event: %w", model.ErrInvalid)
		}
		sha, err := hex.DecodeString(doc.Event.PayloadSHA256)
		if err != nil || len(sha) != 32 {
			return fmt.Errorf("malformed payload digest: %w", model.ErrInvalid)
		}
		path, err := parseHashes(doc.AuditPath)
		if err != nil {
			return err
		}
		leaf := store.EventLeaf(doc.TreeHead.ProjectID, doc.Event.Event, sha)
		if doc.LeafIndex != doc.Event.LeafIndex || !merkle.VerifyInclusion(doc.LeafIndex, doc.TreeHead.TreeSize, leaf, path, newRoot) {
			return fmt.Errorf("inclusion proof does not verify: %w", model.ErrConflict)
		}
		if *payloadPath != "" {
			payload, err := os.ReadFile(*payloadPath)
			if err != nil {
				return err
			}
			got := sha256.Sum256(payload)
			if hex.EncodeToString(got[:]) != doc.Event.PayloadSHA256 {
				return fmt.Errorf("payload does not match the committed digest: %w", model.ErrConflict)
			}
			b.WriteString("Payload matches the committed digest.\n")
		}
		fmt.Fprintf(&b, "Event %s (sequence %d, %s) is leaf %d of the signed tree of size %d.\n",
			doc.Event.Event.ID, doc.Event.Event.Sequence, terminalText(doc.Event.Event.Type, false), doc.LeafIndex, doc.TreeHead.TreeSize)
	case "consistency":
		if doc.OldTreeHead == nil {
			return fmt.Errorf("consistency proof without an old tree head: %w", model.ErrInvalid)
		}
		if err := doc.OldTreeHead.Check(trusted); err != nil {
			return fmt.Errorf("old tree head signature: %v: %w", err, model.ErrConflict)
		}
		oldRoot, err := hexHash(doc.OldTreeHead.Root)
		if err != nil {
			return err
		}
		path, err := parseHashes(doc.ConsistencyPath)
		if err != nil {
			return err
		}
		if doc.OldTreeHead.ProjectID != doc.TreeHead.ProjectID ||
			!merkle.VerifyConsistency(doc.OldTreeHead.TreeSize, doc.TreeHead.TreeSize, oldRoot, newRoot, path) {
			return fmt.Errorf("consistency proof does not verify: the log was not only appended to: %w", model.ErrConflict)
		}
		fmt.Fprintf(&b, "The log of size %d extends the signed log of size %d: nothing before it was changed or removed.\n", doc.TreeHead.TreeSize, doc.OldTreeHead.TreeSize)
	default:
		return fmt.Errorf("unknown proof kind %q: %w", doc.Kind, model.ErrInvalid)
	}
	if trusted == nil {
		b.WriteString("Signatures are self-consistent; with no local signing key the signer is not checked against a trusted key.\n")
	} else {
		b.WriteString("Signed by this user's key.\n")
	}
	return a.print(map[string]any{"verified": true, "kind": doc.Kind, "tree_size": doc.TreeHead.TreeSize}, b.String())
}

// parseAge accepts Go durations plus days ("90d").
func parseAge(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") {
		var days int
		if _, err := fmt.Sscanf(strings.TrimSuffix(s, "d"), "%d", &days); err != nil || days <= 0 {
			return 0, usage("--older-than: invalid age %q", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, usage("--older-than: invalid age %q (use 90d, 12h, ...)", s)
	}
	return d, nil
}

func (a *App) prune(ctx context.Context, args []string) error {
	f := a.flags("prune")
	older := f.String("older-than", "", "erase payloads received longer ago than this (90d, 36h, ...)")
	session := f.String("session", "", "erase payloads of this execution")
	dryRun := f.Bool("dry-run", false, "report what would be erased")
	deleteBackups := f.Bool("delete-backups", false, "also delete .mnemo/backups snapshots, which still hold erased payloads")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || (*older == "" && *session == "") {
		return usage("prune requires --older-than AGE and/or --session ID")
	}
	sel := store.PruneSelection{SessionID: *session, DryRun: *dryRun}
	if *older != "" {
		age, err := parseAge(*older)
		if err != nil {
			return err
		}
		sel.Before = time.Now().Add(-age)
	}
	s, err := a.open(ctx, !*dryRun)
	if err != nil {
		return err
	}
	defer s.Close()
	if *session != "" {
		if _, err := s.Session(ctx, *session); err != nil {
			return err
		}
	}
	r, err := s.Prune(ctx, sel)
	if err != nil {
		return err
	}
	removed := 0
	if *deleteBackups && !*dryRun {
		for _, b := range r.Backups {
			if err := os.Remove(b); err == nil {
				removed++
			}
		}
	}
	var b strings.Builder
	verb := "Erased"
	if *dryRun {
		verb = "Would erase"
	}
	fmt.Fprintf(&b, "%s the payloads of %d events in %d executions. Digests, Merkle leaves, cost rows and the redaction ledger are kept: the log and its proofs stay verifiable.\n", verb, r.Events, r.Sessions)
	if len(r.Backups) > 0 && removed == 0 {
		fmt.Fprintf(&b, "Warning: %d backups in .mnemo/backups still hold the old payloads; use --delete-backups to remove them.\n", len(r.Backups))
	} else if removed > 0 {
		fmt.Fprintf(&b, "Deleted %d backups that held the old payloads.\n", removed)
	}
	return a.print(r, b.String())
}
