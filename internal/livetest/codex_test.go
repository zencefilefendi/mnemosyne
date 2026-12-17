// Package livetest drives real agent harnesses against a scripted local
// model server, so their hook APIs are checked as they ship rather than as
// fixtures remember them. Nothing leaves the machine and no account is used.
// Each test is skipped unless its harness is named in the environment.
package livetest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// scriptedResponses serves the OpenAI Responses API as Codex's own tests do
// (codex-rs core/tests/common/responses.rs): one SSE stream per request. The
// step is the number of tool outputs the request already carries, so a
// thread advances call by call and each new thread starts over.
func scriptedResponses(t *testing.T, calls []map[string]any) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"models":[],"data":[]}`)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Input []struct {
				Type string `json:"type"`
			} `json:"input"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		step := 0
		for _, item := range req.Input {
			if item.Type == "function_call_output" {
				step++
			}
		}
		mu.Lock()
		defer mu.Unlock()
		id := fmt.Sprintf("resp_live_%d", step)
		events := []map[string]any{{"type": "response.created", "response": map[string]any{"id": id}}}
		if step < len(calls) {
			events = append(events, map[string]any{"type": "response.output_item.done", "item": calls[step]})
		} else {
			events = append(events, map[string]any{"type": "response.output_item.done", "item": map[string]any{
				"type": "message", "role": "assistant", "id": "msg_live",
				"content": []map[string]any{{"type": "output_text", "text": "done"}}}})
		}
		events = append(events, map[string]any{"type": "response.completed", "response": map[string]any{"id": id, "usage": map[string]any{
			"input_tokens": 1000, "input_tokens_details": map[string]any{"cached_tokens": 400},
			"output_tokens": 20, "output_tokens_details": map[string]any{"reasoning_tokens": 0}, "total_tokens": 1020}}})
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range events {
			data, _ := json.Marshal(ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], data)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func execCall(id, cmd string) map[string]any {
	args, _ := json.Marshal(map[string]string{"cmd": cmd})
	return map[string]any{"type": "function_call", "call_id": id, "name": "exec_command", "arguments": string(args)}
}

// buildMnemo builds mnemo (and mnemo-hook beside it, for the fast path).
func buildMnemo(t *testing.T, withHook bool) string {
	t.Helper()
	dir := t.TempDir()
	pkgs := []string{"./cmd/mnemo"}
	if withHook {
		pkgs = append(pkgs, "./cmd/mnemo-hook")
	}
	cmd := exec.Command("go", append([]string{"build", "-o", dir + string(filepath.Separator)}, pkgs...)...)
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return filepath.Join(dir, "mnemo")
}

func run(t *testing.T, dir string, env []string, name string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = dir, env, nil
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	return out.String(), code
}

// TestCodexHooksLive runs `mnemo run -- codex exec` against the scripted
// server: one command succeeds, one fails. Set MNEMO_LIVE_CODEX to the codex
// executable (npm @openai/codex). Both hook paths are exercised: mnemo-hook
// and the fallback script. Codex runs hooks with the shell it detects for
// the user (codex-rs core/src/session/mod.rs: the environment's shell), not
// $SHELL, so the script meets the machine's login shell here, zsh on macOS;
// adapters' TestHookScriptAcknowledgesInEveryShell covers the others.
func TestCodexHooksLive(t *testing.T) {
	codex := os.Getenv("MNEMO_LIVE_CODEX")
	if codex == "" {
		t.Skip("set MNEMO_LIVE_CODEX to a codex executable")
	}
	codex, err := filepath.Abs(codex)
	if err != nil {
		t.Fatal(err)
	}
	version, _ := exec.Command(codex, "--version").CombinedOutput()
	t.Logf("harness: %s", bytes.TrimSpace(version))
	srv := scriptedResponses(t, []map[string]any{
		execCall("call_live_ok", "echo hello-mnemo"),
		// Exit 1 with both GNU and BSD cat (GNU ls would exit 2).
		execCall("call_live_bad", "cat /nonexistent-mnemo-file"),
	})
	type variant struct {
		name     string
		withHook bool
	}
	variants := []variant{{"mnemo-hook", true}, {"script", false}}
	// Built once, in the parent test's directories, which outlive subtests.
	bins := map[bool]string{true: buildMnemo(t, true), false: buildMnemo(t, false)}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			mnemo := bins[v.withHook]
			project, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			home := t.TempDir()
			config := fmt.Sprintf("model = \"gpt-5.5\"\nmodel_provider = \"live\"\n\n[model_providers.live]\nname = \"live\"\nbase_url = %q\nwire_api = \"responses\"\n\n[projects.%q]\ntrust_level = \"trusted\"\n",
				srv.URL+"/v1", project)
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			env := []string{"HOME=" + os.Getenv("HOME"), "CODEX_HOME=" + home, "SHELL=" + os.Getenv("SHELL"),
				"PATH=" + filepath.Dir(codex) + string(os.PathListSeparator) + os.Getenv("PATH"), "TMPDIR=" + os.TempDir()}
			for _, args := range [][]string{{"init", "--storage-only"}, {"attach", "codex"}} {
				if out, code := run(t, project, env, mnemo, args...); code != 0 {
					t.Fatalf("mnemo %v: %d\n%s", args, code, out)
				}
			}
			out, code := run(t, project, env, mnemo, "run", "--", filepath.Base(codex), "exec", "--skip-git-repo-check",
				"--dangerously-bypass-hook-trust", "-s", "danger-full-access", "list things")
			if code != 0 || strings.Contains(out, "Failed") || strings.Contains(out, "capture incomplete") {
				t.Fatalf("codex run: exit %d\n%s", code, out)
			}
			actionsJSON, _ := run(t, project, env, mnemo, "--json", "actions")
			var actions []struct {
				CallID    string `json:"tool_call_id"`
				Tool      string `json:"tool_name"`
				Input     any    `json:"input"`
				ToolError *bool  `json:"tool_error"`
				ExitCode  *int   `json:"exit_code"`
			}
			if err := json.Unmarshal([]byte(actionsJSON), &actions); err != nil {
				t.Fatalf("%v\n%s", err, actionsJSON)
			}
			var got []string
			for _, a := range actions {
				s := a.CallID + ":" + a.Tool
				if a.ToolError != nil {
					s += fmt.Sprintf(":error=%v", *a.ToolError)
				}
				if a.ExitCode != nil {
					s += fmt.Sprintf(":exit=%d", *a.ExitCode)
				}
				got = append(got, s)
			}
			want := "call_live_ok:Bash:error=false:exit=0 call_live_bad:Bash:error=true:exit=1"
			if strings.Join(got, " ") != want {
				t.Fatalf("actions:\n got %v\nwant %v\nrun output:\n%s", got, want, out)
			}
			if errs, _ := run(t, project, env, mnemo, "errors"); !strings.Contains(errs, "Bash:cat") {
				t.Fatalf("errors should name the failing command:\n%s", errs)
			}
			if verify, code := run(t, project, env, mnemo, "verify"); code != 0 || !strings.Contains(verify, "intact") {
				t.Fatalf("verify: %d\n%s", code, verify)
			}
		})
	}
}
