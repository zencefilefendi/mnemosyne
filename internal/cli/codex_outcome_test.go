package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Codex's PostToolUse hook gives a command's output text only (observed
// live with codex-cli 0.178: "tool_response":"ls: …: No such file…"), so a
// failing command looked like a success. Its rollout's completed items carry
// the exit code; the Stop harvest records them as each call's outcome.
func TestCodexHooksHarvestToolOutcomes(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	rollout := filepath.Join(t.TempDir(), "rollout-2026-12-17T10-00-00-thread.jsonl")
	lines := []string{
		`{"timestamp":"2026-12-17T10:00:00.000Z","type":"session_meta","payload":{"id":"thread-1","cwd":"/w","model_provider":"openai"}}`,
		`{"timestamp":"2026-12-17T10:00:02.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"call_ok","source":"unified_exec_startup","status":"completed","command":["/bin/zsh","-lc","echo hi"],"cwd":"/w","aggregated_output":"hi","exit_code":0}}}`,
		`{"timestamp":"2026-12-17T10:00:03.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"call_bad","source":"unified_exec_startup","status":"failed","command":["/bin/zsh","-lc","ls /nope"],"cwd":"/w","aggregated_output":"SECRET OUTPUT","exit_code":1}}}`,
		// A code-mode nested call that no hook presented, and the user's own command.
		`{"timestamp":"2026-12-17T10:00:04.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","id":"exec-1","server":"docs","tool":"search","arguments":{"q":"x"},"status":"completed","result":{"isError":true,"content":[]},"duration":{"secs":0,"nanos":250000000}}}}`,
		`{"timestamp":"2026-12-17T10:00:05.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"u-1","source":"user_shell","status":"completed","command":["ls"],"exit_code":0}}}`,
	}
	os.WriteFile(rollout, []byte(strings.Join(lines, "\n")+"\n"), 0600)
	hook := func(fields map[string]any) {
		t.Helper()
		base := map[string]any{"session_id": "thread-1", "turn_id": "t1", "transcript_path": rollout, "cwd": root, "model": "gpt-5.5"}
		for k, v := range fields {
			base[k] = v
		}
		raw, _ := json.Marshal(base)
		mustInvoke(t, root, string(raw), "hook", "codex")
	}
	hook(map[string]any{"hook_event_name": "SessionStart", "source": "startup"})
	for _, c := range []struct{ id, command, output string }{{"call_ok", "echo hi", "hi\n"}, {"call_bad", "ls /nope", "ls: /nope: No such file or directory\n"}} {
		hook(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "tool_use_id": c.id, "tool_input": map[string]any{"command": c.command}})
		hook(map[string]any{"hook_event_name": "PostToolUse", "tool_name": "Bash", "tool_use_id": c.id, "tool_input": map[string]any{"command": c.command}, "tool_response": c.output})
	}
	hook(map[string]any{"hook_event_name": "Stop"})
	hook(map[string]any{"hook_event_name": "Stop"}) // nothing new
	if events := mustInvoke(t, root, "", "--json", "events", "--limit", "1000"); strings.Contains(events, "SECRET OUTPUT") {
		t.Fatal("a completed item's output was copied")
	}
	var actions []struct {
		CallID    string   `json:"tool_call_id"`
		Tool      string   `json:"tool_name"`
		State     string   `json:"state"`
		ToolError *bool    `json:"tool_error"`
		ExitCode  *int     `json:"exit_code"`
		Duration  *float64 `json:"reported_duration_ms"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions")), &actions)
	got := []string{}
	for _, a := range actions {
		s := a.CallID + ":" + a.Tool + ":" + a.State
		if a.ToolError != nil {
			s += map[bool]string{true: ":failed", false: ":ok"}[*a.ToolError]
		}
		if a.ExitCode != nil {
			s += fmt.Sprintf(":exit=%d", *a.ExitCode)
		}
		if a.Duration != nil {
			s += fmt.Sprintf(":%gms", *a.Duration)
		}
		got = append(got, s)
	}
	want := "call_ok:Bash:result_observed:ok:exit=0 call_bad:Bash:result_observed:failed:exit=1 exec-1:mcp__docs__search:result_observed:failed:250ms"
	if strings.Join(got, " ") != want {
		t.Fatalf("actions:\n got %v\nwant %v", got, want)
	}
	// The failure now reaches analysis, with the output the hook recorded.
	if out := mustInvoke(t, root, "", "errors"); !strings.Contains(out, "ls") || !strings.Contains(out, "1 failures") && !strings.Contains(out, "behind 1 failure") {
		t.Fatalf("errors:\n%s", out)
	}
}
