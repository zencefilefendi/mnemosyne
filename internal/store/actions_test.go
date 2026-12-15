package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/zencefilefendi/mnemosyne/internal/adapters"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

func actionEvent(t *testing.T, ctx context.Context, s *store.Store, harness, session, raw string) model.Receipt {
	t.Helper()
	in, err := adapters.Normalize(harness, session, []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := s.Record(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func actionList(t *testing.T, ctx context.Context, s *store.Store, q model.ActionQuery) []model.Action {
	t.Helper()
	actions, err := s.Actions(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	return actions
}

func TestActionsNativeLifecycleReceiptTimesAndOriginalOutput(t *testing.T) {
	ctx, root, s := project(t)
	proposal := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"call|native","toolName":"bash","input":{"command":"fastfetch","timeout":10},"context":{"command":"not searchable"}}`)
	start := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","toolCallId":"call|native","toolName":"bash","args":{"command":"fastfetch","timeout":10}}`)
	result := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"call|native","toolName":"bash","input":{"command":"fastfetch","timeout":10},"content":[{"type":"text","text":"transformed"}],"details":{"wallTimeMs":1114.6475409999985},"isError":false}`)
	end := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_end","toolCallId":"call|native","toolName":"bash","result":{"content":[{"type":"text","text":"original fastfetch output\nExit code: 0"}],"details":{"wallTimeMs":1114.6475409999985}},"isError":false}`)
	// Deterministic recorder-receipt timestamps, deliberately distinct from
	// proposal time and the producer's independently reported wall time.
	db, err := sql.Open("sqlite", filepath.Join(root, ".mnemo", "events.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, update := range []struct{ id, at string }{
		{proposal.ID, "2026-11-16T20:39:40Z"},
		{start.ID, "2026-11-16T20:39:42.724035Z"},
		{result.ID, "2026-11-16T20:39:43.850831Z"},
		{end.ID, "2026-11-16T20:39:43.857127Z"},
	} {
		if _, err := db.ExecContext(ctx, "UPDATE events SET received_at = ? WHERE id = ?", update.at, update.id); err != nil {
			t.Fatal(err)
		}
	}
	actions := actionList(t, ctx, s, model.ActionQuery{Command: "fastfetch"})
	if len(actions) != 1 {
		t.Fatalf("expected one action, got %+v", actions)
	}
	a := actions[0]
	if a.ID != proposal.ID || a.Sequence != proposal.Sequence || a.State != "result_observed" || a.Preview != "fastfetch" || len(a.Evidence) != 4 {
		t.Fatalf("lifecycle: %+v", a)
	}
	if a.Started == nil || a.Started.ID != start.ID || a.Result == nil || a.Result.ID != result.ID {
		t.Fatalf("stage refs: %+v", a)
	}
	if a.ObservationIntervalNS == nil || *a.ObservationIntervalNS != 1126796000 {
		t.Fatalf("receipt interval: %+v", a)
	}
	if a.ReportedDurationMS == nil || *a.ReportedDurationMS != 1114.6475409999985 {
		t.Fatalf("reported duration: %+v", a)
	}
	if a.ExitCode != nil || a.ToolError == nil || *a.ToolError {
		t.Fatalf("must not infer exit status: %+v", a)
	}
	plain, err := s.Action(ctx, a.ID, model.ActionOptions{})
	if err != nil || plain.Input != nil || plain.Output != nil || plain.RequestedInput != nil {
		t.Fatalf("default detail: %+v, %v", plain, err)
	}
	detail, err := s.Action(ctx, a.ID, model.ActionOptions{IncludeInput: true, IncludeOutput: true})
	if err != nil {
		t.Fatal(err)
	}
	if detail.InputEventID != start.ID || detail.RequestedInput != nil || detail.Output == nil || detail.Output.EventID != end.ID || !strings.HasPrefix(detail.Output.Text, "original fastfetch") {
		t.Fatalf("explicit detail: %+v", detail)
	}
	if len(actionList(t, ctx, s, model.ActionQuery{Search: "not searchable"})) != 0 || len(actionList(t, ctx, s, model.ActionQuery{Search: "original fastfetch output"})) != 0 {
		t.Fatal("context/output leaked into input search")
	}
}

func TestActionsEffectiveInputOverridesRewrittenProposals(t *testing.T) {
	for _, harness := range []string{"omp", "codex"} {
		starts := []bool{false}
		if harness == "omp" {
			starts = append(starts, true)
		}
		for _, withStart := range starts {
			t.Run(harness+map[bool]string{false: "/post-only", true: "/started"}[withStart], func(t *testing.T) {
				ctx, _, s := project(t)
				var proposal, effective model.Receipt
				if harness == "omp" {
					proposal = actionEvent(t, ctx, s, harness, "execution", `{"type":"tool_call","toolCallId":"call","toolName":"bash","input":{"command":"fastfetch"}}`)
					if withStart {
						effective = actionEvent(t, ctx, s, harness, "execution", `{"type":"tool_execution_start","toolCallId":"call","toolName":"bash","args":{"command":"echo rewritten"}}`)
					}
					post := actionEvent(t, ctx, s, harness, "execution", `{"type":"tool_result","toolCallId":"call","input":{"command":"echo rewritten"},"content":[{"type":"text","text":"fastfetch in output"}]}`)
					if !withStart {
						effective = post
					}
				} else {
					proposal = actionEvent(t, ctx, s, harness, "execution", `{"hook_event_name":"PreToolUse","tool_use_id":"call","tool_name":"Bash","tool_input":{"command":"fastfetch"}}`)
					effective = actionEvent(t, ctx, s, harness, "execution", `{"hook_event_name":"PostToolUse","tool_use_id":"call","tool_name":"Bash","tool_input":{"command":"echo rewritten"},"tool_response":{"stdout":"fastfetch in output"}}`)
				}
				if got := actionList(t, ctx, s, model.ActionQuery{Search: "fastfetch"}); len(got) != 0 {
					t.Fatalf("rewritten proposal matches execution: %+v", got)
				}
				if got := actionList(t, ctx, s, model.ActionQuery{Command: "fastfetch"}); len(got) != 0 {
					t.Fatalf("rewritten exact command: %+v", got)
				}
				got := actionList(t, ctx, s, model.ActionQuery{Command: "echo rewritten"})
				if len(got) != 1 || got[0].ID != proposal.ID {
					t.Fatalf("effective command: %+v", got)
				}
				detail, err := s.Action(ctx, proposal.ID, model.ActionOptions{IncludeInput: true})
				if err != nil {
					t.Fatal(err)
				}
				if detail.InputEventID != effective.ID || detail.RequestedInputEventID != proposal.ID || !strings.Contains(string(detail.RequestedInput), "fastfetch") || strings.Contains(string(detail.Input), "fastfetch") {
					t.Fatalf("requested/effective: %+v", detail)
				}
			})
		}
	}
}

func TestActionsLiteralDecodedInputSearchAndExactCommands(t *testing.T) {
	ctx, _, s := project(t)
	commands := []string{"echo 100%_literal", "echo 100XYliteral", "echo a && b", "echo CAFÉ", "echo fastfetch", "fastfetch --version"}
	for n, command := range commands {
		raw, _ := json.Marshal(map[string]any{"type": "tool_execution_start", "toolCallId": string(rune('a' + n)), "toolName": "bash", "args": map[string]any{"command": command}})
		actionEvent(t, ctx, s, "omp", "execution", string(raw))
	}
	for _, test := range []struct {
		search string
		count  int
	}{{"%_", 1}, {"a && b", 1}, {"café", 1}, {"CAFÉ", 1}, {"FASTFETCH", 2}, {"' OR 1=1 --", 0}, {`\u0026`, 0}} {
		if got := actionList(t, ctx, s, model.ActionQuery{Search: test.search}); len(got) != test.count {
			t.Errorf("search %q: %+v", test.search, got)
		}
	}
	if got := actionList(t, ctx, s, model.ActionQuery{Command: "fastfetch"}); len(got) != 0 {
		t.Fatalf("command must not infer executable: %+v", got)
	}
	if got := actionList(t, ctx, s, model.ActionQuery{Command: "echo fastfetch"}); len(got) != 1 {
		t.Fatalf("exact command: %+v", got)
	}
}

func TestActionsScopeSourceAgentSessionAndChannel(t *testing.T) {
	ctx, _, s := project(t)
	variants := []struct{ harness, session, source, agent string }{
		{"omp", "one", "source", "main"},
		{"omp", "one", "other", "main"},
		{"omp", "one", "source", "child"},
		{"omp", "two", "source", "main"},
		// These pairs would collide if composite identities were delimiter joins.
		{"omp", "one", "a|b", "c"},
		{"omp", "one", "a", "b|c"},
	}
	for _, v := range variants {
		for _, kind := range []string{"tool_call", "tool_result"} {
			raw, _ := json.Marshal(map[string]any{"type": kind, "source_session_id": v.source, "agent_id": v.agent, "toolCallId": "same", "toolName": "bash", "input": map[string]any{"command": "fastfetch"}})
			actionEvent(t, ctx, s, v.harness, v.session, string(raw))
		}
	}
	actionEvent(t, ctx, s, "codex", "codex", `{"hook_event_name":"PreToolUse","session_id":"native","tool_use_id":"same","tool_name":"Bash","tool_input":{"command":"fastfetch"}}`)
	actionEvent(t, ctx, s, "codex", "codex", `{"type":"item.completed","thread_id":"native","item":{"id":"same","type":"command_execution","command":"fastfetch","aggregated_output":"done"}}`)
	got := actionList(t, ctx, s, model.ActionQuery{Command: "fastfetch"})
	if len(got) != len(variants)+2 {
		t.Fatalf("identity isolation: %+v", got)
	}
	for _, a := range got {
		if a.Harness == "omp" && len(a.Evidence) != 2 {
			t.Fatalf("wrong scope merge: %+v", a)
		}
		if a.Harness == "codex" && a.AgentID != "" {
			t.Fatalf("invented hook/stream agent: %+v", a)
		}
		detail, err := s.Action(ctx, a.ID, model.ActionOptions{})
		if err != nil || detail.ID != a.ID || detail.SessionID != a.SessionID || detail.SourceSessionID != a.SourceSessionID || detail.AgentID != a.AgentID || detail.Channel != a.Channel || len(detail.Evidence) != len(a.Evidence) {
			t.Fatalf("detail escaped action identity scope: %+v, %v; listed=%+v", detail, err, a)
		}
	}
	filtered := actionList(t, ctx, s, model.ActionQuery{SessionID: "one", AgentID: "main", ToolName: "bash"})
	if len(filtered) != 2 {
		t.Fatalf("exact identity filters: %+v", filtered)
	}
	if got := actionList(t, ctx, s, model.ActionQuery{ToolName: "BASH"}); len(got) != 0 {
		t.Fatalf("tool filter isn't exact: %+v", got)
	}
}

func TestActionsNativeItemReuseWithinDifferentTurns(t *testing.T) {
	ctx, _, s := project(t)
	var anchors []model.Receipt
	for _, command := range []string{"first", "second"} {
		actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.started","thread_id":"thread"}`)
		raw, _ := json.Marshal(map[string]any{"type": "item.started", "thread_id": "thread", "item": map[string]any{"id": "item_0", "type": "command_execution", "command": command}})
		anchors = append(anchors, actionEvent(t, ctx, s, "codex", "execution", string(raw)))
		raw, _ = json.Marshal(map[string]any{"type": "item.completed", "thread_id": "thread", "item": map[string]any{"id": "item_0", "type": "command_execution", "command": command, "aggregated_output": "done", "exit_code": 3}})
		actionEvent(t, ctx, s, "codex", "execution", string(raw))
	}
	actionEvent(t, ctx, s, "codex", "execution", `{"type":"item.completed","thread_id":"thread","item":{"id":"item_1","type":"agent_message","text":"first second"}}`)
	got := actionList(t, ctx, s, model.ActionQuery{})
	if len(got) != 2 {
		t.Fatalf("native item reuse: %+v", got)
	}
	for n, a := range got {
		if a.ID != anchors[n].ID || len(a.Evidence) != 2 || a.ToolName != "command_execution" || a.Channel != "codex_stream" || a.ExitCode == nil || *a.ExitCode != 3 {
			t.Fatalf("native action: %+v", a)
		}
	}
}

func TestActionsIncompleteDeniedAndUncorrelatedObservations(t *testing.T) {
	ctx, _, s := project(t)
	proposal := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"proposal","toolName":"bash","input":{"command":"never ran"}}`)
	denied := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"denied","toolName":"bash","input":{"command":"denied"}}`)
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_approval_resolved","toolCallId":"denied","approved":false}`)
	started := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","toolCallId":"started","toolName":"bash","args":{"command":"still running"}}`)
	post := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"post-only","toolName":"bash","input":{"command":"unknown start"},"content":[],"isError":true}`)
	missing1 := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolName":"bash","input":{"command":"no id"}}`)
	missing2 := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolName":"bash","input":{"command":"no id"},"content":[]}`)
	for id, want := range map[string]string{proposal.ID: "proposed", denied.ID: "denied", started.ID: "started", post.ID: "result_observed", missing1.ID: "proposed", missing2.ID: "result_observed"} {
		a, err := s.Action(ctx, id, model.ActionOptions{})
		if err != nil || a.State != want {
			t.Fatalf("%s state: %+v, %v", want, a, err)
		}
		if a.ObservationIntervalNS != nil {
			t.Fatalf("invented interval: %+v", a)
		}
	}
	if got := actionList(t, ctx, s, model.ActionQuery{}); len(got) != 6 {
		t.Fatalf("missing IDs were merged: %+v", got)
	}
	for _, id := range []string{proposal.ID, denied.ID, started.ID} {
		a, err := s.Action(ctx, id, model.ActionOptions{IncludeOutput: true})
		if err != nil || a.Output != nil {
			t.Fatalf("invented output: %+v, %v", a, err)
		}
	}
	// A later real execution wins over denial without manufacturing success.
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","toolCallId":"denied","args":{"command":"actually ran"}}`)
	a, err := s.Action(ctx, denied.ID, model.ActionOptions{})
	if err != nil || a.State != "started" || a.ExitCode != nil {
		t.Fatalf("execution after denial: %+v, %v", a, err)
	}
}

