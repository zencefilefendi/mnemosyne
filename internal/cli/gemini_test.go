package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/spool"
)

// Gemini CLI hooks as Gemini CLI 0.6x emits them (field names from its
// HookEventHandler), with the chat recording it appends.
func TestGeminiHooksPairCallsAndHarvestUsage(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	transcript := filepath.Join(t.TempDir(), "session-abc.jsonl")
	hook := func(event string, fields map[string]any) {
		t.Helper()
		payload := map[string]any{"session_id": "conv-1", "transcript_path": transcript, "cwd": root,
			"hook_event_name": event, "timestamp": "2026-12-15T10:00:00.000Z"}
		for k, v := range fields {
			payload[k] = v
		}
		raw, _ := json.Marshal(payload)
		if out := mustInvoke(t, root, string(raw), "hook", "gemini"); out != "" {
			t.Fatalf("hook wrote to stdout: %q", out)
		}
	}
	write := func(lines ...string) {
		f, _ := os.OpenFile(transcript, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		for _, l := range lines {
			f.WriteString(l + "\n")
		}
		f.Close()
	}
	ls := map[string]any{"command": "ls -la"}
	hook("SessionStart", map[string]any{"source": "startup"})
	hook("BeforeAgent", map[string]any{"prompt": "list files twice"})
	// Two identical calls, then their results: k-th start pairs with k-th end.
	hook("BeforeTool", map[string]any{"tool_name": "run_shell_command", "tool_input": ls})
	hook("BeforeTool", map[string]any{"tool_name": "run_shell_command", "tool_input": ls})
	hook("AfterTool", map[string]any{"tool_name": "run_shell_command", "tool_input": ls, "tool_response": map[string]any{"llmContent": "first", "returnDisplay": "first"}})
	hook("AfterTool", map[string]any{"tool_name": "run_shell_command", "tool_input": ls, "tool_response": map[string]any{"llmContent": "second", "returnDisplay": "second"}})
	read := map[string]any{"file_path": "/nope.txt"}
	hook("BeforeTool", map[string]any{"tool_name": "read_file", "tool_input": read})
	hook("AfterTool", map[string]any{"tool_name": "read_file", "tool_input": read, "tool_response": map[string]any{
		"llmContent": "", "returnDisplay": "", "error": map[string]any{"type": "file_not_found", "message": "File not found: /nope.txt"}}})
	// The response is recorded first, its tokens appended later (same id).
	write(`{"sessionId":"conv-1","projectHash":"x","startTime":"2026-12-15T10:00:00.000Z","messages":[]}`,
		`{"id":"u1","timestamp":"2026-12-15T10:00:00.000Z","type":"user","content":"SECRET PROMPT COPY"}`,
		`{"id":"m1","timestamp":"2026-12-15T10:00:01.000Z","type":"gemini","content":"REPLY TEXT","model":"gemini-3.1-pro-preview"}`,
		`{"id":"m1","timestamp":"2026-12-15T10:00:01.000Z","type":"gemini","content":"REPLY TEXT","model":"gemini-3.1-pro-preview","tokens":{"input":1000,"output":50,"cached":400,"thoughts":30,"tool":20,"total":1100}}`,
		`{"$set":{"lastUpdated":"2026-12-15T10:00:02.000Z"}}`)
	hook("AfterAgent", map[string]any{"prompt": "list files twice", "prompt_response": "REPLY TEXT", "stop_hook_active": false})
	hook("AfterAgent", map[string]any{"prompt": "again", "prompt_response": "REPLY TEXT"}) // nothing new: no duplicate usage

	events := mustInvoke(t, root, "", "--json", "events", "--limit", "1000")
	for _, private := range []string{"REPLY TEXT", "SECRET PROMPT COPY"} {
		if strings.Contains(events, private) {
			t.Fatalf("%q was stored", private)
		}
	}
	var actions []struct {
		ID        string `json:"id"`
		Tool      string `json:"tool_name"`
		State     string `json:"state"`
		ToolError *bool  `json:"tool_error"`
		CallID    string `json:"tool_call_id"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions")), &actions)
	if len(actions) != 3 {
		t.Fatalf("want 3 paired actions, got %+v", actions)
	}
	outputs := []string{}
	for _, a := range actions {
		if a.State != "result_observed" {
			t.Fatalf("unpaired action: %+v", a)
		}
		var d struct {
			Output struct {
				Text string `json:"text"`
			} `json:"output"`
		}
		json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "action", "--output", a.ID)), &d)
		outputs = append(outputs, fmt.Sprintf("%s:%v:%s", a.Tool, *a.ToolError, d.Output.Text))
	}
	// Two open starts with identical inputs are indistinguishable: either
	// may take either result. Compare the outcomes, not their order.
	sort.Strings(outputs)
	want := "read_file:true:File not found: /nope.txt run_shell_command:false:first run_shell_command:false:second"
	if strings.Join(outputs, " ") != want {
		t.Fatalf("pairing/outcome:\n got %v\nwant %v", outputs, want)
	}
	var sessions []struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &sessions)
	var c struct {
		Records []struct {
			Provider string           `json:"provider"`
			Model    string           `json:"model"`
			State    string           `json:"state"`
			Usage    map[string]int64 `json:"usage"`
		} `json:"records"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", sessions[0].ID, "--details")), &c)
	if len(c.Records) != 1 {
		t.Fatalf("usage records: %+v", c.Records)
	}
	r := c.Records[0]
	// input = prompt - cached + tool; output = candidates + thoughts.
	if r.Provider != "google" || r.Model != "gemini-3.1-pro-preview" || r.State != "completed" ||
		r.Usage["input"] != 620 || r.Usage["cache_read"] != 400 || r.Usage["output"] != 80 || r.Usage["reasoning"] != 30 || r.Usage["cache_write"] != 0 {
		t.Fatalf("gemini usage: %+v", r)
	}
	var priced struct {
		Summary struct {
			Calculated []struct {
				Currency string `json:"currency"`
				Value    string `json:"value"`
			} `json:"calculated_api_equivalent"`
		} `json:"summary"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", sessions[0].ID)), &priced)
	// 620 × $2 + 400 × $0.20 + 80 × $12 per million (3.1 Pro, short prompt).
	if len(priced.Summary.Calculated) != 1 || priced.Summary.Calculated[0].Value != "0.00228" {
		t.Fatalf("gemini pricing: %+v", priced.Summary)
	}
	// An atomic rewrite (new inode, same content) re-reads; IDs deduplicate.
	data, _ := os.ReadFile(transcript)
	os.Remove(transcript)
	os.WriteFile(transcript, data, 0600)
	hook("SessionEnd", map[string]any{"reason": "exit"})
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", sessions[0].ID, "--details")), &c)
	if len(c.Records) != 1 {
		t.Fatalf("rewrite duplicated usage: %d records", len(c.Records))
	}
	summary := mustInvoke(t, root, "", "summary", sessions[0].ID)
	if !strings.Contains(summary, "ended") && !strings.Contains(summary, "end") {
		t.Fatalf("session end not recognized:\n%s", summary)
	}
}

func TestAttachGeminiWritesProjectHooksInMilliseconds(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	os.MkdirAll(filepath.Join(root, ".gemini"), 0700)
	os.WriteFile(filepath.Join(root, ".gemini", "settings.json"), []byte(`{"model":{"name":"gemini-2.5-pro"},"hooks":{"BeforeTool":[{"matcher":"x","hooks":[{"type":"command","command":"mine"}]}]}}`), 0600)
	out := mustInvoke(t, root, "", "attach", "gemini")
	if !strings.Contains(out, "trusted folders") {
		t.Fatal(out)
	}
	data, _ := os.ReadFile(filepath.Join(root, ".gemini", "settings.json"))
	var settings struct {
		Model json.RawMessage `json:"model"`
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil || len(settings.Model) == 0 {
		t.Fatalf("settings: %v %s", err, data)
	}
	for _, event := range []string{"SessionStart", "SessionEnd", "BeforeAgent", "AfterAgent", "BeforeTool", "AfterTool", "PreCompress"} {
		groups := settings.Hooks[event]
		last := groups[len(groups)-1].Hooks[0]
		if !strings.Contains(last.Command, "gemini") || last.Timeout < 1000 {
			t.Fatalf("%s: %+v", event, last)
		}
	}
	if len(settings.Hooks["BeforeTool"]) != 2 || settings.Hooks["BeforeTool"][0].Hooks[0].Command != "mine" {
		t.Fatal("existing hooks were not preserved")
	}
	for _, skipped := range []string{"AfterModel", "BeforeModel", "BeforeToolSelection"} {
		if settings.Hooks[skipped] != nil {
			t.Fatalf("%s must not be hooked: it repeats the whole request", skipped)
		}
	}
	mustInvoke(t, root, "", "attach", "gemini")
	again, _ := os.ReadFile(filepath.Join(root, ".gemini", "settings.json"))
	if string(again) != string(data) {
		t.Fatal("attach is not idempotent")
	}
}

func TestOpencodeSpoolDrainsIntoActions(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	env := spool.Envelope{Harness: "opencode", Session: "exec", SourceSession: "oc", Cwd: root}
	for _, payload := range []string{
		`{"type":"session.created","sessionID":"oc"}`,
		`{"type":"tool.execute.before","sessionID":"oc","tool":"bash","callID":"c1","args":{"command":"false"}}`,
		`{"type":"tool.error","sessionID":"oc","tool":"bash","callID":"c1","input":{"command":"false"},"error":"exit 1","time":{"start":1,"end":21}}`,
		`{"type":"session.error","sessionID":"oc","error":"APIError"}`,
	} {
		if _, err := spool.WriteEnvelope(root, env, []byte(payload), time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	mustInvoke(t, root, "", "drain", "--wait")
	var actions []struct {
		Tool      string   `json:"tool_name"`
		ToolError *bool    `json:"tool_error"`
		Duration  *float64 `json:"reported_duration_ms"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions")), &actions)
	if len(actions) != 1 || actions[0].Tool != "bash" || !*actions[0].ToolError || *actions[0].Duration != 20 {
		t.Fatalf("%+v", actions)
	}
	if out := mustInvoke(t, root, "", "summary", "exec"); !strings.Contains(out, "failed") && !strings.Contains(out, "error") {
		t.Fatalf("session error not surfaced:\n%s", out)
	}
	if out := mustInvoke(t, root, "", "--json", "doctor"); !strings.Contains(out, `"opencode"`) {
		t.Fatal("doctor does not report opencode")
	}
}

// A call that never reports a result (cancelled, crashed) must not shift
// every later identical call onto the wrong result.
func TestGeminiPairingSurvivesAMissingResult(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	hook := func(event string, fields map[string]any) {
		t.Helper()
		payload := map[string]any{"session_id": "conv", "cwd": root, "hook_event_name": event, "tool_name": "run_shell_command",
			"tool_input": map[string]any{"command": "make test"}}
		for k, v := range fields {
			payload[k] = v
		}
		raw, _ := json.Marshal(payload)
		mustInvoke(t, root, string(raw), "hook", "gemini")
	}
	result := func(text string) map[string]any {
		return map[string]any{"tool_response": map[string]any{"llmContent": text}}
	}
	hook("BeforeTool", nil) // cancelled: no AfterTool
	hook("BeforeTool", nil)
	hook("AfterTool", result("second"))
	hook("BeforeTool", nil)
	hook("AfterTool", result("third"))
	// A result with no open start of its own is its own action.
	hook("AfterTool", map[string]any{"tool_input": map[string]any{"command": "make lint"}, "tool_response": map[string]any{"llmContent": "orphan"}})
	var actions []struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions")), &actions)
	got := []string{}
	for _, a := range actions {
		var d struct {
			Output *struct {
				Text string `json:"text"`
			} `json:"output"`
		}
		json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "action", "--output", a.ID)), &d)
		text := "-"
		if d.Output != nil {
			text = d.Output.Text
		}
		got = append(got, a.State+":"+text)
	}
	want := "started:- result_observed:second result_observed:third result_observed:orphan"
	if strings.Join(got, " ") != want {
		t.Fatalf("pairing:\n got %v\nwant %v", got, want)
	}
}
