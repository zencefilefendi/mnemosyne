// Package checkpoint signs Merkle tree heads (STHs) so truncation and
// rewritten logs become detectable.
//
// Recomputing the log proves internal consistency only: whoever can write
// the database can delete the newest events or rebuild every leaf. A
// checkpoint signs (tree size, root) with an Ed25519 key kept outside the
// project (the user's config directory), so it cannot be forged from inside
// the project; a consistency proof then shows any later log extends it.
package checkpoint

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Version 2 signs Merkle tree heads; version 1 signed the linear chain of
// unreleased schema 4 and is reported as superseded.
const Version = 2

// Statement is what is signed: a signed tree head.
type Statement struct {
	Version   int    `json:"version"`
	ProjectID string `json:"project_id"`
	TreeSize  uint64 `json:"tree_size"`
	Root      string `json:"root"`
	CreatedAt string `json:"created_at"`
}

// Checkpoint is a signed statement with the signer's public key.
type Checkpoint struct {
	Statement
	PublicKey string `json:"public_key"`
	Signature string `json:"signature"`
}

func (s Statement) message() []byte {
	data, _ := json.Marshal(s) // Field order is fixed by the struct.
	return append([]byte("mnemosyne-tree-head-v2\x00"), data...)
}

// KeyPath is where the signing key lives: outside every project.
func KeyPath() (string, error) {
	if dir := os.Getenv("MNEMO_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "signing.key"), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "mnemosyne", "signing.key"), nil
}

// LoadKey reads the signing key, creating it (0600) when create is set.
func LoadKey(create bool) (ed25519.PrivateKey, error) {
	path, err := KeyPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && create {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if errors.Is(err, os.ErrExist) {
			return LoadKey(false)
		}
		if err != nil {
			return nil, err
		}
		_, err = f.WriteString(hex.EncodeToString(key.Seed()) + "\n")
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			return nil, err
		}
		return key, nil
	}
	if err != nil {
		return nil, err
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("signing key %s is malformed", path)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// Fingerprint identifies a public key in human output.
func Fingerprint(public ed25519.PublicKey) string {
	sum := sha256.Sum256(public)
	return "ed25519:" + hex.EncodeToString(sum[:8])
}

// Sign creates a signed tree head.
func Sign(key ed25519.PrivateKey, projectID string, size uint64, root string, now time.Time) Checkpoint {
	st := Statement{Version: Version, ProjectID: projectID, TreeSize: size, Root: root, CreatedAt: now.UTC().Format(time.RFC3339Nano)}
	return Checkpoint{Statement: st, PublicKey: hex.EncodeToString(key.Public().(ed25519.PublicKey)), Signature: hex.EncodeToString(ed25519.Sign(key, st.message()))}
}

// Check verifies the signature. trusted, when non-nil, must be the signer.
func (c Checkpoint) Check(trusted ed25519.PublicKey) error {
	public, err := hex.DecodeString(c.PublicKey)
	if err != nil || len(public) != ed25519.PublicKeySize {
		return errors.New("malformed public key")
	}
	signature, err := hex.DecodeString(c.Signature)
	if err != nil || !ed25519.Verify(public, c.Statement.message(), signature) {
		return errors.New("signature does not match the statement")
	}
	if trusted != nil && !trusted.Equal(ed25519.PublicKey(public)) {
		return fmt.Errorf("signed by %s, not by this user's key %s", Fingerprint(public), Fingerprint(trusted))
	}
	if c.Version != Version {
		return fmt.Errorf("unsupported checkpoint version %d", c.Version)
	}
	return nil
}

// Digest is the SHA-512 of the signed statement: what a transparency log
// witnesses, without learning the project, size or root.
func (c Checkpoint) Digest() [64]byte { return sha512.Sum512(c.Statement.message()) }

// WitnessSignature signs Digest with Ed25519ph, the form Rekor's
// hashedrekord accepts for Ed25519 keys (it verifies a prehashed digest).
func WitnessSignature(key ed25519.PrivateKey, c Checkpoint) ([]byte, error) {
	digest := c.Digest()
	return key.Sign(nil, digest[:], &ed25519.Options{Hash: crypto.SHA512})
}

// Dir holds a project's checkpoints.
func Dir(root string) string { return filepath.Join(root, ".mnemo", "checkpoints") }

// Save writes a checkpoint file and returns its path.
func Save(root string, c Checkpoint) (string, error) {
	if err := os.MkdirAll(Dir(root), 0700); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(Dir(root), fmt.Sprintf("%012d-%s.json", c.TreeSize, c.Signature[:12]))
	return path, os.WriteFile(path, append(data, '\n'), 0600)
}

// Superseded reports a version-1 (linear chain) checkpoint file.
func Superseded(data []byte) bool {
	var v struct {
		Version int `json:"version"`
	}
	return json.Unmarshal(data, &v) == nil && v.Version == 1
}

// Load reads every current checkpoint of a project, smallest tree first;
// superseded lists version-1 files that no longer apply.
func Load(root string) ([]Checkpoint, []string, error) {
	cs, paths, _, err := LoadAll(root)
	return cs, paths, err
}

// LoadAll also returns the paths of superseded version-1 checkpoints.
func LoadAll(root string) ([]Checkpoint, []string, []string, error) {
	all, err := filepath.Glob(filepath.Join(Dir(root), "*.json"))
	if err != nil {
		return nil, nil, nil, err
	}
	sort.Strings(all)
	var out []Checkpoint
	var paths, superseded []string
	for _, path := range all {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, nil, err
		}
		if Superseded(data) {
			superseded = append(superseded, path)
			continue
		}
		c, err := Parse(data)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", path, err)
		}
		out, paths = append(out, c), append(paths, path)
	}
	return out, paths, superseded, nil
}

// Parse decodes one checkpoint strictly.
func Parse(data []byte) (Checkpoint, error) {
	var c Checkpoint
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&c); err != nil {
		return Checkpoint{}, err
	}
	return c, nil
}