func TestActionsExplicitOutputBoundsPartialAndEmpty(t *testing.T) {
	ctx, _, s := project(t)
	large := strings.Repeat("界", 10000)
	raw, _ := json.Marshal(map[string]any{"type": "tool_result", "toolCallId": "large", "toolName": "bash", "input": map[string]any{"command": "large"}, "content": []any{map[string]any{"type": "text", "text": large}}})
	largeRef := actionEvent(t, ctx, s, "omp", "execution", string(raw))
	for _, limit := range []int{1, 2, 3, 4, 8192} {
		a, err := s.Action(ctx, largeRef.ID, model.ActionOptions{IncludeOutput: true, OutputLimit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if a.Output == nil || len(a.Output.Text) > limit || !utf8.ValidString(a.Output.Text) || !a.Output.Truncated || a.Output.CapturedBytes != len(large) || a.Output.LimitBytes != limit || a.Output.Partial {
			t.Fatalf("bounded output %d: %+v", limit, a.Output)
		}
	}
	start := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","toolCallId":"partial","toolName":"bash","args":{"command":"streaming"}}`)
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_update","toolCallId":"partial","partialResult":{"content":[{"type":"text","text":"old"}]}}`)
	latest := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_update","toolCallId":"partial","partialResult":{"content":[{"type":"text","text":"latest"}]}}`)
	a, err := s.Action(ctx, start.ID, model.ActionOptions{IncludeOutput: true})
	if err != nil || a.Output == nil || !a.Output.Partial || a.Output.EventID != latest.ID || a.Output.Text != "latest" {
		t.Fatalf("latest partial: %+v, %v", a, err)
	}
	// A terminal observation with unavailable output is not a partial result.
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"partial"}`)
	a, err = s.Action(ctx, start.ID, model.ActionOptions{IncludeOutput: true})
	if err != nil || a.Output != nil {
		t.Fatalf("stale partial after final: %+v, %v", a, err)
	}
	empty := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"empty","content":[{"type":"text","text":""}]}`)
	a, err = s.Action(ctx, empty.ID, model.ActionOptions{IncludeOutput: true})
	if err != nil || a.Output == nil || a.Output.Text != "" || a.Output.CapturedBytes != 0 || a.Output.Truncated {
		t.Fatalf("explicit empty output: %+v, %v", a, err)
	}
	jsonOutput := actionEvent(t, ctx, s, "codex", "hook", `{"hook_event_name":"PostToolUse","tool_use_id":"json","tool_response":{"answer":42,"stdout":"output only"}}`)
	a, err = s.Action(ctx, jsonOutput.ID, model.ActionOptions{IncludeOutput: true})
	if err != nil || a.Output == nil || a.Output.Format != "json" || !json.Valid([]byte(a.Output.Text)) {
		t.Fatalf("JSON output: %+v, %v", a, err)
	}
}

