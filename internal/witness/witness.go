// Package witness publishes signed tree heads to a Rekor transparency log
// (Sigstore), so their existence at a time is attested by a party the
// project owner does not control: rewriting history would then also require
// rewriting a public, append-only log.
//
// Only a SHA-512 digest of the signed statement, the public key and an
// Ed25519ph signature leave the machine: not the project, size or root.
// The public key does link a user's entries to each other.
package witness

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
)

// DefaultLog is Sigstore's public Rekor instance.
const DefaultLog = "https://rekor.sigstore.dev"

// Receipt is the log's answer, kept next to the checkpoint.
type Receipt struct {
	Log                  string `json:"log"`
	UUID                 string `json:"uuid"`
	LogIndex             int64  `json:"log_index"`
	LogID                string `json:"log_id"`
	IntegratedTime       int64  `json:"integrated_time"`
	Body                 string `json:"body"`
	SignedEntryTimestamp string `json:"signed_entry_timestamp"`
	Digest               string `json:"digest_sha512"`
}

type hashedRekord struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		Signature struct {
			Content   string `json:"content"`
			PublicKey struct {
				Content string `json:"content"`
			} `json:"publicKey"`
		} `json:"signature"`
		Data struct {
			Hash struct {
				Algorithm string `json:"algorithm"`
				Value     string `json:"value"`
			} `json:"hash"`
		} `json:"data"`
	} `json:"spec"`
}

type logEntry struct {
	Body           string `json:"body"`
	IntegratedTime int64  `json:"integratedTime"`
	LogID          string `json:"logID"`
	LogIndex       int64  `json:"logIndex"`
	Verification   struct {
		SignedEntryTimestamp string `json:"signedEntryTimestamp"`
	} `json:"verification"`
}

func publicKeyPEM(public ed25519.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// Entry builds the hashedrekord proposal for a checkpoint.
func Entry(key ed25519.PrivateKey, c checkpoint.Checkpoint) ([]byte, error) {
	signature, err := checkpoint.WitnessSignature(key, c)
	if err != nil {
		return nil, err
	}
	public, err := publicKeyPEM(key.Public().(ed25519.PublicKey))
	if err != nil {
		return nil, err
	}
	digest := c.Digest()
	var e hashedRekord
	e.APIVersion, e.Kind = "0.0.1", "hashedrekord"
	e.Spec.Signature.Content = base64.StdEncoding.EncodeToString(signature)
	e.Spec.Signature.PublicKey.Content = base64.StdEncoding.EncodeToString(public)
	e.Spec.Data.Hash.Algorithm, e.Spec.Data.Hash.Value = "sha512", hex.EncodeToString(digest[:])
	return json.Marshal(e)
}

// Submit proposes the checkpoint to the log at base and returns the receipt.
// A checkpoint already in the log (the signature is deterministic, so a
// repeat is the same entry) returns the existing entry's receipt.
func Submit(ctx context.Context, client *http.Client, base string, key ed25519.PrivateKey, c checkpoint.Checkpoint) (Receipt, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return Receipt{}, fmt.Errorf("invalid log URL %q", base)
	}
	body, err := Entry(key, c)
	if err != nil {
		return Receipt{}, err
	}
	endpoint := strings.TrimSuffix(base, "/") + "/api/v1/log/entries"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Receipt{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return Receipt{}, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return Receipt{}, err
	}
	switch res.StatusCode {
	case http.StatusCreated, http.StatusOK:
	case http.StatusConflict:
		location := res.Header.Get("Location")
		if location == "" {
			return Receipt{}, errors.New("log reports the entry exists but gives no location")
		}
		existing, err := u.Parse(location)
		if err != nil || existing.Host != u.Host {
			return Receipt{}, fmt.Errorf("log reports the entry at an unexpected location %q", location)
		}
		get, err := http.NewRequestWithContext(ctx, http.MethodGet, existing.String(), nil)
		if err != nil {
			return Receipt{}, err
		}
		get.Header.Set("Accept", "application/json")
		again, err := client.Do(get)
		if err != nil {
			return Receipt{}, err
		}
		defer again.Body.Close()
		if again.StatusCode != http.StatusOK {
			return Receipt{}, fmt.Errorf("log returned %s for the existing entry", again.Status)
		}
		if data, err = io.ReadAll(io.LimitReader(again.Body, 1<<20)); err != nil {
			return Receipt{}, err
		}
	default:
		return Receipt{}, fmt.Errorf("log rejected the entry: %s: %s", res.Status, strings.TrimSpace(string(data[:min(len(data), 512)])))
	}
	var entries map[string]logEntry
	if err := json.Unmarshal(data, &entries); err != nil || len(entries) != 1 {
		return Receipt{}, errors.New("log returned an unexpected response")
	}
	digest := c.Digest()
	for uuid, e := range entries {
		r := Receipt{Log: strings.TrimSuffix(base, "/"), UUID: uuid, LogIndex: e.LogIndex, LogID: e.LogID, IntegratedTime: e.IntegratedTime,
			Body: e.Body, SignedEntryTimestamp: e.Verification.SignedEntryTimestamp, Digest: hex.EncodeToString(digest[:])}
		if err := r.Check(c); err != nil {
			return Receipt{}, fmt.Errorf("log answered with a different entry: %w", err)
		}
		return r, nil
	}
	return Receipt{}, errors.New("unreachable")
}

