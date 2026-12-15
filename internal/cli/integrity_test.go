package cli

import (
	"database/sql"
	"encoding/json"
	"fmt"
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
		mustInvoke(t, root, fmt.Sprintf(`{"type":"tool_call","toolCallId":"c%d","toolName":"bash","input":{"command":"echo %d"}}`, i, i),
			"ingest", "--harness", "omp", "--session", "exec")
	}
	return root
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

func TestCheckpointDetectsTruncation(t *testing.T) {
	root := checkpointProject(t)
	mustInvoke(t, root, "", "checkpoint")
	if code, v := verifyResultOf(t, root); code != 0 || len(v.Checkpoints) != 1 || !v.SignerTrusted {
		t.Fatalf("fresh checkpoint: %d %+v", code, v)
	}
	// Remove the newest event and its link: the chain alone still verifies.
	rawSQL(t, root, "DELETE FROM action_observations WHERE sequence = (SELECT max(sequence) FROM events); DELETE FROM event_chain WHERE sequence = (SELECT max(sequence) FROM events); DELETE FROM events WHERE sequence = (SELECT max(sequence) FROM events)")
	code, v := verifyResultOf(t, root)
	if code != 5 || v.Break != "" || !strings.Contains(v.Checkpoints[0].Problem, "truncated") {
		t.Fatalf("truncation not detected: %d %+v", code, v)
	}
}

func TestCheckpointDetectsRebuiltChain(t *testing.T) {
	root := checkpointProject(t)
	mustInvoke(t, root, "", "checkpoint")
	// Rewrite an event, then rebuild a self-consistent chain via migration.
	rawSQL(t, root, `UPDATE events SET payload = CAST('{"type":"tool_call","toolCallId":"c1","toolName":"bash","input":{"command":"innocent"}}' AS BLOB) WHERE tool_call_id = 'c1' OR payload LIKE '%c1%';
DROP TABLE event_chain; DROP TABLE event_redactions; PRAGMA user_version = 3;`)
	mustInvoke(t, root, "", "migrate")
	code, v := verifyResultOf(t, root)
	if v.Break != "" {
		t.Fatalf("rebuilt chain should be internally consistent: %+v", v)
	}
	if code != 5 || !strings.Contains(v.Checkpoints[0].Problem, "rewritten") {
		t.Fatalf("rebuilt chain not detected: %d %+v", code, v)
	}
}

func TestCheckpointRefusesBrokenChainAndForeignSigner(t *testing.T) {
	root := checkpointProject(t)
	rawSQL(t, root, "UPDATE events SET received_at = '2000-01-01T00:00:00Z' WHERE sequence = 2")
	if code, _, stderr := invoke(t, root, "", "checkpoint"); code != 5 || !strings.Contains(stderr, "refusing") {
		t.Fatalf("signed a broken chain: %d %s", code, stderr)
	}
	clean := checkpointProject(t)
	mustInvoke(t, clean, "", "checkpoint")
	t.Setenv("MNEMO_CONFIG_DIR", t.TempDir()) // A different user's key.
	mustInvoke(t, clean, "", "checkpoint")    // creates that key
	code, v := verifyResultOf(t, clean)
	if code != 5 || !strings.Contains(v.Checkpoints[0].Problem+v.Checkpoints[1].Problem, "not by this user's key") {
		t.Fatalf("foreign signer trusted: %d %+v", code, v)
	}
}
