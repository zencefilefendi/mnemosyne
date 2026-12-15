package adapters

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func claudeCommand(t *testing.T, path, event string) string {
	t.Helper()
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
	if err := json.Unmarshal(hooks[event], &groups); err != nil || len(groups) == 0 {
		t.Fatalf("%s hook missing: %v", event, err)
	}
	return groups[len(groups)-1].Hooks[0].Command
}

func TestClaudeAttachPreservesHooksIgnoresLocalFileAndIsIdempotent(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	foreign := `{"permissions":{"allow":["Bash(ls)"]},"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"./guard.sh"}]}]}}`
	settings := filepath.Join(root, ".claude", "settings.local.json")
	if err := os.WriteFile(settings, []byte(foreign), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("node_modules/"), 0644); err != nil {
		t.Fatal(err)
	}
	path, err := Attach(root, "claude", "/usr/local/bin/mnemo")
	if err != nil {
		t.Fatal(err)
	}
	if path != settings {
		t.Fatalf("wrote %s, want per-machine settings", path)
	}
	first, _ := os.ReadFile(path)
	if _, err := Attach(root, "claude", "/usr/local/bin/mnemo"); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(path)
	if !bytes.Equal(first, second) {
		t.Fatal("repeated attach changed settings")
	}
	decoded, hooks, err := decodeHooks(second)
	if err != nil {
		t.Fatal(err)
	}
	if !sameJSON(decoded["permissions"], []byte(`{"allow":["Bash(ls)"]}`)) {
		t.Fatalf("unrelated settings changed: %s", decoded["permissions"])
	}
	if !bytes.Contains(hooks["PreToolUse"], []byte("./guard.sh")) {
		t.Fatal("foreign hook removed")
	}
	for _, event := range claudeEvents {
		if strings.Count(string(hooks[event]), hookMarker) != 1 {
			t.Fatalf("%s: want exactly one owned hook: %s", event, hooks[event])
		}
	}
	ignore, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if string(ignore) != "node_modules/\n.claude/settings.local.json\n" {
		t.Fatalf("gitignore: %q", ignore)
	}
	state, err := Inspect(root, "claude")
	if err != nil || state["configured"] != true || state["trust_required"] != false {
		t.Fatalf("inspect: %v %v", state, err)
	}
}

