package adapters

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Codex runs a hook command with the user's $SHELL -lc (codex-rs
// hooks/src/engine/command_runner.rs), so the fallback script must behave
// the same in every POSIX-family shell a user may have: zsh, macOS's
// default, made $status read-only and broke every acknowledgement.
func TestHookScriptAcknowledgesInEveryShell(t *testing.T) {
	var shells []string
	for _, name := range []string{"sh", "bash", "zsh", "dash", "ksh"} {
		if path, err := exec.LookPath(name); err == nil {
			shells = append(shells, path)
		}
	}
	if len(shells) == 0 {
		t.Skip("no POSIX shell")
	}
	for _, shell := range shells {
		for _, tc := range []struct {
			harness  string
			recorder int // the recorder's exit status
			want     int // the hook's
			pending  int // receipts left
		}{
			{"codex", 0, 0, 0},
			{"codex", 3, 3, 1},
			{"claude", 0, 0, 0},
			{"claude", 2, 1, 1}, // never 2: that would block the action
			{"gemini", 0, 0, 0},
		} {
			name := filepath.Base(shell) + "/" + tc.harness + "/" + strconv.Itoa(tc.recorder)
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir() // no mnemo-hook beside the recorder: the script path
				recorder := filepath.Join(dir, "mnemo")
				script := "#!/bin/sh\ncat >/dev/null\nexit " + strconv.Itoa(tc.recorder) + "\n"
				if err := os.WriteFile(recorder, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				command := hookCommand(tc.harness, recorder, dir)
				if strings.Contains(command, "mnemo-hook") {
					t.Fatal("expected the fallback script")
				}
				statusDir := t.TempDir()
				cmd := exec.Command(shell, "-c", command)
				cmd.Env = append(os.Environ(), "MNEMO_CAPTURE_STATUS_DIR="+statusDir)
				cmd.Stdin = strings.NewReader(`{"hook_event_name":"Stop"}`)
				out, err := cmd.CombinedOutput()
				code := 0
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					code = exit.ExitCode()
				} else if err != nil {
					t.Fatal(err)
				}
				pending, _ := os.ReadDir(statusDir)
				if code != tc.want || len(pending) != tc.pending || len(out) != 0 {
					t.Fatalf("exit %d (want %d), %d receipts left (want %d), output %q", code, tc.want, len(pending), tc.pending, out)
				}
			})
		}
	}
}
