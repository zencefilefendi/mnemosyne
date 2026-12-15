package adapters

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func TestPiAutoInstall(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	bin := filepath.Join(dir, "bin with spaces", "mnemo")
	for range 2 {
		path, err := InstallPiAuto(bin)
		if err != nil {
			t.Fatal(err)
		}
		if path != filepath.Join(dir, "extensions", "mnemo-auto.ts") {
			t.Fatal(path)
		}
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(data, []byte(bin)) {
			t.Fatalf("missing recorder: %v", err)
		}
	}
	path := filepath.Join(dir, "extensions", "mnemo-auto.ts")
	if err := os.WriteFile(path, []byte("user extension"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallPiAuto(bin); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
}

func TestCodexAttachPreservesAndIsIdempotent(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".codex", "hooks.json")
	before := []byte(`{"description":"user settings","future":{"enabled":true},"hooks":{"PreToolUse":[{"matcher":"Read|Write","hooks":[{"type":"command","command":"user-command","timeout":23,"future":true}]}],"FutureEvent":[{"hooks":[{"type":"command","command":"future-command"}]}]}}`)
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(root, "bin with 'quotes'", "mnemo;$(touch nope)")
	got, err := Attach(root, "codex", executable)
	if err != nil {
		t.Fatal(err)
	}
	if got != path {
		t.Fatalf("path: %s", got)
	}
	firstBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	settings, hooks, err := decodeHooks(firstBytes)
	if err != nil {
		t.Fatal(err)
	}
	originalSettings, originalHooks, _ := decodeHooks(before)
	for _, key := range []string{"description", "future"} {
		if !sameJSON(settings[key], originalSettings[key]) {
			t.Fatalf("changed setting %s", key)
		}
	}
	if !sameJSON(hooks["FutureEvent"], originalHooks["FutureEvent"]) {
		t.Fatal("changed future event")
	}
	var pre, originalPre []json.RawMessage
	_ = json.Unmarshal(hooks["PreToolUse"], &pre)
	_ = json.Unmarshal(originalHooks["PreToolUse"], &originalPre)
	if len(pre) != 2 || !sameJSON(pre[0], originalPre[0]) {
		t.Fatal("changed existing hook group")
	}
	for _, event := range codexEvents {
		var groups []struct {
			Hooks []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		}
		if err := json.Unmarshal(hooks[event], &groups); err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, group := range groups {
			for _, handler := range group.Hooks {
				if strings.HasPrefix(handler.Command, hookMarker) {
					count++
					if (event == "SessionEnd" || event == "Interrupt") && handler.Timeout > 3 {
						t.Fatal("shutdown timeout too long")
					}
				}
			}
		}
		if count != 1 {
			t.Fatalf("%s: %d mnemo entries", event, count)
		}
	}
	if _, err := Attach(root, "codex", executable); err != nil {
		t.Fatal(err)
	}
	secondBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatal("repeat attach changed settings")
	}
	inspected, err := Inspect(root, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if inspected["configured"] != true || inspected["trust"] != "not_checked" || inspected["runtime_verified"] != false {
		t.Fatalf("inspection: %#v", inspected)
	}
}

func TestAttachUpdatesOnlyOwnedHandlers(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".codex", "hooks.json")
	content := `{"hooks":{"Stop":[{"matcher":"custom","future":42,"hooks":[{"type":"command","command":": mnemo-adapter=1; old"},{"type":"command","command":"keep me"}]}]}}`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Attach(root, "codex", "/new/mnemo"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, hooks, err := decodeHooks(data)
	if err != nil {
		t.Fatal(err)
	}
	var groups []map[string]json.RawMessage
	_ = json.Unmarshal(hooks["Stop"], &groups)
	if len(groups) != 2 || text(groups[0], "matcher") != "custom" || string(groups[0]["future"]) != "42" {
		t.Fatalf("groups: %s", hooks["Stop"])
	}
	var handlers []map[string]json.RawMessage
	_ = json.Unmarshal(groups[0]["hooks"], &handlers)
	if len(handlers) != 1 || text(handlers[0], "command") != "keep me" {
		t.Fatal("changed user handler")
	}
}

func TestAttachRejectsMalformedAndSymlinkedConfig(t *testing.T) {
	for _, malformed := range []string{`null`, `[]`, `{"hooks":null}`, `{"hooks":{"Stop":{}}}`, `{"hooks":{"Stop":[{"hooks":null}]}}`} {
		t.Run(malformed, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".codex"), 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, ".codex", "hooks.json")
			if err := os.WriteFile(path, []byte(malformed), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Attach(root, "codex", "/bin/mnemo"); err == nil {
				t.Fatal("accepted malformed settings")
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != malformed {
				t.Fatal("modified malformed settings")
			}
		})
	}
	root, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(root, ".codex")); err != nil {
		t.Fatal(err)
	}
	if _, err := Attach(root, "codex", "/bin/mnemo"); err == nil {
		t.Fatal("followed project directory symlink")
	}
	root = t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".codex"), 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(elsewhere, "user-hooks.json")
	if err := os.WriteFile(target, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, ".codex", "hooks.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Attach(root, "codex", "/bin/mnemo"); err == nil {
		t.Fatal("followed hooks file symlink")
	}
}

