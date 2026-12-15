package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func analysisProject(t *testing.T) string {
	t.Helper()
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	n := 0
	tool := func(session, command string, failed bool) {
		n++
		id := fmt.Sprintf("toolu_%d", n)
		input, _ := json.Marshal(map[string]string{"command": command})
		mustInvoke(t, root, fmt.Sprintf(`{"hook_event_name":"PreToolUse","session_id":%q,"tool_name":"Bash","tool_use_id":%q,"tool_input":%s}`, session, id, input), "hook", "claude")
		post := fmt.Sprintf(`{"hook_event_name":"PostToolUse","session_id":%q,"tool_name":"Bash","tool_use_id":%q,"tool_input":%s,"tool_response":{"stdout":"ok"}}`, session, id, input)
		if failed {
			post = fmt.Sprintf(`{"hook_event_name":"PostToolUseFailure","session_id":%q,"tool_name":"Bash","tool_use_id":%q,"tool_input":%s,"error":"Exit code 1"}`, session, id, input)
		}
		mustInvoke(t, root, post, "hook", "claude")
	}
	for i, session := range []string{"conv-a", "conv-b"} {
		mustInvoke(t, root, fmt.Sprintf(`{"hook_event_name":"SessionStart","session_id":%q,"source":"startup"}`, session), "hook", "claude")
		tool(session, "git status", false)
		tool(session, fmt.Sprintf("go test ./pkg%d/...", i), false)
		tool(session, "go vet ./...", false)
		tool(session, "curl -s https://api.target.com/v1/health", false)
	}
	tool("conv-b", "pytest -x", true)
	tool("conv-b", "pytest -x tests/test_a.py", true)
	tool("conv-b", "pip install -e . && pytest -x", false)
	tool("conv-b", "nmap -p 443 10.0.0.9 evil.example.org", false)
	return root
}

func TestAnalysisCommandsEndToEnd(t *testing.T) {
	root := analysisProject(t)

	var loops struct {
		Struggles []struct {
			Family     string `json:"family"`
			Failures   int    `json:"failures"`
			Resolution *struct {
				Preview string `json:"preview"`
			} `json:"resolution"`
		} `json:"struggles"`
	}
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "loops")), &loops); err != nil {
		t.Fatal(err)
	}
	if len(loops.Struggles) != 1 || loops.Struggles[0].Family != "Bash:pytest" || loops.Struggles[0].Failures != 2 {
		t.Fatalf("loops: %+v", loops)
	}
	// pip install && pytest succeeded: its family is pip, so pytest stays
	// unresolved by family; the resolution field must not invent one.
	if r := loops.Struggles[0].Resolution; r != nil && !strings.Contains(r.Preview, "pytest") {
		t.Fatalf("resolution: %+v", r)
	}

	var patterns struct {
		Patterns []struct {
			Signatures []string `json:"signatures"`
			Sessions   int      `json:"sessions"`
		} `json:"patterns"`
	}
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "patterns")), &patterns); err != nil {
		t.Fatal(err)
	}
	want := "Bash:git status|Bash:go test|Bash:go vet|Bash:curl"
	if len(patterns.Patterns) == 0 || strings.Join(patterns.Patterns[0].Signatures, "|") != want || patterns.Patterns[0].Sessions != 2 {
		t.Fatalf("family patterns: %+v", patterns)
	}
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "patterns", "--by", "signature")), &patterns); err != nil {
		t.Fatal(err)
	}
	want = "Bash:git status|Bash:go test <path>|Bash:go vet <path>|Bash:curl -s <url>"
	if len(patterns.Patterns) == 0 || strings.Join(patterns.Patterns[0].Signatures, "|") != want {
		t.Fatalf("signature patterns: %+v", patterns)
	}

	scope := filepath.Join(t.TempDir(), "scope.json")
	os.WriteFile(scope, []byte(`{"allow":["*.target.com","10.0.0.0/24"],"deny":["10.0.0.9"]}`), 0600)
	code, out, stderr := invoke(t, root, "", "--json", "targets", "--scope", scope, "--fail-on-violation")
	if code != 5 {
		t.Fatalf("violations must exit 5: %d %s", code, stderr)
	}
	var targets struct {
		Targets []struct {
			Host  string `json:"host"`
			Scope string `json:"scope"`
		} `json:"targets"`
		Violations int `json:"violations"`
	}
	if err := json.Unmarshal([]byte(out), &targets); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, tg := range targets.Targets {
		got[tg.Host] = tg.Scope
	}
	if got["api.target.com"] != "in_scope" || got["10.0.0.9"] != "denied" || got["evil.example.org"] != "out_of_scope" || targets.Violations != 2 {
		t.Fatalf("targets: %+v", targets)
	}
	clean := filepath.Join(t.TempDir(), "clean.json")
	os.WriteFile(clean, []byte(`{"allow":["*.target.com","10.0.0.9","evil.example.org"]}`), 0600)
	if code, _, stderr := invoke(t, root, "", "targets", "--scope", clean, "--fail-on-violation"); code != 0 {
		t.Fatalf("clean scope: %d %s", code, stderr)
	}
	if code, _, _ := invoke(t, root, "", "targets", "--fail-on-violation"); code != 2 {
		t.Fatal("--fail-on-violation without --scope must be a usage error")
	}
}

func TestDiffCommand(t *testing.T) {
	root := analysisProject(t)
	var sessions []model.Session
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &sessions)
	if len(sessions) != 2 {
		t.Fatalf("sessions: %+v", sessions)
	}
	a, b := sessions[1].ID, sessions[0].ID // oldest first
	out := mustInvoke(t, root, "", "diff", a, b)
	for _, want := range []string{"Only in B: Bash:nmap, Bash:pip install, Bash:pytest", "+ Bash:pytest ✗", "  Bash:git status ✓ | ✓"} {
		if !strings.Contains(out, want) {
			t.Fatalf("diff output lacks %q:\n%s", want, out)
		}
	}
	if code, _, _ := invoke(t, root, "", "diff", a); code != 2 {
		t.Fatal("one session must be a usage error")
	}
	if code, _, _ := invoke(t, root, "", "diff", a, "missing"); code != 4 {
		t.Fatal("unknown session must be not found")
	}
}

func TestErrorsAndAnomaliesCommands(t *testing.T) {
	root := analysisProject(t)
	var errs struct {
		Clusters []struct {
			Template string `json:"template"`
			Count    int    `json:"count"`
		} `json:"clusters"`
	}
	if err := json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "errors")), &errs); err != nil {
		t.Fatal(err)
	}
	if len(errs.Clusters) != 1 || errs.Clusters[0].Template != "exit code <n>" || errs.Clusters[0].Count != 2 {
		t.Fatalf("errors: %+v", errs)
	}
	out := mustInvoke(t, root, "", "anomalies")
	for _, want := range []string{"statistics skipped", "new hosts never contacted before: 10.0.0.9, evil.example.org"} {
		if !strings.Contains(out, want) {
			t.Fatalf("anomalies output lacks %q:\n%s", want, out)
		}
	}
	if code, _, _ := invoke(t, root, "", "anomalies", "--threshold", "0"); code != 2 {
		t.Fatal("non-positive threshold must be a usage error")
	}
}
