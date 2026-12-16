package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

// Claude Code (and Codex) send PermissionRequest without tool_use_id. The
// sequence below is the one a live Claude Code session produced: two calls
// gated by a permission prompt and never run, then one allowed call.
func TestPermissionRequestsJoinTheirCall(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	hook := func(event, id, command string, extra map[string]any) {
		t.Helper()
		p := map[string]any{"hook_event_name": event, "session_id": "conv", "cwd": root, "tool_name": "Bash",
			"tool_input": map[string]any{"command": command, "description": "run it"}}
		if id != "" {
			p["tool_use_id"] = id
		}
		for k, v := range extra {
			p[k] = v
		}
		raw, _ := json.Marshal(p)
		mustInvoke(t, root, string(raw), "hook", "claude")
	}
	hook("SessionStart", "", "", map[string]any{"source": "startup"})
	hook("PreToolUse", "t1", `python3 hello.py; echo "exit=$?"`, nil)
	hook("PermissionRequest", "", `python3 hello.py; echo "exit=$?"`, map[string]any{"permission_suggestions": []any{}})
	hook("PreToolUse", "t2", "python3 missing.py", nil)
	hook("PermissionRequest", "", "python3 missing.py", nil)
	hook("PreToolUse", "t3", "python3 hello.py", nil)
	hook("PostToolUse", "t3", "python3 hello.py", map[string]any{"tool_response": map[string]any{"stdout": "hello"}})
	// A prompt for a call that already finished joins nothing new.
	hook("PermissionRequest", "", "python3 hello.py", nil)
	var actions []struct {
		CallID   string `json:"tool_call_id"`
		State    string `json:"state"`
		Evidence []struct {
			Type string `json:"type"`
		} `json:"evidence"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions")), &actions)
	got := []string{}
	for _, a := range actions {
		types := []string{}
		for _, e := range a.Evidence {
			types = append(types, e.Type)
		}
		got = append(got, a.CallID+":"+a.State+":"+strings.Join(types, "+"))
	}
	want := "t1:proposed:PreToolUse+PermissionRequest t2:proposed:PreToolUse+PermissionRequest t3:result_observed:PreToolUse+PostToolUse :proposed:PermissionRequest"
	if strings.Join(got, " ") != want {
		t.Fatalf("actions:\n got %v\nwant %v", got, want)
	}
}
