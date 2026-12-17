package adapters

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

//go:embed omp.ts
var ompSource []byte

//go:embed pi.ts
var piSource []byte

//go:embed opencode.ts
var opencodeSource []byte

// extensionDir is where a harness loads project extensions from.
func extensionDir(harness string) (string, string) {
	if harness == "opencode" {
		return ".opencode", "plugins"
	}
	return "." + harness, "extensions"
}

const hookMarker = ": mnemo-adapter=1; "

var codexEvents = []string{
	"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PermissionRequest",
	"PostToolUse", "SubagentStart", "SubagentStop", "Stop", "Interrupt", "PreCompact",
	"PostCompact", "PreModelRequest", "PostModelRequest",
}

// Claude Code hook events observed from Claude Code 2.1.x. Matcher-less
// groups apply to every tool. Notification is omitted: it carries UI text only.
var claudeEvents = []string{
	"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PermissionRequest",
	"PostToolUse", "PostToolUseFailure", "SubagentStart", "SubagentStop", "Stop", "PreCompact",
}

// Gemini CLI hook events (0.6x). BeforeModel, AfterModel and
// BeforeToolSelection are omitted: they carry the whole request, AfterModel
// once per streamed chunk. Usage comes from the chat recording instead.
var geminiEvents = []string{"SessionStart", "SessionEnd", "BeforeAgent", "AfterAgent", "BeforeTool", "AfterTool", "PreCompress"}

type hookSpec struct {
	dir, file string
	events    []string
}

var hookSpecs = map[string]hookSpec{
	"codex": {".codex", "hooks.json", codexEvents},
	// settings.local.json is Claude Code's per-machine, uncommitted layer.
	"claude": {".claude", "settings.local.json", claudeEvents},
	// Gemini CLI reads project hooks from .gemini/settings.json, and only in
	// trusted folders.
	"gemini": {".gemini", "settings.json", geminiEvents},
}

// hookCommand creates the pending receipt before invoking the recorder: a
// missing executable or a hook killed at its deadline must remain incomplete.
// Claude Code treats exit status 2 as "block this action", so a recorder
// failure there is always reported as 1: capture must never steer the agent.
func hookCommand(harness, executable, root string) string {
	// Fast path: mnemo-hook, installed beside mnemo, spools durably without
	// loading SQLite and leaves the database work to a background drainer.
	// It owns the pending receipt and never exits 2.
	fast := filepath.Join(filepath.Dir(executable), "mnemo-hook")
	if info, err := os.Stat(fast); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
		return hookMarker + "exec " + shellQuote(fast) + " " + harness + " " + shellQuote(root) + " " + shellQuote(executable)
	}
	// Codex runs hook commands with the user's $SHELL -lc, so the script
	// must mean the same in sh, bash and zsh: zsh's $status is read-only.
	failure := `"$rc"`
	if harness == "claude" || harness == "gemini" {
		failure = "1" // 2 would block the action
	}
	return hookMarker + `pending=
if [ -n "${MNEMO_CAPTURE_STATUS_DIR:-}" ]; then
  pending=$(mktemp "${MNEMO_CAPTURE_STATUS_DIR}/` + harness + `.XXXXXXXXXX") || exit 1
fi
` + shellQuote(executable) + " --project " + shellQuote(root) + ` hook ` + harness + ` >/dev/null
rc=$?
if [ "$rc" -ne 0 ]; then
  exit ` + failure + `
fi
if [ -n "$pending" ]; then
  rm -f -- "$pending" || exit 1
fi
exit 0`
}

