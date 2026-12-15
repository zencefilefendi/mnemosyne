package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func TestRootsDiscoveryAndBackupRejectBadInput(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, []byte("x"), 0600)
	for name, err := range map[string]error{
		"empty root":   func() error { _, err := Init(ctx, " "); return err }(),
		"file root":    func() error { _, err := Init(ctx, file); return err }(),
		"missing root": func() error { _, err := Init(ctx, filepath.Join(file, "x")); return err }(),
		"empty start":  func() error { _, err := Discover(""); return err }(),
	} {
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	// Discovery from a file starts at its directory; nothing is found.
	if root, err := Discover(file); err == nil && root != "" {
		t.Fatalf("discovered %q from an uninitialized tree", root)
	}
	if _, err := Open(ctx, t.TempDir(), false); err == nil {
		t.Fatal("opened a project that was never initialized")
	}
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	if found, err := Discover(filepath.Join(root, ".mnemo")); err != nil || found != root {
		t.Fatalf("discover from inside: %q %v", found, err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, dest := range map[string]string{"empty": "", "existing": file, "missing dir": filepath.Join(file, "x", "y")} {
		if err := s.Backup(ctx, dest); err == nil {
			t.Fatalf("backup to %s accepted", name)
		}
	}
	if _, err := s.Sessions(ctx, -1, ""); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("negative session limit")
	}
	if _, err := s.Session(ctx, ""); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("empty session ID")
	}
	if err := s.EndSession(ctx, "", nil); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("empty end session ID")
	}
	code := 1
	for name, session := range map[string]model.Session{
		"no harness":         {ID: "a", AdapterVersion: "1"},
		"bad start":          {ID: "a", Harness: "pi", AdapterVersion: "1", StartedAt: "yesterday"},
		"bad end":            {ID: "a", Harness: "pi", AdapterVersion: "1", EndedAt: "later"},
		"exit without ended": {ID: "a", Harness: "pi", AdapterVersion: "1", ExitCode: &code},
	} {
		if err := validateSession(session); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