func TestAttachPreservesEmptyUnownedExtension(t *testing.T) {
	for _, harness := range []string{"pi", "omp"} {
		t.Run(harness, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "."+harness, "extensions")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "mnemo.ts")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Attach(root, harness, "/bin/mnemo"); !errors.Is(err, model.ErrConflict) {
				t.Fatalf("expected ownership conflict, got %v", err)
			}
			if data, err := os.ReadFile(path); err != nil || len(data) != 0 {
				t.Fatal("unowned extension changed")
			}
		})
	}
}

func TestOMPAttachPreservesSettingsAndQuotesRouting(t *testing.T) {
	root := filepath.Join(t.TempDir(), "project ' \" $()")
	if err := os.MkdirAll(filepath.Join(root, ".omp"), 0700); err != nil {
		t.Fatal(err)
	}
	settingsPath := filepath.Join(root, ".omp", "settings.json")
	settings := []byte("{\"extensions\":[\"mine.ts\"],\"other\":true}\n")
	if err := os.WriteFile(settingsPath, settings, 0600); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(root, "binary ' \" \\ file")
	path, err := Attach(root, "omp", executable)
	if err != nil {
		t.Fatal(err)
	}
	firstBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{root, executable} {
		encoded, _ := json.Marshal(value)
		if !bytes.Contains(firstBytes, encoded) {
			t.Fatalf("missing escaped routing %s", value)
		}
	}
	if _, err := Attach(root, "omp", executable); err != nil {
		t.Fatal(err)
	}
	secondBytes, _ := os.ReadFile(path)
	if !bytes.Equal(firstBytes, secondBytes) {
		t.Fatal("non-idempotent extension")
	}
	unchanged, _ := os.ReadFile(settingsPath)
	if !bytes.Equal(settings, unchanged) {
		t.Fatal("modified OMP settings")
	}
	if err := os.WriteFile(path, []byte("// user extension\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Attach(root, "omp", executable); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("replaced unowned extension: %v", err)
	}
}

func TestNormalizePreservesProducerIdentity(t *testing.T) {
	cases := []struct{ name, harness, raw, eventType, source, agent, parent, tool, toolName, turn, eventID, timestamp string }{
		{name: "codex hook", harness: "codex", raw: ` {"hook_event_name":"PostToolUse","session_id":"conversation","agent_id":"child","parent_agent_id":"parent","tool_use_id":"call","tool_name":"shell","turn_id":"turn","event_id":"event","timestamp":"2026-11-16T12:34:56Z","tool_response":{"out":"full"}} `, eventType: "PostToolUse", source: "conversation", agent: "child", parent: "parent", tool: "call", toolName: "shell", turn: "turn", eventID: "event", timestamp: "2026-11-16T12:34:56Z"},
		{name: "omp tool", harness: "omp", raw: `{"type":"tool_execution_end","toolCallId":"call","toolName":"read","result":{"content":[{"text":"full"}]},"isError":false}`, eventType: "tool_execution_end", tool: "call", toolName: "read"},
		{name: "omp approval", harness: "omp", raw: `{"type":"tool_approval_resolved","sessionId":"source","toolCallId":"call","approved":false}`, eventType: "tool_approval_resolved", source: "source", tool: "call"},
		{name: "omp envelope", harness: "omp", raw: `{"source_session_id":"source","agent_id":"agent","parent_agent_id":"parent","cwd":"/project","event":{"type":"message_end","message":{"id":"message-not-event","timestamp":1720000000000,"content":[]}}}`, eventType: "message_end", source: "source", agent: "agent", parent: "parent"},
		{name: "native thread", harness: "codex", raw: `{"type":"thread.started","thread_id":"thread"}`, eventType: "thread.started", source: "thread"},
		{name: "native command", harness: "codex", raw: `{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"echo hi","aggregated_output":"hi","exit_code":0}}`, eventType: "item.completed", tool: "item_1"},
		{name: "native mcp", harness: "codex", raw: `{"type":"item.started","item":{"id":"item_2","type":"mcp_tool_call","server":"server","tool":"read"}}`, eventType: "item.started", tool: "item_2", toolName: "read"},
		{name: "native reasoning", harness: "codex", raw: `{"type":"item.completed","item":{"id":"item_3","type":"reasoning","text":"summary"}}`, eventType: "item.completed"},
		{name: "native message", harness: "codex", raw: `{"type":"item.completed","item":{"id":"item_4","type":"agent_message","text":"full message"}}`, eventType: "item.completed"},
		{name: "unknown", harness: "codex", raw: `{"type":"future.event","id":"not-known-event-id","tool_use_id":"tool","timestamp":"not-a-date","extra":[1,2,3]}`, eventType: "future.event", tool: "tool"},
		{name: "untyped", harness: "omp", raw: `{"anything":true}`},
		{name: "numeric timestamp", harness: "omp", raw: `{"type":"turn_start","timestamp":1720000000000,"turnIndex":2}`, eventType: "turn_start"},
		{name: "custom harness", harness: "custom", raw: `{"type":"custom.event","full":{"any":"payload"}}`, eventType: "custom.event"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.raw)
			in, err := Normalize(tc.harness, "execution", raw)
			if err != nil {
				t.Fatal(err)
			}
			if in.SessionID != "execution" || in.Harness != tc.harness || in.AdapterVersion != "1" {
				t.Fatalf("capture metadata: %#v", in)
			}
			if in.Type != tc.eventType || in.SourceSessionID != tc.source || in.AgentID != tc.agent || in.ParentAgentID != tc.parent || in.ToolCallID != tc.tool || in.ToolName != tc.toolName || in.TurnID != tc.turn || in.SourceEventID != tc.eventID || in.SourceTimestamp != tc.timestamp {
				t.Fatalf("normalized metadata: %#v", in)
			}
			if !bytes.Equal(in.Payload, raw) {
				t.Fatal("changed raw JSON")
			}
		})
	}
	for _, raw := range []string{`null`, `[]`, `true`, `invalid`, `{} {}`} {
		if _, err := Normalize("omp", "execution", []byte(raw)); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
	if _, err := Normalize("", "execution", []byte(`{}`)); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("accepted empty harness")
	}
}

