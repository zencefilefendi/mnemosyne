package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

type transcriptWriter struct {
	lines []string
	at    time.Time
}

func (w *transcriptWriter) add(v map[string]any) {
	w.at = w.at.Add(time.Second)
	v["timestamp"] = w.at.Format(time.RFC3339Nano)
	if _, ok := v["sessionId"]; !ok {
		v["sessionId"] = "conv-1"
	}
	v["cwd"] = "/work/proj"
	b, _ := json.Marshal(v)
	w.lines = append(w.lines, string(b))
}

func writeLines(t *testing.T, path string, lines []string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0700)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	os.Chtimes(path, old, old)
}

func secretLikeToken() string {
	return strings.Join([]string{"gh", "p_", strings.Repeat("Wq5e", 9)}, "")
}

// A transcript with a prompt, a failing then succeeding command, a subagent,
// usage, and content that must never be imported.
func fixtureTranscripts(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	w := &transcriptWriter{at: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}
	w.add(map[string]any{"type": "api-request-blob", "content": []any{map[string]any{"type": "text", "text": "SYSTEM PROMPT user@example.com"}}})
	w.add(map[string]any{"type": "user", "uuid": "u1", "message": map[string]any{"role": "user", "content": "deploy with " + secretLikeToken()}})
	w.add(map[string]any{"type": "user", "uuid": "meta", "isMeta": true, "message": map[string]any{"role": "user", "content": "<command-name>/clear</command-name>"}})
	usage := map[string]any{"input_tokens": 10, "output_tokens": 20, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0, "service_tier": "standard"}
	w.add(map[string]any{"type": "assistant", "uuid": "a1", "requestId": "r1", "message": map[string]any{"id": "msg_1", "model": "claude-opus-5-5", "usage": usage,
		"content": []any{map[string]any{"type": "thinking", "thinking": "PRIVATE THOUGHT"}, map[string]any{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": "pytest -x"}}}}})
	w.add(map[string]any{"type": "user", "uuid": "r1u", "toolUseResult": "Error: Exit code 1", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "is_error": true, "content": "Exit code 1\nFAILED"}}}})
	w.add(map[string]any{"type": "assistant", "uuid": "a2", "requestId": "r2", "message": map[string]any{"id": "msg_2", "model": "claude-opus-5-5", "usage": usage,
		"content": []any{map[string]any{"type": "tool_use", "id": "toolu_2", "name": "Bash", "input": map[string]any{"command": "pytest -x --lf"}}}}})
	w.add(map[string]any{"type": "user", "uuid": "r2u", "toolUseResult": map[string]any{"stdout": "1 passed", "stderr": ""}, "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_2", "content": "1 passed"}}}})
	w.add(map[string]any{"type": "assistant", "uuid": "a3", "message": map[string]any{"id": "msg_3", "content": []any{map[string]any{"type": "text", "text": "ASSISTANT REPLY TEXT"}}}})
	main := filepath.Join(dir, "-work-proj", "conv-1.jsonl")
	writeLines(t, main, w.lines)
	sub := &transcriptWriter{at: time.Date(2026, 12, 1, 10, 0, 3, 500, time.UTC)}
	sub.add(map[string]any{"type": "assistant", "uuid": "s1", "isSidechain": true, "message": map[string]any{"id": "msg_s", "model": "claude-haiku-5-5", "usage": usage,
		"content": []any{map[string]any{"type": "tool_use", "id": "toolu_s", "name": "Bash", "input": map[string]any{"command": "curl -s https://api.target.com/x"}}}}})
	sub.add(map[string]any{"type": "user", "uuid": "s2", "isSidechain": true, "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_s", "content": "ok"}}}})
	writeLines(t, filepath.Join(dir, "-work-proj", "conv-1", "subagents", "agent-abc123.jsonl"), sub.lines)
	other := &transcriptWriter{at: time.Now()}
	other.add(map[string]any{"type": "user", "uuid": "x", "sessionId": "elsewhere", "message": map[string]any{"role": "user", "content": "hi"}})
	writeLines(t, filepath.Join(dir, "-elsewhere", "elsewhere.jsonl"), strings.Split(strings.ReplaceAll(strings.Join(other.lines, "\n"), "/work/proj", "/other"), "\n"))
	return dir
}

