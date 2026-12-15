package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/zencefilefendi/mnemosyne/internal/report"
)

func readTimeline(t *testing.T, root string, flags ...string) report.Timeline {
	t.Helper()
	out := mustInvoke(t, root, "", append([]string{"--json", "timeline", "--session", "execution"}, flags...)...)
	var page report.Timeline
	if err := json.Unmarshal([]byte(out), &page); err != nil {
		t.Fatal(err)
	}
	if page.Entries == nil || page.ProjectionVersion == "" || page.SessionID != "execution" {
		t.Fatalf("invalid timeline envelope: %s", out)
	}
	return page
}

func TestReportsPrivateContentAndStageLocalEvidence(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	proposal := recordActionEvent(t, root, `{"type":"tool_call","toolName":"bash","toolCallId":"private","input":{"command":"SECRET-INPUT"}}`)
	start := recordActionEvent(t, root, `{"type":"tool_execution_start","toolName":"bash","toolCallId":"private","args":{"command":"SECRET-EFFECTIVE"}}`)
	result := recordActionEvent(t, root, `{"type":"tool_result","toolName":"bash","toolCallId":"private","content":[{"type":"text","text":"SECRET-OUTPUT"}],"isError":true}`)
	recordActionEvent(t, root, `{"type":"message_end","message":{"role":"assistant","content":[{"text":"SECRET-MESSAGE"}]}}`)
	for _, command := range [][]string{{"summary", "execution"}, {"timeline", "--session", "execution"}} {
		for _, jsonFlag := range [][]string{nil, {"--json"}} {
			out := mustInvoke(t, root, "", append(jsonFlag, command...)...)
			if strings.Contains(out, "SECRET-") || strings.Contains(out, `"payload"`) || strings.Contains(out, `"preview"`) {
				t.Fatalf("default report leaked content: %s", out)
			}
		}
	}
	page := readTimeline(t, root)
	stages := map[string]report.Entry{}
	for _, entry := range page.Entries {
		stages[entry.ID] = entry
	}
	for _, id := range []string{proposal.ID, start.ID, result.ID} {
		entry, ok := stages[id]
		if !ok || entry.ActionID != proposal.ID || entry.Type == "" {
			t.Fatalf("missing linked evidence %s: %+v", id, page)
		}
	}
	if stages[proposal.ID].ToolError != nil || stages[start.ID].ToolError != nil || stages[result.ID].ToolError == nil || !*stages[result.ID].ToolError {
		t.Fatalf("result propagated backwards: %+v", stages)
	}
	withPreview := readTimeline(t, root, "--previews")
	encoded, _ := json.Marshal(withPreview)
	if !strings.Contains(string(encoded), "SECRET-INPUT") || strings.Contains(string(encoded), "SECRET-OUTPUT") || strings.Contains(string(encoded), "SECRET-MESSAGE") {
		t.Fatalf("preview opt-in has wrong scope: %s", encoded)
	}
	for _, entry := range withPreview.Entries {
		if len([]rune(entry.Preview)) > 160 {
			t.Fatalf("unbounded preview: %+v", entry)
		}
	}
	out := mustInvoke(t, root, "", "--json", "summary", "execution")
	var summary report.Summary
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Actions.Total != 1 || summary.Actions.ExplicitErrors != 1 || summary.Usage.ThroughSequence != summary.ThroughSequence || summary.Usage.GroupBy != "agent" || summary.Usage.Records != nil {
		t.Fatalf("invalid typed summary: %+v", summary)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &fields); err != nil {
		t.Fatal(err)
	}
	if summary.ProjectionVersion != "2" || len(summary.Observations) != 1 || summary.Observations[0].Kind != "explicit_tool_error" || summary.Observations[0].Evidence[0].ID != result.ID {
		t.Fatalf("diagnostic observations lost evidence: %+v", summary)
	}
	if _, ok := fields["observations"]; !ok {
		t.Fatalf("summary omitted observations: %s", out)
	}
	for _, key := range []string{"entries", "usage_records", "findings", "outcomes"} {
		if _, ok := fields[key]; ok {
			t.Fatalf("summary exposed internal records: %s", out)
		}
	}
}

