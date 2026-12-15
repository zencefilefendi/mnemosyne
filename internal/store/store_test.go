package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

func project(t testing.TB) (context.Context, string, *store.Store) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	if _, err := store.Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return ctx, root, s
}

func input(session string) model.Input {
	return model.Input{
		SessionID: session, Harness: "test", AdapterVersion: "1",
		Type: "unknown.future.event", Payload: []byte(" {\n  \"message\" : \"exact bytes\"\n } \n"),
	}
}

func TestDurabilityAcrossReopen(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p, err := store.Init(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := store.Init(ctx, root)
	if err != nil || p.ID != p2.ID {
		t.Fatalf("idempotent init: %+v, %v", p2, err)
	}
	s, err := store.Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	in := input("execution")
	in.SourceTimestamp = "2026-11-16T12:34:56.123456789Z"
	receipt, err := s.Record(ctx, in)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	code := 7
	if err := s.EndSession(ctx, in.SessionID, &code); err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(ctx, root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Check(ctx); err != nil {
		t.Fatal(err)
	}
	events, err := s.Events(ctx, "", 0, 0, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("events: %+v, %v", events, err)
	}
	if events[0].ID != receipt.ID || events[0].Sequence != receipt.Sequence || !bytes.Equal(events[0].Payload, in.Payload) || events[0].SourceTimestamp != in.SourceTimestamp {
		t.Fatalf("event did not survive exactly: %+v", events[0])
	}
	session, err := s.Session(ctx, in.SessionID)
	if err != nil || session.EventCount != 1 || session.EndedAt == "" || session.ExitCode == nil || *session.ExitCode != code {
		t.Fatalf("session: %+v, %v", session, err)
	}
	for _, path := range []string{filepath.Join(root, ".mnemo"), p.Database} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0077 != 0 {
			t.Fatalf("not private: %s mode %o", path, info.Mode().Perm())
		}
	}
}

func TestDedupDoesNotEraseIdenticalActions(t *testing.T) {
	ctx, _, s := project(t)
	in := input("execution")
	first, err := s.Record(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Record(ctx, in)
	if err != nil || second.Duplicate || second.Sequence <= first.Sequence {
		t.Fatalf("repeated action: %+v, %v", second, err)
	}
	in.SourceEventID = "source-event"
	original, err := s.Record(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	duplicate, err := s.Record(ctx, in)
	if err != nil || !duplicate.Duplicate || duplicate.ID != original.ID || duplicate.Sequence != original.Sequence {
		t.Fatalf("dedup: %+v, %v", duplicate, err)
	}
	changed := in
	changed.Payload = []byte(`{"message":"different"}`)
	if _, err := s.Record(ctx, changed); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("changed duplicate: %v", err)
	}
	variants := []model.Input{in, in, in, in, in}
	variants[0].SessionID = "other-execution"
	variants[1].SourceSessionID = "other-source"
	variants[2].AgentID = "other-agent"
	variants[3].Type = "other-type"
	variants[4].SessionID = "other-harness-execution"
	variants[4].Harness = "other-harness"
	for _, variant := range variants {
		r, err := s.Record(ctx, variant)
		if err != nil || r.Duplicate {
			t.Fatalf("scoped source identity: %+v, %v", r, err)
		}
	}
	events, err := s.Events(ctx, "", 0, 0, 0)
	if err != nil || len(events) != 8 {
		t.Fatalf("events: count %d, %v", len(events), err)
	}
}

func TestReadOnlyNeverCreatesMissingDatabase(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	for _, writable := range []bool{false, true} {
		if s, err := store.Open(ctx, root, writable); !errors.Is(err, model.ErrNotFound) {
			if s != nil {
				s.Close()
			}
			t.Fatalf("open missing (%v): %v", writable, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".mnemo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read created mnemo directory: %v", err)
	}
	if _, err := store.Discover(root); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("discover missing: %v", err)
	}
}

func TestReadOnlySeesLiveWALAndRejectsWrites(t *testing.T) {
	ctx, root, writer := project(t)
	before, err := os.ReadDir(filepath.Join(root, ".mnemo"))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := store.Open(ctx, root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := writer.Record(ctx, input("execution")); err != nil {
		t.Fatal(err)
	}
	events, err := reader.Events(ctx, "", 0, 0, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("live WAL read: %+v, %v", events, err)
	}
	if _, err := reader.Record(ctx, input("blocked")); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("readonly write: %v", err)
	}
	if err := reader.Check(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadDir(filepath.Join(root, ".mnemo"))
	if err != nil {
		t.Fatal(err)
	}
	if len(before) != len(after) {
		t.Fatalf("reader created files: %d -> %d", len(before), len(after))
	}
}

func TestConcurrentIndependentWriters(t *testing.T) {
	ctx, root, _ := project(t)
	const writers, perWriter = 4, 20
	stores := make([]*store.Store, writers)
	for i := range stores {
		s, err := store.Open(ctx, root, true)
		if err != nil {
			t.Fatal(err)
		}
		stores[i] = s
		t.Cleanup(func() { s.Close() })
	}
	var wg sync.WaitGroup
	errors := make(chan error, writers)
	for i, s := range stores {
		wg.Add(1)
		go func(i int, s *store.Store) {
			defer wg.Done()
			for j := range perWriter {
				in := input(fmt.Sprintf("execution-%d", i))
				in.SourceEventID = fmt.Sprintf("event-%d", j)
				if _, err := s.Record(ctx, in); err != nil {
					errors <- err
					return
				}
			}
		}(i, s)
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	events, err := stores[0].Events(ctx, "", 0, 0, 0)
	if err != nil || len(events) != writers*perWriter {
		t.Fatalf("concurrent events: %d, %v", len(events), err)
	}
	for i, event := range events {
		if i > 0 && event.Sequence <= events[i-1].Sequence {
			t.Fatal("sequence not increasing")
		}
	}
}

func TestSourceExecutionRotation(t *testing.T) {
	ctx, _, s := project(t)
	first, err := s.ResolveSourceSession(ctx, "codex", "conversation", false, "/work")
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.ResolveSourceSession(ctx, "codex", "conversation", false, "/different")
	if err != nil || again.ID != first.ID {
		t.Fatalf("reuse: %+v, %v", again, err)
	}
	rotated, err := s.ResolveSourceSession(ctx, "codex", "conversation", true, "/work")
	if err != nil || rotated.ID == first.ID {
		t.Fatalf("rotate: %+v, %v", rotated, err)
	}
	latest, err := s.ResolveSourceSession(ctx, "codex", "conversation", false, "/work")
	if err != nil || latest.ID != rotated.ID {
		t.Fatalf("latest: %+v, %v", latest, err)
	}
	if err := s.EndSession(ctx, rotated.ID, nil); err != nil {
		t.Fatal(err)
	}
	afterEnd, err := s.ResolveSourceSession(ctx, "codex", "conversation", false, "/work")
	if err != nil || afterEnd.ID == rotated.ID {
		t.Fatalf("new after ended: %+v, %v", afterEnd, err)
	}
	otherHarness, err := s.ResolveSourceSession(ctx, "omp", "conversation", false, "/work")
	if err != nil || otherHarness.ID == afterEnd.ID {
		t.Fatalf("harness scope: %+v, %v", otherHarness, err)
	}
}

func TestConcurrentSourceResolution(t *testing.T) {
	ctx, root, first := project(t)
	second, err := store.Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	results := make(chan model.Session, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, s := range []*store.Store{first, second} {
		wg.Add(1)
		go func(s *store.Store) {
			defer wg.Done()
			session, err := s.ResolveSourceSession(ctx, "codex", "conversation", false, "")
			results <- session
			errs <- err
		}(s)
	}
	wg.Wait()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	a, b := <-results, <-results
	if a.ID == "" || a.ID != b.ID {
		t.Fatalf("racing mappings diverged: %+v %+v", a, b)
	}
	sessions, err := first.Sessions(ctx, 0, "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("racing sessions: %+v, %v", sessions, err)
	}
}

func TestSourceConversationCanChangeWithinExecution(t *testing.T) {
	ctx, _, s := project(t)
	if err := s.StartSession(ctx, model.Session{ID: "launcher", Harness: "omp", AdapterVersion: "1"}); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"initial", "next"} {
		in := input("launcher")
		in.Harness = "omp"
		in.SourceSessionID = source
		if _, err := s.Record(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	session, err := s.Session(ctx, "launcher")
	if err != nil || session.SourceSessionID != "initial" {
		t.Fatalf("initial identity: %+v, %v", session, err)
	}
	events, err := s.Events(ctx, "launcher", 0, 0, 0)
	if err != nil || len(events) != 2 || events[1].SourceSessionID != "next" {
		t.Fatalf("per-event identity: %+v, %v", events, err)
	}
}

func TestBackupSafetyAndStandaloneValidity(t *testing.T) {
	ctx, _, s := project(t)
	in := input("execution")
	if _, err := s.Record(ctx, in); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, ".mnemo")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "events.sqlite")
	if err := s.Backup(ctx, destination); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(destination)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private snapshot: %v, %v", info, err)
	}
	before, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Backup(ctx, destination); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("overwrite: %v", err)
	}
	after, err := os.ReadFile(destination)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("existing snapshot changed: %v", err)
	}
	backup, err := store.Open(ctx, root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer backup.Close()
	if err := backup.Check(ctx); err != nil {
		t.Fatal(err)
	}
	events, err := backup.Events(ctx, "", 0, 0, 0)
	if err != nil || len(events) != 1 || !bytes.Equal(events[0].Payload, in.Payload) {
		t.Fatalf("snapshot content: %+v, %v", events, err)
	}
	if _, err := s.Record(ctx, input("after-snapshot")); err != nil {
		t.Fatal(err)
	}
	events, err = backup.Events(ctx, "", 0, 0, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("snapshot changed after source write: %+v, %v", events, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(destination + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("backup requires sidecar %s: %v", suffix, err)
		}
	}
}

func TestValidationAndEmptyQueries(t *testing.T) {
	ctx, _, s := project(t)
	events, err := s.Events(ctx, "", 0, 0, 0)
	if err != nil || events == nil || len(events) != 0 {
		t.Fatalf("empty events: %+v, %v", events, err)
	}
	sessions, err := s.Sessions(ctx, 0, "")
	if err != nil || sessions == nil || len(sessions) != 0 {
		t.Fatalf("empty sessions: %+v, %v", sessions, err)
	}
	if _, err := s.Session(ctx, "absent"); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	if err := s.EndSession(ctx, "absent", nil); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing end: %v", err)
	}
	in := input("execution")
	in.SourceTimestamp = "private-secret-invalid-timestamp"
	if _, err := s.Record(ctx, in); !errors.Is(err, model.ErrInvalid) || strings.Contains(err.Error(), in.SourceTimestamp) {
		t.Fatalf("timestamp validation leaked input: %v", err)
	}
	in = input("execution")
	in.Payload = []byte("private-secret-invalid-json")
	if _, err := s.Record(ctx, in); !errors.Is(err, model.ErrInvalid) || strings.Contains(err.Error(), string(in.Payload)) {
		t.Fatalf("JSON validation leaked input: %v", err)
	}
	session := model.Session{ID: "same", Harness: "test", AdapterVersion: "1"}
	if err := s.StartSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	if err := s.StartSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	session.Harness = "other"
	if err := s.StartSession(ctx, session); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("session conflict: %v", err)
	}
}

func TestDiscoverNearestAndRejectUnknownSchema(t *testing.T) {
	ctx, root, s := project(t)
	child := filepath.Join(root, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	found, err := store.Discover(child)
	if err != nil || found != root {
		t.Fatalf("discover ancestor: %s, %v", found, err)
	}
	if _, err := store.Init(ctx, child); err != nil {
		t.Fatal(err)
	}
	found, err = store.Discover(child)
	if err != nil || found != child {
		t.Fatalf("discover nearest: %s, %v", found, err)
	}
	p, err := s.Project(ctx)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", p.Database)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA user_version = 999"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if opened, err := store.Open(ctx, root, false); !errors.Is(err, model.ErrInvalid) {
		if opened != nil {
			opened.Close()
		}
		t.Fatalf("unsupported schema accepted: %v", err)
	}
}

func TestConcurrentInitializationKeepsOneIdentity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	type result struct {
		project model.Project
		err     error
	}
	results := make(chan result, 4)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := store.Init(ctx, root)
			results <- result{p, err}
		}()
	}
	wg.Wait()
	close(results)
	var id string
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if id == "" {
			id = result.project.ID
		}
		if result.project.ID != id {
			t.Fatal("concurrent initialization changed identity")
		}
	}
}

