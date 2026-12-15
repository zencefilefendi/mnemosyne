package store_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/report"
)

func reportObservation(s report.Snapshot, kind string) *report.Observation {
	for i := range s.Observations {
		if s.Observations[i].Kind == kind {
			return &s.Observations[i]
		}
	}
	return nil
}

func reportEntry(s report.Snapshot, id string) *report.Entry {
	for i := range s.Entries {
		if s.Entries[i].ID == id {
			return &s.Entries[i]
		}
	}
	return nil
}

func TestSessionReportBoundedInterleavedActionsAndStageLocalMetadata(t *testing.T) {
	ctx, _, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","source_session_id":"source","agent_id":"a","toolCallId":"same","toolName":"bash","input":{"command":"original"}}`)
	start := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","source_session_id":"source","agent_id":"a","toolCallId":"same","toolName":"bash","args":{"command":"rewritten"}}`)
	other := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","source_session_id":"source","agent_id":"b","parent_agent_id":"a","toolCallId":"same","toolName":"read","args":{"path":"private"}}`)
	duplicate := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_start","source_session_id":"source","agent_id":"a","toolCallId":"same","toolName":"bash","args":{"command":"again"}}`)
	end := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_end","source_session_id":"source","agent_id":"a","toolCallId":"same","toolName":"bash","isError":true,"result":{"content":"private output","exit_code":7}}`)
	bounded, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution", ThroughSequence: duplicate.Sequence})
	if err != nil {
		t.Fatal(err)
	}
	if bounded.ThroughSequence != duplicate.Sequence || bounded.Actions.Total != 2 || bounded.Actions.Started != 2 || bounded.Actions.Unresolved != 2 || bounded.Actions.ExplicitErrors != 0 || bounded.Actions.ResultObserved != 0 {
		t.Fatalf("bounded counts: %+v", bounded)
	}
	if reportEntry(bounded, end.ID) != nil || len(bounded.Entries) != 4 {
		t.Fatalf("late result included: %+v", bounded.Entries)
	}
	for _, e := range bounded.Entries {
		if e.Preview != "" || e.ToolError != nil || e.ExitCode != nil {
			t.Fatalf("private/future metadata: %+v", e)
		}
	}
	current, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution", IncludePreviews: true})
	if err != nil {
		t.Fatal(err)
	}
	if current.Actions.Total != 2 || current.Actions.ResultObserved != 1 || current.Actions.ExplicitErrors != 1 || current.Actions.Unresolved != 1 || len(current.Entries) != 5 {
		t.Fatalf("current counts: %+v", current)
	}
	if reportEntry(current, first.ID).Preview != "original" || reportEntry(current, start.ID).Preview != "rewritten" || reportEntry(current, duplicate.ID).Preview != "again" {
		t.Fatalf("stage input copied backward: %+v", current.Entries)
	}
	if reportEntry(current, start.ID).ToolError != nil || reportEntry(current, first.ID).ExitCode != nil {
		t.Fatal("terminal result copied backward")
	}
	if reportEntry(current, end.ID).ActionID != first.ID || reportEntry(current, other.ID).ActionID != other.ID {
		t.Fatal("interleaved agents conflated")
	}
	if len(current.Agents) != 2 || current.Agents[0].ID != "a" || current.Agents[1].ID != "b" || !current.Agents[1].ParentObserved || current.Agents[1].Total != 1 {
		t.Fatalf("agents: %+v", current.Agents)
	}
	if f := reportObservation(current, "explicit_tool_error"); f == nil || f.Count != 1 || len(f.Evidence) != 1 || f.Evidence[0].ID != end.ID {
		t.Fatalf("error evidence: %+v", f)
	}
}

func TestSessionReportActionUnknownOutcomesAndDeniedProposal(t *testing.T) {
	ctx, _, s := project(t)
	proposal := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"denied","toolName":"bash","input":{"command":"never"}}`)
	denied := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_approval_resolved","toolCallId":"denied","toolName":"bash","approved":false}`)
	result := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"result-only","toolName":"read","content":"not proof of success"}`)
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_execution_update","toolCallId":"update-only","toolName":"bash","partialResult":"private"}`)
	out, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Actions.Total != 3 || out.Actions.Proposed != 1 || out.Actions.Denied != 1 || out.Actions.Started != 1 || out.Actions.ResultObserved != 1 || out.Actions.ExplicitErrors != 0 || out.Actions.Unresolved != 1 {
		t.Fatalf("outcomes: %+v", out.Actions)
	}
	if reportEntry(out, denied.ID).Kind != "action.denied" || reportEntry(out, denied.ID).ActionID != proposal.ID {
		t.Fatal("denial not linked")
	}
	if reportEntry(out, result.ID).ToolError != nil || reportEntry(out, result.ID).ExitCode != nil {
		t.Fatal("unknown outcome invented")
	}
	if out.Execution.StartedAt != "" || out.Execution.EndedAt != "" || out.Execution.ExitCode != nil {
		t.Fatalf("session registration was mistaken for process evidence: %+v", out.Execution)
	}
	if f := reportObservation(out, "action_start_missing"); f == nil || f.Count != 1 || f.Evidence[0].ID != result.ID {
		t.Fatalf("missing start: %+v", f)
	}
}

