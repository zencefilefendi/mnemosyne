package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/adapters"
)

func claudeProjectsDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "projects")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "projects")
}

// transcriptCwd reads only as far as the first line naming a cwd.
func transcriptCwd(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 1<<20)
	for i := 0; i < 200; i++ {
		line, err := reader.ReadBytes('\n')
		var l struct {
			Cwd string `json:"cwd"`
		}
		if json.Unmarshal(line, &l) == nil && l.Cwd != "" {
			return l.Cwd
		}
		if err != nil {
			return ""
		}
	}
	return ""
}

// within reports whether path is dir or below it. The root contains
// everything: a separator-suffix test would make it "//" and match nothing.
func within(path, dir string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

type importLine struct {
	Transcript string `json:"transcript"`
	Source     string `json:"source_session_id"`
	Cwd        string `json:"cwd"`
	Status     string `json:"status"`
	Session    string `json:"session_id,omitempty"`
	Events     int    `json:"events"`
	Recorded   int    `json:"recorded"`
	ToolCalls  int    `json:"tool_calls"`
	Prompts    int    `json:"prompts"`
	Responses  int    `json:"responses"`
	Subagents  int    `json:"subagents"`
}

func (a *App) importHistory(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "gemini" {
		return a.importRecordings(ctx, args[1:], geminiSource)
	}
	if len(args) > 0 && args[0] == "codex" {
		return a.importRecordings(ctx, args[1:], codexSource)
	}
	if len(args) == 0 || args[0] != "claude" {
		return usage("import supports: claude, gemini, codex")
	}
	f := a.flags("import")
	cwd := f.String("cwd", "", "import conversations whose working directory is this directory or below it (default: project root)")
	source := f.String("projects-dir", claudeProjectsDir(), "Claude Code projects directory")
	dryRun := f.Bool("dry-run", false, "report what would be imported without writing")
	includeActive := f.Bool("include-active", false, "also import transcripts modified in the last --active-window")
	window := f.Duration("active-window", 5*time.Minute, "a transcript modified this recently may still be running")
	if err := parse(f, args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usage("import claude takes no positional arguments")
	}
	s, err := a.open(ctx, !*dryRun)
	if err != nil {
		return err
	}
	defer s.Close()
	p, err := s.Project(ctx)
	if err != nil {
		return err
	}
	filter := p.Root
	if *cwd != "" {
		if filter, err = filepath.Abs(*cwd); err != nil {
			return err
		}
	}
	transcripts, err := adapters.FindTranscripts(*source)
	if err != nil {
		return err
	}
	mains := make([]string, 0, len(transcripts))
	for main := range transcripts {
		mains = append(mains, main)
	}
	sort.Strings(mains)
	var lines []importLine
	totals := map[string]int{}
	for _, main := range mains {
		dir := transcriptCwd(main)
		if dir == "" || !within(dir, filter) {
			continue
		}
		line := importLine{Transcript: main, Cwd: dir}
		t, err := adapters.ReadTranscript(main, "")
		if err != nil {
			return fmt.Errorf("%s: %w", main, err)
		}
		line.Source = t.SourceSessionID
		inputs := t.Inputs
		line.ToolCalls, line.Prompts, line.Responses = t.ToolCalls, t.Prompts, t.Responses
		last, first := t.Last, t.First
		modified := t.Modified
		for _, sub := range transcripts[main] {
			agent, err := adapters.SubagentID(sub)
			if err != nil {
				continue
			}
			st, err := adapters.ReadTranscript(sub, agent)
			if err != nil {
				return fmt.Errorf("%s: %w", sub, err)
			}
			if st.SourceSessionID != "" && st.SourceSessionID != t.SourceSessionID {
				continue
			}
			line.Subagents++
			inputs = append(inputs, st.Inputs...)
			line.ToolCalls, line.Responses = line.ToolCalls+st.ToolCalls, line.Responses+st.Responses
			if st.Last != "" && (last == "" || adapters.Before(last, st.Last)) {
				last = st.Last
			}
			if st.First != "" && (first == "" || adapters.Before(st.First, first)) {
				first = st.First
			}
			if st.Modified.After(modified) {
				modified = st.Modified
			}
		}
		// Interleave subagent work with the main conversation by time.
		sort.SliceStable(inputs, func(i, j int) bool { return adapters.Before(inputs[i].ReceivedAt, inputs[j].ReceivedAt) })
		line.Events = len(inputs)
		active := time.Since(modified) < *window
		switch {
		case len(inputs) == 0 || t.SourceSessionID == "":
			line.Status = "empty"
		case active && !*includeActive:
			line.Status = "active"
		case *dryRun:
			line.Status = "would_import"
		default:
			for i := range inputs {
				inputs[i].SourceSessionID = t.SourceSessionID
			}
			r, err := s.ImportSession(ctx, "claude", adapters.ImportAdapterVersion, t.SourceSessionID, dir, first, last, inputs, !active)
			if err != nil {
				return fmt.Errorf("import %s: %w", t.SourceSessionID, err)
			}
			line.Status, line.Session, line.Recorded = r.Status, r.SessionID, r.Recorded
		}
		totals[line.Status]++
		totals["events"] += line.Recorded
		lines = append(lines, line)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Claude Code transcripts under %s for %s\n", terminalText(*source, false), terminalText(filter, false))
	for _, l := range lines {
		fmt.Fprintf(&b, "  %-13s %s  events=%d recorded=%d tools=%d prompts=%d responses=%d subagents=%d\n",
			l.Status, l.Source, l.Events, l.Recorded, l.ToolCalls, l.Prompts, l.Responses, l.Subagents)
	}
	fmt.Fprintf(&b, "Conversations: %d imported, %d unchanged, %d already captured live, %d active (skipped), %d empty", totals["imported"], totals["unchanged"], totals["live_captured"], totals["active"], totals["empty"])
	if *dryRun {
		fmt.Fprintf(&b, ", %d would be imported (dry run)", totals["would_import"])
	}
	fmt.Fprintf(&b, "\nEvents recorded: %d. Imported events carry adapter_version %s and the transcript's timestamps; credentials are redacted as for live capture.\n", totals["events"], adapters.ImportAdapterVersion)
	if len(lines) == 0 {
		b.WriteString("No transcripts matched. Use --cwd to select another original working directory.\n")
	}
	return a.print(map[string]any{"projects_dir": *source, "cwd": filter, "conversations": lines, "totals": totals}, b.String())
}

func geminiDir() string {
	if dir := os.Getenv("GEMINI_CLI_HOME"); dir != "" {
		return filepath.Join(dir, ".gemini")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".gemini")
}

type recording struct{ path, cwd string }

// recordingSource describes where a harness keeps its history and how one
// file becomes the events its hooks produce.
type recordingSource struct {
	harness, label, dirFlag, dirHelp, defaultDir, missing string
	find                                                  func(dir, root string) ([]recording, error)
	read                                                  func(path string) (adapters.Transcript, error)
}

var geminiSource = recordingSource{
	harness: "gemini", label: "Gemini CLI recordings", dirFlag: "gemini-dir", dirHelp: "Gemini CLI directory (holds projects.json and tmp/)",
	defaultDir: geminiDir(),
	missing:    "No recordings matched. Gemini CLI records chats under <gemini-dir>/tmp/<project>/chats; use --cwd or --gemini-dir to select others.\n",
	find: func(dir, root string) ([]recording, error) {
		found, err := adapters.FindGeminiRecordings(dir, root)
		out := make([]recording, len(found))
		for i, r := range found {
			out[i] = recording{r.Path, r.Cwd}
		}
		return out, err
	},
	read: adapters.ReadGeminiRecording,
}

var codexSource = recordingSource{
	harness: "codex", label: "Codex rollouts", dirFlag: "codex-home", dirHelp: "Codex home (holds sessions/ and archived_sessions/)",
	defaultDir: codexHome(),
	missing:    "No rollouts matched. Codex keeps threads under <codex-home>/sessions; use --cwd or --codex-home to select others.\n",
	find: func(dir, root string) ([]recording, error) {
		found, err := adapters.FindCodexRollouts(dir, root)
		out := make([]recording, len(found))
		for i, r := range found {
			out[i] = recording{r.Path, r.Cwd}
		}
		return out, err
	},
	read: adapters.ReadCodexRollout,
}

func codexHome() string {
	if dir := os.Getenv("CODEX_HOME"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

// importRecordings backfills a harness's history as the events its hooks
// produce, through the same path as Claude imports: known events are
// skipped, conversations captured live are left alone, redaction and the
// Merkle log apply.
func (a *App) importRecordings(ctx context.Context, args []string, src recordingSource) error {
	f := a.flags("import " + src.harness)
	cwd := f.String("cwd", "", "import conversations of this project directory or below it (default: project root)")
	source := f.String(src.dirFlag, src.defaultDir, src.dirHelp)
	dryRun := f.Bool("dry-run", false, "report what would be imported without writing")
	includeActive := f.Bool("include-active", false, "also import files modified in the last --active-window")
	window := f.Duration("active-window", 5*time.Minute, "a file modified this recently may still be running")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usage("import %s takes no positional arguments", src.harness)
	}
	s, err := a.open(ctx, !*dryRun)
	if err != nil {
		return err
	}
	defer s.Close()
	p, err := s.Project(ctx)
	if err != nil {
		return err
	}
	filter := p.Root
	if *cwd != "" {
		if filter, err = filepath.Abs(*cwd); err != nil {
			return err
		}
	}
	recordings, err := src.find(*source, filter)
	if err != nil {
		return err
	}
	var lines []importLine
	totals := map[string]int{}
	for _, rec := range recordings {
		t, err := src.read(rec.path)
		if err != nil {
			return fmt.Errorf("%s: %w", rec.path, err)
		}
		line := importLine{Transcript: rec.path, Cwd: rec.cwd, Source: t.SourceSessionID, Events: len(t.Inputs),
			ToolCalls: t.ToolCalls, Prompts: t.Prompts, Responses: t.Responses}
		active := time.Since(t.Modified) < *window
		switch {
		case len(t.Inputs) == 0 || t.SourceSessionID == "":
			line.Status = "empty"
		case active && !*includeActive:
			line.Status = "active"
		case *dryRun:
			line.Status = "would_import"
		default:
			r, err := s.ImportSession(ctx, src.harness, adapters.ImportAdapterVersion, t.SourceSessionID, rec.cwd, t.First, t.Last, t.Inputs, !active)
			if err != nil {
				return fmt.Errorf("import %s: %w", t.SourceSessionID, err)
			}
			line.Status, line.Session, line.Recorded = r.Status, r.SessionID, r.Recorded
		}
		totals[line.Status]++
		totals["events"] += line.Recorded
		lines = append(lines, line)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s under %s for %s\n", src.label, terminalText(*source, false), terminalText(filter, false))
	for _, l := range lines {
		fmt.Fprintf(&b, "  %-13s %s  events=%d recorded=%d tools=%d prompts=%d responses=%d\n",
			l.Status, terminalText(l.Source, false), l.Events, l.Recorded, l.ToolCalls, l.Prompts, l.Responses)
	}
	fmt.Fprintf(&b, "Conversations: %d imported, %d unchanged, %d already captured live, %d active (skipped), %d empty", totals["imported"], totals["unchanged"], totals["live_captured"], totals["active"], totals["empty"])
	if *dryRun {
		fmt.Fprintf(&b, ", %d would be imported (dry run)", totals["would_import"])
	}
	fmt.Fprintf(&b, "\nEvents recorded: %d. Model replies and reasoning are not imported; credentials are redacted as for live capture.\n", totals["events"])
	if len(lines) == 0 {
		b.WriteString(src.missing)
	}
	return a.print(map[string]any{src.dirFlag: *source, "cwd": filter, "conversations": lines, "totals": totals}, b.String())
}
