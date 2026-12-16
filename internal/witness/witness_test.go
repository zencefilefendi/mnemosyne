package witness

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
	"github.com/zencefilefendi/mnemosyne/internal/witness/witnesstest"
)

func TestWitnessSubmitCheckAndTimestamp(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	c := checkpoint.Sign(key, "project", 42, strings.Repeat("ab", 32), time.Now())
	f, srv := witnesstest.New(t)
	ctx := context.Background()
	r, err := Submit(ctx, srv.Client(), srv.URL, key, c)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Check(c); err != nil {
		t.Fatal(err)
	}
	if err := r.CheckTimestamp(f.PublicPEM()); err != nil {
		t.Fatal(err)
	}
	// What leaves the machine: a digest, the key and a signature, never the
	// project, size or root.
	body, _ := base64.StdEncoding.DecodeString(r.Body)
	for _, private := range []string{"project", strings.Repeat("ab", 32), `"42"`, "tree"} {
		if strings.Contains(string(body), private) {
			t.Fatalf("logged entry reveals %q", private)
		}
	}
	// Resubmission is the same entry: the log's existing receipt comes back.
	again, err := Submit(ctx, srv.Client(), srv.URL, key, c)
	if err != nil || again.UUID != r.UUID || again.LogIndex != r.LogIndex {
		t.Fatalf("resubmission: %+v %v", again, err)
	}
	// Another log key, another checkpoint, a tampered receipt: all refused.
	other, _ := witnesstest.New(t)
	if err := r.CheckTimestamp(other.PublicPEM()); err == nil {
		t.Fatal("timestamp verified with a foreign log key")
	}
	c2 := checkpoint.Sign(key, "project", 43, strings.Repeat("cd", 32), time.Now())
	if err := r.Check(c2); err == nil {
		t.Fatal("receipt accepted for another checkpoint")
	}
	tampered := r
	tampered.LogIndex++
	if err := tampered.CheckTimestamp(f.PublicPEM()); err == nil {
		t.Fatal("timestamp verified for a changed log index")
	}
	path := filepath.Join(t.TempDir(), "000000000042-abc.json")
	if _, err := Save(path, r); err != nil {
		t.Fatal(err)
	}
	loaded, ok, err := Load(path)
	if err != nil || !ok || loaded != r {
		t.Fatalf("round trip: %+v %v %v", loaded, ok, err)
	}
	if _, ok, _ := Load(filepath.Join(t.TempDir(), "none.json")); ok {
		t.Fatal("missing receipt loaded")
	}
}

func TestWitnessRejections(t *testing.T) {
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	c := checkpoint.Sign(key, "p", 1, strings.Repeat("00", 32), time.Now())
	ctx := context.Background()
	for _, base := range []string{"ftp://x", "not a url", "https://"} {
		if _, err := Submit(ctx, http.DefaultClient, base, key, c); err == nil {
			t.Fatalf("accepted log URL %q", base)
		}
	}
	rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"code":400,"message":"verifying signature"}`, http.StatusBadRequest)
	}))
	defer rejecting.Close()
	if _, err := Submit(ctx, rejecting.Client(), rejecting.URL, key, c); err == nil || !strings.Contains(err.Error(), "verifying signature") {
		t.Fatalf("log rejection not reported: %v", err)
	}
	lying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"x":{"body":"e30=","integratedTime":1,"logID":"a","logIndex":0}}`)
	}))
	defer lying.Close()
	if _, err := Submit(ctx, lying.Client(), lying.URL, key, c); err == nil {
		t.Fatal("a log answering with another entry was believed")
	}
}
