package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/scopes"
)

func TestFrozenScopeExcludesLaterWorkAndRetainsIndependentInputs(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	pricing := costCatalogFixture(t)
	raw := `{"type":"message_end","message":{"role":"assistant","responseId":"r1","provider":"test-provider","model":"test-model","upstreamModel":"test-model","serviceTier":"default","stopReason":"stop","usage":{"input":100,"cacheRead":200,"cacheWrite":0,"output":10,"totalTokens":310}}}`
	first := recordCostFixture(t, root, "worker", raw)
	artifact := filepath.Join(t.TempDir(), "existing-findings.json")
	if err := os.WriteFile(artifact, []byte(`[{"id":"finding","status":"confirmed","body":"PRIVATE_FINDING"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	out := mustInvoke(t, root, "", "--json", "scope", "create", "--pricing", pricing, "--outcomes", artifact, "--accepted-status", "confirmed", "--unit", "finding", "assessment")
	var view scopes.View
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatal(err)
	}
	before := readProjectReport(t, root, "--scope", "assessment")
	if before.Scope.Name != "assessment" || before.Scope.ThroughSequence != first.Sequence || before.Scope.ManifestHash != view.Hash || before.Outcomes.Accepted != 1 || before.Average[0].Value != "0.00032000" {
		t.Fatalf("incorrect frozen report: %+v", before)
	}
	recordCostFixture(t, root, "worker", strings.Replace(raw, `"r1"`, `"r2"`, 1))
	projectUsage(t, root, "analyst-execution", "analysis-cost", 100000, 0, 10)
	if err := os.Remove(artifact); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pricing); err != nil {
		t.Fatal(err)
	}
	after := readProjectReport(t, root, "--scope", "assessment")
	if len(after.Scope.SessionIDs) != 1 || after.Scope.SessionIDs[0] != "execution" || after.Scope.ThroughSequence != before.Scope.ThroughSequence || after.Cost.PricingHash != before.Cost.PricingHash || after.Cost.Summary.Calculated[0] != before.Cost.Summary.Calculated[0] || after.Outcomes.Source.Hash != before.Outcomes.Source.Hash || after.Average[0] != before.Average[0] {
		t.Fatal("analyst/future work or changed source files altered frozen accounting")
	}
	manifest := mustInvoke(t, root, "", "--json", "scope", "show", "assessment")
	if strings.Contains(manifest, "PRIVATE_FINDING") {
		t.Fatal("scope copied finding body")
	}
	for _, flags := range [][]string{{"--through", "1"}, {"--session", "execution"}, {"--pricing", pricing}, {"--outcomes", artifact}, {"--pricing-at", "2026-11-17T00:00:00Z"}} {
		args := append([]string{"--json", "report", "--scope", "assessment"}, flags...)
		if code, out, _ := invoke(t, root, "", args...); code != 2 || out != "" {
			t.Fatalf("scope override accepted %v code=%d", flags, code)
		}
	}
	if code, out, _ := invoke(t, root, "", "--json", "scope", "create", "assessment"); code != 5 || out != "" {
		t.Fatal("scope overwrite did not fail")
	}
}

func TestRestoreSnapshotAndScopeWithRawOnlyEvidence(t *testing.T) {
	root, restored := t.TempDir(), t.TempDir()
	mustInvoke(t, root, "", "init")
	projectUsage(t, root, "work", "response", 1000, 0, 10)
	mustInvoke(t, root, `{"type":"tool_execution_start","args":1,"args":2}`, "ingest", "--harness", "omp", "--session", "ambiguous")
	mustInvoke(t, root, "", "scope", "create", "frozen")
	before := readProjectReport(t, root, "--scope", "frozen")
	state := filepath.Join(restored, ".mnemo")
	if err := os.MkdirAll(filepath.Join(state, "scopes"), 0700); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, root, "", "backup", filepath.Join(state, "events.sqlite"))
	if code, _, _ := invoke(t, restored, "", "report", "--scope", "frozen"); code != 4 {
		t.Fatal("SQLite backup unexpectedly included a scope manifest")
	}
	manifest, err := os.ReadFile(filepath.Join(root, ".mnemo", "scopes", "frozen.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "scopes", "frozen.json"), manifest, 0600); err != nil {
		t.Fatal(err)
	}
	var health struct {
		Issues map[string]int `json:"projection_issues"`
	}
	if err := json.Unmarshal([]byte(mustInvoke(t, restored, "", "--json", "doctor")), &health); err != nil || health.Issues["duplicate_json_key"] != 1 {
		t.Fatalf("restored diagnostics: %+v %v", health, err)
	}
	after := readProjectReport(t, restored, "--scope", "frozen")
	if after.ProjectID != before.ProjectID || after.Scope.ManifestHash != before.Scope.ManifestHash || after.Cost.Summary.Coverage.RawOnly != 1 || len(after.Cost.Summary.Calculated) != 1 || after.Cost.Summary.Calculated[0] != before.Cost.Summary.Calculated[0] {
		t.Fatal("restored scope lost identity, diagnostics, or priced usage")
	}
}

func TestEmptyFrozenScopeStaysEmptyAfterCaptureBegins(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	mustInvoke(t, root, "", "scope", "create", "empty")
	projectUsage(t, root, "later", "later-response", 100000, 0, 10)
	r := readProjectReport(t, root, "--scope", "empty")
	if r.Scope.ThroughSequence != 0 || len(r.Scope.SessionIDs) != 0 || len(r.Cost.Summary.Calculated) != 0 || len(r.Cost.Groups) != 0 {
		t.Fatal("empty scope fell back to live project")
	}
	for _, args := range [][]string{{"scope", "show", "missing"}, {"report", "--scope", "missing"}} {
		if code, out, _ := invoke(t, root, "", args...); code != 4 || out != "" {
			t.Fatal("missing scope silently fell back")
		}
	}
}