func TestSessionReportUsesSameReconciledUsageAndGlobalWatermark(t *testing.T) {
	ctx, _, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "execution", `{"type":"message_end","source_session_id":"source","message":{"role":"assistant","provider":"openai","model":"gpt-5","upstreamModel":"gpt-5","serviceTier":"standard","responseId":"response","usage":{"input":10,"output":2,"cacheRead":0,"cacheWrite":0}}}`)
	boundary := actionEvent(t, ctx, s, "omp", "other", `{"type":"agent_start"}`)
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"message_end","source_session_id":"source","message":{"role":"assistant","provider":"openai","model":"gpt-5","upstreamModel":"gpt-5","serviceTier":"standard","responseId":"response","usage":{"input":99,"output":2,"cacheRead":0,"cacheWrite":0}}}`)
	for _, through := range []int64{boundary.Sequence, 0} {
		out, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution", ThroughSequence: through, IncludeUsage: true})
		if err != nil {
			t.Fatal(err)
		}
		usage, err := s.CostSnapshot(ctx, cost.Selection{SessionIDs: []string{"execution"}, ThroughSequence: through})
		if err != nil {
			t.Fatal(err)
		}
		if out.ThroughSequence != usage.ThroughSequence || !reflect.DeepEqual(out.UsageRecords, usage.Records) {
			t.Fatalf("different accounting snapshots: %+v / %+v", out.UsageRecords, usage.Records)
		}
		if through != 0 && (out.ThroughSequence != boundary.Sequence || out.Execution.EventCount != 1 || out.LastObserved.ID != first.ID || len(out.UsageRecords) != 1 || out.UsageRecords[0].State == "conflict") {
			t.Fatalf("late reconciliation leaked: %+v", out)
		}
		if through == 0 && out.UsageRecords[0].State != "conflict" {
			t.Fatalf("expected current conflict: %+v", out.UsageRecords)
		}
		withoutUsage, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution", ThroughSequence: through})
		if err != nil {
			t.Fatal(err)
		}
		if len(withoutUsage.UsageRecords) != 0 || withoutUsage.ThroughSequence != out.ThroughSequence {
			t.Fatalf("usage was not opt-in: %+v", withoutUsage)
		}
	}
}

func TestSessionReportHistoricalCaptureEndAndMutableEndOmission(t *testing.T) {
	ctx, _, s := project(t)
	started := actionEvent(t, ctx, s, "omp", "execution", `{"type":"capture.started","argv":["private"]}`)
	harnessEnd := actionEvent(t, ctx, s, "omp", "execution", `{"type":"agent_end","messages":["private"]}`)
	code := 42
	if err := s.EndSession(ctx, "execution", &code); err != nil {
		t.Fatal(err)
	}
	manual, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution"})
	if err != nil {
		t.Fatal(err)
	}
	if manual.Execution.EndedAt != "" || manual.Execution.ExitCode != nil || reportObservation(manual, "capture_end_missing") == nil {
		t.Fatalf("mutable/harness end leaked: %+v", manual)
	}
	ended := actionEvent(t, ctx, s, "omp", "execution", `{"type":"capture.ended","exit_code":7,"capture_error":true,"error":"private diagnostic"}`)
	bounded, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution", ThroughSequence: harnessEnd.Sequence})
	if err != nil {
		t.Fatal(err)
	}
	if bounded.Execution.EndedAt != "" || bounded.Execution.ExitCode != nil || reportObservation(bounded, "capture_failure") != nil {
		t.Fatalf("historical end leaked: %+v", bounded)
	}
	current, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution"})
	if err != nil {
		t.Fatal(err)
	}
	if current.Execution.StartedAt != reportEntry(current, started.ID).ReceivedAt || current.Execution.EndedAt != reportEntry(current, ended.ID).ReceivedAt || current.Execution.ExitCode == nil || *current.Execution.ExitCode != 7 || reportObservation(current, "capture_end_missing") != nil || reportObservation(current, "capture_failure").Count != 1 {
		t.Fatalf("capture evidence: %+v", current)
	}
}

func TestSessionReportEmptySessionValidationAndArrays(t *testing.T) {
	ctx, _, s := project(t)
	if err := s.StartSession(ctx, model.Session{ID: "empty", Harness: "omp", AdapterVersion: "1"}); err != nil {
		t.Fatal(err)
	}
	out, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "empty"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Execution.EventCount != 0 || out.FirstObserved != nil || out.LastObserved != nil || out.ThroughSequence != 0 || out.Execution.EndedAt != "" {
		t.Fatalf("empty: %+v", out)
	}
	if out.Entries == nil || out.UsageRecords == nil || out.Tools == nil || out.Agents == nil || out.Observations == nil || out.Unsupported == nil {
		t.Fatal("null arrays")
	}
	for _, q := range []report.Query{{}, {SessionID: "empty", ThroughSequence: -1}} {
		if _, err := s.SessionReport(ctx, q); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("invalid query: %v", err)
		}
	}
	if _, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "missing"}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

func TestSessionReportPrivateMalformedMetadataAndKnownContentOmission(t *testing.T) {
	ctx, _, s := project(t)
	for _, raw := range []string{
		`{"type":"tool_call","toolCallId":"call","toolName":"bash","input":{"command":"PRIVATE_SENTINEL"},"context":"PRIVATE_SENTINEL"}`,
		`{"type":"tool_execution_start","toolCallId":"call","toolName":"bash","args":"PRIVATE_SENTINEL","isError":{"private":"PRIVATE_SENTINEL"},"exit_code":"PRIVATE_SENTINEL"}`,
		`{"type":"tool_result","toolCallId":"call","toolName":"bash","input":["PRIVATE_SENTINEL"],"content":"PRIVATE_SENTINEL","details":{"exitCode":{"secret":"PRIVATE_SENTINEL"}},"isError":"PRIVATE_SENTINEL"}`,
		`{"type":"message_end","message":{"role":"user","content":"PRIVATE_SENTINEL","usage":{"private":"PRIVATE_SENTINEL"}}}`,
		`{"type":"context","messages":["PRIVATE_SENTINEL"]}`,
		`{"type":"before_provider_request","request":{"headers":{"Authorization":"PRIVATE_SENTINEL"},"messages":["PRIVATE_SENTINEL"]},"model":{"private":"PRIVATE_SENTINEL"}}`,
		`{"type":"future.event","private":"PRIVATE_SENTINEL"}`,
	} {
		actionEvent(t, ctx, s, "omp", "execution", raw)
	}
	out, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution", IncludeUsage: true})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(struct {
		Snapshot report.Snapshot
		Entries  []report.Entry
		Usage    []cost.Record
	}{out, out.Entries, out.UsageRecords})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "PRIVATE_SENTINEL") {
		t.Fatalf("private value escaped: %s", encoded)
	}
	if len(out.Unsupported) != 1 || out.Unsupported[0].Type != "future.event" || out.Unsupported[0].Count != 1 {
		t.Fatalf("content mislabeled unsupported: %+v", out.Unsupported)
	}
	if len(out.Agents) != 1 || out.Agents[0].ID != "" {
		t.Fatalf("missing agent guessed: %+v", out.Agents)
	}
}

func TestSessionReportScopedParentsConflictsAndDeterministicObservations(t *testing.T) {
	ctx, _, s := project(t)
	for _, raw := range []string{
		`{"type":"agent_start","source_session_id":"one","agent_id":"parent"}`,
		`{"type":"agent_start","source_session_id":"two","agent_id":"child","parent_agent_id":"parent"}`,
		`{"type":"agent_start","source_session_id":"one","agent_id":"child","parent_agent_id":"parent"}`,
		`{"type":"turn_start","source_session_id":"one","agent_id":"child","parent_agent_id":"missing"}`,
	} {
		actionEvent(t, ctx, s, "omp", "execution", raw)
	}
	for i := range 8 {
		actionEvent(t, ctx, s, "omp", "execution", fmt.Sprintf(`{"type":"auto_retry_start","agent_id":"%d","error":"private"}`, i))
		actionEvent(t, ctx, s, "omp", "execution", fmt.Sprintf(`{"type":"tool_execution_end","agent_id":"%d","toolCallId":"call","toolName":"bash","isError":true}`, i))
	}
	out, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution"})
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"retry.started", "explicit_tool_error", "action_start_missing"} {
		f := reportObservation(out, kind)
		if f == nil || f.Count != 8 || len(f.Evidence) != 5 {
			t.Fatalf("bounded observation %s: %+v", kind, f)
		}
	}
	if reportObservation(out, "agent_parent_conflict").Count != 1 || reportObservation(out, "agent_parent_missing").Count != 2 {
		t.Fatalf("parents: %+v", out.Observations)
	}
	for _, a := range out.Agents {
		if a.ID == "child" && a.SourceSessionID == "one" && (!reflect.DeepEqual(a.ParentIDs, []string{"missing", "parent"}) || a.ParentObserved) {
			t.Fatalf("parent conflict: %+v", a)
		}
	}
	for range 3 {
		again, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution"})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(out, again) {
			t.Fatal("nondeterministic snapshot")
		}
	}
}

func TestSessionReportCodexLifecycleAndTurnGeneration(t *testing.T) {
	ctx, _, s := project(t)
	for _, raw := range []string{
		`{"hook_event_name":"SessionStart","session_id":"source","prompt":"private"}`,
		`{"type":"turn.started","thread_id":"source","agent_id":"a"}`,
		`{"type":"item.started","thread_id":"source","agent_id":"a","item":{"id":"same","type":"command_execution","command":"first"}}`,
		`{"type":"item.completed","thread_id":"source","agent_id":"a","item":{"id":"same","type":"command_execution","aggregated_output":"private","exit_code":0}}`,
		`{"type":"turn.started","thread_id":"source","agent_id":"a"}`,
		`{"type":"item.started","thread_id":"source","agent_id":"a","item":{"id":"same","type":"command_execution","command":"second"}}`,
		`{"type":"item.completed","thread_id":"source","agent_id":"a","item":{"id":"message","type":"agent_message","text":"private"}}`,
		`{"hook_event_name":"PreCompact","session_id":"source"}`,
		`{"hook_event_name":"PostCompact","session_id":"source"}`,
		`{"hook_event_name":"Interrupt","session_id":"source","error":"private"}`,
		`{"hook_event_name":"SessionEnd","session_id":"source"}`,
	} {
		actionEvent(t, ctx, s, "codex", "execution", raw)
	}
	out, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution"})
	if err != nil {
		t.Fatal(err)
	}
	if out.Actions.Total != 2 || out.Actions.ResultObserved != 1 || out.Actions.Unresolved != 1 || len(out.Unsupported) != 0 || out.Execution.EndedAt != "" {
		t.Fatalf("codex semantics: %+v", out)
	}
	if reportObservation(out, "compaction.before") == nil || reportObservation(out, "compaction.ended") == nil || reportObservation(out, "interruption") == nil {
		t.Fatalf("codex observations: %+v", out.Observations)
	}
	for _, e := range out.Entries {
		if e.Type == "item.completed" && e.ActionID == "" {
			t.Fatalf("content event retained: %+v", e)
		}
	}
}

func TestSessionReportOMPInterruptionAndCaptureFailureWithoutStart(t *testing.T) {
	ctx, _, s := project(t)
	interrupted := actionEvent(t, ctx, s, "omp", "execution", `{"type":"message_end","message":{"role":"assistant","stopReason":"aborted","content":"private"}}`)
	failed := actionEvent(t, ctx, s, "omp", "execution", `{"type":"capture.failed","stage":"launch","error":"private failure"}`)
	out, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "execution"})
	if err != nil {
		t.Fatal(err)
	}
	if reportEntry(out, interrupted.ID).Kind != "interruption" || reportObservation(out, "interruption").Count != 1 {
		t.Fatalf("OMP interruption: %+v", out)
	}
	if out.Execution.EndedAt != reportEntry(out, failed.ID).ReceivedAt || out.Execution.ExitCode != nil || reportObservation(out, "capture_failure").Count != 1 || reportObservation(out, "capture_start_missing").Evidence[0].ID != failed.ID {
		t.Fatalf("failure evidence: %+v", out)
	}
	if len(out.Unsupported) != 0 {
		t.Fatalf("known events: %+v", out.Unsupported)
	}
}

// Aggregates are identical whether or not the per-event timeline is built.
func TestSessionReportWithoutEntriesKeepsAggregates(t *testing.T) {
	ctx, _, s := project(t)
	for _, raw := range []string{
		`{"type":"tool_call","toolCallId":"a","toolName":"bash","input":{"command":"false"}}`,
		`{"type":"tool_execution_end","toolCallId":"a","toolName":"bash","result":{"details":{"exitCode":1}},"isError":true}`,
		`{"type":"auto_retry_start"}`,
	} {
		actionEvent(t, ctx, s, "omp", "exec", raw)
	}
	full, err := s.SessionReport(ctx, report.Query{SessionID: "exec", IncludeEntries: true})
	if err != nil {
		t.Fatal(err)
	}
	lean, err := s.SessionReport(ctx, report.Query{SessionID: "exec"})
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Entries) == 0 || len(lean.Entries) != 0 {
		t.Fatalf("entries: full=%d lean=%d", len(full.Entries), len(lean.Entries))
	}
	full.Entries, lean.Entries = nil, nil
	if !reflect.DeepEqual(full, lean) {
		t.Fatalf("aggregates differ:\nfull=%+v\nlean=%+v", full, lean)
	}
}