func TestImportClaudeTranscripts(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	projects := fixtureTranscripts(t)
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	var result struct {
		Conversations []importLine `json:"conversations"`
	}
	out := mustInvoke(t, root, "", "--json", "import", "claude", "--projects-dir", projects, "--cwd", "/work/proj")
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Conversations) != 1 || result.Conversations[0].Status != "imported" || result.Conversations[0].Subagents != 1 {
		t.Fatalf("import: %s", out)
	}
	c := result.Conversations[0]
	// prompt + 3 calls + 3 results + 3 usage records
	if c.Recorded != 10 || c.ToolCalls != 3 || c.Prompts != 1 || c.Responses != 3 {
		t.Fatalf("counts: %+v", c)
	}
	dump := mustInvoke(t, root, "", "--json", "events", "--limit", "1000")
	for _, private := range []string{"SYSTEM PROMPT", "user@example.com", "PRIVATE THOUGHT", "ASSISTANT REPLY TEXT", "/clear", secretLikeToken()} {
		if strings.Contains(dump, private) {
			t.Fatalf("imported %q", private)
		}
	}
	if !strings.Contains(dump, "[REDACTED:github_token:") {
		t.Fatal("prompt secret not redacted")
	}
	var actions []model.Action
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions")), &actions)
	if len(actions) != 3 {
		t.Fatalf("actions: %+v", actions)
	}
	// Subagent work is interleaved by time and attributed to its agent.
	if actions[1].AgentID != "abc123" || actions[1].ToolCallID != "toolu_s" {
		t.Fatalf("subagent action order/identity: %+v", actions)
	}
	var loops struct {
		Struggles []json.RawMessage `json:"struggles"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "loops", "--min-failures", "2")), &loops)
	if !strings.Contains(mustInvoke(t, root, "", "targets"), "api.target.com") {
		t.Fatal("imported subagent target missing")
	}
	var sessions []model.Session
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &sessions)
	if len(sessions) != 1 || sessions[0].StartedAt != "2026-12-01T10:00:02Z" || sessions[0].EndedAt == "" {
		t.Fatalf("session times: %+v", sessions)
	}
	var cost struct {
		Summary struct {
			Coverage struct {
				Priced int `json:"priced"`
			} `json:"coverage"`
		} `json:"summary"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", sessions[0].ID)), &cost)
	if cost.Summary.Coverage.Priced != 3 {
		t.Fatalf("imported usage not priced: %+v", cost)
	}

	// Re-import is a no-op.
	out = mustInvoke(t, root, "", "--json", "import", "claude", "--projects-dir", projects, "--cwd", "/work/proj")
	json.Unmarshal([]byte(out), &result)
	if result.Conversations[0].Status != "unchanged" || result.Conversations[0].Recorded != 0 {
		t.Fatalf("re-import: %s", out)
	}
	if v := mustInvoke(t, root, "", "verify"); !strings.Contains(v, "intact") {
		t.Fatal(v)
	}
}

func TestImportSkipsLiveCapturedAndActiveConversations(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	projects := fixtureTranscripts(t)
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	// The same conversation was captured live by hooks.
	mustInvoke(t, root, `{"hook_event_name":"SessionStart","session_id":"conv-1","source":"startup"}`, "hook", "claude")
	out := mustInvoke(t, root, "", "--json", "import", "claude", "--projects-dir", projects, "--cwd", "/work/proj")
	if !strings.Contains(out, `"status":"live_captured"`) {
		t.Fatalf("live conversation re-imported: %s", out)
	}
	// A transcript still being written is skipped unless asked.
	fresh := t.TempDir()
	root2 := t.TempDir()
	mustInvoke(t, root2, "", "init", "--storage-only")
	main := filepath.Join(projects, "-work-proj", "conv-1.jsonl")
	data, _ := os.ReadFile(main)
	activePath := filepath.Join(fresh, "-work-proj", "conv-1.jsonl")
	os.MkdirAll(filepath.Dir(activePath), 0700)
	os.WriteFile(activePath, data, 0600)
	out = mustInvoke(t, root2, "", "--json", "import", "claude", "--projects-dir", fresh, "--cwd", "/work/proj")
	if !strings.Contains(out, `"status":"active"`) {
		t.Fatalf("active transcript imported: %s", out)
	}
	out = mustInvoke(t, root2, "", "--json", "import", "claude", "--projects-dir", fresh, "--cwd", "/work/proj", "--include-active")
	if !strings.Contains(out, `"status":"imported"`) {
		t.Fatalf("--include-active ignored: %s", out)
	}
	var sessions []model.Session
	json.Unmarshal([]byte(mustInvoke(t, root2, "", "--json", "sessions")), &sessions)
	if len(sessions) != 1 || sessions[0].EndedAt != "" {
		t.Fatalf("an active conversation must not be marked ended: %+v", sessions)
	}
	_ = fmt.Sprint
}
