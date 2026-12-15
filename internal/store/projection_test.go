package store_test

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/report"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

func TestRawOnlyEventsRemainReadableWithoutPoisoningReports(t *testing.T) {
	ctx, root, s := project(t)
	in := model.Input{SessionID: "mixed", Harness: "omp", AdapterVersion: "1", Type: "tool_execution_start", ToolName: "shell"}
	payloads := []string{
		`{"args":{"command":"one"},"args":{"command":"two"}}`,
		`{"args":{"command":"one","\u0063ommand":"two"}}`,
		`{"args":` + strings.Repeat("[", 1050) + `0` + strings.Repeat("]", 1050) + `}`,
		`{"args":{"command":"ok","items":[{"id":1},{"id":2}]}}`,
	}
	for i, raw := range payloads {
		in.ToolCallID, in.Payload = fmt.Sprint(i), []byte(raw)
		if _, err := s.Record(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	// No write-time marker, migration, or per-process cache is needed.
	reader, err := store.Open(ctx, root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	issues, err := reader.ProjectionIssues(ctx)
	if err != nil || issues["duplicate_json_key"] != 2 || issues["unsupported_json"] != 1 {
		t.Fatalf("issues: %v %v", issues, err)
	}
	events, err := reader.Events(ctx, "", 0, 0, 10)
	if err != nil || len(events) != len(payloads) {
		t.Fatalf("events: %d %v", len(events), err)
	}
	for i, e := range events {
		if !bytes.Equal(e.Payload, []byte(payloads[i])) || (e.ProjectionIssue == "") != (i == 3) {
			t.Fatalf("raw event %d: %q", i, e.ProjectionIssue)
		}
	}
	actions, err := reader.Actions(ctx, model.ActionQuery{Limit: 1})
	if err != nil || len(actions) != 1 || actions[0].ID != events[3].ID {
		t.Fatalf("actions: %+v %v", actions, err)
	}
	if _, err := reader.Action(ctx, events[0].ID, model.ActionOptions{IncludeInput: true}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("ambiguous action returned: %v", err)
	}
	detail, err := reader.Action(ctx, events[3].ID, model.ActionOptions{IncludeInput: true})
	if err != nil || detail.Preview != "ok" {
		t.Fatalf("detail: %+v %v", detail, err)
	}
	for _, usage := range []bool{false, true} {
		r, err := reader.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: in.SessionID, IncludeUsage: usage})
		if err != nil || len(r.Unsupported) != 1 || r.Unsupported[0].Count != 3 || r.Unsupported[0].Type != "unprojectable_payload" {
			t.Fatalf("report: %+v %v", r.Unsupported, err)
		}
	}
	snap, err := reader.CostSnapshot(ctx, cost.Selection{})
	if err != nil || len(snap.Records) != 3 {
		t.Fatalf("cost: %+v %v", snap, err)
	}
	group := cost.BuildReport(cost.ReportOptions{}, cost.Catalog{}, snap.Records).Summary
	if group.Coverage.RawOnly != 3 || group.Coverage.RequestObservations != 0 || group.Coverage.Responses != 0 || len(group.Calculated) != 0 {
		t.Fatalf("raw events counted as requests: %+v", group)
	}
}

func TestStandaloneHookRollback(t *testing.T) {
	ctx, _, s := project(t)
	p, err := s.Project(ctx)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", p.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	in := model.Input{Harness: "codex", SourceSessionID: "conversation", AdapterVersion: "1", Type: "SessionStart", Payload: []byte(`{}`)}
	rotate := store.SourceLifecycle{Rotate: true}
	for _, existing := range []bool{false, true} {
		if existing {
			if _, err := s.RecordSource(ctx, in, rotate); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.Exec(`CREATE TRIGGER fail BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT,'test event failure'); END`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.RecordSource(ctx, in, rotate); err == nil || !strings.Contains(err.Error(), "test event failure") {
			t.Fatalf("expected injected failure: %v", err)
		}
		if _, err := db.Exec(`DROP TRIGGER fail`); err != nil {
			t.Fatal(err)
		}
		var sessions, mappings, events int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM sessions),(SELECT count(*) FROM source_sessions),(SELECT count(*) FROM events)`).Scan(&sessions, &mappings, &events); err != nil {
			t.Fatal(err)
		}
		want := 0
		if existing {
			want = 1
		}
		if sessions != want || mappings != want || events != want {
			t.Fatalf("partial rotation: %d %d %d", sessions, mappings, events)
		}
	}
	in.Type = "SessionEnd"
	if _, err := db.Exec(`CREATE TRIGGER fail BEFORE UPDATE OF ended_at ON sessions BEGIN SELECT RAISE(ABORT,'test end failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordSource(ctx, in, store.SourceLifecycle{End: true}); err == nil || !strings.Contains(err.Error(), "test end failure") {
		t.Fatalf("expected end failure: %v", err)
	}
	rows, err := s.Sessions(ctx, 0, "")
	if err != nil || len(rows) != 1 || rows[0].EventCount != 1 || rows[0].EndedAt != "" {
		t.Fatalf("partial end: %+v %v", rows, err)
	}
}
