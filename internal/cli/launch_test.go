package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/store"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func launchHarness(t *testing.T, name, output string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	script := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then printf 'test harness\\n'; exit 0; fi\ncat <<'MNEMO_TEST_EVENTS'\n" + output + "MNEMO_TEST_EVENTS\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func launchEvidence(t *testing.T, root string) ([]model.Session, []model.Event) {
	t.Helper()
	s, err := store.Open(context.Background(), root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sessions, err := s.Sessions(context.Background(), 0, "")
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.Events(context.Background(), "", 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return sessions, events
}

func TestRunCodexContinuesCaptureAfterLineFailures(t *testing.T) {
	thread := " {\"type\":\"thread.started\",\"thread_id\":\"source-thread\"} \n"
	item := "{\"type\":\"item.completed\",\"item\":{\"id\":\"item-1\",\"type\":\"agent_message\",\"text\":\"still captured\"}}\n"
	identifiedThread := "{\"type\":\"thread.started\",\"thread_id\":\"source-thread\",\"event_id\":\"stable\"}\n"
	conflictingThread := "{\"type\":\"thread.started\",\"thread_id\":\"source-thread\",\"event_id\":\"stable\",\"changed\":true}\n"
	for _, tc := range []struct {
		name       string
		stream     string
		native     []string
		code       int
		diagnostic string
	}{
		{name: "successful capture", stream: thread + item, native: []string{thread, item}},
		{name: "malformed before thread", stream: "not JSON\n" + thread + item, native: []string{thread, item}, code: 1, diagnostic: "event JSON"},
		{name: "store rejects thread event", stream: "{\"thread_id\":\"source-thread\"}\n" + item, native: []string{item}, code: 1, diagnostic: "event type are required"},
		{name: "store identity conflict", stream: identifiedThread + conflictingThread + item, native: []string{identifiedThread, item}, code: 1, diagnostic: "source event identity has different payload bytes"},
		{name: "earliest failure retained", stream: "not JSON\n{}\n" + thread + item, native: []string{thread, item}, code: 1, diagnostic: "event JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			mustInvoke(t, root, "", "init")
			bin := launchHarness(t, "codex", tc.stream)
			code, out, stderr := invoke(t, root, "", "run", "--", bin, "exec", "--json")
			if code != tc.code || out != tc.stream {
				t.Fatalf("exit=%d stdout=%q stderr=%s", code, out, stderr)
			}
			if tc.code != 0 && (!strings.Contains(stderr, "capture incomplete") || !strings.Contains(stderr, tc.diagnostic)) {
				t.Fatalf("missing incomplete-capture diagnostic: %s", stderr)
			}
			sessions, events := launchEvidence(t, root)
			if len(sessions) != 1 || sessions[0].EndedAt == "" || sessions[0].ExitCode == nil || *sessions[0].ExitCode != 0 {
				t.Fatalf("child termination was not retained: %+v", sessions)
			}
			if len(events) != len(tc.native)+2 || events[0].Type != "capture.started" || events[len(events)-1].Type != "capture.ended" {
				t.Fatalf("missing captured events: %+v", events)
			}
			for i, raw := range tc.native {
				event := events[i+1]
				if string(event.Payload) != raw || event.SourceSessionID != "source-thread" || event.WorkingDirectory == "" {
					t.Fatalf("lost raw bytes or source identity after error: %+v payload=%q", event, event.Payload)
				}
			}
			var ended struct {
				CaptureError bool `json:"capture_error"`
			}
			if err := json.Unmarshal(events[len(events)-1].Payload, &ended); err != nil {
				t.Fatal(err)
			}
			if ended.CaptureError != (tc.code != 0) {
				t.Fatalf("incomplete capture not recorded: %s", events[len(events)-1].Payload)
			}
		})
	}
}

type launchWriterFunc func([]byte) (int, error)

func (f launchWriterFunc) Write(p []byte) (int, error) { return f(p) }

func TestRunCodexCommitsLaterEventsAfterOutputFailure(t *testing.T) {
	for _, shortWrite := range []bool{false, true} {
		name := "writer error"
		if shortWrite {
			name = "short write"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			mustInvoke(t, root, "", "init")
			thread := "{\"type\":\"thread.started\",\"thread_id\":\"thread\"}\n"
			item := "{\"type\":\"turn.completed\"}\n"
			bin := launchHarness(t, "codex", thread+item)
			writes := 0
			var stderr bytes.Buffer
			out := launchWriterFunc(func(p []byte) (int, error) {
				writes++
				_, events := launchEvidence(t, root)
				if len(events) != writes+1 || !bytes.Equal(events[len(events)-1].Payload, p) {
					t.Fatalf("forwarded before durable commit: writes=%d events=%+v", writes, events)
				}
				if writes == 1 {
					if shortWrite {
						return len(p) - 1, nil
					}
					return 0, errors.New("output unavailable")
				}
				return len(p), nil
			})
			code := Run([]string{"--project", root, "run", "--", bin, "exec", "--json"}, strings.NewReader(""), out, &stderr, "test")
			diagnostic := "output unavailable"
			if shortWrite {
				diagnostic = io.ErrShortWrite.Error()
			}
			if code != 1 || writes != 2 || !strings.Contains(stderr.String(), "forward child output: "+diagnostic) {
				t.Fatalf("exit=%d writes=%d stderr=%s", code, writes, &stderr)
			}
			_, events := launchEvidence(t, root)
			if len(events) != 4 || events[2].Type != "turn.completed" || events[2].SourceSessionID != "thread" {
				t.Fatalf("later event lost after output failure: %+v", events)
			}
		})
	}
}

func TestRunSetupConflictDoesNotCreateExecution(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	dir := filepath.Join(root, ".omp", "extensions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "mnemo.ts")
	original := "// user-owned extension\n"
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	bin := launchHarness(t, "omp", "should not run\n")
	code, out, stderr := invoke(t, root, "", "run", "--", bin)
	if code != 5 || out != "" || !strings.Contains(stderr, "refusing to replace unowned extension") {
		t.Fatalf("exit=%d stdout=%q stderr=%s", code, out, stderr)
	}
	sessions, events := launchEvidence(t, root)
	if len(sessions) != 0 || len(events) != 0 {
		t.Fatalf("setup failure created unexplained execution: sessions=%+v events=%+v", sessions, events)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != original {
		t.Fatalf("changed conflicting extension: %q, %v", got, err)
	}
}

func TestRunProcessStartFailureFinalizesWithoutExitCode(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	bin := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(bin, []byte("#!/nonexistent/mnemo-test-interpreter\n"), 0700); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := invoke(t, root, "", "run", "--", bin, "exec", "--json")
	if code != 1 || out != "" || !strings.Contains(stderr, "start codex") {
		t.Fatalf("exit=%d stdout=%q stderr=%s", code, out, stderr)
	}
	sessions, events := launchEvidence(t, root)
	if len(sessions) != 1 || sessions[0].EndedAt == "" || sessions[0].ExitCode != nil || len(events) != 2 || events[1].Type != "capture.failed" {
		t.Fatalf("unexplained or fabricated process termination: sessions=%+v events=%+v", sessions, events)
	}
	var failed struct {
		Stage string `json:"stage"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(events[1].Payload, &failed); err != nil {
		t.Fatal(err)
	}
	if failed.Stage != "process_start" || failed.Error == "" {
		t.Fatalf("missing actual failure stage: %s", events[1].Payload)
	}
}
