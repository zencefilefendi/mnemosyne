package cli

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func (a *App) checkpoint(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return usage("checkpoint takes no arguments")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	p, err := s.Project(ctx)
	if err != nil {
		return err
	}
	// Sign only a chain that verifies: a checkpoint must never bless tampering.
	v, err := s.Verify(ctx)
	if err != nil {
		return err
	}
	if v.Break != "" {
		return fmt.Errorf("refusing to sign a broken chain (sequence %d: %s): %w", v.BreakSequence, v.Break, model.ErrConflict)
	}
	through, head, err := s.ChainHead(ctx)
	if err != nil {
		return err
	}
	key, err := checkpoint.LoadKey(true)
	if err != nil {
		return err
	}
	c := checkpoint.Sign(key, p.ID, through, head, time.Now())
	path, err := checkpoint.Save(p.Root, c)
	if err != nil {
		return err
	}
	return a.print(c, fmt.Sprintf("Signed checkpoint through sequence %d\nHead: %s\nSigner: %s\nFile: %s\nCopy the file somewhere this project's owner cannot rewrite to detect truncation or a rebuilt chain.\n",
		through, head, checkpoint.Fingerprint(key.Public().(ed25519.PublicKey)), terminalText(path, false)))
}

type checkpointResult struct {
	Path    string `json:"path"`
	Through int64  `json:"through_sequence"`
	Signer  string `json:"signer"`
	Problem string `json:"problem,omitempty"`
}

type verifyResult struct {
	Events        int64              `json:"events"`
	Head          string             `json:"head"`
	Break         string             `json:"break,omitempty"`
	BreakSequence int64              `json:"break_sequence,omitempty"`
	Checkpoints   []checkpointResult `json:"checkpoints"`
	SignerTrusted bool               `json:"signer_checked_against_local_key"`
}

func (a *App) verify(ctx context.Context, args []string) (int, error) {
	if len(args) != 0 {
		return 0, usage("verify takes no arguments")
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
	v, err := s.Verify(ctx)
	if err != nil {
		return 0, err
	}
	out := verifyResult{Events: v.Events, Head: v.Head, Break: v.Break, BreakSequence: v.BreakSequence, Checkpoints: []checkpointResult{}}
	var trusted ed25519.PublicKey
	if key, err := checkpoint.LoadKey(false); err == nil {
		trusted, out.SignerTrusted = key.Public().(ed25519.PublicKey), true
	}
	checkpoints, paths, err := checkpoint.Load(p.Root)
	if err != nil {
		return 0, err
	}
	broken := v.Break != ""
	for i, c := range checkpoints {
		r := checkpointResult{Path: paths[i], Through: c.Through}
		if err := c.Check(trusted); err != nil {
			r.Problem = "invalid signature: " + err.Error()
		} else if c.ProjectID != p.ID {
			r.Problem = "checkpoint belongs to another project"
		} else if hash, ok, err := s.ChainHashAt(ctx, c.Through); err != nil {
			return 0, err
		} else if !ok {
			r.Problem = "signed sequence no longer exists: events were truncated or removed"
		} else if hash != c.Head {
			r.Problem = "chain differs from the signed head: history was rewritten"
		}
		if pub, err := hexPublic(c.PublicKey); err == nil {
			r.Signer = checkpoint.Fingerprint(pub)
		}
		broken = broken || r.Problem != ""
		out.Checkpoints = append(out.Checkpoints, r)
	}
	var b strings.Builder
	if v.Break != "" {
		fmt.Fprintf(&b, "TAMPERED at sequence %d: %s\nVerified %d events before the break.\n", v.BreakSequence, v.Break, v.Events)
	} else {
		fmt.Fprintf(&b, "Event chain intact: %d events\nHead: %s\n", v.Events, v.Head)
	}
	for _, r := range out.Checkpoints {
		status := "ok"
		if r.Problem != "" {
			status = "TAMPERED: " + r.Problem
		}
		fmt.Fprintf(&b, "Checkpoint through %d by %s: %s\n", r.Through, r.Signer, status)
	}
	if len(out.Checkpoints) == 0 {
		b.WriteString("No signed checkpoints: truncation or a rebuilt chain cannot be detected. Run mnemo checkpoint.\n")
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

func hexPublic(s string) (ed25519.PublicKey, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("malformed public key")
	}
	return ed25519.PublicKey(b), nil
}
