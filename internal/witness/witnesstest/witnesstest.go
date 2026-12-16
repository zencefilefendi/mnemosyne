// Package witnesstest is a Rekor stand-in for tests: it validates
// hashedrekord proposals as Rekor does and signs entry timestamps.
package witnesstest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type rekord struct {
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

type entry struct {
	Body           string `json:"body"`
	IntegratedTime int64  `json:"integratedTime"`
	LogID          string `json:"logID"`
	LogIndex       int64  `json:"logIndex"`
	Verification   struct {
		SignedEntryTimestamp string `json:"signedEntryTimestamp"`
	} `json:"verification"`
}

// Server validates hashedrekord proposals as Rekor does (PKIX key,
// Ed25519ph signature over the stated digest) and signs entry timestamps.
type Server struct {
	mu      sync.Mutex
	key     *ecdsa.PrivateKey
	entries map[string]entry
}

// New starts a fake Rekor log for tests; it is closed when the test ends.
func New(t testing.TB) (*Server, *httptest.Server) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	f := &Server{key: key, entries: map[string]entry{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

// PublicPEM is the log's key, as a verifier would be given it.
func (f *Server) PublicPEM() []byte {
	der, _ := x509.MarshalPKIXPublicKey(&f.key.PublicKey)
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func (f *Server) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/log/entries/") {
		uuid := strings.TrimPrefix(r.URL.Path, "/api/v1/log/entries/")
		e, ok := f.entries[uuid]
		if !ok {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]entry{uuid: e})
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/api/v1/log/entries" {
		http.NotFound(w, r)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var e rekord
	if json.Unmarshal(raw, &e) != nil || e.Kind != "hashedrekord" || e.APIVersion != "0.0.1" || e.Spec.Data.Hash.Algorithm != "sha512" {
		http.Error(w, "bad entry", http.StatusBadRequest)
		return
	}
	keyPEM, _ := base64.StdEncoding.DecodeString(e.Spec.Signature.PublicKey.Content)
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	public, ok := parsed.(ed25519.PublicKey)
	digest, _ := hex.DecodeString(e.Spec.Data.Hash.Value)
	signature, _ := base64.StdEncoding.DecodeString(e.Spec.Signature.Content)
	if err != nil || !ok || len(digest) != 64 || ed25519.VerifyWithOptions(public, digest, signature, &ed25519.Options{Hash: crypto.SHA512}) != nil {
		http.Error(w, "verifying signature", http.StatusBadRequest)
		return
	}
	sum := sha256.Sum256(raw)
	uuid := hex.EncodeToString(sum[:])
	if _, exists := f.entries[uuid]; exists {
		w.Header().Set("Location", "/api/v1/log/entries/"+uuid)
		w.WriteHeader(http.StatusConflict)
		return
	}
	e2 := entry{Body: base64.StdEncoding.EncodeToString(raw), IntegratedTime: time.Now().Unix(), LogID: "c0d23d6a", LogIndex: int64(len(f.entries))}
	payload, _ := json.Marshal(struct {
		Body           string `json:"body"`
		IntegratedTime int64  `json:"integratedTime"`
		LogID          string `json:"logID"`
		LogIndex       int64  `json:"logIndex"`
	}{e2.Body, e2.IntegratedTime, e2.LogID, e2.LogIndex})
	set := sha256.Sum256(payload)
	sig, _ := ecdsa.SignASN1(rand.Reader, f.key, set[:])
	e2.Verification.SignedEntryTimestamp = base64.StdEncoding.EncodeToString(sig)
	f.entries[uuid] = e2
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]entry{uuid: e2})
}