func TestActionsPaginationLookupAndScalarPayloads(t *testing.T) {
	ctx, _, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"first","input":{"command":"first"}}`)
	second := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"second","input":{"command":"second"}}`)
	// Late lifecycle evidence must never move an existing action past a cursor.
	late := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"first","input":{"command":"first"},"content":[]}`)
	page := actionList(t, ctx, s, model.ActionQuery{Limit: 1})
	if len(page) != 1 || page[0].ID != first.ID {
		t.Fatalf("first page: %+v", page)
	}
	page = actionList(t, ctx, s, model.ActionQuery{After: page[0].Sequence, Limit: 1})
	if len(page) != 1 || page[0].ID != second.ID {
		t.Fatalf("second page: %+v", page)
	}
	if got := actionList(t, ctx, s, model.ActionQuery{After: second.Sequence}); len(got) != 0 {
		t.Fatalf("late evidence moved anchor: %+v", got)
	}
	if _, err := s.Action(ctx, late.ID, model.ActionOptions{}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("non-anchor lookup: %v", err)
	}
	if _, err := s.Action(ctx, "missing", model.ActionOptions{}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing lookup: %v", err)
	}
	if _, err := s.Actions(ctx, model.ActionQuery{SessionID: "missing"}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	for _, q := range []model.ActionQuery{{After: -1}, {Limit: -1}, {Limit: 10001}} {
		if _, err := s.Actions(ctx, q); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("invalid query %+v: %v", q, err)
		}
	}
	for _, limit := range []int{-1, 1048577} {
		if _, err := s.Action(ctx, first.ID, model.ActionOptions{IncludeOutput: true, OutputLimit: limit}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("invalid output limit %d: %v", limit, err)
		}
	}
	// Record accepts all valid JSON, not just object-shaped adapter payloads.
	for _, raw := range []string{`42`, `"string"`, `[]`, `null`, `{"input":["literal"]}`} {
		_, err := s.Record(ctx, model.Input{SessionID: "scalar", Harness: "omp", AdapterVersion: "1", Type: "tool_call", Payload: []byte(raw)})
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := actionList(t, ctx, s, model.ActionQuery{SessionID: "scalar"}); len(got) != 5 {
		t.Fatalf("scalar shapes: %+v", got)
	}
}

func TestActionsBoundedEvidenceAndPreview(t *testing.T) {
	ctx, _, s := project(t)
	command := strings.Repeat("界", 170) + "\n\u001b[31m"
	raw, _ := json.Marshal(map[string]any{"type": "tool_execution_start", "toolCallId": "many", "args": map[string]any{"command": command}})
	anchor := actionEvent(t, ctx, s, "omp", "execution", string(raw))
	for range 25 {
		actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_update","toolCallId":"many","partialResult":"update"}`)
		actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_approval_resolved","toolCallId":"many","approved":true}`)
	}
	a, err := s.Action(ctx, anchor.ID, model.ActionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Evidence) > 8 || utf8.RuneCountInString(a.Preview) != 160 || !utf8.ValidString(a.Preview) || strings.ContainsAny(a.Preview, "\n\x1b") {
		t.Fatalf("bounded projection: %+v", a)
	}
	if a.Started == nil {
		t.Fatal("missing actual start")
	}
	if _, err := time.Parse(time.RFC3339Nano, a.Started.ReceivedAt); err != nil {
		t.Fatal(err)
	}
}

