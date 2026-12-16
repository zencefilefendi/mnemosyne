package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Codex hooks name the rollout; its token_usage_record lines (codex-rs
// RolloutLine) are harvested at Stop, priced, and never duplicated.
func TestCodexHooksHarvestRolloutUsage(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	rollout := filepath.Join(t.TempDir(), "rollout-2026-12-16T10-00-00-thread.jsonl")
	lines := []string{
		`{"timestamp":"2026-12-16T10:00:00.000Z","type":"session_meta","payload":{"id":"thread-1","session_id":"thread-1","timestamp":"2026-12-16T10:00:00.000Z","cwd":"/w","originator":"codex_cli_rs","cli_version":"0.99.0","model_provider":"openai","base_instructions":{"text":"SECRET INSTRUCTIONS"}}}`,
		`{"timestamp":"2026-12-16T10:00:01.000Z","type":"turn_context","payload":{"turn_id":"t1","cwd":"/w","model":"gpt-4.1-mini"}}`,
		`{"timestamp":"2026-12-16T10:00:02.000Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"REPLY"}]}}`,
		`{"timestamp":"2026-12-16T10:00:03.000Z","type":"token_usage_record","payload":{"thread_id":"thread-1","turn_id":"t1","session_id":"thread-1","root_turn_id":"t1","response_id":"resp_1","model":"gpt-4.1-mini","usage":{"input_tokens":1000,"cached_input_tokens":400,"cache_write_input_tokens":0,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":1300},"turn_token_usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":1300},"thread_token_usage":{"input_tokens":1000,"cached_input_tokens":400,"output_tokens":300,"reasoning_output_tokens":100,"total_tokens":1300}}}`,
	}
	os.WriteFile(rollout, []byte(strings.Join(lines, "\n")+"\n"), 0600)
	hook := func(event string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"hook_event_name": event, "session_id": "thread-1", "turn_id": "t1",
			"transcript_path": rollout, "cwd": root, "model": "gpt-4.1-mini", "source": "startup"})
		if out := mustInvoke(t, root, string(raw), "hook", "codex"); out != "" {
			t.Fatalf("hook wrote to stdout: %q", out)
		}
	}
	hook("SessionStart")
	hook("Stop")
	hook("Stop") // nothing new
	events := mustInvoke(t, root, "", "--json", "events", "--limit", "1000")
	for _, private := range []string{"SECRET INSTRUCTIONS", "REPLY"} {
		if strings.Contains(events, private) {
			t.Fatalf("%q was copied from the rollout", private)
		}
	}
	var sessions []struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &sessions)
	type report struct {
		Records []struct {
			Provider string           `json:"provider"`
			Model    string           `json:"model"`
			Usage    map[string]int64 `json:"usage"`
			Type     string           `json:"identity"`
		} `json:"records"`
		Summary struct {
			Calculated []struct {
				Value string `json:"value"`
			} `json:"calculated_api_equivalent"`
			Assumptions []struct {
				Issue string `json:"issue"`
			} `json:"assumptions"`
		} `json:"summary"`
	}
	var c report
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", sessions[0].ID, "--details")), &c)
	usage := 0
	for _, r := range c.Records {
		if r.Model == "gpt-4.1-mini" && r.Usage != nil {
			usage++
			if r.Provider != "openai" || r.Usage["input"] != 600 || r.Usage["cache_read"] != 400 || r.Usage["output"] != 300 || r.Usage["reasoning"] != 100 {
				t.Fatalf("codex usage: %+v", r)
			}
		}
	}
	if usage != 1 {
		t.Fatalf("want one usage record, got %d: %+v", usage, c.Records)
	}
	// 600 x 0.40 + 400 x 0.10 + 300 x 1.60 per million; the tier is unknown,
	// so the standard valuation says it assumed the default tier.
	if len(c.Summary.Calculated) != 1 || c.Summary.Calculated[0].Value != "0.00076" {
		t.Fatalf("pricing: %+v", c.Summary)
	}
	revalued := false
	for _, a := range c.Summary.Assumptions {
		revalued = revalued || a.Issue == "service_tier_revalued"
	}
	if !revalued {
		t.Fatalf("the unknown tier must be a stated assumption: %+v", c.Summary.Assumptions)
	}
	// A replaced rollout (new inode) is re-read; the response ID deduplicates.
	data, _ := os.ReadFile(rollout)
	os.Remove(rollout)
	os.WriteFile(rollout, data, 0600)
	hook("SessionEnd")
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", sessions[0].ID, "--details")), &c)
	if len(c.Summary.Calculated) != 1 || c.Summary.Calculated[0].Value != "0.00076" {
		t.Fatalf("rewrite changed the total: %+v", c.Summary)
	}
}
