package cli

import (
	"encoding/json"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

func recordActionEvent(t *testing.T, root, raw string) model.Receipt {
	t.Helper()
	var receipt model.Receipt
	out := mustInvoke(t, root, raw, "--json", "ingest", "--harness", "omp", "--session", "execution", "--agent", "worker", "--source-session", "conversation")
	if err := json.Unmarshal([]byte(out), &receipt); err != nil {
		t.Fatal(err)
	}
	return receipt
}

func actionFixture(t *testing.T) (string, model.Receipt, model.Receipt, model.Receipt) {
	t.Helper()
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	proposal := recordActionEvent(t, root, `{"type":"tool_call","toolName":"bash","toolCallId":"first","input":{"command":"requested fastfetch"}}`)
	start := recordActionEvent(t, root, `{"type":"tool_execution_start","toolName":"bash","toolCallId":"first","timestamp":"2026-11-16T10:00:00-05:00","args":{"command":"fastfetch"}}`)
	result := recordActionEvent(t, root, `{"type":"tool_result","toolName":"bash","toolCallId":"first","input":{"command":"fastfetch"},"content":[{"type":"text","text":"private-output\u001b[31m\r\u0007\u009b31m\nnext\tcolumn"}],"details":{"wallTimeMs":1114.6475},"isError":false}`)
	recordActionEvent(t, root, `{"type":"tool_call","toolName":"bash","toolCallId":"second","input":{"command":"echo fastfetch"}}`)
	recordActionEvent(t, root, `{"type":"message_end","message":{"text":"fastfetch mention only"}}`)
	return root, proposal, start, result
}

func readActions(t *testing.T, root string, filters ...string) []model.Action {
	t.Helper()
	args := append([]string{"--json", "actions"}, filters...)
	out := mustInvoke(t, root, "", args...)
	var rows []model.Action
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("invalid action JSON %q: %v", out, err)
	}
	if rows == nil {
		t.Fatalf("actions must return an array, got %s", out)
	}
	return rows
}

func TestPiMetadataAction(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	for _, event := range []string{
		`{"type":"tool_execution_start","toolCallId":"a","toolName":"bash"}`,
		`{"type":"tool_execution_end","toolCallId":"a","toolName":"bash","isError":true}`,
	} {
		mustInvoke(t, root, event, "ingest", "--harness", "pi", "--session", "execution", "--source-session", "conversation")
	}
	rows := readActions(t, root, "--session", "execution", "--tool", "bash")
	if len(rows) != 1 || rows[0].Started == nil || rows[0].Result == nil || rows[0].ToolError == nil || !*rows[0].ToolError {
		t.Fatalf("missing Pi start, result, or error: %+v", rows)
	}
}

func TestActionSearchFiltersPaginationAndReceiptTiming(t *testing.T) {
	root, proposal, start, result := actionFixture(t)
	rows := readActions(t, root, "--search", "FASTFETCH", "--session", "execution", "--agent", "worker", "--tool", "bash")
	if len(rows) != 2 || rows[0].ID != proposal.ID || rows[0].Sequence != proposal.Sequence {
		t.Fatalf("lost action identity or input search scope: %+v", rows)
	}
	first := rows[0]
	if first.Started == nil || first.Started.ID != start.ID || first.Result == nil || first.Result.ID != result.ID || len(first.Evidence) < 3 {
		t.Fatalf("missing correlated lifecycle evidence: %+v", first)
	}
	if first.State != "result_observed" || first.ExitCode != nil || first.ToolError == nil || *first.ToolError || first.ObservationIntervalNS == nil || first.ReportedDurationMS == nil || *first.ReportedDurationMS != 1114.6475 {
		t.Fatalf("incorrect timing/status semantics: %+v", first)
	}
	exact := readActions(t, root, "--command", "fastfetch")
	if len(exact) != 1 || exact[0].ID != first.ID {
		t.Fatalf("exact command matched mention or requested input: %+v", exact)
	}
	for _, filters := range [][]string{{"--search", "requested fastfetch"}, {"--search", "private-output"}, {"--search", "mention only"}, {"--search", "%"}, {"--search", "_"}, {"--agent", "other"}, {"--tool", "Bash"}, {"--command", "FASTFETCH"}} {
		if got := readActions(t, root, filters...); len(got) != 0 {
			t.Fatalf("%v matched noncanonical input: %+v", filters, got)
		}
	}
	page := readActions(t, root, "--limit", "1")
	next := readActions(t, root, "--after", strconv.FormatInt(page[0].Sequence, 10), "--limit", "1")
	if len(page) != 1 || len(next) != 1 || next[0].Sequence <= page[0].Sequence || next[0].ID != rows[1].ID {
		t.Fatalf("broken action pagination: first=%+v next=%+v", page, next)
	}
}

