package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func claudeUsageLine(id, model, usage string) string {
	return `{"type":"assistant","requestId":"req_` + id + `","timestamp":"2026-12-15T10:00:00Z","message":{"id":"` + id + `","model":"` + model + `","role":"assistant","content":[{"type":"text","text":"reply"}],"usage":` + usage + `}}` + "\n"
}

type claudeCost struct {
	Summary struct {
		Coverage struct {
			Responses int `json:"responses"`
			Priced    int `json:"priced"`
			Partial   int `json:"partial"`
		} `json:"coverage"`
		KnownTokens struct {
			CacheWrite   string `json:"cache_write"`
			CacheWrite1h string `json:"cache_write_1h"`
		} `json:"known_tokens"`
		Amounts []struct {
			Currency string `json:"currency"`
			Value    string `json:"value"`
		} `json:"calculated_api_equivalent"`
		Issues []struct {
			Issue string `json:"issue"`
		} `json:"issues"`
	} `json:"summary"`
}

func TestClaudeHooksRecordActionsUsageAndCostOnce(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	transcript := filepath.Join(t.TempDir(), "conversation.jsonl")
	// msg_1: 5m and 1h writes split exactly. msg_2: fast mode, valued only partially.
	lines := claudeUsageLine("msg_1", "claude-opus-5-5", `{"input_tokens":1000,"cache_read_input_tokens":2000,"cache_creation_input_tokens":300,"cache_creation":{"ephemeral_5m_input_tokens":100,"ephemeral_1h_input_tokens":200},"output_tokens":400,"service_tier":"standard","speed":"standard","inference_geo":"global","server_tool_use":{"web_search_requests":0}}`) +
		claudeUsageLine("msg_2", "claude-opus-5-5", `{"input_tokens":10,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":20,"service_tier":"standard","speed":"fast"}`)
	if err := os.WriteFile(transcript, []byte(lines), 0600); err != nil {
		t.Fatal(err)
	}
	hook := func(event string, fields string) {
		t.Helper()
		raw := `{"hook_event_name":"` + event + `","session_id":"conv","transcript_path":` + jsonString(transcript) + `,"cwd":"/w"` + fields + `}`
		if out := mustInvoke(t, root, raw, "--json", "hook", "claude"); out != "" {
			t.Fatalf("hook wrote to Claude's context: %q", out)
		}
	}
	hook("SessionStart", `,"source":"startup"`)
	hook("UserPromptSubmit", `,"prompt":"do it","prompt_id":"p1"`)
	hook("PreToolUse", `,"prompt_id":"p1","tool_name":"Bash","tool_use_id":"toolu_ok","tool_input":{"command":"cat a.txt"}`)
	hook("PostToolUse", `,"prompt_id":"p1","tool_name":"Bash","tool_use_id":"toolu_ok","tool_input":{"command":"cat a.txt"},"tool_response":{"stdout":"hello"},"duration_ms":12`)
	hook("PreToolUse", `,"prompt_id":"p1","tool_name":"Bash","tool_use_id":"toolu_bad","tool_input":{"command":"cat missing"}`)
	hook("PostToolUseFailure", `,"prompt_id":"p1","tool_name":"Bash","tool_use_id":"toolu_bad","tool_input":{"command":"cat missing"},"error":"Exit code 1","duration_ms":5`)
	hook("Stop", `,"prompt_id":"p1","stop_hook_active":false`)
	hook("Stop", `,"prompt_id":"p1","stop_hook_active":false`) // Repeated delivery.

	var sessions []model.Session
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &sessions); err != nil || len(sessions) != 1 {
		t.Fatalf("sessions: %v %s", err, mustInvoke(t, root, "", "sessions"))
	}
	session := sessions[0].ID

	var actions []model.Action
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions", "--session", session)), &actions); err != nil {
		t.Fatal(err)
	}
	if len(actions) != 2 {
		t.Fatalf("actions: %+v", actions)
	}
	byCall := map[string]model.Action{}
	for _, a := range actions {
		byCall[a.ToolCallID] = a
		if a.Channel != "claude_hook" || a.State != "result_observed" || a.ToolName != "Bash" {
			t.Fatalf("action: %+v", a)
		}
	}
	if e := byCall["toolu_ok"].ToolError; e == nil || *e {
		t.Fatalf("PostToolUse not recorded as success: %+v", byCall["toolu_ok"])
	}
	if e := byCall["toolu_bad"].ToolError; e == nil || !*e {
		t.Fatalf("PostToolUseFailure not recorded as error: %+v", byCall["toolu_bad"])
	}
	if d := byCall["toolu_ok"].ReportedDurationMS; d == nil || *d != 12 {
		t.Fatalf("duration: %+v", byCall["toolu_ok"])
	}
	var detail model.ActionDetail
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "action", "--output", byCall["toolu_bad"].ID)), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Output == nil || detail.Output.Text != "Exit code 1" {
		t.Fatalf("failure output: %+v", detail.Output)
	}

	// Resume opens a new execution of the same conversation; with the cursor
	// lost, replayed usage must still not be counted again.
	hook("SessionEnd", `,"reason":"other"`)
	if err := os.RemoveAll(filepath.Join(root, ".mnemo", "cursors")); err != nil {
		t.Fatal(err)
	}
	hook("SessionStart", `,"source":"resume"`)
	hook("Stop", `,"stop_hook_active":false`)
	var events []model.Event
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "events", "--limit", "1000")), &events); err != nil {
		t.Fatal(err)
	}
	usage := 0
	for _, e := range events {
		if e.Type == "assistant_usage" {
			usage++
			if strings.Contains(string(e.Payload), "reply") {
				t.Fatal("assistant content stored with usage")
			}
		}
	}
	if usage != 2 {
		t.Fatalf("usage stored %d times, want once per response", usage)
	}

	var report claudeCost
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", session)), &report); err != nil {
		t.Fatal(err)
	}
	c := report.Summary
	if c.Coverage.Responses != 2 || c.Coverage.Priced != 1 || c.Coverage.Partial != 1 {
		t.Fatalf("coverage: %+v issues=%+v", c.Coverage, c.Issues)
	}
	if c.KnownTokens.CacheWrite != "100" || c.KnownTokens.CacheWrite1h != "200" {
		t.Fatalf("cache writes not split by TTL: %+v", c.KnownTokens)
	}
	// Opus 5.5 per million: input 4, cache read 0.20, 5m write 5, 1h write 8, output 20.
	// msg_1: 0.004 + 0.0004 + 0.0005 + 0.0016 + 0.008 = 0.0145
	// msg_2 (partial, fast premium not valued): 0.00004 + 0.0004 = 0.00044
	if len(c.Amounts) != 1 || c.Amounts[0].Currency != "USD" || c.Amounts[0].Value != "0.01494" {
		t.Fatalf("amount: %+v", c.Amounts)
	}
	found := false
	for _, issue := range c.Issues {
		found = found || issue.Issue == "unsupported_speed_premium"
	}
	if !found {
		t.Fatalf("fast mode premium not disclosed: %+v", c.Issues)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