// Attach changes project files only. It never writes trust decisions or enables
// globally disabled hooks; Codex must admit project configuration itself.
func Attach(root, harness, executable string) (string, error) {
	root, err := projectRoot(root)
	if err != nil {
		return "", err
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(executable, '\x00') {
		return "", fmt.Errorf("%w: executable contains NUL", model.ErrInvalid)
	}
	switch harness {
	case "omp", "pi", "opencode":
		dir, sub := extensionDir(harness)
		if err := ensureLocalDir(root, dir, sub); err != nil {
			return "", err
		}
		path := filepath.Join(root, dir, sub, "mnemo.ts")
		existing, err := readLocal(path)
		if err != nil {
			return "", err
		}
		if existing != nil && !bytes.HasPrefix(existing, []byte("// mnemo-adapter=1\n")) {
			return "", fmt.Errorf("%w: refusing to replace unowned extension %s", model.ErrConflict, path)
		}
		projectJSON, _ := json.Marshal(root)
		executableJSON, _ := json.Marshal(executable)
		template := ompSource
		switch harness {
		case "pi":
			template = piSource
		case "opencode":
			template = opencodeSource
		}
		source := bytes.Replace(template, []byte(`const attachedProject = ""; // mnemo-project`), []byte("const attachedProject = "+string(projectJSON)+"; // mnemo-project"), 1)
		source = bytes.Replace(source, []byte(`const attachedExecutable = "mnemo"; // mnemo-executable`), []byte("const attachedExecutable = "+string(executableJSON)+"; // mnemo-executable"), 1)
		if !bytes.Equal(existing, source) {
			if err := replaceFile(path, source); err != nil {
				return "", err
			}
		}
		return path, nil
	case "codex", "claude", "gemini":
		spec := hookSpecs[harness]
		if err := ensureLocalDir(root, spec.dir); err != nil {
			return "", err
		}
		if harness == "claude" {
			// The hook command embeds machine-specific paths: keep it out of git.
			if err := ensureIgnored(root, spec.dir+"/"+spec.file); err != nil {
				return "", err
			}
		}
		path := filepath.Join(root, spec.dir, spec.file)
		existing, err := readLocal(path)
		if err != nil {
			return "", err
		}
		settings, hooks, err := decodeHooks(existing)
		if err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
		}
		command := hookCommand(harness, executable, root)
		for _, event := range spec.events {
			groups, err := cleanGroups(hooks[event])
			if err != nil {
				return "", fmt.Errorf("%s %s: %w", path, event, err)
			}
			timeout := 10
			if event == "SessionEnd" || event == "Interrupt" {
				timeout = 3
			}
			if harness == "claude" && (event == "Stop" || event == "SubagentStop" || event == "SessionEnd") {
				// These also harvest transcript usage; SessionEnd still runs
				// during shutdown, so allow it the same budget.
				timeout = 15
			}
			if harness == "gemini" {
				if event == "AfterAgent" || event == "PreCompress" {
					timeout = 15 // these also harvest usage
				}
				timeout *= 1000 // Gemini CLI timeouts are milliseconds
			}
			group, _ := json.Marshal(map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": timeout}}})
			groups = append(groups, group)
			hooks[event], _ = json.Marshal(groups)
		}
		settings["hooks"], _ = json.Marshal(hooks)
		result, err := json.MarshalIndent(settings, "", "  ")
		if err != nil {
			return "", err
		}
		result = append(result, '\n')
		if !bytes.Equal(existing, result) {
			if err := replaceFile(path, result); err != nil {
				return "", err
			}
		}
		return path, nil
	default:
		return "", fmt.Errorf("%w: unsupported harness %q", model.ErrInvalid, harness)
	}
}

// InstallPiAuto configures the user's Pi, independent of any project.
func InstallPiAuto(executable string) (string, error) {
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".pi", "agent")
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%w: Pi agent directory must be absolute", model.ErrInvalid)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := ensureLocalDir(dir, "extensions"); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "extensions", "mnemo-auto.ts")
	data, err := readLocal(path)
	if err != nil {
		return "", err
	}
	const marker = "// mnemo-pi-auto=1\n"
	if data != nil && !bytes.HasPrefix(data, []byte(marker)) {
		return "", fmt.Errorf("%w: refusing to replace %s", model.ErrConflict, path)
	}
	bin, err := json.Marshal(executable)
	if err != nil {
		return "", err
	}
	source := append([]byte(marker), bytes.Replace(piSource, []byte(`const attachedExecutable = "mnemo";`), []byte("const attachedExecutable = "+string(bin)+";"), 1)...)
	if !bytes.Equal(data, source) {
		err = replaceFile(path, source)
	}
	return path, err
}