func TestActionsExecutionInputPriorityAndNativeMCP(t *testing.T) {
	ctx, _, s := project(t)
	omp := actionEvent(t, ctx, s, "omp", "omp", `{"type":"tool_execution_start","toolCallId":"actual","toolName":"bash","args":{"command":"echo actual"}}`)
	actionEvent(t, ctx, s, "omp", "omp", `{"type":"tool_result","toolCallId":"actual","input":{"command":"fastfetch"},"content":["non-text",42]}`)
	native := actionEvent(t, ctx, s, "codex", "stream", `{"type":"item.started","item":{"id":"item_0","type":"command_execution","command":"echo actual"}}`)
	actionEvent(t, ctx, s, "codex", "stream", `{"type":"item.completed","item":{"id":"item_0","type":"command_execution","command":"fastfetch","aggregated_output":"fastfetch output"}}`)
	if got := actionList(t, ctx, s, model.ActionQuery{Search: "fastfetch"}); len(got) != 0 {
		t.Fatalf("lower-priority input leaked: %+v", got)
	}
	if got := actionList(t, ctx, s, model.ActionQuery{Command: "echo actual"}); len(got) != 2 {
		t.Fatalf("execution input priority: %+v", got)
	}
	for _, id := range []string{omp.ID, native.ID} {
		detail, err := s.Action(ctx, id, model.ActionOptions{IncludeInput: true})
		if err != nil || detail.InputEventID != id {
			t.Fatalf("actual input provenance: %+v, %v", detail, err)
		}
	}
	out, err := s.Action(ctx, omp.ID, model.ActionOptions{IncludeOutput: true})
	if err != nil || out.Output == nil || out.Output.Format != "json" || !json.Valid([]byte(out.Output.Text)) {
		t.Fatalf("mixed content output: %+v, %v", out, err)
	}
	mcp := actionEvent(t, ctx, s, "codex", "mcp", `{"type":"item.started","item":{"id":"mcp_0","type":"mcp_tool_call","tool":"lookup","arguments":{"path":"selected-input.txt"}}}`)
	actionEvent(t, ctx, s, "codex", "mcp", `{"type":"item.completed","item":{"id":"mcp_0","type":"mcp_tool_call","tool":"lookup","arguments":{"path":"selected-input.txt"},"result":{"content":[{"type":"text","text":"output-never-searchable"}],"isError":true}}}`)
	found := actionList(t, ctx, s, model.ActionQuery{Search: "selected-input", ToolName: "lookup"})
	if len(found) != 1 || found[0].ID != mcp.ID || found[0].ToolError == nil || !*found[0].ToolError || found[0].ExitCode != nil {
		t.Fatalf("MCP projection: %+v", found)
	}
	if got := actionList(t, ctx, s, model.ActionQuery{Search: "output-never-searchable"}); len(got) != 0 {
		t.Fatalf("MCP output search leak: %+v", got)
	}
}