// Claude Code blocks the pending action when a hook exits 2. A recorder
// failure, including a usage error (exit 2), must surface as exit 1.
func TestClaudeHookNeverReportsBlockingStatus(t *testing.T) {
	root := t.TempDir()
	recorder := filepath.Join(root, "recorder")
	if err := os.WriteFile(recorder, []byte("#!/bin/sh\ncat >/dev/null\necho visible-only-on-stdout\nexit 2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	path, err := Attach(root, "claude", recorder)
	if err != nil {
		t.Fatal(err)
	}
	statusDir := t.TempDir()
	command := exec.Command("/bin/sh", "-c", claudeCommand(t, path, "PreToolUse"))
	command.Env = append(os.Environ(), "MNEMO_CAPTURE_STATUS_DIR="+statusDir)
	command.Stdin = strings.NewReader(`{"hook_event_name":"PreToolUse","session_id":"s"}`)
	var stdout bytes.Buffer
	command.Stdout = &stdout
	err = command.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("want exit 1, got %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("recorder stdout reached Claude's context: %q", stdout.String())
	}
	if pending, _ := os.ReadDir(statusDir); len(pending) != 1 {
		t.Fatalf("failed capture acknowledged: %v", pending)
	}
}

func writeTranscript(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0600); err != nil {
		t.Fatal(err)
	}
}

func assistantLine(id, model string, output int, sidechain bool) string {
	line, _ := json.Marshal(map[string]any{"type": "assistant", "requestId": "req_" + id, "timestamp": "2026-12-15T10:00:00.000Z",
		"isSidechain": sidechain, "message": map[string]any{"id": id, "model": model, "role": "assistant", "stop_reason": nil,
			"content": []any{map[string]any{"type": "text", "text": "SECRET-ASSISTANT-TEXT"}},
			"usage":   map[string]any{"input_tokens": 3, "output_tokens": output, "cache_read_input_tokens": 10, "cache_creation_input_tokens": 0}}})
	return string(line) + "\n"
}

func TestHarvestClaudeUsageLastBlockWinsAndCursorResumes(t *testing.T) {
	dir := t.TempDir()
	transcript := filepath.Join(dir, "session.jsonl")
	cursors := filepath.Join(dir, "cursors")
	writeTranscript(t, transcript,
		`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n",
		assistantLine("msg_1", "claude-opus-5-5", 5, false),
		assistantLine("msg_1", "claude-opus-5-5", 9, false), // later content block of the same response
		assistantLine("msg_side", "claude-haiku-5-5", 1, true),
		"not json\n",
		`{"type":"assistant","message":{"id":"msg_partial"`, // still being written
	)
	inputs, commit, err := HarvestClaudeUsage(transcript, cursors, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs) != 1 || inputs[0].SourceEventID != "msg_1" || inputs[0].Type != ClaudeUsageType || inputs[0].Harness != "claude" {
		t.Fatalf("inputs: %+v", inputs)
	}
	if bytes.Contains(inputs[0].Payload, []byte("SECRET-ASSISTANT-TEXT")) {
		t.Fatal("assistant content crossed into the usage payload")
	}
	var usage struct {
		Usage struct {
			Output int `json:"output_tokens"`
		} `json:"usage"`
		RequestID string `json:"request_id"`
	}
	if err := json.Unmarshal(inputs[0].Payload, &usage); err != nil || usage.Usage.Output != 9 || usage.RequestID != "req_msg_1" {
		t.Fatalf("payload %s: %v", inputs[0].Payload, err)
	}
	if inputs[0].SourceTimestamp != "2026-12-15T10:00:00.000Z" {
		t.Fatalf("timestamp: %q", inputs[0].SourceTimestamp)
	}
	// An uncommitted harvest is retried in full.
	if again, _, _ := HarvestClaudeUsage(transcript, cursors, false); len(again) != 1 {
		t.Fatalf("uncommitted cursor advanced: %+v", again)
	}
	if err := commit(); err != nil {
		t.Fatal(err)
	}
	if again, _, _ := HarvestClaudeUsage(transcript, cursors, false); len(again) != 0 {
		t.Fatalf("committed lines harvested twice: %+v", again)
	}
	// Completing the partial line makes it, and only it, visible.
	f, _ := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0600)
	f.WriteString(`,"model":"claude-opus-5-5","usage":{"input_tokens":1,"output_tokens":2}}}` + "\n")
	f.Close()
	next, _, err := HarvestClaudeUsage(transcript, cursors, false)
	if err != nil || len(next) != 1 || next[0].SourceEventID != "msg_partial" {
		t.Fatalf("resumed harvest: %+v %v", next, err)
	}
	// A rewritten, shorter transcript restarts rather than skipping data.
	writeTranscript(t, transcript, assistantLine("msg_new", "claude-opus-5-5", 1, false))
	if fresh, _, _ := HarvestClaudeUsage(transcript, cursors, false); len(fresh) != 1 || fresh[0].SourceEventID != "msg_new" {
		t.Fatalf("truncated transcript: %+v", fresh)
	}
}

func TestHarvestClaudeUsageSubagentSidechainAndPathChecks(t *testing.T) {
	dir := t.TempDir()
	transcript := filepath.Join(dir, "agent-a1.jsonl")
	writeTranscript(t, transcript, assistantLine("msg_a", "claude-haiku-5-5", 4, true))
	inputs, _, err := HarvestClaudeUsage(transcript, filepath.Join(dir, "c"), true)
	if err != nil || len(inputs) != 1 {
		t.Fatalf("subagent sidechain usage: %+v %v", inputs, err)
	}
	if inputs, _, err := HarvestClaudeUsage(filepath.Join(dir, "absent.jsonl"), dir, false); err != nil || len(inputs) != 0 {
		t.Fatalf("missing transcript is not an error: %v", err)
	}
	for _, bad := range []string{"relative.jsonl", filepath.Join(dir, "notes.txt")} {
		if _, _, err := HarvestClaudeUsage(bad, dir, false); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("%s accepted: %v", bad, err)
		}
	}
	link := filepath.Join(dir, "link.jsonl")
	if err := os.Symlink(transcript, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := HarvestClaudeUsage(link, dir, false); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("symlinked transcript followed: %v", err)
	}
}

func TestNormalizeClaudeHookIdentity(t *testing.T) {
	in, err := Normalize("claude", "", []byte(`{"hook_event_name":"PostToolUseFailure","session_id":"s1","prompt_id":"p1","agent_id":"a1","tool_use_id":"toolu_1","tool_name":"Bash","cwd":"/w"}`))
	if err != nil {
		t.Fatal(err)
	}
	if in.Type != "PostToolUseFailure" || in.SourceSessionID != "s1" || in.TurnID != "p1" || in.AgentID != "a1" ||
		in.ToolCallID != "toolu_1" || in.ToolName != "Bash" || in.WorkingDirectory != "/w" {
		t.Fatalf("%+v", in)
	}
}
