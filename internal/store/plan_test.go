package store

import (
	"strings"
	"testing"
)

// The write path runs these for every recorded event. A plan that scans the
// table or ORs whole-harness index ranges makes recording slow down as the
// project grows; nothing else would notice, so the plans are pinned here.
func TestWritePathQueryPlans(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	plan := func(q string) string {
		args := make([]any, strings.Count(q, "?"))
		for i := range args {
			args[i] = "x"
		}
		rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, "\n")
	}
	identity := plan(sourceIdentitySQL)
	if !strings.Contains(identity, "events_source_identity (session_id=? AND harness=? AND source_session_id=? AND agent_id=? AND type=? AND source_event_id=?)") {
		t.Fatalf("source identity lookup does not use the unique index:\n%s", identity)
	}
	for name, q := range map[string]string{"source identity": sourceIdentitySQL, "observe": observeSQL} {
		p := plan(q)
		if strings.Contains(p, "SCAN events") || strings.Contains(p, "MULTI-INDEX OR") {
			t.Fatalf("%s plan scans events:\n%s", name, p)
		}
	}
}

// A partial index on a column the write path compares to a parameter makes
// SQLite re-prepare that statement on every execution (whether the index
// applies depends on the bound value). Only the source identity index may be
// partial: its predicate is repeated literally by sourceIdentitySQL.
func TestEventsHaveNoParameterSensitivePartialIndexes(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.db.QueryContext(ctx, "SELECT name, sql FROM sqlite_master WHERE type = 'index' AND tbl_name = 'events' AND sql LIKE '% WHERE %'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, sql string
		if err := rows.Scan(&name, &sql); err != nil {
			t.Fatal(err)
		}
		if name != "events_source_identity" {
			t.Fatalf("partial index on events: %s", sql)
		}
	}
}
