package cli

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/spool"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

// buildBinaries compiles mnemo and mnemo-hook side by side, as installed.
func buildBinaries(t *testing.T) (mnemo string) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds binaries")
	}
	dir := t.TempDir()
	for _, pkg := range []string{"mnemo", "mnemo-hook"} {
		cmd := exec.Command("go", "build", "-o", filepath.Join(dir, pkg), "github.com/zencefilefendi/mnemosyne/cmd/"+pkg)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", pkg, err, out)
		}
	}
	return filepath.Join(dir, "mnemo")
}

func claudeHookCommand(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, ".claude", "settings.local.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	command := settings.Hooks["PreToolUse"][0].Hooks[0].Command
	if !strings.Contains(command, "mnemo-hook") {
		t.Fatalf("attach did not use the spooling fast path: %s", command)
	}
	return command
}

func countToolEvents(t *testing.T, root string) map[string]int {
	t.Helper()
	s, err := store.Open(context.Background(), root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	seen := map[string]int{}
	var after int64
	for {
		events, err := s.Events(context.Background(), "", after, 0, 10000)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) == 0 {
			return seen
		}
		for _, e := range events {
			if e.Type == "PreToolUse" {
				seen[e.ToolCallID]++
			}
			after = e.Sequence
		}
	}
}

