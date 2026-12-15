package store_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func TestEventsThroughBoundsPaginationAndSession(t *testing.T) {
	ctx, _, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"first"}`)
	actionEvent(t, ctx, s, "omp", "other", `{"type":"tool_call","toolCallId":"other"}`)
	last := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_result","toolCallId":"first","content":[]}`)
	later := actionEvent(t, ctx, s, "omp", "execution", `{"type":"tool_call","toolCallId":"later"}`)
	for _, session := range []string{"", "execution"} {
		var ids []string
		var after int64
		for {
			page, err := s.Events(ctx, session, after, last.Sequence, 1)
			if err != nil {
				t.Fatal(err)
			}
			if len(page) == 0 {
				break
			}
			if len(page) != 1 || page[0].Sequence <= after || page[0].Sequence > last.Sequence {
				t.Fatalf("page crossed cursor or boundary: %+v", page)
			}
			ids = append(ids, page[0].ID)
			after = page[0].Sequence
		}
		want := 3
		if session != "" {
			want = 2
		}
		if len(ids) != want || ids[0] != first.ID || ids[len(ids)-1] != last.ID {
			t.Fatalf("session %q pagination: %+v", session, ids)
		}
		page, err := s.Events(ctx, session, later.Sequence, last.Sequence, 1)
		if err != nil || page == nil || len(page) != 0 {
			t.Fatalf("after beyond boundary: %+v, %v", page, err)
		}
	}
	for _, through := range []int64{0, later.Sequence + 100} {
		rows, err := s.Events(ctx, "execution", 0, through, 0)
		if err != nil || len(rows) != 3 || rows[2].ID != later.ID {
			t.Fatalf("unbounded/future boundary %d: %+v, %v", through, rows, err)
		}
	}
	if _, err := s.Events(ctx, "", 0, -1, 0); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("negative boundary: %v", err)
	}
}

func TestSourceEventDuplicateRequiresUnchangedEnvelopeEvidence(t *testing.T) {
	ctx, _, s := project(t)
	in := model.Input{
		SessionID: "execution", Harness: "custom", SourceSessionID: "conversation",
		HarnessVersion: "2.3", AdapterVersion: "1", Type: "tool.call",
		SourceEventID: "source-event", SourceTimestamp: "2026-11-16T12:34:56.123456789Z",
		AgentID: "agent", ParentAgentID: "parent", TurnID: "turn",
		ToolCallID: "call", ToolName: "shell", WorkingDirectory: "/original",
		Payload: []byte(`{"command":"pwd"}`),
	}
	first, err := s.Record(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	original, err := s.Events(ctx, in.SessionID, 0, 0, 0)
	if err != nil || len(original) != 1 {
		t.Fatalf("original evidence: %+v, %v", original, err)
	}
	cases := []struct {
		name   string
		change func(*model.Input)
	}{
		{"harness version", func(v *model.Input) { v.HarnessVersion = "2.4" }},
		{"adapter version", func(v *model.Input) { v.AdapterVersion = "2" }},
		{"source timestamp", func(v *model.Input) { v.SourceTimestamp = "2026-11-16T12:34:56.123456789+00:00" }},
		{"parent agent", func(v *model.Input) { v.ParentAgentID = "other-parent" }},
		{"turn", func(v *model.Input) { v.TurnID = "other-turn" }},
		{"tool call", func(v *model.Input) { v.ToolCallID = "other-call" }},
		{"tool name", func(v *model.Input) { v.ToolName = "other-tool" }},
		{"working directory", func(v *model.Input) { v.WorkingDirectory = "/other" }},
		{"removed parent", func(v *model.Input) { v.ParentAgentID = "" }},
		{"payload bytes", func(v *model.Input) { v.Payload = []byte(`{ "command": "pwd" }`) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			changed := in
			tc.change(&changed)
			if receipt, err := s.Record(ctx, changed); !errors.Is(err, model.ErrConflict) {
				t.Fatalf("changed evidence accepted: %+v, %v", receipt, err)
			}
			duplicate, err := s.Record(ctx, in)
			if err != nil || !duplicate.Duplicate || duplicate.ID != first.ID || duplicate.Sequence != first.Sequence {
				t.Fatalf("unchanged duplicate: %+v, %v", duplicate, err)
			}
			current, err := s.Events(ctx, in.SessionID, 0, 0, 0)
			if err != nil || !reflect.DeepEqual(current, original) {
				t.Fatalf("stored evidence changed: %+v, %v", current, err)
			}
		})
	}
}