func TestRejectSymlinkStorageWithoutChangingTargets(t *testing.T) {
	ctx := context.Background()
	for _, symlinkDirectory := range []bool{false, true} {
		t.Run(fmt.Sprint(symlinkDirectory), func(t *testing.T) {
			root, target := t.TempDir(), t.TempDir()
			targetFile := filepath.Join(target, "events.sqlite")
			raw := []byte("unrelated private data")
			if err := os.WriteFile(targetFile, raw, 0644); err != nil {
				t.Fatal(err)
			}
			if symlinkDirectory {
				if err := os.Symlink(target, filepath.Join(root, ".mnemo")); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(filepath.Join(root, ".mnemo"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(targetFile, filepath.Join(root, ".mnemo", "events.sqlite")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.Init(ctx, root); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("init symlink: %v", err)
			}
			for _, writable := range []bool{false, true} {
				if s, err := store.Open(ctx, root, writable); !errors.Is(err, model.ErrInvalid) {
					if s != nil {
						s.Close()
					}
					t.Fatalf("open symlink (%v): %v", writable, err)
				}
			}
			got, err := os.ReadFile(targetFile)
			if err != nil || !bytes.Equal(got, raw) {
				t.Fatalf("target changed: %v", err)
			}
			info, err := os.Stat(targetFile)
			if err != nil || info.Mode().Perm() != 0644 {
				t.Fatalf("target permissions changed: %v", err)
			}
		})
	}
}

func TestRejectUnrelatedDatabaseWithoutChmod(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, ".mnemo")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "events.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TABLE unrelated (value TEXT); INSERT INTO unrelated VALUES ('keep')"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Init(ctx, root); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("unrelated schema: %v", err)
	}
	for path, mode := range map[string]os.FileMode{dir: 0755, path: 0644} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("permissions changed for %s: %v", path, err)
		}
	}
}

func TestBackupFailureDoesNotLeaveDestination(t *testing.T) {
	_, _, s := project(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	destination := filepath.Join(t.TempDir(), "snapshot.sqlite")
	if err := s.Backup(ctx, destination); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled backup: %v", err)
	}
	if _, err := os.Stat(destination); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed backup remains: %v", err)
	}
	// Even an empty preexisting file belongs to the caller.
	if err := os.WriteFile(destination, nil, 0640); err != nil {
		t.Fatal(err)
	}
	if err := s.Backup(context.Background(), destination); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("empty existing destination: %v", err)
	}
	info, err := os.Stat(destination)
	if err != nil || info.Size() != 0 || info.Mode().Perm() != 0640 {
		t.Fatalf("empty destination changed: %v", err)
	}
}