func TestActionDetailSchemaOptInAndBoundedOutput(t *testing.T) {
	root, proposal, start, _ := actionFixture(t)
	out := mustInvoke(t, root, "", "--json", "action", proposal.ID)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "sequence", "session_id", "harness", "channel", "tool_name", "preview", "state", "first_observed", "started", "result", "evidence", "observation_interval_ns", "reported_duration_ms"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing public schema field %q: %s", key, out)
		}
	}
	for _, key := range []string{"input", "requested_input", "output", "exit_code"} {
		if _, ok := fields[key]; ok {
			t.Fatalf("unexpected default payload or inferred status %q: %s", key, out)
		}
	}
	var detail model.ActionDetail
	out = mustInvoke(t, root, "", "--json", "action", "--input", "--output", "--output-limit", "7", proposal.ID)
	if err := json.Unmarshal([]byte(out), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.InputEventID != start.ID || detail.RequestedInputEventID != proposal.ID || !strings.Contains(string(detail.Input), "fastfetch") || !strings.Contains(string(detail.RequestedInput), "requested fastfetch") {
		t.Fatalf("missing input provenance: %+v", detail)
	}
	if detail.Output == nil || len(detail.Output.Text) > 7 || !detail.Output.Truncated || detail.Output.Partial || detail.Output.CapturedBytes <= 7 || detail.Output.LimitBytes != 7 || detail.Output.EventID == "" {
		t.Fatalf("unbounded or unattributed output: %+v", detail.Output)
	}
	full := mustInvoke(t, root, "", "action", "--output", proposal.ID)
	for _, r := range full {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			t.Fatalf("human detail emitted terminal control %U: %q", r, full)
		}
	}
	if !strings.Contains(full, "private-output") || !strings.Contains(full, `\x1b`) || !strings.Contains(full, `\r`) {
		t.Fatalf("output was hidden rather than safely escaped: %q", full)
	}
}

func TestActionsErrorsEmptyReadsAndBounds(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{{"actions"}, {"--json", "actions"}, {"action", "missing"}} {
		code, out, _ := invoke(t, root, "", args...)
		if code != 4 || out != "" {
			t.Fatalf("missing project %v: code=%d out=%q", args, code, out)
		}
	}
	for _, command := range []string{"actions", "action"} {
		mustInvoke(t, root, "", command, "--help")
	}
	if _, err := os.Stat(filepath.Join(root, ".mnemo")); !os.IsNotExist(err) {
		t.Fatalf("action reads/help created state: %v", err)
	}
	mustInvoke(t, root, "", "init")
	for _, args := range [][]string{
		{"actions", "unexpected"}, {"actions", "--limit", "0"}, {"actions", "--limit", "10001"}, {"actions", "--after", "-1"}, {"actions", "--after", "9223372036854775808"}, {"actions", "--limit", "x"}, {"actions", "--unknown"},
		{"action"}, {"action", ""}, {"action", "one", "two"}, {"action", "--output-limit", "10", "missing"}, {"action", "--output", "--output-limit", "0", "missing"}, {"action", "--output", "--output-limit", "1048577", "missing"}, {"action", "--output-limit", "bad", "missing"},
	} {
		code, out, stderr := invoke(t, root, "", append([]string{"--json"}, args...)...)
		if code != 2 || out != "" || stderr == "" {
			t.Fatalf("invalid invocation %v: code=%d out=%q err=%q", args, code, out, stderr)
		}
	}
	for _, args := range [][]string{{"action", "missing"}, {"actions", "--session", "missing"}, {"action", "--output", "--output-limit", "1", "missing"}, {"action", "--output", "--output-limit", "1048576", "missing"}} {
		code, out, _ := invoke(t, root, "", args...)
		if code != 4 || out != "" {
			t.Fatalf("not-found/boundary %v: code=%d out=%q", args, code, out)
		}
	}
	for _, limit := range []string{"1", "10000"} {
		if out := mustInvoke(t, root, "", "--json", "actions", "--limit", limit, "--after", "0"); strings.TrimSpace(out) != "[]" {
			t.Fatalf("empty actions JSON: %q", out)
		}
	}
	if out := mustInvoke(t, root, "", "actions"); out == "" {
		t.Fatal("empty human result needs a visible explanation")
	}
}

func TestActionUnavailableAndExplicitEmptyOutputDiffer(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	proposal := recordActionEvent(t, root, `{"type":"tool_call","toolName":"bash","toolCallId":"unstarted","input":{"command":"fastfetch"}}`)
	var missing model.ActionDetail
	out := mustInvoke(t, root, "", "--json", "action", "--output", proposal.ID)
	if err := json.Unmarshal([]byte(out), &missing); err != nil {
		t.Fatal(err)
	}
	if missing.State != "proposed" || missing.Started != nil || missing.Result != nil || missing.ExitCode != nil || missing.Output != nil || missing.ObservationIntervalNS != nil {
		t.Fatalf("proposal inferred execution/outcome: %+v", missing)
	}
	empty := recordActionEvent(t, root, `{"type":"tool_result","toolName":"bash","toolCallId":"empty","input":{"command":"true"},"content":[{"type":"text","text":""}],"isError":false}`)
	var captured model.ActionDetail
	out = mustInvoke(t, root, "", "--json", "action", "--output", empty.ID)
	if err := json.Unmarshal([]byte(out), &captured); err != nil {
		t.Fatal(err)
	}
	if captured.Output == nil || captured.Output.Text != "" || captured.Output.CapturedBytes != 0 || captured.ExitCode != nil {
		t.Fatalf("explicit empty output lost or success inferred: %+v", captured)
	}
}