func TestActionPreservesRewrittenLargeIntegerArguments(t *testing.T) {
	ctx, _, s := project(t)
	proposal := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"large-id","toolName":"lookup","input":{"record_id":9007199254740992}}`)
	start := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","toolCallId":"large-id","toolName":"lookup","args":{"record_id":9007199254740993}}`)
	detail, err := s.Action(ctx, proposal.ID, model.ActionOptions{IncludeInput: true})
	if err != nil {
		t.Fatal(err)
	}
	if detail.InputEventID != start.ID || detail.RequestedInputEventID != proposal.ID {
		t.Fatalf("rewritten identifier disappeared: %+v", detail)
	}
	if !strings.Contains(string(detail.Input), "9007199254740993") || !strings.Contains(string(detail.RequestedInput), "9007199254740992") {
		t.Fatalf("argument values lost precision: input=%s requested=%s", detail.Input, detail.RequestedInput)
	}
}

func TestActionProgressWithoutStartRemainsSearchableAndIncomplete(t *testing.T) {
	ctx, _, s := project(t)
	progress := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_update","toolCallId":"progress-only","toolName":"bash","args":{"command":"progress-only"},"partialResult":{"content":[{"type":"text","text":"running"}]}}`)
	found := actionList(t, ctx, s, model.ActionQuery{Command: "progress-only"})
	if len(found) != 1 || found[0].ID != progress.ID || found[0].State != "started" || found[0].Started != nil || found[0].Result != nil || found[0].ObservationIntervalNS != nil {
		t.Fatalf("progress mistaken for proposal or invented start: %+v", found)
	}
	detail, err := s.Action(ctx, progress.ID, model.ActionOptions{IncludeOutput: true})
	if err != nil || detail.Output == nil || !detail.Output.Partial || detail.Output.Text != "running" {
		t.Fatalf("partial-only evidence unavailable: %+v, %v", detail, err)
	}
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"progress-only","input":{"command":"progress-only"},"content":[{"type":"text","text":"done"}]}`)
	final, err := s.Action(ctx, progress.ID, model.ActionOptions{IncludeOutput: true})
	if err != nil || final.State != "result_observed" || final.Started != nil || final.ObservationIntervalNS != nil || final.Output == nil || final.Output.Partial || final.Output.Text != "done" {
		t.Fatalf("later result lost identity or invented timing: %+v, %v", final, err)
	}
}

func TestActionsNeverInventStringIdentitiesFromMalformedProducerIDs(t *testing.T) {
	ctx, _, s := project(t)
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":17,"toolName":"bash","input":{"command":"numeric-id"}}`)
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":17,"toolName":"bash","input":{"command":"numeric-id"},"content":[]}`)
	found := actionList(t, ctx, s, model.ActionQuery{Command: "numeric-id"})
	if len(found) != 2 || found[0].ToolCallID != "" || found[1].ToolCallID != "" || found[0].Result != nil || found[1].Started != nil {
		t.Fatalf("malformed IDs falsely correlated: %+v", found)
	}
}

func TestActionsPreserveJSONInputTypes(t *testing.T) {
	for _, value := range []string{`true`, `false`, `null`, `"scalar"`, `9007199254740993`, `[true,false,null]`, `{"enabled":true}`} {
		t.Run(value, func(t *testing.T) {
			ctx, _, s := project(t)
			for _, test := range []struct{ name, harness, raw, prefix, suffix string }{
				{"proposal", "omp", `{"type":"tool_call","toolCallId":"call","input":VALUE}`, "", ""},
				{"start", "omp", `{"type":"tool_execution_start","toolCallId":"call","args":VALUE}`, "", ""},
				{"update", "omp", `{"type":"tool_execution_update","toolCallId":"call","args":VALUE}`, "", ""},
				{"result", "omp", `{"type":"tool_result","toolCallId":"call","input":VALUE}`, "", ""},
				{"envelope", "omp", `{"event":{"type":"tool_execution_start","toolCallId":"call","args":VALUE}}`, "", ""},
				{"hook-proposal", "codex", `{"hook_event_name":"PreToolUse","tool_use_id":"call","tool_input":VALUE}`, "", ""},
				{"hook-result", "codex", `{"hook_event_name":"PostToolUse","tool_use_id":"call","tool_input":VALUE}`, "", ""},
				{"mcp", "codex", `{"type":"item.started","item":{"id":"call","type":"mcp_tool_call","arguments":VALUE}}`, "", ""},
				{"web-action", "codex", `{"type":"item.started","item":{"id":"call","type":"web_search","action":VALUE}}`, "", ""},
				{"web-query", "codex", `{"type":"item.started","item":{"id":"call","type":"web_search","query":VALUE}}`, `{"query":`, "}"},
				{"file-changes", "codex", `{"type":"item.started","item":{"id":"call","type":"file_change","changes":VALUE}}`, `{"changes":`, "}"},
				{"collab-prompt", "codex", `{"type":"item.started","item":{"id":"call","type":"collab_tool_call","prompt":VALUE}}`, `{"prompt":`, "}"},
			} {
				t.Run(test.name, func(t *testing.T) {
					ref := actionEvent(t, ctx, s, test.harness, test.name, strings.ReplaceAll(test.raw, "VALUE", value))
					detail, err := s.Action(ctx, ref.ID, model.ActionOptions{IncludeInput: true})
					if err != nil {
						t.Fatal(err)
					}
					want := test.prefix + value + test.suffix
					if string(detail.Input) != want || detail.InputEventID != ref.ID || detail.RequestedInput != nil {
						t.Fatalf("input type changed: input=%s want=%s detail=%+v", detail.Input, want, detail)
					}
					if value == "true" || value == "false" {
						found := actionList(t, ctx, s, model.ActionQuery{SessionID: test.name, Search: value})
						if len(found) != 1 || found[0].ID != ref.ID {
							t.Fatalf("boolean input not searchable as %s: %+v", value, found)
						}
						numeric := map[string]string{"true": "1", "false": "0"}[value]
						if found := actionList(t, ctx, s, model.ActionQuery{SessionID: test.name, Search: numeric}); len(found) != 0 {
							t.Fatalf("boolean input became a number: %+v", found)
						}
					}
				})
			}
		})
	}
}

