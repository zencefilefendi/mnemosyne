package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A Gemini CLI 0.6x directory: projects.json, a JSONL recording (metadata,
// re-appended messages, $set) and a legacy .json recording under the
// path-hash directory.
func geminiFixture(t *testing.T, root string) string {
	t.Helper()
	dir := t.TempDir()
	real, _ := filepath.EvalSymlinks(root)
	registry, _ := json.Marshal(map[string]any{"projects": map[string]string{real: "proj-ab12"}})
	os.WriteFile(filepath.Join(dir, "projects.json"), registry, 0600)
	chats := filepath.Join(dir, "tmp", "proj-ab12", "chats")
	os.MkdirAll(chats, 0700)
	lines := []string{
		`{"sessionId":"g-1","projectHash":"x","startTime":"2026-12-10T10:00:00.000Z","lastUpdated":"2026-12-10T10:00:00.000Z"}`,
		`{"id":"u1","timestamp":"2026-12-10T10:00:00.000Z","type":"user","content":[{"text":"fix the build"}]}`,
		`{"id":"m1","timestamp":"2026-12-10T10:00:01.000Z","type":"gemini","content":"REPLY TEXT","thoughts":[{"subject":"THOUGHT"}],"model":"gemini-3.1-pro-preview"}`,
		`{"id":"m1","timestamp":"2026-12-10T10:00:01.000Z","type":"gemini","content":"REPLY TEXT","model":"gemini-3.1-pro-preview","toolCalls":[` +
			`{"id":"call-1","name":"run_shell_command","args":{"command":"go build ./..."},"status":"success","timestamp":"2026-12-10T10:00:02.000Z","result":[{"functionResponse":{"id":"call-1","name":"run_shell_command","response":{"output":"ok"}}}]},` +
			`{"id":"call-2","name":"read_file","args":{"absolute_path":"/nope"},"status":"error","timestamp":"2026-12-10T10:00:03.000Z","result":[{"functionResponse":{"id":"call-2","name":"read_file","response":{"error":"File not found: /nope"}}}]}]}`,
		`{"id":"m1","timestamp":"2026-12-10T10:00:01.000Z","type":"gemini","content":"REPLY TEXT","model":"gemini-3.1-pro-preview","toolCalls":[` +
			`{"id":"call-1","name":"run_shell_command","args":{"command":"go build ./..."},"status":"success","timestamp":"2026-12-10T10:00:02.000Z","result":[{"functionResponse":{"id":"call-1","name":"run_shell_command","response":{"output":"ok"}}}]},` +
			`{"id":"call-2","name":"read_file","args":{"absolute_path":"/nope"},"status":"error","timestamp":"2026-12-10T10:00:03.000Z","result":[{"functionResponse":{"id":"call-2","name":"read_file","response":{"error":"File not found: /nope"}}}]}],` +
			`"tokens":{"input":1000,"output":50,"cached":400,"thoughts":30,"tool":20,"total":1100}}`,
		`{"$set":{"lastUpdated":"2026-12-10T10:00:04.000Z"}}`,
	}
	path := filepath.Join(chats, "session-2026-12-10T10-00-g1.jsonl")
	os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600)
	sum := sha256.Sum256([]byte(root))
	legacy := filepath.Join(dir, "tmp", hex.EncodeToString(sum[:]), "chats")
	os.MkdirAll(legacy, 0700)
	os.WriteFile(filepath.Join(legacy, "session-old.json"), []byte(`{"sessionId":"g-old","messages":[`+
		`{"id":"u9","timestamp":"2026-11-01T09:00:00.000Z","type":"user","content":"old prompt"},`+
		`{"id":"m9","timestamp":"2026-11-01T09:00:01.000Z","type":"gemini","content":"OLD REPLY","model":"gemini-2.5-flash-lite","tokens":{"input":10,"output":2,"total":12}}]}`), 0600)
	old := time.Now().Add(-time.Hour)
	for _, p := range []string{path, filepath.Join(legacy, "session-old.json")} {
		os.Chtimes(p, old, old)
	}
	return dir
}

func TestImportGeminiRecordings(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	dir := geminiFixture(t, root)
	if out := mustInvoke(t, root, "", "import", "gemini", "--gemini-dir", dir, "--dry-run"); !strings.Contains(out, "2 would be imported") {
		t.Fatal(out)
	}
	if out := mustInvoke(t, root, "", "import", "gemini", "--gemini-dir", dir); !strings.Contains(out, "Conversations: 2 imported") {
		t.Fatal(out)
	}
	events := mustInvoke(t, root, "", "--json", "events", "--limit", "1000")
	for _, private := range []string{"REPLY TEXT", "OLD REPLY", "THOUGHT"} {
		if strings.Contains(events, private) {
			t.Fatalf("%q was imported", private)
		}
	}
	var actions []struct {
		Tool      string `json:"tool_name"`
		State     string `json:"state"`
		ToolError *bool  `json:"tool_error"`
		ID        string `json:"id"`
		CallID    string `json:"tool_call_id"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "actions")), &actions)
	if len(actions) != 2 || actions[0].Tool != "run_shell_command" || *actions[0].ToolError || !*actions[1].ToolError || actions[1].State != "result_observed" {
		t.Fatalf("actions: %+v", actions)
	}
	var detail struct {
		Output struct {
			Text string `json:"text"`
		} `json:"output"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "action", "--output", actions[1].ID)), &detail)
	if detail.Output.Text != "File not found: /nope" {
		t.Fatalf("failure output: %q", detail.Output.Text)
	}
	errorsOut := mustInvoke(t, root, "", "errors")
	if !strings.Contains(errorsOut, "file not found: <path>") {
		t.Fatalf("errors analysis did not see the imported failure:\n%s", errorsOut)
	}
	var sessions []struct {
		ID     string `json:"id"`
		Source string `json:"source_session_id"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &sessions)
	priced := 0
	for _, s := range sessions {
		var c struct {
			Records []struct {
				Model string `json:"model"`
			} `json:"records"`
			Summary struct {
				Calculated []struct {
					Value string `json:"value"`
				} `json:"calculated_api_equivalent"`
			} `json:"summary"`
		}
		json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "cost", "--session", s.ID, "--details")), &c)
		if len(c.Records) != 1 {
			t.Fatalf("%s usage records: %+v", s.Source, c.Records)
		}
		if len(c.Summary.Calculated) == 1 {
			priced++
		}
	}
	if priced != 2 {
		t.Fatalf("both conversations' usage must be priced, %d were", priced)
	}
	// Re-import adds nothing; a conversation captured live is left alone.
	if out := mustInvoke(t, root, "", "import", "gemini", "--gemini-dir", dir); !strings.Contains(out, "Events recorded: 0") {
		t.Fatal(out)
	}
}

func TestImportGeminiSkipsLiveConversations(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	dir := geminiFixture(t, root)
	mustInvoke(t, root, `{"hook_event_name":"SessionStart","session_id":"g-1","source":"startup","cwd":"/x","timestamp":"2026-12-10T10:00:00.000Z"}`, "hook", "gemini")
	out := mustInvoke(t, root, "", "import", "gemini", "--gemini-dir", dir)
	if !strings.Contains(out, "1 already captured live") || !strings.Contains(out, "1 imported") {
		t.Fatal(out)
	}
	if out := mustInvoke(t, root, "", "import", "gemini", "--gemini-dir", t.TempDir()); !strings.Contains(out, "No recordings matched") {
		t.Fatal(out)
	}
	if code, _, _ := invoke(t, root, "", "import", "gemini", "extra"); code != 2 {
		t.Fatal("positional argument accepted")
	}
}
