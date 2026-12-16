package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/spool"
)

// Each case is a command and what its exit code and output must show.
func TestCommandSurface(t *testing.T) {
	root := analysisProject(t)
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"version"}, 0, "mnemo test"},
		{[]string{"--json", "version"}, 0, `"version":"test"`},
		{[]string{"version", "x"}, 2, ""},
		{[]string{"skill"}, 0, "mnemo"},
		{[]string{"skill", "analyst"}, 0, "analyst"},
		{[]string{"skill", "other"}, 2, ""},
		{[]string{"--help"}, 0, "Commands:"},
		{[]string{"errors", "--help"}, 0, "MinHash"},
		{[]string{"no-such-command"}, 2, ""},
		{[]string{"migrate"}, 0, "schema"},
		{[]string{"migrate", "x"}, 2, ""},
		{[]string{"attach", "nothing"}, 2, ""},
		{[]string{"ui", "x"}, 2, ""},
		{[]string{"ui", "--addr", "nonsense"}, 2, ""},
		{[]string{"ui", "--addr", "0.0.0.0:0"}, 2, ""},
		{[]string{"ui", "--addr", "192.168.1.5:80"}, 2, ""},
		{[]string{"mcp", "x"}, 2, ""},
		{[]string{"drain", "x"}, 2, ""},
		{[]string{"scope"}, 2, ""},
		{[]string{"scope", "bogus"}, 2, ""},
		{[]string{"scope", "list"}, 0, "No saved scopes."},
		{[]string{"scope", "list", "--limit", "0"}, 2, ""},
		{[]string{"scope", "create", "--pricing-at", "yesterday", "s"}, 2, ""},
		{[]string{"scope", "create", "--accepted-status", "ok", "s"}, 2, ""},
		{[]string{"scope", "show"}, 2, ""},
		{[]string{"scope", "show", "missing"}, 4, ""},
		{[]string{"report", "--scope", ""}, 2, ""},
		{[]string{"report", "--details"}, 0, "Accepted outcomes: unknown"},
		{[]string{"export", "--format", "csv"}, 2, ""},
		{[]string{"verify-export"}, 2, ""},
	} {
		code, out, stderr := invoke(t, root, "", c.args...)
		if code != c.code || !strings.Contains(out, c.want) {
			t.Fatalf("%v: exit %d (want %d), output %q, stderr %q", c.args, code, c.code, out, stderr)
		}
	}
	mustInvoke(t, root, "", "scope", "create", "audit")
	if out := mustInvoke(t, root, "", "scope", "list"); !strings.Contains(out, "audit  executions=") {
		t.Fatal(out)
	}
	if out := mustInvoke(t, root, "", "scope", "show", "audit"); !strings.Contains(out, "Outcomes: unknown") {
		t.Fatal(out)
	}
	if out := mustInvoke(t, root, "", "report", "--scope", "audit", "--details"); !strings.Contains(out, "Named scope: audit") {
		t.Fatal(out)
	}
}

func TestAttachConfiguresEveryHarness(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	mustInvoke(t, root, "", "init", "--storage-only")
	for harness, want := range map[string]string{"pi": ".pi", "omp": ".omp", "codex": "Codex", "claude": ".claude"} {
		code, out, stderr := invoke(t, root, "", "attach", harness)
		if code != 0 && !strings.Contains(stderr, "mnemo-hook") {
			t.Fatalf("attach %s: %d %s", harness, code, stderr)
		}
		if code == 0 && !strings.Contains(out, want) {
			t.Fatalf("attach %s: %s", harness, out)
		}
	}
	if out := mustInvoke(t, root, "", "attach", "--global", "pi"); !strings.Contains(out, "mnemo-auto.ts") {
		t.Fatal(out)
	}
}