// Inspect reports on-disk declarations, not whether a host trusted or ran them.
func Inspect(root, harness string) (map[string]any, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"harness": harness, "configured": false, "trust": "not_checked", "runtime_verified": false}
	switch harness {
	case "omp", "pi", "opencode":
		dir, sub := extensionDir(harness)
		path := filepath.Join(root, dir, sub, "mnemo.ts")
		if err := inspectLocalParents(root, dir, sub); err != nil {
			return nil, err
		}
		result["path"] = path
		data, err := readLocal(path)
		if err != nil {
			return nil, err
		}
		result["configured"] = bytes.HasPrefix(data, []byte("// mnemo-adapter=1\n"))
		result["discovery"] = "project cwd/" + dir + "/" + sub + "; use explicit --extension for descendant launches"
		if harness == "opencode" {
			result["discovery"] = "opencode loads .opencode/plugins/*.ts from the project"
		}
		if harness == "pi" {
			result["trust_required"] = true
		}
	case "codex", "claude", "gemini":
		spec := hookSpecs[harness]
		path := filepath.Join(root, spec.dir, spec.file)
		if err := inspectLocalParents(root, spec.dir); err != nil {
			return nil, err
		}
		result["path"] = path
		data, err := readLocal(path)
		if err != nil {
			return nil, err
		}
		_, hooks, err := decodeHooks(data)
		if err != nil {
			return nil, err
		}
		configured := []string{}
		for _, event := range spec.events {
			var groups []json.RawMessage
			if err := json.Unmarshal(hooks[event], &groups); len(hooks[event]) > 0 && err != nil {
				return nil, err
			}
			found := false
			for _, raw := range groups {
				var group map[string]json.RawMessage
				if err := json.Unmarshal(raw, &group); err != nil {
					return nil, err
				}
				var handlers []map[string]json.RawMessage
				if err := json.Unmarshal(group["hooks"], &handlers); err != nil {
					return nil, err
				}
				for _, handler := range handlers {
					if ownedHook(handler) {
						found = true
					}
				}
			}
			if found {
				configured = append(configured, event)
			}
		}
		result["configured_events"] = configured
		result["configured"] = len(configured) == len(spec.events)
		result["trust_required"] = harness == "codex"
	default:
		return nil, fmt.Errorf("%w: unsupported harness %q", model.ErrInvalid, harness)
	}
	return result, nil
}

func decodeHooks(data []byte) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	settings := map[string]json.RawMessage{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &settings); err != nil {
			return nil, nil, err
		}
		if settings == nil {
			return nil, nil, fmt.Errorf("%w: hooks file must be an object", model.ErrInvalid)
		}
	}
	hooks := map[string]json.RawMessage{}
	if raw, ok := settings["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return nil, nil, err
		}
		if hooks == nil {
			return nil, nil, fmt.Errorf("%w: hooks must be an object", model.ErrInvalid)
		}
	}
	return settings, hooks, nil
}

func ownedHook(handler map[string]json.RawMessage) bool {
	return text(handler, "type") == "command" && strings.HasPrefix(text(handler, "command"), hookMarker)
}

// Remove only this adapter's handlers, preserving every other group and key.
func cleanGroups(raw json.RawMessage) ([]json.RawMessage, error) {
	groups := []json.RawMessage{}
	if len(raw) == 0 {
		return groups, nil
	}
	if err := json.Unmarshal(raw, &groups); err != nil {
		return nil, err
	}
	if groups == nil {
		return nil, fmt.Errorf("%w: hook groups must be an array", model.ErrInvalid)
	}
	kept := make([]json.RawMessage, 0, len(groups))
	for _, entry := range groups {
		var group map[string]json.RawMessage
		if err := json.Unmarshal(entry, &group); err != nil {
			return nil, err
		}
		if group == nil {
			return nil, fmt.Errorf("%w: hook group must be an object", model.ErrInvalid)
		}
		var handlers []json.RawMessage
		if err := json.Unmarshal(group["hooks"], &handlers); err != nil {
			return nil, err
		}
		if handlers == nil {
			return nil, fmt.Errorf("%w: group hooks must be an array", model.ErrInvalid)
		}
		filtered := make([]json.RawMessage, 0, len(handlers))
		changed := false
		for _, handlerRaw := range handlers {
			var handler map[string]json.RawMessage
			if err := json.Unmarshal(handlerRaw, &handler); err != nil {
				return nil, err
			}
			if ownedHook(handler) {
				changed = true
				continue
			}
			filtered = append(filtered, handlerRaw)
		}
		if !changed {
			kept = append(kept, entry)
			continue
		}
		if len(filtered) == 0 {
			continue
		}
		group["hooks"], _ = json.Marshal(filtered)
		updated, err := json.Marshal(group)
		if err != nil {
			return nil, err
		}
		kept = append(kept, updated)
	}
	return kept, nil
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func projectRoot(root string) (string, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	resolvedRoot, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: project root is not a directory", model.ErrInvalid)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	if resolvedRoot == home {
		return "", fmt.Errorf("%w: refusing project attachment in user home", model.ErrInvalid)
	}
	return absolute, nil
}

func ensureLocalDir(root string, parts ...string) error {
	path := root
	for _, part := range parts {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(path, 0700); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: refusing nonlocal configuration directory %s", model.ErrInvalid, path)
		}
	}
	return nil
}

func inspectLocalParents(root string, parts ...string) error {
	path := root
	for _, part := range parts {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: refusing nonlocal configuration directory %s", model.ErrInvalid, path)
		}
	}
	return nil
}

func readLocal(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: refusing nonregular configuration file %s", model.ErrInvalid, path)
	}
	return os.ReadFile(path)
}

func replaceFile(path string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".mnemo-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer os.Remove(temporary)
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}
