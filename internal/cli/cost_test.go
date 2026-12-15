package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func costCatalogFixture(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pricing.json")
	err := os.WriteFile(path, []byte(`{"version":"test-contract","rates":[{"id":"test-standard","provider":"test-provider","model":"test-model","service_tier":"default","currency":"USD","effective_from":"2020-01-01T00:00:00Z","source":"https://example.com/rates","retrieved_at":"2026-01-01T00:00:00Z","input_per_million":"2","cache_read_per_million":"0.1","cache_write_per_million":"3","output_per_million":"10"}]}`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func costReportFixture(t *testing.T, root string, args ...string) cost.Report {
	t.Helper()
	out := mustInvoke(t, root, "", append([]string{"--json", "cost", "--session", "execution"}, args...)...)
	var report cost.Report
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func recordCostFixture(t *testing.T, root, agent, raw string) model.Receipt {
	t.Helper()
	out := mustInvoke(t, root, raw, "--json", "ingest", "--harness", "omp", "--session", "execution", "--source-session", "thread", "--agent", agent)
	var receipt model.Receipt
	if err := json.Unmarshal([]byte(out), &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

func TestCostCLIReconcilesResponsesAndPreservesSnapshot(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	catalog := costCatalogFixture(t)
	message := `{"type":"message_end","message":{"role":"assistant","responseId":"response-1","provider":"test-provider","model":"test-model","upstreamModel":"test-model","serviceTier":"default","stopReason":"toolUse","content":[{"text":"SECRET-PROMPT"}],"usage":{"input":100,"cacheRead":200,"cacheWrite":0,"output":10,"reasoningTokens":5,"totalTokens":310,"cost":{"total":0.99}}}}`
	recordCostFixture(t, root, "parent", message)
	last := recordCostFixture(t, root, "parent", message)
	recordCostFixture(t, root, "child", `{"type":"message_end","message":{"role":"assistant","responseId":"response-2","provider":"test-provider","model":"test-model","upstreamModel":"test-model","serviceTier":"default","stopReason":"stop","usage":{"input":0,"cacheRead":0,"cacheWrite":0,"output":5,"totalTokens":5}}}`)
	report := costReportFixture(t, root, "--pricing", catalog, "--group-by", "agent", "--details")
	if report.Summary.Coverage.Responses != 2 || report.Summary.Coverage.WithUsage != 2 || report.Summary.KnownTokens.Output != "15" {
		t.Fatalf("double counted duplicate response: %+v", report.Summary)
	}
	if len(report.Summary.Calculated) != 1 || report.Summary.Calculated[0].Value != "0.00037" {
		t.Fatalf("cache/reasoning accounting incorrect: %+v", report.Summary.Calculated)
	}
	if len(report.Groups) != 2 || report.Groups[0].AgentID != "child" || report.Groups[1].AgentID != "parent" {
		t.Fatalf("incorrect subagent groups: %+v", report.Groups)
	}
	if report.Records == nil || len(*report.Records) != 2 || len((*report.Records)[0].Evidence) != 2 {
		t.Fatalf("missing reconciled evidence: %+v", report.Records)
	}
	encoded, _ := json.Marshal(report)
	if strings.Contains(string(encoded), "SECRET-PROMPT") {
		t.Fatal("report exposed content")
	}
	before := costReportFixture(t, root, "--pricing", catalog, "--through", strconv.FormatInt(last.Sequence, 10))
	if before.Summary.Coverage.Responses != 1 || before.Summary.Calculated[0].Value != "0.00032" {
		t.Fatalf("snapshot included later response: %+v", before)
	}
	recordCostFixture(t, root, "parent", strings.Replace(message, `"input":100`, `"input":101`, 1))
	after := costReportFixture(t, root, "--pricing", catalog)
	if after.Summary.Coverage.Conflicts != 1 || after.Summary.Calculated[0].Value != "0.00005" {
		t.Fatalf("conflicting response remained priced: %+v", after.Summary)
	}
	replay := costReportFixture(t, root, "--pricing", catalog, "--through", strconv.FormatInt(last.Sequence, 10))
	if replay.PricingHash != before.PricingHash || replay.Summary.Calculated[0] != before.Summary.Calculated[0] || replay.ThroughSequence != before.ThroughSequence {
		t.Fatal("bounded report was not reproducible")
	}
}

func TestCostCLIUnknownEvidenceIsNotFree(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	recordCostFixture(t, root, "worker", `{"type":"before_provider_request","payload":{"model":"unknown","instructions":"SECRET-PROMPT"}}`)
	recordCostFixture(t, root, "worker", `{"type":"message_end","message":{"role":"assistant","responseId":"missing","provider":"unknown","model":"unknown","stopReason":"error"}}`)
	report := costReportFixture(t, root, "--details")
	c := report.Summary.Coverage
	if c.RequestObservations != 1 || c.Responses != 1 || c.MissingUsage != 1 || c.Unpriced != 1 || len(report.Summary.Calculated) != 0 {
		t.Fatalf("missing usage treated as free/complete: %+v", report)
	}
	text := mustInvoke(t, root, "", "cost", "--session", "execution", "--details")
	if strings.Contains(text, "SECRET-PROMPT") || strings.ContainsRune(text, '\x1b') {
		t.Fatal("unsafe report output")
	}
}

func TestCostCLIErrorsAndHelpDoNotInitialize(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "cost", "--help")
	if _, err := os.Stat(filepath.Join(root, ".mnemo")); !os.IsNotExist(err) {
		t.Fatalf("help created state: %v", err)
	}
	for _, args := range [][]string{{"cost"}, {"cost", "--session", "x", "--group-by", "tool"}, {"cost", "--session", "x", "--through", "0"}, {"cost", "--session", "x", "--through", "-1"}, {"cost", "--session", "x", "extra"}, {"cost", "--session", "x", "--pricing", ""}} {
		code, out, _ := invoke(t, root, "", args...)
		if code != 2 || out != "" {
			t.Fatalf("%v: code=%d out=%s", args, code, out)
		}
	}
	code, out, _ := invoke(t, root, "", "--json", "cost", "--session", "missing")
	if code != 4 || out != "" {
		t.Fatalf("missing project code=%d out=%s", code, out)
	}
	mustInvoke(t, root, "", "init")
	code, out, _ = invoke(t, root, "", "--json", "cost", "--session", "missing")
	if code != 4 || out != "" {
		t.Fatalf("missing session code=%d out=%s", code, out)
	}
}
