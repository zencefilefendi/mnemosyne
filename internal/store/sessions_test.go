package store_test

import (
	"errors"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func TestSessionsCursorPreservesTiesAndIgnoresNewerInsertions(t *testing.T) {
	ctx, _, s := project(t)
	start := func(id, timestamp string) {
		t.Helper()
		if err := s.StartSession(ctx, model.Session{ID: id, Harness: "custom", AdapterVersion: "1", StartedAt: timestamp}); err != nil {
			t.Fatal(err)
		}
	}
	start("a", "2026-11-16T12:00:00Z")
	start("b", "2026-11-16T12:00:00Z")
	start("c", "2026-11-16T12:01:00Z")
	first, err := s.Sessions(ctx, 2, "")
	if err != nil || len(first) != 2 || first[0].ID != "c" || first[1].ID != "b" {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	start("new", "2026-11-16T12:02:00Z")
	next, err := s.Sessions(ctx, 2, first[1].ID)
	if err != nil || len(next) != 1 || next[0].ID != "a" {
		t.Fatalf("continuation skipped a tied session or repeated newer sessions: %+v, %v", next, err)
	}
	empty, err := s.Sessions(ctx, 2, next[0].ID)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("end of history: %+v, %v", empty, err)
	}
	if _, err := s.Sessions(ctx, 2, "missing"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing cursor: %v", err)
	}
}