func TestTimelineBoundsFilteringAndStablePagination(t *testing.T) {
	root, proposal, start, result := actionFixture(t)
	first := readTimeline(t, root, "--agent", "worker", "--limit", "1")
	if len(first.Entries) != 1 || first.Entries[0].ID != proposal.ID || !first.HasMore || first.NextAfter != proposal.Sequence {
		t.Fatalf("invalid first page: %+v", first)
	}
	watermark := strconv.FormatInt(first.ThroughSequence, 10)
	recordActionEvent(t, root, `{"type":"tool_call","toolName":"bash","toolCallId":"later","input":{"command":"later"}}`)
	cursor := first.NextAfter
	ids := []string{first.Entries[0].ID}
	for {
		page := readTimeline(t, root, "--agent", "worker", "--through", watermark, "--after", strconv.FormatInt(cursor, 10), "--limit", "1")
		if page.ThroughSequence != first.ThroughSequence {
			t.Fatalf("watermark changed: %+v", page)
		}
		for _, entry := range page.Entries {
			if entry.Sequence <= cursor || entry.Sequence > first.ThroughSequence || entry.AgentID != "worker" {
				t.Fatalf("invalid filtered cursor: %+v", page)
			}
			ids = append(ids, entry.ID)
		}
		cursor = page.NextAfter
		if !page.HasMore {
			break
		}
	}
	if len(ids) < 3 || ids[1] != start.ID || ids[2] != result.ID {
		t.Fatalf("lost event stages: %v", ids)
	}
	for _, agent := range []string{"Worker", "absent"} {
		page := readTimeline(t, root, "--agent", agent)
		if len(page.Entries) != 0 || page.HasMore || page.NextAfter != 0 {
			t.Fatalf("agent filter is not exact: %+v", page)
		}
	}
	bounded := readTimeline(t, root, "--through", strconv.FormatInt(start.Sequence, 10))
	if len(bounded.Entries) != 2 || bounded.Entries[1].ID != start.ID || bounded.Entries[1].ToolError != nil {
		t.Fatalf("bound applied after correlation: %+v", bounded)
	}
	out := mustInvoke(t, root, "", "--json", "summary", "--through", strconv.FormatInt(start.Sequence, 10), "execution")
	var summary report.Summary
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Actions.ResultObserved != 0 || summary.Actions.Unresolved != 1 || summary.ThroughSequence != start.Sequence {
		t.Fatalf("summary crossed evidence bound: %+v", summary)
	}
}

func TestSummaryReceiptContextRemainsBoundedAndUnknown(t *testing.T) {
	root, _, start, _ := actionFixture(t)
	bound := strconv.FormatInt(start.Sequence, 10)
	var bounded report.Summary
	encoded := mustInvoke(t, root, "", "--json", "summary", "--through", bound, "execution")
	if err := json.Unmarshal([]byte(encoded), &bounded); err != nil {
		t.Fatal(err)
	}
	if bounded.FirstObserved == nil || bounded.LastObserved == nil || bounded.LastObserved.ID != start.ID {
		t.Fatalf("invalid bounded receipt evidence: %+v", bounded)
	}
	out := mustInvoke(t, root, "", "summary", "--through", bound, "execution")
	for _, want := range []string{
		"first=" + bounded.FirstObserved.ReceivedAt,
		"last=" + bounded.LastObserved.ReceivedAt,
		"Capture receipts: start=unknown end=unknown exit=unknown",
		"actual process duration is unknown",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing bounded receipt context %q: %s", want, out)
		}
	}
}

