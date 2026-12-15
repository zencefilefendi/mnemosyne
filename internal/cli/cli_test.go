package cli

import (
	"bytes"
	"encoding/json"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func invoke(t *testing.T, root, input string, args ...string) (int, string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	all := append([]string{"--project", root}, args...)
	code := Run(all, bytes.NewBufferString(input), &out, &stderr, "test")
	return code, out.String(), stderr.String()
}

func mustInvoke(t *testing.T, root, input string, args ...string) string {
	t.Helper()
	code, out, err := invoke(t, root, input, args...)
	if code != 0 {
		t.Fatalf("%v: exit %d: %s", args, code, err)
	}
	return out
}

func TestCodexHookIsSilentAndSeparatesResumedExecutions(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	hook := func(raw string) {
		t.Helper()
		if out := mustInvoke(t, root, raw, "--json", "hook", "codex"); out != "" {
			t.Fatalf("hook contaminated model context with %q", out)
		}
	}
	hook(`{"hook_event_name":"SessionStart","session_id":"conversation","source":"startup","cwd":"/work"}`)
	hook(`{"hook_event_name":"PreToolUse","session_id":"conversation","tool_name":"Bash","tool_use_id":"call-1","tool_input":{"command":"false"}}`)
	hook(`{"hook_event_name":"PostToolUse","session_id":"conversation","tool_name":"Bash","tool_use_id":"call-1","tool_response":{"exit_code":1,"stdout":"failure detail"}}`)
	hook(`{"hook_event_name":"SessionStart","session_id":"conversation","source":"compact"}`)
	var before []model.Session
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &before); err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 || before[0].EventCount != 4 {
		t.Fatalf("compact split execution: %+v", before)
	}
	hook(`{"hook_event_name":"SessionStart","session_id":"conversation","source":"resume"}`)
	var after []model.Session
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &after); err != nil {
		t.Fatal(err)
	}
	if len(after) != 2 || after[0].ID == after[1].ID {
		t.Fatalf("resume did not create execution identity: %+v", after)
	}
	for _, s := range after {
		if s.SourceSessionID != "conversation" {
			t.Fatalf("lost source identity: %+v", s)
		}
	}
	var events []model.Event
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "events", "--session", before[0].ID)), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 4 || events[1].ToolCallID != "call-1" || events[2].ToolCallID != "call-1" {
		t.Fatalf("lost correlation: %+v", events)
	}
	var result struct {
		Response struct {
			Code   int    `json:"exit_code"`
			Output string `json:"stdout"`
		} `json:"tool_response"`
	}
	if err := json.Unmarshal(events[2].Payload, &result); err != nil {
		t.Fatal(err)
	}
	if result.Response.Code != 1 || result.Response.Output != "failure detail" {
		t.Fatalf("lost failed-tool evidence: %+v", result)
	}
}

func TestReadsDoNotInitializeMissingProjects(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{{"--json", "sessions"}, {"doctor"}, {"events"}, {"show", "missing"}} {
		code, out, _ := invoke(t, root, "", args...)
		if code != 4 || out != "" {
			t.Fatalf("%v: code=%d stdout=%q", args, code, out)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".mnemo")); !os.IsNotExist(err) {
		t.Fatalf("read created state: %v", err)
	}
	for _, cmd := range []string{"init", "attach", "run", "ingest", "hook", "sessions", "show", "events", "doctor", "backup", "session", "version", "skill"} {
		code, _, stderr := invoke(t, root, "", cmd, "--help")
		if code != 0 {
			t.Fatalf("%s help: %d %s", cmd, code, stderr)
		}
	}
}

func TestCustomIngestionAndPaginationPreserveSeparateActions(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init")
	payload := `{"type":"action.result","result":{"exit_code":7,"output":"specific failure"}}`
	for range 3 {
		mustInvoke(t, root, payload, "ingest", "--harness", "custom", "--session", "execution")
	}
	var first []model.Event
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "events", "--limit", "2")), &first); err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || first[0].ID == first[1].ID {
		t.Fatalf("identical real actions collapsed: %+v", first)
	}
	var next []model.Event
	args := []string{"--json", "events", "--after", strconv.FormatInt(first[1].Sequence, 10), "--limit", "2"}
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", args...)), &next); err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || next[0].Sequence <= first[1].Sequence {
		t.Fatalf("bad pagination: %+v", next)
	}
	code, out, _ := invoke(t, root, `{"type":"broken"} trailing`, "ingest", "--harness", "custom", "--session", "execution")
	if code != 2 || out != "" {
		t.Fatalf("invalid input accepted: %d %q", code, out)
	}
}

func TestExplicitProjectNeverFallsBackToAncestorEvidence(t *testing.T) {
	parent := t.TempDir()
	mustInvoke(t, parent, "", "init")
	mustInvoke(t, parent, `{"type":"parent.evidence"}`, "ingest", "--harness", "custom", "--session", "parent")
	child := filepath.Join(parent, "uninitialized")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := invoke(t, child, "", "--json", "sessions")
	if code != 4 || out != "" {
		t.Fatalf("explicit child selected parent evidence: exit=%d out=%q err=%s", code, out, stderr)
	}
	code, out, stderr = invoke(t, child, `{"type":"misrouted"}`, "ingest", "--harness", "custom", "--session", "child")
	if code != 4 || out != "" {
		t.Fatalf("write escaped explicit project: exit=%d out=%q err=%s", code, out, stderr)
	}
	var events []model.Event
	if err := json.Unmarshal([]byte(mustInvoke(t, parent, "", "--json", "events")), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != "parent.evidence" {
		t.Fatalf("child write contaminated parent: %+v", events)
	}
}