func TestActionPreviewEscapesControlsAndBoundsUnicode(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	tool := "bash\x1b[2J\r\n\t\x7f\u009b\u202e"
	raw, err := json.Marshal(map[string]any{
		"type": "tool_call", "toolName": tool, "toolCallId": "hostile",
		"input": map[string]string{"command": "echo \x1b[2J\r\n\t" + strings.Repeat("界", 170)},
	})
	if err != nil {
		t.Fatal(err)
	}
	recordActionEvent(t, root, string(raw))
	rows := readActions(t, root)
	if len(rows) != 1 || rows[0].ToolName != tool || len([]rune(rows[0].Preview)) > 160 {
		t.Fatalf("JSON lost original strings or bounded preview: %+v", rows)
	}
	for _, args := range [][]string{{"actions"}, {"action", "--input", rows[0].ID}} {
		text := mustInvoke(t, root, "", args...)
		if !strings.Contains(text, "echo") || !strings.Contains(text, `\x1b`) {
			t.Fatalf("human rendering hid source instead of escaping it: %q", text)
		}
		for _, r := range text {
			if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Cf, r) {
				t.Fatalf("unsafe human terminal control %U: %q", r, text)
			}
		}
	}
}

func TestActionsThroughCLIUsesBoundedEvidence(t *testing.T) {
	root, proposal, start, result := actionFixture(t)
	database := filepath.Join(root, ".mnemo", "events.sqlite")
	before, err := os.ReadFile(database)
	if err != nil {
		t.Fatal(err)
	}
	through := strconv.FormatInt(proposal.Sequence, 10)
	rows := readActions(t, root, "--session", "execution", "--through", through, "--after", "0", "--limit", "1", "--command", "requested fastfetch")
	if len(rows) != 1 || rows[0].ID != proposal.ID || rows[0].State != "proposed" || rows[0].Started != nil || rows[0].Result != nil || len(rows[0].Evidence) != 1 {
		t.Fatalf("bounded proposal: %+v", rows)
	}
	for _, test := range []struct {
		through int64
		inputID string
		state   string
	}{
		{proposal.Sequence, proposal.ID, "proposed"},
		{start.Sequence, start.ID, "started"},
	} {
		var detail model.ActionDetail
		out := mustInvoke(t, root, "", "--json", "action", "--through", strconv.FormatInt(test.through, 10), "--input", "--output", proposal.ID)
		if err := json.Unmarshal([]byte(out), &detail); err != nil {
			t.Fatal(err)
		}
		if detail.State != test.state || detail.InputEventID != test.inputID || detail.Output != nil || detail.Result != nil || detail.ToolError != nil || detail.ExitCode != nil {
			t.Fatalf("later input/output/result leaked: %+v", detail)
		}
	}
	if got := readActions(t, root, "--through", through, "--after", strconv.FormatInt(result.Sequence, 10)); len(got) != 0 {
		t.Fatalf("after beyond boundary: %+v", got)
	}
	later := readActions(t, root)[1]
	code, out, _ := invoke(t, root, "", "--json", "action", "--through", through, later.ID)
	if code != 4 || out != "" {
		t.Fatalf("anchor beyond boundary: code=%d out=%q", code, out)
	}
	mustInvoke(t, root, "", "actions", "--help")
	mustInvoke(t, root, "", "action", "--help")
	after, err := os.ReadFile(database)
	if err != nil || string(after) != string(before) {
		t.Fatalf("bounded reads/help changed database metadata: %v", err)
	}
}

func TestActionsThroughCLIRejectsInvalidBoundsWithoutState(t *testing.T) {
	root := t.TempDir()
	for _, command := range []string{"actions", "action"} {
		for _, through := range []string{"0", "-1", "bad", "9223372036854775808"} {
			args := []string{"--json", command, "--through", through}
			if command == "action" {
				args = append(args, "missing")
			}
			code, out, stderr := invoke(t, root, "", args...)
			if code != 2 || out != "" || stderr == "" {
				t.Fatalf("invalid bound %v: code=%d out=%q err=%q", args, code, out, stderr)
			}
		}
		mustInvoke(t, root, "", command, "--help")
	}
	if _, err := os.Stat(filepath.Join(root, ".mnemo")); !os.IsNotExist(err) {
		t.Fatalf("invalid bounded reads/help created state: %v", err)
	}
	for _, args := range [][]string{{"actions", "--through", "1"}, {"action", "--through", "1", "missing"}} {
		code, out, _ := invoke(t, root, "", args...)
		if code != 4 || out != "" {
			t.Fatalf("valid bound on missing project %v: code=%d out=%q", args, code, out)
		}
	}
}
