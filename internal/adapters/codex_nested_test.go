package adapters

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Imported Codex tool calls read as Codex's hooks present them, and code
// mode's nested calls (shaped as observed in codex 0.153 rollouts: only an
// item_completed with an "exec-<uuid>" ID) become actions of their own.
func TestCodexImportNamesToolsAsHooksAndKeepsNestedCalls(t *testing.T) {
	lines := []string{
		`{"timestamp":"2026-12-10T10:00:00.000Z","type":"session_meta","payload":{"id":"th","cwd":"/w"}}`,
		// exec_command, its output and its completed item (same call ID).
		`{"timestamp":"2026-12-10T10:00:01.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"go test ./...\",\"workdir\":\"/w\"}"}}`,
		`{"timestamp":"2026-12-10T10:00:02.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"c1","source":"agent","status":"failed","command":["/bin/zsh","-lc","go test ./..."],"exit_code":1,"duration":{"secs":0,"nanos":2000}},"started_at_ms":1796896801000,"completed_at_ms":1796896802000}}`,
		`{"timestamp":"2026-12-10T10:00:02.100Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c1","output":"FAIL"}}`,
		// An MCP namespace with a trailing underscore, as hooks join it.
		`{"timestamp":"2026-12-10T10:00:03.000Z","type":"response_item","payload":{"type":"function_call","namespace":"mcp__docs_","name":"_search","call_id":"c2","arguments":"{\"q\":\"x\"}"}}`,
		`{"timestamp":"2026-12-10T10:00:04.000Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","id":"c2","server":"docs","tool":"search","status":"completed","result":{"isError":false,"content":[]},"duration":{"secs":1,"nanos":250000000}},"started_at_ms":1796896803000,"completed_at_ms":1796896804250}}`,
		`{"timestamp":"2026-12-10T10:00:04.300Z","type":"response_item","payload":{"type":"function_call_output","call_id":"c2","output":"hit"}}`,
		// Code mode: the script's own call, then what it ran.
		`{"timestamp":"2026-12-10T10:00:05.000Z","type":"response_item","payload":{"type":"custom_tool_call","name":"exec","call_id":"c3","input":"await tools.exec_command({cmd:'curl -s https://api.example.test/v1'})"}}`,
		`{"timestamp":"2026-12-10T10:00:06.500Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-1","source":"unified_exec_startup","status":"completed","command":["/bin/bash","-c","curl -s https://api.example.test/v1"],"cwd":"/w","aggregated_output":"refused","exit_code":7,"duration":{"secs":0,"nanos":2584}},"started_at_ms":1796896806000,"completed_at_ms":1796896806400}}`,
		`{"timestamp":"2026-12-10T10:00:06.700Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","id":"exec-2","server":"codex_apps","tool":"plugins.get","arguments":{"ref":"p"},"status":"completed","result":{"isError":true,"content":[{"type":"text","text":"denied"}]},"duration":{"secs":0,"nanos":500000000}},"started_at_ms":1796896806500,"completed_at_ms":1796896806600}}`,
		// The user's own shell command is not an agent tool call.
		`{"timestamp":"2026-12-10T10:00:06.800Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"u-1","source":"user_shell","status":"completed","command":["ls"],"exit_code":0},"started_at_ms":1796896806700,"completed_at_ms":1796896806800}}`,
		`{"timestamp":"2026-12-10T10:00:07.000Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c3","output":"done"}}`,
	}
	path := filepath.Join(t.TempDir(), "rollout-x.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tr, err := ReadCodexRollout(path)
	if err != nil {
		t.Fatal(err)
	}
	type post struct {
		ToolName   string          `json:"tool_name"`
		ToolInput  json.RawMessage `json:"tool_input"`
		DurationMS *float64        `json:"duration_ms"`
		Response   struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError  *bool `json:"isError"`
			ExitCode *int  `json:"exit_code"`
		} `json:"tool_response"`
	}
	pre, res := map[string]post{}, map[string]post{}
	var order []string
	for _, in := range tr.Inputs {
		var p post
		if err := json.Unmarshal(in.Payload, &p); err != nil {
			t.Fatal(err)
		}
		switch in.Type {
		case "PreToolUse":
			pre[in.ToolCallID] = p
			order = append(order, in.ToolCallID)
			if in.ToolName != p.ToolName {
				t.Errorf("%s: event tool %q, payload %q", in.ToolCallID, in.ToolName, p.ToolName)
			}
		case "PostToolUse":
			res[in.ToolCallID] = p
		}
	}
	if got := strings.Join(order, ","); got != "c1,c2,c3,exec-1,exec-2" || tr.ToolCalls != 5 {
		t.Fatalf("calls %s (%d); want the user's shell skipped and nested calls in time order", got, tr.ToolCalls)
	}
	check := func(id, tool, input string, failed bool, exit int, output string, duration float64) {
		t.Helper()
		p, r := pre[id], res[id]
		if p.ToolName != tool || string(p.ToolInput) != input {
			t.Errorf("%s: %s %s", id, p.ToolName, p.ToolInput)
		}
		if r.Response.IsError == nil || *r.Response.IsError != failed {
			t.Errorf("%s: isError %v", id, r.Response.IsError)
		}
		if (exit < 0) != (r.Response.ExitCode == nil) || r.Response.ExitCode != nil && *r.Response.ExitCode != exit {
			t.Errorf("%s: exit %v", id, r.Response.ExitCode)
		}
		if len(r.Response.Content) != 1 || r.Response.Content[0].Text != output {
			t.Errorf("%s: output %+v", id, r.Response.Content)
		}
		if (duration < 0) != (r.DurationMS == nil) || r.DurationMS != nil && *r.DurationMS != duration {
			t.Errorf("%s: duration %v", id, r.DurationMS)
		}
	}
	check("c1", "Bash", `{"command":"go test ./...","workdir":"/w"}`, true, 1, "FAIL", -1)
	check("c2", "mcp__docs__search", `{"q":"x"}`, false, -1, "hit", 1250)
	check("exec-1", "Bash", `{"command":"curl -s https://api.example.test/v1","cwd":"/w"}`, true, 7, "refused", -1)
	check("exec-2", "mcp__codex_apps__plugins_get", `{"ref":"p"}`, true, -1, "denied", 500)
	for _, in := range tr.Inputs {
		if in.ToolCallID == "exec-1" && in.Type == "PreToolUse" && in.ReceivedAt != "2026-12-10T10:00:06.000Z" {
			t.Errorf("nested call starts at its item's start, got %s", in.ReceivedAt)
		}
	}
}
