package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/projectreport"
)

func projectUsage(t *testing.T, root, session, response string, input, cached, output int) model.Receipt {
	t.Helper()
	event := map[string]any{"type": "message_end", "message": map[string]any{"role": "assistant", "responseId": response, "provider": "openai-codex", "model": "gpt-6.1-sol", "upstreamModel": "gpt-6.1-sol", "serviceTier": "priority", "stopReason": "stop", "content": []any{map[string]any{"text": "PRIVATE_RESEARCH"}}, "usage": map[string]any{"input": input, "cacheRead": cached, "cacheWrite": 0, "output": output, "totalTokens": input + cached + output}}}
	body, _ := json.Marshal(event)
	out := mustInvoke(t, root, string(body), "--json", "ingest", "--harness", "omp", "--session", session, "--agent", "worker")
	var receipt model.Receipt
	if err := json.Unmarshal([]byte(out), &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}
func readProjectReport(t *testing.T, root string, args ...string) projectreport.Report {
	t.Helper()
	out := mustInvoke(t, root, "", append([]string{"--json", "report"}, args...)...)
	var r projectreport.Report
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestProjectReportStandardCostPerFindingAndGenericProjectIsolation(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	first := projectUsage(t, root, "research", "short", 100, 200, 10)
	last := projectUsage(t, root, "validation", "long", 272001, 0, 10)
	items := []map[string]any{}
	for n := 1; n <= 10; n++ {
		items = append(items, map[string]any{"number": n, "state": "confirmed", "body": "PRIVATE_FINDING"})
	}
	items = append(items, items[0], map[string]any{"number": 11, "state": "rejected"}, map[string]any{"number": 12, "state": "candidate"})
	artifact := filepath.Join(t.TempDir(), "existing-results.json")
	body, _ := json.Marshal(map[string]any{"findings": items})
	if err := os.WriteFile(artifact, body, 0600); err != nil {
		t.Fatal(err)
	}
	flags := []string{"--outcomes", artifact, "--items", "/findings", "--id-field", "number", "--status-field", "state", "--accepted-status", "confirmed", "--unit", "finding"}
	r := readProjectReport(t, root, flags...)
	if len(r.Scope.SessionIDs) != 2 || r.Outcomes == nil || r.Outcomes.Accepted != 10 || r.Outcomes.Total != 12 || r.Outcomes.DuplicateRows != 1 {
		t.Fatalf("wrong distinct finding scope: %+v", r)
	}
	if len(r.Cost.Summary.Calculated) != 1 || r.Cost.Summary.Calculated[0].Value != "1.088474" || len(r.Average) != 1 || r.Average[0].Value != "0.10884740" || r.Average[0].Denominator != 10 {
		t.Fatalf("wrong per-request tier or average: %+v", r)
	}
	if r.Cost.PricingBasis != "standard" || r.Cost.PricingAt == "" || r.Cost.Records != nil {
		t.Fatalf("missing reference valuation/opt-in evidence: %+v", r.Cost)
	}
	serialized, _ := json.Marshal(r)
	if strings.Contains(string(serialized), "PRIVATE_") {
		t.Fatal("report leaked artifact/message bodies")
	}
	bounded := readProjectReport(t, root, "--through", strconv.FormatInt(first.Sequence, 10))
	if len(bounded.Scope.SessionIDs) != 1 || bounded.Cost.Summary.Calculated[0].Value != "0.00032" {
		t.Fatalf("future work leaked across snapshot: %+v", bounded)
	}
	selected := readProjectReport(t, root, "--session", "validation", "--session", "validation", "--through", strconv.FormatInt(last.Sequence, 10))
	if len(selected.Scope.SessionIDs) != 1 || selected.Cost.Summary.Calculated[0].Value != "1.088154" {
		t.Fatal("duplicate execution selection double-counted cost")
	}
	other := t.TempDir()
	mustInvoke(t, other, "", "init")
	projectUsage(t, other, "research", "short", 100, 200, 10)
	separate := readProjectReport(t, other)
	if separate.ProjectID == r.ProjectID || separate.ProjectRoot == r.ProjectRoot || separate.Cost.Summary.Calculated[0].Value != "0.00032" {
		t.Fatal("project directories shared accounting state")
	}
	before, _ := os.ReadFile(artifact)
	mustInvoke(t, root, "", append([]string{"report"}, flags...)...)
	after, _ := os.ReadFile(artifact)
	if string(before) != string(after) {
		t.Fatal("report modified independent artifact")
	}
}

func TestProjectReportUnknownAndZeroOutcomesAndReadOnlyHelp(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "report", "--help")
	if _, err := os.Stat(filepath.Join(root, ".mnemo")); !os.IsNotExist(err) {
		t.Fatal("help initialized capture state")
	}
	if code, out, _ := invoke(t, root, "", "--json", "report"); code != 4 || out != "" {
		t.Fatalf("missing project code=%d out=%s", code, out)
	}
	mustInvoke(t, root, "", "init")
	unknown := readProjectReport(t, root)
	if unknown.Outcomes != nil || len(unknown.Average) != 0 || unknown.AverageStatus != "outcome_inventory_not_supplied" {
		t.Fatal("absent artifact became zero outcomes")
	}
	artifact := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(artifact, []byte(`[]`), 0600); err != nil {
		t.Fatal(err)
	}
	zero := readProjectReport(t, root, "--outcomes", artifact)
	if zero.Outcomes == nil || zero.Outcomes.Accepted != 0 || zero.AverageStatus != "no_accepted_outcomes" || len(zero.Average) != 0 {
		t.Fatal("zero denominator became a zero-dollar finding")
	}
	for _, args := range [][]string{{"--through", "0"}, {"--through", "-1"}, {"--items", "/findings"}, {"--pricing-at", "bad"}, {"--session", ""}, {"--outcomes", ""}, {"extra"}} {
		code, out, _ := invoke(t, root, "", append([]string{"--json", "report"}, args...)...)
		if code != 2 || out != "" {
			t.Fatalf("invalid report flags %v code=%d out=%s", args, code, out)
		}
	}
	projectUsage(t, root, "execution", "r", 100, 200, 10)
	if err := os.WriteFile(artifact, []byte(`[{"id":"same","status":"accepted"},{"id":"same","status":"rejected"}]`), 0600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := invoke(t, root, "", "--json", "report", "--outcomes", artifact); code != 5 || out != "" {
		t.Fatalf("conflicting denominator code=%d out=%s", code, out)
	}
}
