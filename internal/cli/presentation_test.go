package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func TestTextCommandsEscapeCapturedFieldsWithoutChangingJSON(t *testing.T) {
	root := filepath.Join(t.TempDir(), "project\x1b[2J\nname")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, root, "", "init")
	id := "session\x1b[2J\nforged"
	harness := "custom\u202e"
	eventType := "event\x1b[2J\nforged"
	raw, err := json.Marshal(map[string]any{"type": eventType})
	if err != nil {
		t.Fatal(err)
	}
	mustInvoke(t, root, string(raw), "ingest", "--harness", harness, "--session", id, "--cwd", root)
	mustInvoke(t, root, "", "session", "end", id, "7")
	for _, args := range [][]string{{"sessions"}, {"show", id}, {"events"}, {"doctor"}} {
		out := mustInvoke(t, root, "", args...)
		if strings.ContainsAny(out, "\x1b\u202e") || strings.Contains(out, "\nforged") || strings.Contains(out, "\nname") {
			t.Fatalf("%v emitted source controls: %q", args, out)
		}
	}
	if out := mustInvoke(t, root, "", "show", id); !strings.Contains(out, "Exit code: 7\n") {
		t.Fatalf("known outcome omitted: %s", out)
	}
	var events []model.Event
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "events")), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != eventType || events[0].SessionID != id || events[0].Harness != harness || events[0].WorkingDirectory != root {
		t.Fatalf("JSON lost original source strings: %+v", events)
	}
}

func TestRunForwardsChildHelpArguments(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	bin := filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo probe; exit; fi\nprintf '{\"type\":\"probe\",\"args\":\"%s\"}\\n' \"$*\"\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	out := mustInvoke(t, root, "", "run", "--", bin, "exec", "--json", "--help", "-h")
	var event struct {
		Args string `json:"args"`
	}
	if err := json.Unmarshal([]byte(out), &event); err != nil {
		t.Fatalf("child did not run: %q, %v", out, err)
	}
	if event.Args != "exec --json --help -h" {
		t.Fatalf("child arguments changed: %q", event.Args)
	}
}

func TestSessionCursorCLIAndUnknownExit(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	for _, id := range []string{"first", "second"} {
		mustInvoke(t, root, `{"type":"observed"}`, "ingest", "--harness", "custom", "--session", id)
	}
	var first []model.Session
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions", "--limit", "1")), &first); err != nil || len(first) != 1 {
		t.Fatalf("first page: %+v, %v", first, err)
	}
	var next []model.Session
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions", "--limit", "1", "--before", first[0].ID)), &next); err != nil || len(next) != 1 || next[0].ID == first[0].ID {
		t.Fatalf("continuation: %+v, %v", next, err)
	}
	code, out, _ := invoke(t, root, "", "sessions", "--before", "missing")
	if code != 4 || out != "" {
		t.Fatalf("missing cursor: exit=%d stdout=%q", code, out)
	}
	if out := mustInvoke(t, root, "", "show", first[0].ID); !strings.Contains(out, "Exit code: unknown\n") {
		t.Fatalf("missing outcome was not explicit: %s", out)
	}
}
