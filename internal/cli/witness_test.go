package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
	"github.com/zencefilefendi/mnemosyne/internal/witness"
	"github.com/zencefilefendi/mnemosyne/internal/witness/witnesstest"
)

func TestCheckpointWitnessAndVerify(t *testing.T) {
	root := checkpointProject(t)
	log, srv := witnesstest.New(t)
	out := mustInvoke(t, root, "", "checkpoint", "--witness", "--log", srv.URL)
	if !strings.Contains(out, "Witnessed: "+srv.URL+" entry 0") || !strings.Contains(out, "Only a SHA-512 digest") {
		t.Fatal(out)
	}
	heads, _ := filepath.Glob(filepath.Join(checkpoint.Dir(root), "*.json"))
	if len(heads) != 1 {
		t.Fatalf("checkpoints: %v", heads)
	}
	if out := mustInvoke(t, root, "", "verify"); !strings.Contains(out, "witnessed by "+srv.URL+", entry 0") || !strings.Contains(out, "pass --rekor-key") {
		t.Fatal(out)
	}
	keyFile := filepath.Join(t.TempDir(), "rekor.pub")
	os.WriteFile(keyFile, log.PublicPEM(), 0600)
	if out := mustInvoke(t, root, "", "verify", "--rekor-key", keyFile); !strings.Contains(out, "(log signature verified)") {
		t.Fatal(out)
	}
	// A receipt that does not match its checkpoint fails verification.
	receiptPath := witness.ReceiptPath(heads[0])
	var r witness.Receipt
	data, _ := os.ReadFile(receiptPath)
	json.Unmarshal(data, &r)
	r.LogIndex = 7
	altered, _ := json.Marshal(r)
	os.WriteFile(receiptPath, altered, 0600)
	if code, out, _ := invoke(t, root, "", "verify", "--rekor-key", keyFile); code != 5 || !strings.Contains(out, "witness receipt INVALID") {
		t.Fatalf("altered receipt: %d\n%s", code, out)
	}
	// A failed witness keeps the checkpoint and says so.
	if code, _, stderr := invoke(t, root, "", "checkpoint", "--witness", "--log", "http://127.0.0.1:1"); code == 0 || !strings.Contains(stderr, "checkpoint saved at") {
		t.Fatalf("unreachable log: %d %s", code, stderr)
	}
	if code, _, _ := invoke(t, root, "", "checkpoint", "extra"); code != 2 {
		t.Fatal("positional argument accepted")
	}
}
