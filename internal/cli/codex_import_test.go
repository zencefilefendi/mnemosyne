package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A Codex Desktop rollout, shaped as observed (codex 0.153): session_meta,
// developer and injected user context, a UserMessage item, MCP function
// calls (one failing) with completed items, a custom exec tool, reasoning,
// assistant text and token usage records.
func codexFixture(t *testing.T, cwd string) string {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "12", "10")
	os.MkdirAll(dir, 0700)
	lines := []string{
		`{"timestamp":"2026-12-10T10:00:00.000Z","type":"session_meta","payload":{"id":"th-1","session_id":"th-1","timestamp":"2026-12-10T10:00:00.000Z","cwd":` + quote(cwd) + `,"originator":"Codex Desktop","cli_version":"0.153.4","source":"vscode","model_provider":"openai","base_instructions":{"text":"BASE INSTRUCTIONS"}}}`,
		`{"timestamp":"2026-12-10T10:00:00.100Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"DEVELOPER TEXT"}]}}`,
		`{"timestamp":"2026-12-10T10:00:00.200Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>INJECTED</environment_context>"}]}}`,
		`{"timestamp":"2026-12-10T10:00:01.000Z","type":"event_msg","payload":{"type":"item_completed","thread_id":"th-1","turn_id":"t1","item":{"type":"UserMessage","id":"um-1","client_id":"c","content":[{"type":"text","text":"open the dashboard","text_elements":[]}]}}}`,
		`{"timestamp":"2026-12-10T10:00:02.000Z","type":"response_item","payload":{"type":"reasoning","id":"r1","summary":[],"encrypted_content":"ENCRYPTED"}}`,
		`{"timestamp":"2026-12-10T10:00:03.000Z","type":"response_item","payload":{"type":"function_call","id":"fc1","call_id":"call-ok","name":"js","namespace":"mcp__cua_repl","arguments":"{\"code\":\"1+1\"}"}}`,
		`{"timestamp":"2026-12-10T10:00:04.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-ok","output":[{"type":"input_text","text":"2"}]}}`,
		`{"timestamp":"2026-12-10T10:00:04.100Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","id":"call-ok","server":"cua_repl","tool":"js","arguments":{},"status":"completed","result":{"isError":false},"duration":{"secs":1,"nanos":500000000}}}}`,
		`{"timestamp":"2026-12-10T10:00:05.000Z","type":"response_item","payload":{"type":"function_call","id":"fc2","call_id":"call-bad","name":"js","namespace":"mcp__cua_repl","arguments":"{\"code\":\"throw 1\"}"}}`,
		`{"timestamp":"2026-12-10T10:00:06.000Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-bad","output":[{"type":"input_text","text":"Uncaught 1"}]}}`,
		`{"timestamp":"2026-12-10T10:00:06.100Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"McpToolCall","id":"call-bad","server":"cua_repl","tool":"js","status":"failed","result":{},"duration":{}}}}`,
		`{"timestamp":"2026-12-10T10:00:07.000Z","type":"response_item","payload":{"type":"custom_tool_call","id":"ct1","call_id":"call-exec","name":"exec","input":"ls -la","status":"completed"}}`,
		// Code mode ran a command for that script: a nested call, seen only as its item.
		`{"timestamp":"2026-12-10T10:00:07.900Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-9","source":"unified_exec_startup","status":"completed","command":["/bin/zsh","-lc","go vet ./..."],"cwd":"/w","aggregated_output":"vet: bad","exit_code":2,"duration":{"secs":0,"nanos":2584}},"started_at_ms":1796896807500,"completed_at_ms":1796896807800}}`,
		`{"timestamp":"2026-12-10T10:00:08.000Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call-exec","output":[{"type":"input_text","text":"total 0"}]}}`,
		`{"timestamp":"2026-12-10T10:00:09.000Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"ASSISTANT REPLY"}]}}`,
		`{"timestamp":"2026-12-10T10:00:09.500Z","type":"token_usage_record","payload":{"thread_id":"th-1","turn_id":"t1","session_id":"th-1","root_turn_id":"t1","response_id":"resp_1","model":"gpt-5.5","usage":{"input_tokens":1000,"cached_input_tokens":400,"cache_write_input_tokens":0,"output_tokens":300,"reasoning_output_tokens":50,"total_tokens":1300},"turn_token_usage":{},"thread_token_usage":{}}}`,
	}
	path := filepath.Join(dir, "rollout-2026-12-10T10-00-00-th-1.jsonl")
	os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600)
	// A thread from another project is not imported.
	other := strings.Replace(lines[0], quote(cwd), `"/elsewhere"`, 1)
	os.WriteFile(filepath.Join(dir, "rollout-other.jsonl"), []byte(other+"\n"), 0600)
	old := time.Now().Add(-time.Hour)
	os.Chtimes(path, old, old)
	return home
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestImportCodexRollouts(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	home := codexFixture(t, root)
	if out := mustInvoke(t, root, "", "import", "codex", "--codex-home", home, "--dry-run"); !strings.Contains(out, "1 would be imported") {
		t.Fatal(out)
	}
	if out := mustInvoke(t, root, "", "import", "codex", "--codex-home", home); !strings.Contains(out, "Conversations: 1 imported") {
		t.Fatal(out)
	}
	events := mustInvoke(t, root, "", "--json", "events", "--limit", "1000")
	for _, private := range []string{"BASE INSTRUCTIONS", "DEVELOPER TEXT", "INJECTED", "ENCRYPTED", "ASSISTANT REPLY"} {
		if strings.Contains(events, private) {
			t.Fatalf("%q was imported", private)
		}
	}
	if !strings.Contains(events, "open the dashboard") {
		t.Fatal("the user's prompt was not imported")
	}
	var actions []struct {
		ID        string   `json:"id"`
		Tool      string   `json:"tool_name"`
		State     string   `json:"state"`
		ToolError *bool    `json:"tool_error"`
		Duration  *float64 `json:"reported_duration_ms"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions")), &actions)
	got := []string{}
	for _, a := range actions {
		outcome := "unknown"
		if a.ToolError != nil {
			outcome = map[bool]string{true: "failed", false: "ok"}[*a.ToolError]
		}
		got = append(got, a.Tool+":"+a.State+":"+outcome)
	}
	want := "mcp__cua_repl__js:result_observed:ok mcp__cua_repl__js:result_observed:failed exec:result_observed:unknown Bash:result_observed:failed"
	if strings.Join(got, " ") != want {
		t.Fatalf("actions:\n got %v\nwant %v", got, want)
	}
	// Codex's own duration for the MCP call; none for an item that gave none.
	if actions[0].Duration == nil || *actions[0].Duration != 1500 || actions[1].Duration != nil {
		t.Fatalf("reported durations: %v %v", actions[0].Duration, actions[1].Duration)
	}
	// The nested command is analyzed as the command it ran.
	if out := mustInvoke(t, root, "", "errors"); !strings.Contains(out, "go vet") {
		t.Fatalf("errors should name the nested command:\n%s", out)
	}
	var detail struct {
		Output struct {
			Text string `json:"text"`
		} `json:"output"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "action", "--output", actions[1].ID)), &detail)
	if detail.Output.Text != "Uncaught 1" {
		t.Fatalf("failure output: %q", detail.Output.Text)
	}
	var sessions []struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &sessions)
	var c struct {
		Summary struct {
			Calculated []struct {
				Value string `json:"value"`
			} `json:"calculated_api_equivalent"`
		} `json:"summary"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", sessions[0].ID)), &c)
	// gpt-5.5 short: 600 x 5 + 400 x 0.50 + 300 x 30 per million.
	if len(c.Summary.Calculated) != 1 || c.Summary.Calculated[0].Value != "0.0122" {
		t.Fatalf("cost: %+v", c.Summary)
	}
	if out := mustInvoke(t, root, "", "import", "codex", "--codex-home", home); !strings.Contains(out, "Events recorded: 0") {
		t.Fatal(out)
	}
}

func TestImportCodexSkipsLiveThreads(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	home := codexFixture(t, root)
	mustInvoke(t, root, `{"hook_event_name":"SessionStart","session_id":"th-1","source":"startup","cwd":"/x"}`, "hook", "codex")
	if out := mustInvoke(t, root, "", "import", "codex", "--codex-home", home); !strings.Contains(out, "1 already captured live") {
		t.Fatal(out)
	}
	if out := mustInvoke(t, root, "", "import", "codex", "--codex-home", t.TempDir()); !strings.Contains(out, "No rollouts matched") {
		t.Fatal(out)
	}
}

func TestDoctorCountsImportableHistory(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	t.Setenv("CODEX_HOME", codexFixture(t, root))
	t.Setenv("GEMINI_CLI_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	out := mustInvoke(t, root, "", "doctor")
	if !strings.Contains(out, "claude=0 gemini=0 codex=1 conversations") {
		t.Fatal(out)
	}
	t.Setenv("CODEX_HOME", t.TempDir())
	if out := mustInvoke(t, root, "", "doctor"); strings.Contains(out, "History on this machine") {
		t.Fatalf("nothing importable, but: %s", out)
	}
}