func TestUIServesUntilCancelled(t *testing.T) {
	root := analysisProject(t)
	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuffer
	a := &App{in: strings.NewReader(""), out: &out, err: &bytes.Buffer{}, version: "test", project: root}
	done := make(chan error, 1)
	go func() { done <- a.ui(ctx, []string{"--addr", "127.0.0.1:0"}) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "token=") {
		if time.Now().After(deadline) {
			t.Fatal("ui never printed its URL")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestDrainQuarantinesWhatCannotSucceed(t *testing.T) {
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	t.Setenv("MNEMO_DRAIN_IDLE_MS", "0")
	if _, err := spool.WriteEnvelope(root, spool.Envelope{Harness: "unknown", Session: "s"}, []byte(`{}`), time.Now()); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(spool.Dir(root), "1-broken.claude.json"), []byte("not an envelope"), 0600)
	_, err := spool.Write(root, "claude", "", []byte(`{"hook_event_name":"PreToolUse"}`), time.Now()) // no session_id
	if err != nil {
		t.Fatal(err)
	}
	code, out, stderr := invoke(t, root, "", "drain")
	if code != 0 || !strings.Contains(out, "quarantined 3") || strings.Count(stderr, "quarantined") != 3 {
		t.Fatalf("%d %q %q", code, out, stderr)
	}
	if names, _ := spool.List(root); len(names) != 0 {
		t.Fatalf("queue not empty: %v", names)
	}
}

// syncBuffer is a bytes.Buffer safe for one writer and one reader.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestMCPCommandOverStdinAndStdoutExports(t *testing.T) {
	root := analysisProject(t)
	var listed []struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(mustInvoke(t, root, "", "--json", "sessions")), &listed)
	if len(listed) != 2 {
		t.Fatalf("sessions: %+v", listed)
	}
	// The last message has no trailing newline: EOF still ends it.
	in := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"patterns","arguments":{"gap":0,"min_sessions":2}}}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"diff","arguments":{"session_a":"` + listed[0].ID + `","session_b":"` + listed[1].ID + `","by":"family"}}}` + "\n" +
		`{"jsonrpc":"1.0","id":3,"method":"ping"}` + "\n" +
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"anomalies","arguments":{"threshold":2.5}}}`
	out := mustInvoke(t, root, in, "mcp")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 || !strings.Contains(lines[0], `"isError":false`) || !strings.Contains(lines[1], `"isError":false`) ||
		!strings.Contains(lines[2], "-32600") || !strings.Contains(lines[3], `"isError":false`) {
		t.Fatalf("%d lines:\n%s", len(lines), out)
	}
	if jsonl := mustInvoke(t, root, "", "export"); !strings.HasPrefix(jsonl, `{"kind":"tree_head"`) {
		t.Fatal(jsonl[:80])
	}
	if otlp := mustInvoke(t, root, "", "export", "--format", "otlp", "--session", listed[0].ID); !strings.Contains(otlp, "invoke_agent") || strings.Count(otlp, "invoke_agent ") != 1 {
		t.Fatal("otlp session filter")
	}
}

func TestStorageOnlyInitKeepsRecordingsOutOfGit(t *testing.T) {
	repo := t.TempDir()
	os.Mkdir(filepath.Join(repo, ".git"), 0700)
	root := filepath.Join(repo, "service") // a subdirectory of the work tree
	os.Mkdir(root, 0700)
	os.WriteFile(filepath.Join(root, ".gitignore"), []byte("node_modules/\n"), 0600)
	mustInvoke(t, root, "", "init", "--storage-only")
	data, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if !strings.Contains(string(data), ".mnemo/") || !strings.Contains(string(data), "node_modules/") {
		t.Fatalf(".gitignore: %q", data)
	}
	mustInvoke(t, root, "", "init", "--storage-only")
	again, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if strings.Count(string(again), ".mnemo/") != 1 {
		t.Fatalf("not idempotent: %q", again)
	}
}

// The snapshot embeds recorded text as JSON, never as markup, and may not
// reach the network.
func TestDashboardSnapshot(t *testing.T) {
	t.Setenv("MNEMO_SESSION_ID", "")
	root := t.TempDir()
	mustInvoke(t, root, "", "init", "--storage-only")
	for _, raw := range []string{
		`{"hook_event_name":"UserPromptSubmit","session_id":"s","prompt":"<script>alert(1)</script>"}`,
		`{"hook_event_name":"PreToolUse","session_id":"s","tool_use_id":"t","tool_name":"Bash","tool_input":{"command":"curl https://x.example/"}}`,
		`{"hook_event_name":"PostToolUseFailure","session_id":"s","tool_use_id":"t","tool_name":"Bash","tool_input":{"command":"curl https://x.example/"},"error":"</script><img src=x onerror=alert(1)>"}`,
	} {
		mustInvoke(t, root, raw, "hook", "claude")
	}
	out := filepath.Join(t.TempDir(), "report.html")
	if msg := mustInvoke(t, root, "", "dashboard", "--output", out, "--days", "30"); !strings.Contains(msg, "makes no network requests") {
		t.Fatal(msg)
	}
	info, _ := os.Stat(out)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v", info.Mode())
	}
	page, _ := os.ReadFile(out)
	html := string(page)
	for _, want := range []string{`connect-src 'none'`, `id="mnemo-static" type="application/json"`, `"days":30`, "\\u003cimg src=x"} {
		if !strings.Contains(html, want) {
			t.Fatalf("snapshot lacks %q", want)
		}
	}
	if strings.Contains(html, "<img src=x") || strings.Count(html, "</script>") != 2 {
		t.Fatal("recorded markup reached the page as markup")
	}
	if code, _, _ := invoke(t, root, "", "dashboard", "--output", out); code == 0 {
		t.Fatal("snapshot overwrote a file")
	}
	if code, _, _ := invoke(t, root, "", "dashboard"); code != 2 {
		t.Fatal("missing --output must be a usage error")
	}
}
