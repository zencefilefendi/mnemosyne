package adapters

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

const skillPath = ".agents/skills/mnemo/SKILL.md"
const skillStub = `---
name: mnemo
description: Review local agent sessions, investigate tool failures, and inspect usage and costs with mnemo.
metadata:
  mnemo-stub: "1"
---
<!-- Managed by mnemo init. -->

Run ` + "`mnemo skill`" + ` and follow the guide for the installed version.
For an explicitly requested analysis of agent behavior, also run ` + "`mnemo skill analyst`" + `.
`

type SetupResult struct {
	Skill  string   `json:"skill"`
	Agents []string `json:"configured_agents"`
}

// PrepareProject protects recordings before creating the database or enabling hooks.
func PrepareProject(root string) error {
	root, err := projectRoot(root)
	if err != nil {
		return err
	}
	return ensureIgnored(root, ".mnemo/")
}

// ensureIgnored appends entry to the project .gitignore unless the entry, or
// its root-anchored spelling, is already listed. Existing line endings are kept.
func ensureIgnored(root, entry string) error {
	path := filepath.Join(root, ".gitignore")
	data, err := readLocal(path)
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		switch strings.TrimSuffix(line, "\r") {
		case entry, "/" + entry:
			return nil
		}
	}
	newline := "\n"
	if bytes.Contains(data, []byte("\r\n")) {
		newline = "\r\n"
	}
	addition := entry + newline
	if len(data) > 0 && data[len(data)-1] != '\n' {
		addition = newline + addition
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(addition); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func SetupProject(root, bin string) (SetupResult, error) {
	result := SetupResult{Skill: skillPath, Agents: []string{}}
	root, err := projectRoot(root)
	if err != nil {
		return result, err
	}
	if err := ensureLocalDir(root, ".agents", "skills", "mnemo"); err != nil {
		return result, err
	}
	path := filepath.Join(root, skillPath)
	data, err := readLocal(path)
	if err != nil {
		return result, err
	}
	if data == nil {
		if err := replaceFile(path, []byte(skillStub)); err != nil {
			return result, err
		}
	} else if string(data) != skillStub {
		return result, fmt.Errorf("%w: refusing to overwrite existing skill %s", model.ErrConflict, path)
	}
	for _, name := range []string{"pi", "omp", "codex", "claude", "opencode"} {
		if _, err := exec.LookPath(name); err != nil {
			continue
		}
		if _, err := Attach(root, name, bin); err != nil {
			return result, fmt.Errorf("configure %s: %w (resolve the conflict and rerun mnemo init)", name, err)
		}
		result.Agents = append(result.Agents, name)
	}
	return result, nil
}