func TestDiagnosticObservationsDoNotBecomeAssessmentOutcomes(t *testing.T) {
	root, _, _, _ := actionFixture(t)
	recordActionEvent(t, root, `{"type":"tool_result","toolName":"bash","toolCallId":"diagnostic-error","isError":true}`)
	withoutInventory := readProjectReport(t, root)
	if withoutInventory.Outcomes != nil {
		t.Fatalf("diagnostic became an outcome inventory: %+v", withoutInventory.Outcomes)
	}
	artifact := filepath.Join(t.TempDir(), "assessment.json")
	if err := os.WriteFile(artifact, []byte(`{"findings":[{"id":"accepted","status":"confirmed"},{"id":"rejected","status":"rejected"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	withInventory := readProjectReport(t, root, "--outcomes", artifact, "--items", "/findings", "--id-field", "id", "--status-field", "status", "--accepted-status", "confirmed", "--unit", "finding")
	if withInventory.Outcomes == nil || withInventory.Outcomes.Accepted != 1 || withInventory.Outcomes.Total != 2 {
		t.Fatalf("diagnostics changed independent assessment outcomes: %+v", withInventory.Outcomes)
	}
}

func TestSummaryUsageBoundaryAndPricing(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	catalog := costCatalogFixture(t)
	last := recordCostFixture(t, root, "parent", `{"type":"message_end","message":{"role":"assistant","responseId":"one","provider":"test-provider","model":"test-model","upstreamModel":"test-model","serviceTier":"default","usage":{"input":100,"cacheRead":0,"cacheWrite":0,"output":10}}}`)
	recordCostFixture(t, root, "child", `{"type":"message_end","message":{"role":"assistant","responseId":"two","provider":"test-provider","model":"test-model","upstreamModel":"test-model","serviceTier":"default","usage":{"input":0,"cacheRead":0,"cacheWrite":0,"output":5}}}`)
	out := mustInvoke(t, root, "", "--json", "summary", "--pricing", catalog, "--through", strconv.FormatInt(last.Sequence, 10), "execution")
	var summary report.Summary
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatal(err)
	}
	u := summary.Usage
	if u.ThroughSequence != last.Sequence || summary.ThroughSequence != last.Sequence || u.Summary.KnownTokens.Output != "10" || len(u.Groups) != 1 || u.Groups[0].AgentID != "parent" || u.PricingVersion != "test-contract" || u.Summary.Coverage.Responses != 1 {
		t.Fatalf("usage not built from snapshot: %+v", summary)
	}
}

func TestReportCLIInvalidInputAndMissingState(t *testing.T) {
	root := t.TempDir()
	for _, command := range []string{"summary", "timeline"} {
		mustInvoke(t, root, "", command, "--help")
	}
	if _, err := os.Stat(filepath.Join(root, ".mnemo")); !os.IsNotExist(err) {
		t.Fatalf("help opened state: %v", err)
	}
	for _, args := range [][]string{
		{"summary"}, {"summary", ""}, {"summary", "one", "two"}, {"summary", "--through", "0", "execution"}, {"summary", "--through", "-1", "execution"}, {"summary", "--through", "x", "execution"}, {"summary", "--pricing", "", "execution"}, {"summary", "execution", "--previews"}, {"summary", "--unknown", "execution"},
		{"timeline"}, {"timeline", "--session", ""}, {"timeline", "--session", "execution", "extra"}, {"timeline", "--session", "execution", "--through", "0"}, {"timeline", "--session", "execution", "--through", "-1"}, {"timeline", "--session", "execution", "--after", "-1"}, {"timeline", "--session", "execution", "--after", "9223372036854775808"}, {"timeline", "--session", "execution", "--limit", "0"}, {"timeline", "--session", "execution", "--limit", "10001"}, {"timeline", "--session", "execution", "--limit", "x"}, {"timeline", "--session", "execution", "--unknown"},
	} {
		code, out, stderr := invoke(t, root, "", args...)
		if code != 2 || out != "" || stderr == "" {
			t.Fatalf("invalid flags %v: code=%d out=%q err=%q", args, code, out, stderr)
		}
	}
	for _, initialized := range []bool{false, true} {
		if initialized {
			mustInvoke(t, root, "", "init")
		}
		for _, args := range [][]string{{"summary", "missing"}, {"timeline", "--session", "missing"}} {
			code, out, _ := invoke(t, root, "", args...)
			if code != 4 || out != "" {
				t.Fatalf("missing state %v: code=%d out=%q", args, code, out)
			}
		}
	}
}

func TestReportHumanFieldsEscapeTerminalControls(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	recordActionEvent(t, root, `{"type":"tool_call","toolName":"evil\u001b[31m","toolCallId":"one","input":{"command":"hello\u001b[31m\r\u202e"}}`)
	for _, command := range [][]string{{"summary", "--previews", "execution"}, {"timeline", "--session", "execution", "--previews"}} {
		out := mustInvoke(t, root, "", command...)
		for _, r := range out {
			if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Cf, r) {
				t.Fatalf("unescaped terminal field: %q", out)
			}
		}
		if !strings.Contains(out, `\x1b`) {
			t.Fatalf("source field hidden rather than escaped: %q", out)
		}
	}
}