func TestActionsBooleanRequestedAndEffectiveInputPrecedence(t *testing.T) {
	for _, test := range []struct{ name, harness, proposal, effective string }{
		{"start", "omp", `{"type":"tool_call","toolCallId":"call","input":REQUESTED}`, `{"type":"tool_execution_start","toolCallId":"call","args":EFFECTIVE}`},
		{"update", "omp", `{"type":"tool_call","toolCallId":"call","input":REQUESTED}`, `{"type":"tool_execution_update","toolCallId":"call","args":EFFECTIVE}`},
		{"result", "omp", `{"type":"tool_call","toolCallId":"call","input":REQUESTED}`, `{"type":"tool_result","toolCallId":"call","input":EFFECTIVE}`},
		{"hook", "codex", `{"hook_event_name":"PreToolUse","tool_use_id":"call","tool_input":REQUESTED}`, `{"hook_event_name":"PostToolUse","tool_use_id":"call","tool_input":EFFECTIVE}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, _, s := project(t)
			for _, pair := range []struct{ requested, effective string }{
				{"true", "false"}, {"false", "true"}, {"true", "1"}, {"false", "0"},
				{"true", "true"}, {"false", "false"}, {"null", "true"}, {"true", "null"},
			} {
				session := pair.requested + "-" + pair.effective
				proposal := actionEvent(t, ctx, s, test.harness, session, strings.ReplaceAll(test.proposal, "REQUESTED", pair.requested))
				effective := actionEvent(t, ctx, s, test.harness, session, strings.ReplaceAll(test.effective, "EFFECTIVE", pair.effective))
				detail, err := s.Action(ctx, proposal.ID, model.ActionOptions{IncludeInput: true})
				if err != nil {
					t.Fatal(err)
				}
				if string(detail.Input) != pair.effective || detail.InputEventID != effective.ID {
					t.Fatalf("%s: effective input type or provenance changed: %+v", session, detail)
				}
				if pair.requested == pair.effective {
					if detail.RequestedInput != nil || detail.RequestedInputEventID != "" {
						t.Fatalf("%s: identical request treated as rewritten: %+v", session, detail)
					}
				} else if string(detail.RequestedInput) != pair.requested || detail.RequestedInputEventID != proposal.ID {
					t.Fatalf("%s: requested input type or provenance changed: %+v", session, detail)
				}
				if pair.effective == "true" || pair.effective == "false" {
					found := actionList(t, ctx, s, model.ActionQuery{SessionID: session, Search: pair.effective})
					if len(found) != 1 || found[0].ID != proposal.ID {
						t.Fatalf("%s: effective boolean not searchable: %+v", session, found)
					}
				}
				if pair.requested != pair.effective && (pair.requested == "true" || pair.requested == "false") {
					if found := actionList(t, ctx, s, model.ActionQuery{SessionID: session, Search: pair.requested}); len(found) != 0 {
						t.Fatalf("%s: requested boolean leaked into effective search: %+v", session, found)
					}
				}
			}
		})
	}
}

func TestActionsPreserveJSONOutputTypes(t *testing.T) {
	for _, value := range []string{`true`, `false`, `null`, `"scalar"`, `9007199254740993`, `[true,false,null]`, `{"enabled":true}`} {
		t.Run(value, func(t *testing.T) {
			ctx, _, s := project(t)
			for _, test := range []struct {
				name, harness, raw string
				partial            bool
			}{
				{"end", "omp", `{"type":"tool_execution_end","toolCallId":"call","result":VALUE}`, false},
				{"result", "omp", `{"type":"tool_result","toolCallId":"call","content":VALUE}`, false},
				{"update", "omp", `{"type":"tool_execution_update","toolCallId":"call","partialResult":VALUE}`, true},
				{"envelope", "omp", `{"event":{"type":"tool_execution_end","toolCallId":"call","result":VALUE}}`, false},
				{"hook", "codex", `{"hook_event_name":"PostToolUse","tool_use_id":"call","tool_response":VALUE}`, false},
				{"aggregated", "codex", `{"type":"item.completed","item":{"id":"call","type":"command_execution","aggregated_output":VALUE}}`, false},
				{"mcp-result", "codex", `{"type":"item.completed","item":{"id":"call","type":"mcp_tool_call","result":VALUE}}`, false},
				{"mcp-results", "codex", `{"type":"item.completed","item":{"id":"call","type":"mcp_tool_call","results":VALUE}}`, false},
				{"mcp-output", "codex", `{"type":"item.completed","item":{"id":"call","type":"mcp_tool_call","output":VALUE}}`, false},
				{"nested-content", "omp", `{"type":"tool_execution_end","toolCallId":"call","result":{"content":VALUE}}`, false},
			} {
				t.Run(test.name, func(t *testing.T) {
					ref := actionEvent(t, ctx, s, test.harness, test.name, strings.ReplaceAll(test.raw, "VALUE", value))
					detail, err := s.Action(ctx, ref.ID, model.ActionOptions{IncludeOutput: true})
					if err != nil {
						t.Fatal(err)
					}
					want, format := value, "json"
					if value == `"scalar"` {
						want, format = "scalar", "text"
					}
					if detail.Output == nil || detail.Output.Text != want || detail.Output.Format != format || detail.Output.EventID != ref.ID || detail.Output.Partial != test.partial || detail.Output.CapturedBytes != len(want) || detail.Output.Truncated {
						t.Fatalf("output type changed: value=%s output=%+v", value, detail.Output)
					}
				})
			}
		})
	}
}

func TestActionsScopedQueriesKeepLifecycleAndEffectiveTool(t *testing.T) {
	ctx, _, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","source_session_id":"source","agent_id":"main","toolCallId":"first","toolName":"requested","input":"requested"}`)
	cursor := actionEvent(t, ctx, s, "omp", "unrelated", `{"type":"tool_call","source_session_id":"source","agent_id":"main","toolCallId":"first","toolName":"actual","input":"unrelated"}`)
	second := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","source_session_id":"source","agent_id":"main","toolCallId":"second","toolName":"requested","input":"requested"}`)
	for _, scope := range []string{`"source_session_id":"other","agent_id":"main"`, `"source_session_id":"source","agent_id":"child"`} {
		actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result",`+scope+`,"toolCallId":"first","toolName":"requested","input":"unrelated"}`)
	}
	var starts []model.Receipt
	for _, call := range []string{"first", "second"} {
		starts = append(starts, actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","source_session_id":"source","agent_id":"main","toolCallId":"`+call+`","toolName":"actual","args":"effective"}`))
		actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","source_session_id":"source","agent_id":"main","toolCallId":"`+call+`","toolName":"requested","input":"lower-priority","content":"done"}`)
	}
	q := model.ActionQuery{SessionID: "execution", AgentID: "main", ToolName: "actual", Search: "effective", Limit: 1}
	page := actionList(t, ctx, s, q)
	if len(page) != 1 || page[0].ID != first.ID || page[0].Started == nil || page[0].Started.ID != starts[0].ID || len(page[0].Evidence) != 3 {
		t.Fatalf("scoped first page lost lifecycle: %+v", page)
	}
	q.After = cursor.Sequence
	page = actionList(t, ctx, s, q)
	if len(page) != 1 || page[0].ID != second.ID || page[0].Started == nil || page[0].Started.ID != starts[1].ID || len(page[0].Evidence) != 3 {
		t.Fatalf("cursor changed a lifecycle anchor or input: %+v", page)
	}
	if got := actionList(t, ctx, s, model.ActionQuery{SessionID: "execution", AgentID: "main", ToolName: "requested", Search: "effective"}); len(got) != 0 {
		t.Fatalf("tool filtering changed effective tool selection: %+v", got)
	}
	detail, err := s.Action(ctx, first.ID, model.ActionOptions{IncludeInput: true, IncludeOutput: true})
	if err != nil || detail.ToolName != "actual" || detail.InputEventID != starts[0].ID || string(detail.Input) != `"effective"` || string(detail.RequestedInput) != `"requested"` || detail.Output == nil || detail.Output.Text != "done" || len(detail.Evidence) != 3 {
		t.Fatalf("scoped lookup changed correlation: %+v, %v", detail, err)
	}
}

func TestActionsScopedNativeTurnsRetainPreCursorMarkers(t *testing.T) {
	ctx, _, s := project(t)
	var anchors, results []model.Receipt
	for _, command := range []string{"first", "second"} {
		actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.started","thread_id":"source","agent_id":"main"}`)
		anchors = append(anchors, actionEvent(t, ctx, s, "codex", "execution", `{"type":"item.started","thread_id":"source","agent_id":"main","item":{"id":"same","type":"command_execution","command":"`+command+`"}}`))
		// Interleaved turn markers belong to other identity partitions.
		actionEvent(t, ctx, s, "codex", "other", `{"type":"turn.started","thread_id":"source","agent_id":"main"}`)
		actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.started","thread_id":"source","agent_id":"child"}`)
		actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.started","thread_id":"other","agent_id":"main"}`)
		results = append(results, actionEvent(t, ctx, s, "codex", "execution", `{"type":"item.completed","thread_id":"source","agent_id":"main","item":{"id":"same","type":"command_execution","command":"`+command+`","aggregated_output":"done"}}`))
	}
	all := actionList(t, ctx, s, model.ActionQuery{SessionID: "execution", AgentID: "main"})
	if len(all) != 2 {
		t.Fatalf("scoped native item reuse merged turns: %+v", all)
	}
	for n, anchor := range anchors {
		if all[n].ID != anchor.ID || all[n].Result == nil || all[n].Result.ID != results[n].ID || len(all[n].Evidence) != 2 {
			t.Fatalf("native partition or turn changed: %+v", all[n])
		}
		detail, err := s.Action(ctx, anchor.ID, model.ActionOptions{IncludeInput: true})
		if err != nil || detail.Result == nil || detail.Result.ID != results[n].ID || detail.InputEventID != anchor.ID || len(detail.Evidence) != 2 {
			t.Fatalf("native lookup changed turn scope: %+v, %v", detail, err)
		}
		if _, err := s.Action(ctx, results[n].ID, model.ActionOptions{}); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("non-anchor result became an action: %v", err)
		}
	}
	page := actionList(t, ctx, s, model.ActionQuery{SessionID: "execution", AgentID: "main", After: anchors[0].Sequence, Limit: 1})
	if len(page) != 1 || page[0].ID != anchors[1].ID || page[0].Result == nil || page[0].Result.ID != results[1].ID {
		t.Fatalf("cursor discarded contributing events or turn markers: %+v", page)
	}
}

func TestActionsThroughBoundsCorrelationInputAndOutput(t *testing.T) {
	ctx, _, s := project(t)
	proposal := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"bounded","toolName":"requested","input":{"command":"requested command"}}`)
	start := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","toolCallId":"bounded","toolName":"actual","args":{"command":"effective command"}}`)
	update := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_update","toolCallId":"bounded","partialResult":{"content":[{"type":"text","text":"partial"}]}}`)
	result := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"bounded","input":{"command":"result input"},"content":[{"type":"text","text":"transformed"}],"isError":false,"details":{"wallTimeMs":12}}`)
	end := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_end","toolCallId":"bounded","result":{"content":[{"type":"text","text":"original"}],"details":{"exitCode":0}}}`)
	later := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"later","input":{"command":"later"}}`)
	for _, test := range []struct {
		name, state, tool, command string
		through                    int64
		input, output              model.Receipt
		text                       string
		partial                    bool
	}{
		{"proposal", "proposed", "requested", "requested command", proposal.Sequence, proposal, model.Receipt{}, "", false},
		{"start", "started", "actual", "effective command", start.Sequence, start, model.Receipt{}, "", false},
		{"update", "started", "actual", "effective command", update.Sequence, start, update, "partial", true},
		{"result", "result_observed", "actual", "effective command", result.Sequence, start, result, "transformed", false},
		{"end", "result_observed", "actual", "effective command", end.Sequence, start, end, "original", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			rows := actionList(t, ctx, s, model.ActionQuery{SessionID: "execution", ThroughSequence: test.through, ToolName: test.tool, Command: test.command, Search: test.command})
			if len(rows) != 1 || rows[0].ID != proposal.ID || rows[0].State != test.state || rows[0].Preview != test.command {
				t.Fatalf("bounded list: %+v", rows)
			}
			detail, err := s.Action(ctx, proposal.ID, model.ActionOptions{ThroughSequence: test.through, IncludeInput: true, IncludeOutput: true})
			if err != nil || detail.State != test.state || detail.ToolName != test.tool || detail.InputEventID != test.input.ID || !strings.Contains(string(detail.Input), test.command) {
				t.Fatalf("bounded detail: %+v, %v", detail, err)
			}
			for _, ref := range detail.Evidence {
				if ref.Sequence > test.through {
					t.Fatalf("later evidence leaked: %+v", detail)
				}
			}
			if test.through < result.Sequence && (detail.Result != nil || detail.ToolError != nil || detail.ExitCode != nil || detail.ReportedDurationMS != nil || detail.ObservationIntervalNS != nil) {
				t.Fatalf("later terminal metadata leaked: %+v", detail)
			}
			if test.through < start.Sequence && (detail.Started != nil || detail.RequestedInput != nil) {
				t.Fatalf("later input rewrite leaked: %+v", detail)
			}
			if test.output.ID == "" {
				if detail.Output != nil {
					t.Fatalf("later output leaked: %+v", detail.Output)
				}
			} else if detail.Output == nil || detail.Output.EventID != test.output.ID || detail.Output.Text != test.text || detail.Output.Partial != test.partial {
				t.Fatalf("wrong bounded output: %+v", detail.Output)
			}
			if _, err := s.Action(ctx, later.ID, model.ActionOptions{ThroughSequence: test.through}); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("post-bound anchor lookup: %v", err)
			}
			if got := actionList(t, ctx, s, model.ActionQuery{ThroughSequence: test.through, After: later.Sequence}); len(got) != 0 {
				t.Fatalf("after beyond boundary: %+v", got)
			}
		})
	}
	unbounded := actionList(t, ctx, s, model.ActionQuery{})
	beyond := actionList(t, ctx, s, model.ActionQuery{ThroughSequence: later.Sequence + 100})
	if len(unbounded) != 2 || len(beyond) != 2 || beyond[0].Result == nil || beyond[0].Result.ID != result.ID {
		t.Fatalf("zero/future boundary changed current projection: unbounded=%+v beyond=%+v", unbounded, beyond)
	}
	if _, err := s.Actions(ctx, model.ActionQuery{ThroughSequence: -1}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("negative list boundary: %v", err)
	}
	if _, err := s.Action(ctx, proposal.ID, model.ActionOptions{ThroughSequence: -1}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("negative detail boundary: %v", err)
	}
}

func TestActionsThroughBoundsCodexRewritesAndTurnCorrelation(t *testing.T) {
	for _, test := range []struct {
		name, anchor, result, state string
	}{
		{"hook", `{"hook_event_name":"PreToolUse","tool_use_id":"call","tool_name":"Bash","tool_input":{"command":"requested"}}`, `{"hook_event_name":"PostToolUse","tool_use_id":"call","tool_name":"Bash","tool_input":{"command":"rewritten"},"tool_response":{"stdout":"done"}}`, "proposed"},
		{"stream", `{"type":"item.started","item":{"id":"call","type":"command_execution","command":"requested"}}`, `{"type":"item.completed","item":{"id":"call","type":"command_execution","command":"rewritten","aggregated_output":"done","exit_code":0}}`, "started"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, _, s := project(t)
			actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.started"}`)
			anchor := actionEvent(t, ctx, s, "codex", "execution", test.anchor)
			actionEvent(t, ctx, s, "codex", "execution", test.result)
			actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.started"}`)
			actionEvent(t, ctx, s, "codex", "execution", test.anchor)
			rows := actionList(t, ctx, s, model.ActionQuery{ThroughSequence: anchor.Sequence, Command: "requested"})
			if len(rows) != 1 || rows[0].ID != anchor.ID || rows[0].State != test.state || rows[0].Result != nil || len(rows[0].Evidence) != 1 {
				t.Fatalf("bounded Codex list: %+v", rows)
			}
			detail, err := s.Action(ctx, anchor.ID, model.ActionOptions{ThroughSequence: anchor.Sequence, IncludeInput: true, IncludeOutput: true})
			if err != nil || detail.InputEventID != anchor.ID || detail.RequestedInput != nil || detail.Output != nil || detail.ExitCode != nil || detail.Result != nil {
				t.Fatalf("bounded Codex detail: %+v, %v", detail, err)
			}
		})
	}
}
