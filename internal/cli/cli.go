package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/zencefilefendi/mnemosyne/internal/adapters"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/spool"
	"github.com/zencefilefendi/mnemosyne/internal/store"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// App keeps presentation at the edge. Every read opens the database read-only.
type App struct {
	in       io.Reader
	out, err io.Writer
	project  string
	json     bool
	version  string
}

type usageError struct{ message string }

func (e usageError) Error() string           { return e.message }
func usage(format string, args ...any) error { return usageError{fmt.Sprintf(format, args...)} }

func Run(args []string, in io.Reader, out, stderr io.Writer, version string) int {
	a := &App{in: in, out: out, err: stderr, version: version}
	code, err := a.execute(context.Background(), args)
	if err == nil {
		return code
	}
	fmt.Fprintln(stderr, "mnemo:", terminalText(err.Error(), false))
	var u usageError
	switch {
	case errors.As(err, &u), errors.Is(err, model.ErrInvalid):
		return 2
	case errors.Is(err, model.ErrNotFound):
		return 4
	case errors.Is(err, model.ErrConflict):
		return 5
	default:
		return 1
	}
}

func (a *App) flags(name string) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	return f
}

func parse(f *flag.FlagSet, args []string) error {
	if err := f.Parse(args); err != nil {
		return usage("%s: %v (see --help)", f.Name(), err)
	}
	return nil
}

func (a *App) execute(ctx context.Context, args []string) (int, error) {
	f := a.flags("mnemo")
	f.StringVar(&a.project, "project", os.Getenv("MNEMO_PROJECT"), "project directory")
	f.BoolVar(&a.json, "json", false, "structured result")
	help := f.Bool("help", false, "help")
	if err := parse(f, args); err != nil {
		return 0, err
	}
	args = f.Args()
	if *help || len(args) == 0 {
		_, err := io.WriteString(a.out, helpText)
		return 0, err
	}
	command := args[0]
	args = args[1:]
	helpArgs := args
	if command == "run" && len(args) > 0 {
		helpArgs = args[:1] // Remaining arguments belong to the child.
	}
	for _, arg := range helpArgs {
		if arg == "--" {
			break
		}
		if arg == "--help" || arg == "-h" {
			return 0, a.commandHelp(command)
		}
	}
	switch command {
	case "version":
		if len(args) != 0 {
			return 0, usage("version takes no arguments")
		}
		return 0, a.print(map[string]string{"version": a.version}, "mnemo "+terminalText(a.version, false)+"\n")
	case "skill":
		text := skillText
		if len(args) == 1 && args[0] == "analyst" {
			text = analystSkillText
		} else if len(args) != 0 {
			return 0, usage("skill accepts only optional analyst")
		}
		_, err := io.WriteString(a.out, text)
		return 0, err
	case "init":
		return 0, a.init(ctx, args)
	case "attach":
		return 0, a.attach(ctx, args)
	case "ingest":
		return 0, a.ingest(ctx, args)
	case "hook":
		return 0, a.hook(ctx, args)
	case "run":
		return a.launch(ctx, args)
	case "sessions":
		return 0, a.sessions(ctx, args)
	case "show":
		return 0, a.show(ctx, args)
	case "events":
		return 0, a.events(ctx, args)
	case "actions":
		return 0, a.actions(ctx, args)
	case "action":
		return 0, a.action(ctx, args)
	case "cost":
		return 0, a.cost(ctx, args)
	case "report":
		return 0, a.report(ctx, args)
	case "scope":
		return 0, a.scope(ctx, args)
	case "summary":
		return 0, a.summary(ctx, args)
	case "timeline":
		return 0, a.timeline(ctx, args)
	case "doctor":
		return 0, a.doctor(ctx, args)
	case "backup":
		return 0, a.backup(ctx, args)
	case "drain":
		return 0, a.drain(ctx, args)
	case "import":
		return 0, a.importHistory(ctx, args)
	case "loops":
		return 0, a.loops(ctx, args)
	case "errors":
		return 0, a.errorsCmd(ctx, args)
	case "mcp":
		return 0, a.mcp(ctx, args)
	case "export":
		return 0, a.export(ctx, args)
	case "dashboard":
		return 0, a.dashboard(ctx, args)
	case "verify-export":
		return 0, a.verifyExport(ctx, args)
	case "anomalies":
		return 0, a.anomalies(ctx, args)
	case "diff":
		return 0, a.diff(ctx, args)
	case "ui":
		return 0, a.ui(ctx, args)
	case "patterns":
		return 0, a.patterns(ctx, args)
	case "targets":
		return 0, a.targets(ctx, args)
	case "verify":
		return a.verify(ctx, args)
	case "checkpoint":
		return 0, a.checkpoint(ctx, args)
	case "prune":
		return 0, a.prune(ctx, args)
	case "prove":
		return 0, a.prove(ctx, args)
	case "verify-proof":
		return 0, a.verifyProof(ctx, args)
	case "migrate":
		if len(args) != 0 {
			return 0, usage("migrate takes no arguments")
		}
		// Opening for write performs any pending upgrade, after a backup.
		s, err := a.open(ctx, true)
		if err != nil {
			return 0, err
		}
		defer s.Close()
		p, err := s.Project(ctx)
		if err != nil {
			return 0, err
		}
		return 0, a.print(map[string]any{"database": p.Database, "schema_version": store.SchemaVersion}, fmt.Sprintf("Database schema is current (version %d): %s\n", store.SchemaVersion, terminalText(p.Database, false)))
	case "session":
		return 0, a.sessionEnd(ctx, args)
	default:
		return 0, usage("unknown command %q (see mnemo --help)", command)
	}
}