func TestInspectIsReadOnlyAndRejectsNonlocalParents(t *testing.T) {
	root := t.TempDir()
	for _, harness := range []string{"omp", "codex"} {
		report, err := Inspect(root, harness)
		if err != nil || report["configured"] != false {
			t.Fatalf("%s: %#v, %v", harness, report, err)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatal("inspection created project files")
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, ".codex")); err != nil {
		t.Fatal(err)
	}
	if _, err := Inspect(root, "codex"); err == nil {
		t.Fatal("reported a global symlink target as project-local")
	}
	input, err := Normalize("codex", "", []byte(`{"hook_event_name":"SessionStart","session_id":"conversation"}`))
	if err != nil || input.SessionID != "" || input.SourceSessionID != "conversation" {
		t.Fatalf("pre-resolution normalization: %#v, %v", input, err)
	}
}

func TestCodexCommandDoesNotInterpretPathsOrPayload(t *testing.T) {
	root := filepath.Join(t.TempDir(), "project ' $(touch injected)")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(root, "argv")
	payloadPath := filepath.Join(root, "payload")
	executable := filepath.Join(root, "mnemo ' ; $(touch injected)")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + shellQuote(capture) + "\ncat > " + shellQuote(payloadPath) + "\n"
	if err := os.WriteFile(executable, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	path, err := Attach(root, "codex", executable)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	_, hooks, _ := decodeHooks(data)
	var groups []map[string]json.RawMessage
	_ = json.Unmarshal(hooks["Stop"], &groups)
	var handlers []map[string]json.RawMessage
	_ = json.Unmarshal(groups[0]["hooks"], &handlers)
	command := exec.Command("/bin/sh", "-c", text(handlers[0], "command"))
	command.Dir = root
	payload := `{"hook_event_name":"Stop","last_assistant_message":"$(touch injected); ' \\\""}`
	command.Stdin = strings.NewReader(payload)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("hook: %v: %s", err, output)
	}
	if len(output) != 0 {
		t.Fatalf("hook emitted stdout: %s", output)
	}
	args, _ := os.ReadFile(capture)
	if string(args) != "--project\n"+root+"\nhook\ncodex\n" {
		t.Fatalf("argv: %s", args)
	}
	got, _ := os.ReadFile(payloadPath)
	if string(got) != payload {
		t.Fatal("payload changed")
	}
	if _, err := os.Stat(filepath.Join(root, "injected")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("shell injection")
	}
}

func TestCodexHookRetainsUnacknowledgedReceiptWhenRecorderIsMissing(t *testing.T) {
	root := t.TempDir()
	path, err := Attach(root, "codex", filepath.Join(root, "missing-recorder"))
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, hooks, err := decodeHooks(data)
	if err != nil {
		t.Fatal(err)
	}
	var groups []struct {
		Hooks []struct {
			Command string `json:"command"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(hooks["SessionEnd"], &groups); err != nil {
		t.Fatal(err)
	}
	statusDir := t.TempDir()
	command := exec.Command("/bin/sh", "-c", groups[0].Hooks[0].Command)
	command.Env = append(os.Environ(), "MNEMO_CAPTURE_STATUS_DIR="+statusDir)
	command.Stdin = strings.NewReader(`{"hook_event_name":"SessionEnd","session_id":"source"}`)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err == nil {
		t.Fatal("missing recorder was acknowledged as successful")
	}
	if stdout.Len() != 0 {
		t.Fatalf("hook emitted model instructions: %q", stdout.String())
	}
	pending, err := os.ReadDir(statusDir)
	if err != nil || len(pending) != 1 {
		t.Fatalf("lost incomplete-capture receipt: pending=%v err=%v stderr=%s", pending, err, &stderr)
	}
}

func sameJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
