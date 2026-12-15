package cli

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func checkpointProject(t *testing.T) string {
	t.Helper()
	t.Setenv("MNEMO_CONFIG_DIR", t.TempDir())
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	for i := range 4 {
		ingestCall(t, root, i)
	}
	return root
}

func ingestCall(t *testing.T, root string, i int) {
	t.Helper()
	mustInvoke(t, root, fmt.Sprintf(`{"type":"tool_call","toolCallId":"c%d","toolName":"bash","input":{"command":"echo %d"}}`, i, i),
		"ingest", "--harness", "omp", "--session", "exec")
}

func rawSQL(t *testing.T, root, statements string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(root, ".mnemo", "events.sqlite")+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(statements); err != nil {
		t.Fatal(err)
	}
}

func verifyResultOf(t *testing.T, root string) (int, verifyResult) {
	t.Helper()
	code, out, _ := invoke(t, root, "", "--json", "verify")
	var v verifyResult
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("verify output %q: %v", out, err)
	}
	return code, v
}

func TestSignedTreeHeadSurvivesAppendsAndDetectsTruncation(t *testing.T) {
	root := checkpointProject(t)
	mustInvoke(t, root, "", "checkpoint")
	ingestCall(t, root, 9) // appending keeps the old head valid
	if code, v := verifyResultOf(t, root); code != 0 || len(v.Checkpoints) != 1 || !v.SignerTrusted || v.TreeSize != 5 {
		t.Fatalf("head after append: %d %+v", code, v)
	}
	// Truncate to below the signed size and rebuild a consistent frontier.
	rawSQL(t, root, `DELETE FROM merkle_leaves WHERE leaf_index >= 3;
DELETE FROM action_observations WHERE sequence > (SELECT sequence FROM merkle_leaves WHERE leaf_index = 2);
DELETE FROM events WHERE sequence > (SELECT sequence FROM merkle_leaves WHERE leaf_index = 2);
DELETE FROM merkle_frontier;`)
	mustRebuildFrontier(t, root)
	code, v := verifyResultOf(t, root)
	if code != 5 || v.Break != "" || !strings.Contains(v.Checkpoints[0].Problem, "truncated") {
		t.Fatalf("truncation not detected: %d %+v", code, v)
	}
}