func (a *App) print(value any, text string) error {
	if a.json {
		return json.NewEncoder(a.out).Encode(value)
	}
	_, err := io.WriteString(a.out, text)
	return err
}

func (a *App) root(existing bool) (string, error) {
	p := a.project
	if p == "" {
		var err error
		p, err = os.Getwd()
		if err != nil {
			return "", err
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if existing && a.project == "" {
		return store.Discover(abs)
	}
	return abs, nil
}

func (a *App) open(ctx context.Context, write bool) (*store.Store, error) {
	root, err := a.root(true)
	if err != nil {
		return nil, err
	}
	return store.Open(ctx, root, write)
}

const claudeCaptureNotice = "Claude Code records prompts, tool inputs and outputs, final assistant messages, and token usage from its transcript. These can contain secrets. Hooks load when a session starts; restart running sessions.\n"

const geminiCaptureNotice = "Gemini CLI records prompts, tool inputs and outputs, and token usage from its chat recording; model replies are not stored. These can contain secrets. .gemini/settings.json now holds absolute paths: keep it out of shared commits if the project is shared. Project hooks run only in trusted folders; restart running sessions.\n"

const piCaptureNotice = "Pi records user prompts, tool arguments and results, and model usage by default. These can contain secrets. Set MNEMO_PI_TOOLS=0 before starting Pi for metadata only, or MNEMO_PI_PROMPTS=0 or MNEMO_PI_USAGE=0 to omit those events.\n"

func (a *App) init(ctx context.Context, args []string) error {
	f := a.flags("init")
	storageOnly := f.Bool("storage-only", false, "create only the database")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return usage("init takes no positional arguments; select a directory with --project")
	}
	root, err := a.root(false)
	if err != nil {
		return err
	}
	// Recordings hold prompts and tool output: keep them out of git. A
	// storage-only setup in a git work tree left .mnemo/ untracked, one
	// git add away from a commit; outside git it writes nothing else.
	if !*storageOnly || insideGitWorkTree(root) {
		if err := adapters.PrepareProject(root); err != nil {
			return err
		}
	}
	p, err := store.Init(ctx, root)
	if err != nil {
		return err
	}
	if *storageOnly {
		return a.print(p, fmt.Sprintf("Storage only. Database: %s\n", terminalText(p.Database, false)))
	}
	bin, err := executable()
	if err != nil {
		return err
	}
	setup, err := adapters.SetupProject(p.Root, bin)
	if err != nil {
		return err
	}
	return a.print(struct {
		model.Project
		adapters.SetupResult
	}{p, setup}, renderInit(p, setup, terminalColor(a.out)))
}

func executable() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func (a *App) attach(ctx context.Context, args []string) error {
	if len(args) == 2 && args[0] == "--global" && args[1] == "pi" {
		bin, err := executable()
		if err != nil {
			return err
		}
		path, err := adapters.InstallPiAuto(bin)
		if err != nil {
			return err
		}
		return a.print(map[string]string{"harness": "pi", "path": path, "state": "configured", "scope": "user"}, fmt.Sprintf("Configured Pi auto-capture: %s\n", terminalText(path, false))+piCaptureNotice)
	}
	if len(args) != 1 || (args[0] != "omp" && args[0] != "codex" && args[0] != "pi" && args[0] != "claude" && args[0] != "gemini" && args[0] != "opencode") {
		return usage("attach requires pi, omp, codex, claude, gemini, or opencode")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	p, err := s.Project(ctx)
	s.Close()
	if err != nil {
		return err
	}
	bin, err := executable()
	if err != nil {
		return err
	}
	path, err := adapters.Attach(p.Root, args[0], bin)
	if err != nil {
		return err
	}
	text := fmt.Sprintf("Configured %s: %s\n", args[0], terminalText(path, false))
	if args[0] == "pi" {
		text += piCaptureNotice
	}
	if args[0] == "codex" {
		text += "In Codex, use /hooks to review and trust mnemo hooks. Configuration alone does not prove capture.\n"
	}
	if args[0] == "claude" {
		text += claudeCaptureNotice
	}
	if args[0] == "gemini" {
		text += geminiCaptureNotice
	}
	if args[0] == "opencode" {
		text += "opencode records prompts, tool arguments, results and failures, and model usage; assistant text is not stored. These can contain secrets. Plugins load when opencode starts.\n"
	}
	return a.print(map[string]string{"harness": args[0], "path": path, "state": "configured"}, text)
}

func (a *App) ingest(ctx context.Context, args []string) error {
	f := a.flags("ingest")
	harness := f.String("harness", "", "source harness")
	session := f.String("session", os.Getenv("MNEMO_SESSION_ID"), "capture execution ID")
	source := f.String("source-session", "", "source conversation ID")
	cwd := f.String("cwd", "", "source working directory")
	agent := f.String("agent", "", "source agent ID")
	parent := f.String("parent-agent", "", "source parent agent ID")
	sourceEvent := f.String("source-event", "", "stable source event ID")
	eventType := f.String("type", "", "event type override")
	file := f.String("file", "-", "JSON payload path or -")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *harness == "" || *session == "" {
		return usage("ingest requires --harness and --session")
	}
	raw, err := a.payload(*file)
	if err != nil {
		return err
	}
	input, err := adapters.Normalize(*harness, *session, raw)
	if err != nil {
		return err
	}
	if *source != "" {
		input.SourceSessionID = *source
	}
	if *cwd != "" {
		input.WorkingDirectory = *cwd
	}
	if *agent != "" {
		input.AgentID = *agent
	}
	if *parent != "" {
		input.ParentAgentID = *parent
	}
	if *sourceEvent != "" {
		input.SourceEventID = *sourceEvent
	}
	if *eventType != "" {
		input.Type = *eventType
	}
	s, err := a.open(ctx, true)
	if err != nil {
		return err
	}
	defer s.Close()
	receipt, err := s.Record(ctx, input)
	if err != nil {
		return err
	}
	return a.print(receipt, fmt.Sprintf("%s  committed sequence %d\n", receipt.ID, receipt.Sequence))
}

func (a *App) payload(file string) ([]byte, error) {
	if file == "-" {
		return io.ReadAll(a.in)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("read payload: %w", err)
	}
	return raw, nil
}

// hook intentionally emits nothing on stdout: many hook events interpret stdout
// as instructions to the model. A receipt here would alter the captured run.
func (a *App) hook(ctx context.Context, args []string) error {
	if len(args) != 1 || (args[0] != "codex" && args[0] != "claude" && args[0] != "gemini") {
		return usage("hook requires codex, claude or gemini")
	}
	harness := args[0]
	raw, err := io.ReadAll(a.in)
	if err != nil {
		return err
	}
	s, err := a.open(ctx, true)
	if err != nil {
		return err
	}
	defer s.Close()
	return a.recordHook(ctx, s, harness, raw, os.Getenv("MNEMO_SESSION_ID"), "", "")
}

// recordHook commits one native hook observation. The direct receiver and the
// spool drainer share it, so both paths record identical evidence. receivedAt
// and spoolName come from a spool envelope; usage errors are permanent.
func (a *App) recordHook(ctx context.Context, s *store.Store, harness string, raw []byte, capture, receivedAt, spoolName string) error {
	if harness == "gemini" {
		// AfterAgent repeats the model's whole reply; assistant text is never
		// recorded (the boundary every harness keeps), so drop it here.
		var event map[string]json.RawMessage
		if json.Unmarshal(raw, &event) == nil && event != nil {
			if _, ok := event["prompt_response"]; ok {
				delete(event, "prompt_response")
				if stripped, err := json.Marshal(event); err == nil {
					raw = stripped
				}
			}
		}
	}
	input, err := adapters.Normalize(harness, "", raw)
	if err != nil {
		return err
	}
	if input.Type == "" || input.SourceSessionID == "" {
		return usage("%s hook requires hook_event_name and session_id", harness)
	}
	var fields struct {
		Source              string `json:"source"`
		TranscriptPath      string `json:"transcript_path"`
		AgentTranscriptPath string `json:"agent_transcript_path"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return usage("invalid hook JSON")
	}
	input.ReceivedAt = receivedAt
	fresh := false
	switch harness {
	case "codex":
		fresh = input.Type == "SessionStart" && (fields.Source == "startup" || fields.Source == "resume" || fields.Source == "fork")
	case "claude", "gemini":
		// "compact" continues the same conversation; the others begin one.
		fresh = input.Type == "SessionStart" && (fields.Source == "startup" || fields.Source == "resume" || fields.Source == "clear")
	}
	record := func(in model.Input, lifecycle store.SourceLifecycle) error {
		in.ReceivedAt = receivedAt
		if capture != "" {
			in.SessionID = capture
			_, err := s.Record(ctx, in)
			return err
		}
		// Only a standalone source shutdown closes its session; a launched
		// process has its own independent exit observation.
		_, err := s.RecordSource(ctx, in, lifecycle)
		return err
	}
	if harness == "claude" {
		// Harvest before SessionEnd closes the execution the usage belongs to.
		var harvestErr error
		switch input.Type {
		case "Stop", "SessionEnd", "PreCompact":
			harvestErr = a.harvestClaude(ctx, s, input, fields.TranscriptPath, "", false, record)
		case "SubagentStop":
			harvestErr = a.harvestClaude(ctx, s, input, fields.AgentTranscriptPath, input.AgentID, true, record)
		}
		if harvestErr != nil {
			// Usage is secondary evidence: never lose the hook event over it.
			fmt.Fprintln(a.err, "mnemo: claude usage harvest:", terminalText(harvestErr.Error(), false))
		}
	}
	// Gemini and Codex hooks carry no usage: read it from the transcript the
	// hook names, at turn and session boundaries.
	harvest := (func(string, string) ([]model.Input, func() error, error))(nil)
	transcript, agent := fields.TranscriptPath, ""
	switch {
	case harness == "gemini" && (input.Type == "AfterAgent" || input.Type == "SessionEnd" || input.Type == "PreCompress"):
		harvest = adapters.HarvestGeminiUsage
	case harness == "codex" && (input.Type == "Stop" || input.Type == "SessionEnd" || input.Type == "PreCompact" || input.Type == "Interrupt"):
		harvest = adapters.HarvestCodexUsage
	case harness == "codex" && input.Type == "SubagentStop":
		// A subagent writes its own rollout; its usage is the subagent's.
		harvest = adapters.HarvestCodexUsage
		transcript, agent = fields.AgentTranscriptPath, input.AgentID
	}
	if harvest != nil {
		project, err := s.Project(ctx)
		harvestErr := err
		if err == nil {
			inputs, commit, err := harvest(transcript, filepath.Join(project.Root, ".mnemo", "cursors"))
			harvestErr = err
			if err == nil {
				harvestErr = storeHarvest(ctx, s, input, harness, agent, inputs, commit, record)
			}
		}
		if harvestErr != nil {
			fmt.Fprintln(a.err, "mnemo:", harness, "usage harvest:", terminalText(harvestErr.Error(), false))
		}
	}
	// Only the hook's own event carries the spool receipt: harvested usage is
	// deduplicated by message ID, so replaying it after a crash is harmless.
	input.SpoolName = spoolName
	return record(input, store.SourceLifecycle{Rotate: fresh, End: input.Type == "SessionEnd"})
}

// harvestClaude stores transcript usage under the hook's source session.
// Replays of an already stored message are duplicates, not errors.
func (a *App) harvestClaude(ctx context.Context, s *store.Store, hook model.Input, transcript, agent string, subagent bool,
	record func(model.Input, store.SourceLifecycle) error) error {
	project, err := s.Project(ctx)
	if err != nil {
		return err
	}
	inputs, commit, err := adapters.HarvestClaudeUsage(transcript, filepath.Join(project.Root, ".mnemo", "cursors"), subagent)
	if err != nil {
		return err
	}
	return storeHarvest(ctx, s, hook, "claude", agent, inputs, commit, record)
}

// storeHarvest stores harvested usage under the hook's source session, then
// advances the cursor. Usage already stored by an earlier execution of the
// same conversation is skipped; replays are duplicates, not errors.
func storeHarvest(ctx context.Context, s *store.Store, hook model.Input, harness, agent string, inputs []model.Input, commit func() error,
	record func(model.Input, store.SourceLifecycle) error) error {
	// A harvest may return more than one type (Codex: usage and outcomes);
	// each is deduplicated within its own type.
	ids := map[string][]string{}
	for _, in := range inputs {
		ids[in.Type] = append(ids[in.Type], in.SourceEventID)
	}
	known := map[string]map[string]bool{}
	for typ, list := range ids {
		k, err := s.KnownSourceEvents(ctx, harness, hook.SourceSessionID, agent, typ, list)
		if err != nil {
			return err
		}
		known[typ] = k
	}
	var failures []error
	for _, in := range inputs {
		if known[in.Type][in.SourceEventID] {
			continue // Already stored under an earlier execution of this conversation.
		}
		in.SourceSessionID, in.AgentID, in.WorkingDirectory = hook.SourceSessionID, agent, hook.WorkingDirectory
		if err := record(in, store.SourceLifecycle{}); err != nil && !errors.Is(err, model.ErrConflict) {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	return commit()
}

func (a *App) sessions(ctx context.Context, args []string) error {
	f := a.flags("sessions")
	limit := f.Int("limit", 50, "maximum sessions")
	before := f.String("before", "", "exclusive session ID from the preceding page")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *limit < 1 || *limit > 10000 {
		return usage("sessions: --limit must be 1..10000")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	rows, err := s.Sessions(ctx, *limit, *before)
	if err != nil {
		return err
	}
	var b strings.Builder
	if len(rows) == 0 {
		b.WriteString("No sessions.\n")
	}
	for _, r := range rows {
		state := "end not observed"
		if r.EndedAt != "" {
			state = "ended"
		}
		fmt.Fprintf(&b, "%s  %-7s %s  events=%d  %s\n", terminalText(r.ID, false), terminalText(r.Harness, false), terminalText(r.StartedAt, false), r.EventCount, state)
	}
	return a.print(rows, b.String())
}

func (a *App) show(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usage("show requires an execution session ID")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	row, err := s.Session(ctx, args[0])
	if err != nil {
		return err
	}
	end := row.EndedAt
	if end == "" {
		end = "not observed"
	}
	exit := "unknown"
	if row.ExitCode != nil {
		exit = strconv.Itoa(*row.ExitCode)
	}
	return a.print(row, fmt.Sprintf("%s\nHarness: %s\nSource conversation: %s\nDirectory: %s\nStarted: %s\nEnded: %s\nExit code: %s\nEvents: %d\n", terminalText(row.ID, false), terminalText(row.Harness, false), terminalText(row.SourceSessionID, false), terminalText(row.WorkingDirectory, false), terminalText(row.StartedAt, false), terminalText(end, false), exit, row.EventCount))
}

func (a *App) events(ctx context.Context, args []string) error {
	f := a.flags("events")
	session := f.String("session", "", "capture execution ID")
	after := f.Int64("after", 0, "exclusive ingestion sequence")
	through := f.Int64("through", 0, "positive inclusive snapshot sequence")
	limit := f.Int("limit", 100, "maximum events")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *limit < 1 || *limit > 10000 || *after < 0 || *through < 0 || (flagProvided(f, "through") && *through == 0) {
		return usage("events: --limit must be 1..10000; --after must be nonnegative; --through must be positive")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	if *session != "" {
		if _, err := s.Session(ctx, *session); err != nil {
			return err
		}
	}
	rows, err := s.Events(ctx, *session, *after, *through, *limit)
	if err != nil {
		return err
	}
	var b strings.Builder
	if len(rows) == 0 {
		b.WriteString("No events.\n")
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "%d  %s  %s  %s", r.Sequence, terminalText(r.ID, false), terminalText(r.ReceivedAt, false), terminalText(r.Type, false))
		if r.ProjectionIssue != "" {
			fmt.Fprintf(&b, "  raw-only=%s", r.ProjectionIssue)
		} else if r.ToolName != "" {
			fmt.Fprintf(&b, "  tool=%s call=%s", terminalText(r.ToolName, false), terminalText(r.ToolCallID, false))
		}
		b.WriteByte('\n')
	}
	return a.print(rows, b.String())
}

func (a *App) doctor(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return usage("doctor takes no arguments")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.Check(ctx); err != nil {
		return err
	}
	p, err := s.Project(ctx)
	if err != nil {
		return err
	}
	configured := map[string]any{}
	for _, h := range []string{"omp", "codex", "pi", "claude", "gemini", "opencode"} {
		state, err := adapters.Inspect(p.Root, h)
		if err != nil {
			return err
		}
		configured[h] = state
	}
	rows, err := s.Sessions(ctx, 10, "")
	if err != nil {
		return err
	}
	observations := map[string]int64{}
	for _, row := range rows {
		observations[row.Harness] += row.EventCount
	}
	issues, err := s.ProjectionIssues(ctx)
	if err != nil {
		return err
	}
	pending, err := spool.List(p.Root)
	if err != nil {
		return err
	}
	failed, _ := filepath.Glob(filepath.Join(spool.FailedDir(p.Root), "*.json"))
	value := map[string]any{"project": p, "database_check": "ok", "projection_issues": issues, "adapters": configured, "recent_event_counts": observations, "trust": "not verified; review Codex /hooks", "coverage": "Only events exposed by the selected harness integration are observable.",
		"spool_pending": len(pending), "spool_failed": len(failed)}
	var b strings.Builder
	fmt.Fprintf(&b, "Project: %s\nDatabase: %s\nIntegrity: ok\n", terminalText(p.Root, false), terminalText(p.Database, false))
	if len(issues) > 0 {
		fmt.Fprintf(&b, "Raw-only events: unsupported JSON=%d; duplicate keys=%d (inspect with events)\n", issues["unsupported_json"], issues["duplicate_json_key"])
	}
	for _, h := range []string{"omp", "codex", "pi", "claude", "gemini", "opencode"} {
		encoded, _ := json.Marshal(configured[h])
		fmt.Fprintf(&b, "%s: %s; events in latest 10 sessions=%d\n", h, terminalText(string(encoded), false), observations[h])
	}
	fmt.Fprintf(&b, "Spool: pending=%d failed=%d", len(pending), len(failed))
	if len(pending) > 0 {
		b.WriteString(" (run mnemo drain --wait to commit now)")
	}
	if len(failed) > 0 {
		b.WriteString(" (see .mnemo/spool/failed/*.error)")
	}
	b.WriteString("\n")
	b.WriteString("Codex trust: not verified; review /hooks. Configured is not proof of capture.\nCoverage: native harness events only; nested operations and truncated output may be missing.\n")
	importable := importableHistory(p.Root)
	value["importable_history"] = importable
	if total := importable["claude"] + importable["gemini"] + importable["codex"]; total > 0 {
		fmt.Fprintf(&b, "History on this machine for this project: claude=%d gemini=%d codex=%d conversations (mnemo import <harness> backfills them; already recorded ones are skipped)\n",
			importable["claude"], importable["gemini"], importable["codex"])
	}
	return a.print(value, b.String())
}

// importableHistory counts the conversations each importer would find for
// the project. It reads only directories and first lines; a harness whose
// history is missing or unreadable counts zero rather than failing doctor.
func importableHistory(root string) map[string]int {
	out := map[string]int{"claude": 0, "gemini": 0, "codex": 0}
	if transcripts, err := adapters.FindTranscripts(claudeProjectsDir()); err == nil {
		for main := range transcripts {
			if dir := transcriptCwd(main); dir != "" && within(dir, root) {
				out["claude"]++
			}
		}
	}
	if found, err := adapters.FindGeminiRecordings(geminiDir(), root); err == nil {
		out["gemini"] = len(found)
	}
	if found, err := adapters.FindCodexRollouts(codexHome(), root); err == nil {
		out["codex"] = len(found)
	}
	return out
}

func (a *App) backup(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return usage("backup requires a new destination file")
	}
	destination, err := filepath.Abs(args[0])
	if err != nil {
		return err
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.Backup(ctx, destination); err != nil {
		return err
	}
	return a.print(map[string]string{"path": destination}, "Created consistent backup: "+terminalText(destination, false)+"\n")
}

func (a *App) sessionEnd(ctx context.Context, args []string) error {
	if len(args) < 2 || len(args) > 3 || args[0] != "end" {
		return usage("session end SESSION_ID [EXIT_CODE]")
	}
	var code *int
	if len(args) == 3 {
		v, err := strconv.Atoi(args[2])
		if err != nil {
			return usage("exit code must be an integer")
		}
		code = &v
	}
	s, err := a.open(ctx, true)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.EndSession(ctx, args[1], code); err != nil {
		return err
	}
	return a.print(map[string]string{"id": args[1], "state": "ended"}, terminalText(args[1], false)+"  end recorded\n")
}

// insideGitWorkTree reports whether dir or an ancestor holds .git.
func insideGitWorkTree(dir string) bool {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}
