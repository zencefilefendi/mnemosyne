package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuidedInit(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	for _, name := range []string{"pi", "omp", "codex"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	ignore := filepath.Join(root, ".gitignore")
	if err := os.WriteFile(ignore, []byte("build/"), 0644); err != nil {
		t.Fatal(err)
	}
	text := mustInvoke(t, root, "", "init")
	if strings.Contains(text, "\x1b") {
		t.Fatal("redirected init output contains ANSI escapes")
	}
	for _, want := range []string{"pi, omp, codex", "Warning: Recordings are not redacted and may contain secrets.", "Next steps", "/hooks", "mnemo sessions"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q: %s", want, text)
		}
	}
	var result struct {
		ID     string
		Agents []string `json:"configured_agents"`
	}
	out := mustInvoke(t, root, "", "--json", "init")
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.ID == "" || len(result.Agents) != 3 {
		t.Fatal(out, err)
	}
	if b, err := os.ReadFile(ignore); err != nil || string(b) != "build/\n.mnemo/\n" {
		t.Fatal(string(b), err)
	}
	for _, path := range []string{".pi/extensions/mnemo.ts", ".omp/extensions/mnemo.ts", ".codex/hooks.json", ".agents/skills/mnemo/SKILL.md"} {
		if _, err := os.Stat(filepath.Join(root, path)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestInitStorageOnlyAndSkillConflict(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	mustInvoke(t, root, "", "init", "--storage-only")
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != ".mnemo" {
		t.Fatal(entries, err)
	}
	if out := mustInvoke(t, root, "", "init"); !strings.Contains(out, "No supported agents") {
		t.Fatal(out)
	}
	path := filepath.Join(root, ".agents/skills/mnemo/SKILL.md")
	if err := os.WriteFile(path, []byte("custom"), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := invoke(t, root, "", "init"); code == 0 {
		t.Fatal("expected conflict")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "custom" {
		t.Fatal(string(b), err)
	}
}