// mustRebuildFrontier recomputes the compact range from the stored leaves, as
// an attacker hiding a truncation would.
func mustRebuildFrontier(t *testing.T, root string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(root, ".mnemo", "events.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT hash FROM merkle_leaves ORDER BY leaf_index")
	if err != nil {
		t.Fatal(err)
	}
	var nodes [][]byte
	var size uint64
	for rows.Next() {
		var h []byte
		rows.Scan(&h)
		nodes = append(nodes, h)
		size++
		for merges := trailingZeros(size); merges > 0; merges-- {
			n := len(nodes)
			nodes = append(nodes[:n-2], nodeHash(nodes[n-2], nodes[n-1]))
		}
	}
	rows.Close()
	for i, n := range nodes {
		if _, err := db.Exec("INSERT INTO merkle_frontier (position, hash) VALUES (?, ?)", i, n); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSignedTreeHeadDetectsRewrittenHistory(t *testing.T) {
	root := checkpointProject(t)
	mustInvoke(t, root, "", "checkpoint")
	// Rewrite an event and rebuild a fully self-consistent log.
	rawSQL(t, root, `UPDATE events SET payload = CAST('{"type":"tool_call","toolCallId":"c1","toolName":"bash","input":{"command":"innocent"}}' AS BLOB), payload_sha256 = NULL WHERE tool_call_id = 'c1';
DELETE FROM merkle_leaves; DELETE FROM merkle_frontier;`)
	// Guard the precondition: the rewrite must actually have happened.
	if !strings.Contains(mustInvoke(t, root, "", "--json", "events"), "innocent") {
		t.Fatal("test setup did not rewrite the event")
	}
	rebuildLedgerForTest(t, root)
	code, v := verifyResultOf(t, root)
	if v.Break != "" {
		t.Fatalf("rebuilt log should be internally consistent: %+v", v)
	}
	if code != 5 || !strings.Contains(v.Checkpoints[0].Problem, "rewritten") {
		t.Fatalf("rewritten history not detected: %d %+v", code, v)
	}
}

func TestCheckpointRefusesBrokenLogAndForeignSigner(t *testing.T) {
	root := checkpointProject(t)
	rawSQL(t, root, "UPDATE events SET received_at = '2000-01-01T00:00:00Z' WHERE sequence = 2")
	if code, _, stderr := invoke(t, root, "", "checkpoint"); code != 5 || !strings.Contains(stderr, "refusing") {
		t.Fatalf("signed a broken log: %d %s", code, stderr)
	}
	clean := checkpointProject(t)
	mustInvoke(t, clean, "", "checkpoint")
	t.Setenv("MNEMO_CONFIG_DIR", t.TempDir()) // a different user's key
	mustInvoke(t, clean, "", "checkpoint")
	code, v := verifyResultOf(t, clean)
	if code != 5 || !strings.Contains(v.Checkpoints[0].Problem+v.Checkpoints[1].Problem, "not by this user's key") {
		t.Fatalf("foreign signer trusted: %d %+v", code, v)
	}
}

func TestInclusionAndConsistencyProofsRoundTrip(t *testing.T) {
	root := checkpointProject(t)
	dir := t.TempDir()
	headFile := strings.TrimSpace(func() string {
		var c map[string]any
		json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "checkpoint")), &c)
		files, _ := filepath.Glob(filepath.Join(root, ".mnemo", "checkpoints", "*.json"))
		return files[0]
	}())
	var events []struct {
		ID      string          `json:"id"`
		Payload json.RawMessage `json:"payload"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "events")), &events)
	target := events[1]
	ingestCall(t, root, 7)

	proof := filepath.Join(dir, "inclusion.json")
	os.WriteFile(proof, []byte(mustInvoke(t, root, "", "prove", target.ID)), 0600)
	payload := filepath.Join(dir, "payload.json")
	os.WriteFile(payload, target.Payload, 0600)
	if out := mustInvoke(t, root, "", "verify-proof", "--payload", payload, proof); !strings.Contains(out, "Payload matches") || !strings.Contains(out, "leaf 1") {
		t.Fatalf("inclusion: %s", out)
	}
	// Against the older signed head too.
	old := filepath.Join(dir, "old.json")
	os.WriteFile(old, []byte(mustInvoke(t, root, "", "prove", "--checkpoint", headFile, target.ID)), 0600)
	mustInvoke(t, root, "", "verify-proof", old)

	// The proof verifies with no database at all.
	if code, out, stderr := invoke(t, t.TempDir(), "", "verify-proof", proof); code != 0 {
		t.Fatalf("offline verification: %d %s %s", code, out, stderr)
	}
	// Tampering with the proof, the event, or the payload is caught.
	data, _ := os.ReadFile(proof)
	for name, bad := range map[string]string{
		"event":      strings.Replace(string(data), `"type": "tool_call"`, `"type": "tool_cal1"`, 1),
		"audit path": strings.Replace(string(data), `"audit_path": [`+"\n"+`    "`, `"audit_path": [`+"\n"+`    "0`, 1),
	} {
		if bad == string(data) {
			t.Fatalf("%s mutation did not apply", name)
		}
		f := filepath.Join(dir, name+".json")
		os.WriteFile(f, []byte(bad), 0600)
		if code, _, _ := invoke(t, root, "", "verify-proof", f); code == 0 {
			t.Fatalf("tampered %s accepted", name)
		}
	}
	os.WriteFile(payload, []byte(`{"other":true}`), 0600)
	if code, _, _ := invoke(t, root, "", "verify-proof", "--payload", payload, proof); code != 5 {
		t.Fatal("wrong payload accepted")
	}

	consistency := filepath.Join(dir, "consistency.json")
	os.WriteFile(consistency, []byte(mustInvoke(t, root, "", "prove", "--consistency", headFile)), 0600)
	if out := mustInvoke(t, root, "", "verify-proof", consistency); !strings.Contains(out, "extends the signed log of size 4") {
		t.Fatalf("consistency: %s", out)
	}
}

func TestPruneCommandKeepsProofsValid(t *testing.T) {
	root := checkpointProject(t)
	mustInvoke(t, root, "", "checkpoint")
	var events []struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "events")), &events)
	if out := mustInvoke(t, root, "", "prune", "--session", "exec", "--dry-run"); !strings.Contains(out, "Would erase the payloads of 4 events") {
		t.Fatal(out)
	}
	if out := mustInvoke(t, root, "", "prune", "--older-than", "0h1m", "--session", "exec"); !strings.Contains(out, "Erased the payloads of 0 events") {
		t.Fatalf("recent events must survive an age bound: %s", out)
	}
	mustInvoke(t, root, "", "prune", "--session", "exec")
	if code, v := verifyResultOf(t, root); code != 0 || v.Pruned != 4 || v.Checkpoints[0].Problem != "" {
		t.Fatalf("after prune: %d %+v", code, v)
	}
	proof := filepath.Join(t.TempDir(), "p.json")
	os.WriteFile(proof, []byte(mustInvoke(t, root, "", "prove", events[0].ID)), 0600)
	mustInvoke(t, root, "", "verify-proof", proof)
	if code, _, _ := invoke(t, root, "", "prune"); code != 2 {
		t.Fatal("prune without a selection must be a usage error")
	}
}

func TestScopedReportRefusesRewrittenEvidence(t *testing.T) {
	root := checkpointProject(t)
	mustInvoke(t, root, "", "scope", "create", "audit-1")
	if code, _, stderr := invoke(t, root, "", "report", "--scope", "audit-1"); code != 0 {
		t.Fatalf("fresh scope: %d %s", code, stderr)
	}
	ingestCall(t, root, 8) // later evidence does not disturb the frozen prefix
	if code, _, stderr := invoke(t, root, "", "report", "--scope", "audit-1"); code != 0 {
		t.Fatalf("scope after append: %d %s", code, stderr)
	}
	rawSQL(t, root, `UPDATE events SET payload = CAST('{"type":"tool_call","toolCallId":"c2","toolName":"bash","input":{"command":"innocent"}}' AS BLOB), payload_sha256 = NULL WHERE tool_call_id = 'c2';
DELETE FROM merkle_leaves; DELETE FROM merkle_frontier;`)
	rebuildLedgerForTest(t, root)
	code, _, stderr := invoke(t, root, "", "report", "--scope", "audit-1")
	if code != 5 || !strings.Contains(stderr, "rewritten after the scope was created") {
		t.Fatalf("rewritten evidence accepted: %d %s", code, stderr)
	}
}