// Check verifies that the receipt is this checkpoint's entry: the logged
// body names its digest and signer, and the logged signature verifies.
func (r Receipt) Check(c checkpoint.Checkpoint) error {
	digest := c.Digest()
	if r.Digest != hex.EncodeToString(digest[:]) {
		return errors.New("receipt is for another checkpoint")
	}
	raw, err := base64.StdEncoding.DecodeString(r.Body)
	if err != nil {
		return errors.New("malformed logged body")
	}
	var e hashedRekord
	if err := json.Unmarshal(raw, &e); err != nil || e.Kind != "hashedrekord" {
		return errors.New("logged body is not a hashedrekord")
	}
	if e.Spec.Data.Hash.Algorithm != "sha512" || e.Spec.Data.Hash.Value != r.Digest {
		return errors.New("logged digest differs")
	}
	keyPEM, err := base64.StdEncoding.DecodeString(e.Spec.Signature.PublicKey.Content)
	if err != nil {
		return errors.New("malformed logged key")
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return errors.New("malformed logged key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	public, ok := parsed.(ed25519.PublicKey)
	if err != nil || !ok || hex.EncodeToString(public) != c.PublicKey {
		return errors.New("logged signer differs from the checkpoint's")
	}
	signature, err := base64.StdEncoding.DecodeString(e.Spec.Signature.Content)
	if err != nil || ed25519.VerifyWithOptions(public, digest[:], signature, &ed25519.Options{Hash: crypto.SHA512}) != nil {
		return errors.New("logged signature does not verify")
	}
	if r.IntegratedTime <= 0 {
		return errors.New("receipt has no integration time")
	}
	return nil
}

// CheckTimestamp verifies the log's signed entry timestamp with the log's
// public key (PEM): the log promised to include this body at that time.
func (r Receipt) CheckTimestamp(logKeyPEM []byte) error {
	block, _ := pem.Decode(logKeyPEM)
	if block == nil {
		return errors.New("log key is not PEM")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return err
	}
	key, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		return errors.New("log key is not ECDSA")
	}
	// The signed payload is the canonical JSON of these fields, in this order.
	payload, _ := json.Marshal(struct {
		Body           string `json:"body"`
		IntegratedTime int64  `json:"integratedTime"`
		LogID          string `json:"logID"`
		LogIndex       int64  `json:"logIndex"`
	}{r.Body, r.IntegratedTime, r.LogID, r.LogIndex})
	signature, err := base64.StdEncoding.DecodeString(r.SignedEntryTimestamp)
	if err != nil {
		return errors.New("malformed signed entry timestamp")
	}
	sum := sha256.Sum256(payload)
	if !ecdsa.VerifyASN1(key, sum[:], signature) {
		return errors.New("signed entry timestamp does not verify with this log key")
	}
	return nil
}

// Time is when the log integrated the entry.
func (r Receipt) Time() time.Time { return time.Unix(r.IntegratedTime, 0).UTC() }

// ReceiptPath is where a checkpoint's receipt is kept (not *.json, which
// is the checkpoints' own pattern).
func ReceiptPath(checkpointPath string) string { return checkpointPath + ".rekor" }

// Save writes a receipt next to its checkpoint.
func Save(checkpointPath string, r Receipt) (string, error) {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	path := ReceiptPath(checkpointPath)
	return path, os.WriteFile(path, append(data, '\n'), 0600)
}

// Load reads a checkpoint's receipt; ok is false when it has none.
func Load(checkpointPath string) (Receipt, bool, error) {
	data, err := os.ReadFile(ReceiptPath(checkpointPath))
	if errors.Is(err, os.ErrNotExist) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	var r Receipt
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return Receipt{}, false, fmt.Errorf("receipt: %w", err)
	}
	return r, true, nil
}
