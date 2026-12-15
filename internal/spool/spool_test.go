package spool

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func project(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".mnemo"), 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestWriteReadKeepsPayloadBytesAndReceiptOrder(t *testing.T) {
	root := project(t)
	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	payloads := []string{"{\"b\": 1 }\n", `{"a":"ç"}`, ""}
	for i, p := range payloads {
		// Written out of order; names must still sort by receipt time.
		at := base.Add(time.Duration(len(payloads)-i) * time.Nanosecond)
		if _, err := Write(root, "claude", "exec-1", []byte(p), at); err != nil {
			t.Fatal(err)
		}
	}
	names, err := List(root)
	if err != nil || len(names) != 3 {
		t.Fatalf("list: %v %v", names, err)
	}
	for i, name := range names {
		env, payload, err := Read(root, name)
		if err != nil {
			t.Fatal(err)
		}
		want := payloads[len(payloads)-1-i]
		if string(payload) != want || env.Harness != "claude" || env.Session != "exec-1" {
			t.Fatalf("%s: %+v %q want %q", name, env, payload, want)
		}
		info, _ := os.Stat(filepath.Join(Dir(root), name))
		if info.Mode().Perm() != 0600 {
			t.Fatalf("spool file not private: %v", info.Mode())
		}
	}
	if entries, _ := os.ReadDir(Dir(root)); len(entries) != 3 {
		t.Fatalf("temporary files left behind: %v", entries)
	}
}

func TestWriteRefusesUninitializedProjectAndBadInput(t *testing.T) {
	if _, err := Write(t.TempDir(), "claude", "", nil, time.Now()); err == nil {
		t.Fatal("spooled into a project without .mnemo")
	}
	root := project(t)
	for _, harness := range []string{"", "Claude", "a/b", strings.Repeat("x", 33)} {
		if _, err := Write(root, harness, "", nil, time.Now()); err == nil {
			t.Fatalf("accepted harness %q", harness)
		}
	}
	if _, err := Write(root, "claude", "a\nb", nil, time.Now()); err == nil {
		t.Fatal("accepted multi-line session")
	}
	link := project(t)
	os.Symlink(t.TempDir(), Dir(link))
	if _, err := Write(link, "claude", "", nil, time.Now()); err == nil {
		t.Fatal("followed a symlinked spool directory")
	}
}

func TestReadRejectsForeignEnvelopes(t *testing.T) {
	root := project(t)
	os.MkdirAll(Dir(root), 0700)
	for name, body := range map[string]string{
		"1-a.claude.json": "no newline",
		"2-a.claude.json": `{"v":3,"harness":"claude","received_at":"2026-12-15T10:00:00Z"}` + "\n{}",
		"5-a.pi.json":     `{"v":1,"harness":"pi","received_at":"2026-12-15T10:00:00Z","cwd":"/x"}` + "\n{}",
		"6-a.pi.json":     `{"v":2,"harness":"pi","received_at":"2026-12-15T10:00:00Z","agent":"a\nb"}` + "\n{}",
		"3-a.claude.json": `{"v":1,"harness":"claude","received_at":"yesterday"}` + "\n{}",
		"4-a.claude.json": `{"v":1,"harness":"claude","received_at":"2026-12-15T10:00:00Z","extra":1}` + "\n{}",
	} {
		os.WriteFile(filepath.Join(Dir(root), name), []byte(body), 0600)
		if _, _, err := Read(root, name); err == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	if _, _, err := Read(root, "../escape.json"); err == nil {
		t.Fatal("path traversal")
	}
	if err := Quarantine(root, "1-a.claude.json", os.ErrInvalid); err != nil {
		t.Fatal(err)
	}
	if names, _ := List(root); len(names) != 5 {
		t.Fatalf("quarantined file still queued: %v", names)
	}
	reason, _ := os.ReadFile(filepath.Join(FailedDir(root), "1-a.claude.json.error"))
	if !strings.Contains(string(reason), "invalid") {
		t.Fatalf("reason: %q", reason)
	}
}

func TestLockIsExclusiveAndReleasedWhenHolderDies(t *testing.T) {
	root := project(t)
	first, ok, err := TryLock(root)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, ok, _ := TryLock(root); ok {
		t.Fatal("second holder")
	}
	first.Unlock()
	if os.Getenv("MNEMO_LOCK_HOLDER") == "" {
		// A child process takes the lock and is killed without unlocking.
		cmd := exec.Command(os.Args[0], "-test.run=^TestLockIsExclusiveAndReleasedWhenHolderDies$")
		cmd.Env = append(os.Environ(), "MNEMO_LOCK_HOLDER="+root)
		stdout, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 6)
		stdout.Read(buf) // "locked" once held
		if _, ok, _ := TryLock(root); ok {
			t.Fatal("lock not held by child")
		}
		cmd.Process.Kill()
		cmd.Wait()
		if lock, ok, err := TryLock(root); err != nil || !ok {
			t.Fatalf("lock wedged after holder died: %v", err)
		} else {
			lock.Unlock()
		}
	}
}

func TestMain(m *testing.M) {
	if root := os.Getenv("MNEMO_LOCK_HOLDER"); root != "" {
		lock, ok, err := TryLock(root)
		if err != nil || !ok {
			os.Exit(3)
		}
		_ = lock
		os.Stdout.WriteString("locked")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestVersion2EnvelopeRoundTripsIdentity(t *testing.T) {
	root := project(t)
	want := Envelope{Harness: "omp", Session: "launch", SourceSession: "conv", Cwd: "/work/dir", Agent: "child", ParentAgent: "parent"}
	name, err := WriteEnvelope(root, want, []byte(`{"type":"turn_start"}`), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got, payload, err := Read(root, name)
	if err != nil || string(payload) != `{"type":"turn_start"}` {
		t.Fatal(err, string(payload))
	}
	want.Version, want.ReceivedAt = Version, got.ReceivedAt
	if got != want {
		t.Fatalf("%+v != %+v", got, want)
	}
	// Version 1 files written before the upgrade still drain.
	os.WriteFile(filepath.Join(Dir(root), "0-old.claude.json"), []byte(`{"v":1,"harness":"claude","received_at":"2026-12-15T10:00:00Z"}`+"\n{}"), 0600)
	if _, _, err := Read(root, "0-old.claude.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteEnvelope(root, Envelope{Harness: "pi", Cwd: "a\x00b"}, nil, time.Now()); err == nil {
		t.Fatal("accepted NUL in cwd")
	}
}