// Every hook that reports success is committed exactly once, even while the
// database is write-locked and drainers are repeatedly killed with SIGKILL.
func TestSpooledHooksSurviveLockedDatabaseAndKilledDrainers(t *testing.T) {
	mnemo := buildBinaries(t)
	root := t.TempDir()
	for _, args := range [][]string{{"init", "--storage-only"}, {"attach", "claude"}} {
		if out, err := exec.Command(mnemo, append([]string{"--project", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	command := claudeHookCommand(t, root)

	// Hold the database write lock for the first wave of hooks.
	db, err := sql.Open("sqlite", "file:"+filepath.Join(root, ".mnemo", "events.sqlite")+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	blocker, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}

	const hooks = 60
	var wg sync.WaitGroup
	failures := make(chan string, hooks)
	var slowest time.Duration
	var mu sync.Mutex
	run := func(i int) {
		defer wg.Done()
		payload := fmt.Sprintf(`{"hook_event_name":"PreToolUse","session_id":"conv","tool_name":"Bash","tool_use_id":"t%02d","tool_input":{"command":"echo %d"}}`, i, i)
		cmd := exec.Command("/bin/sh", "-c", command)
		cmd.Env = append(os.Environ(), "MNEMO_DRAIN_IDLE_MS=100")
		cmd.Stdin = strings.NewReader(payload)
		start := time.Now()
		out, err := cmd.Output()
		elapsed := time.Since(start)
		mu.Lock()
		slowest = max(slowest, elapsed)
		mu.Unlock()
		if err != nil || len(out) != 0 {
			failures <- fmt.Sprintf("hook %d: err=%v stdout=%q", i, err, out)
		}
	}
	stopKiller := make(chan struct{})
	killerDone := make(chan struct{})
	kills := 0
	go func() {
		defer close(killerDone)
		for {
			select {
			case <-stopKiller:
				return
			case <-time.After(15 * time.Millisecond):
				if exec.Command("pkill", "-9", "-f", root+" drain").Run() == nil {
					kills++ // pkill exits 0 only when it signalled a drainer.
				}
			}
		}
	}()
	for i := range hooks / 2 {
		wg.Add(1)
		go run(i)
	}
	wg.Wait()
	// Hooks never waited for SQLite: the database was locked the whole time.
	if slowest > 3*time.Second {
		t.Fatalf("a hook blocked on the locked database for %v", slowest)
	}
	if pending, _ := spool.List(root); len(pending) != hooks/2 {
		t.Fatalf("expected all %d observations spooled while locked, found %d", hooks/2, len(pending))
	}
	blocker.Rollback()
	for i := hooks / 2; i < hooks; i++ {
		wg.Add(1)
		go run(i)
	}
	wg.Wait()
	close(stopKiller)
	<-killerDone
	if kills == 0 {
		t.Fatal("no drainer was killed; the test did not exercise crash recovery")
	}
	t.Logf("drainers killed with SIGKILL: %d", kills)
	close(failures)
	for f := range failures {
		t.Error(f)
	}
	if out, err := exec.Command(mnemo, "--project", root, "drain", "--wait").CombinedOutput(); err != nil {
		t.Fatalf("final drain: %v %s", err, out)
	}
	seen := countToolEvents(t, root)
	if len(seen) != hooks {
		t.Fatalf("committed %d distinct observations, want %d", len(seen), hooks)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("%s committed %d times", id, n)
		}
	}
	if pending, _ := spool.List(root); len(pending) != 0 {
		t.Fatalf("spool not empty: %v", pending)
	}
}

// A crash after the commit but before the file is removed must not deliver
// the observation twice; an uninterpretable file is quarantined, not retried.
func TestDrainIsExactlyOnceAndQuarantinesPoison(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	at := time.Now()
	committed, err := spool.Write(root, "claude", "", []byte(`{"hook_event_name":"PreToolUse","session_id":"conv","tool_use_id":"once","tool_name":"Bash","tool_input":{}}`), at)
	if err != nil {
		t.Fatal(err)
	}
	poison, _ := spool.Write(root, "claude", "", []byte(`{not json`), at.Add(time.Microsecond))
	later, _ := spool.Write(root, "claude", "", []byte(`{"hook_event_name":"PreToolUse","session_id":"conv","tool_use_id":"later","tool_name":"Bash","tool_input":{}}`), at.Add(2*time.Microsecond))

	// Simulate the crash: commit the first file's event without removing it.
	ctx := context.Background()
	s, err := store.Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	env, payload, _ := spool.Read(root, committed)
	app := &App{err: os.Stderr}
	if err := app.recordHook(ctx, s, "claude", payload, env.Session, env.ReceivedAt, committed); err != nil {
		t.Fatal(err)
	}
	s.Close()

	code, out, stderr := invoke(t, root, "", "--json", "drain", "--wait")
	if code != 0 {
		t.Fatalf("drain: %d %s", code, stderr)
	}
	var result map[string]int
	json.Unmarshal([]byte(out), &result)
	if result["quarantined"] != 1 {
		t.Fatalf("drain result %s", out)
	}
	seen := countToolEvents(t, root)
	if seen["once"] != 1 || seen["later"] != 1 {
		t.Fatalf("delivery counts: %v", seen)
	}
	if _, err := os.Stat(filepath.Join(spool.FailedDir(root), poison)); err != nil {
		t.Fatalf("poison not kept as evidence: %v", err)
	}
	if names, _ := spool.List(root); len(names) != 0 || later == "" {
		t.Fatalf("queue: %v", names)
	}
	// The event keeps the hook's receipt time, not the drain time.
	s, _ = store.Open(ctx, root, false)
	defer s.Close()
	events, _ := s.Events(ctx, "", 0, 0, 10)
	if len(events) == 0 || events[0].ReceivedAt != at.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("receipt time not preserved: %+v want %s", events, at.UTC().Format(time.RFC3339Nano))
	}
}

// Extension harnesses put their identity in the envelope; drain applies it,
// and a pi file without a capture session is quarantined, not retried.
func TestDrainCommitsExtensionEnvelopes(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	env := spool.Envelope{Harness: "omp", Session: "launch", SourceSession: "conv", Cwd: "/work", Agent: "child", ParentAgent: "parent"}
	if _, err := spool.WriteEnvelope(root, env, []byte(`{"type":"turn_start","turnIndex":0}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := spool.WriteEnvelope(root, spool.Envelope{Harness: "pi"}, []byte(`{"type":"turn_start"}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := invoke(t, root, "", "drain", "--wait"); code != 0 {
		t.Fatal("drain failed")
	}
	var events []struct {
		SessionID     string `json:"session_id"`
		SourceSession string `json:"source_session_id"`
		Cwd           string `json:"working_directory"`
		Agent         string `json:"agent_id"`
		Parent        string `json:"parent_agent_id"`
		Harness       string `json:"harness"`
	}
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "events")), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].SessionID != "launch" || events[0].SourceSession != "conv" || events[0].Cwd != "/work" ||
		events[0].Agent != "child" || events[0].Parent != "parent" || events[0].Harness != "omp" {
		t.Fatalf("events: %+v", events)
	}
	failed, _ := os.ReadDir(spool.FailedDir(root))
	if len(failed) != 2 { // the file and its reason
		t.Fatalf("quarantine: %v", failed)
	}
}
