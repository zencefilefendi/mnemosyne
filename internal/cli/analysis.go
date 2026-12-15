package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/analysis"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func (a *App) analysisInput(ctx context.Context, f *flag.FlagSet, sessions executionFlags, through int64) ([]analysis.Action, int64, error) {
	if through < 0 || (flagProvided(f, "through") && through == 0) {
		return nil, 0, usage("--through must be positive")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return nil, 0, err
	}
	defer s.Close()
	for _, id := range sessions {
		if _, err := s.Session(ctx, id); err != nil {
			return nil, 0, err
		}
	}
	return s.AnalysisActions(ctx, sessions, through)
}

func (a *App) loops(ctx context.Context, args []string) error {
	f := a.flags("loops")
	var sessions executionFlags
	f.Var(&sessions, "session", "execution ID (repeatable; default all)")
	through := f.Int64("through", 0, "positive inclusive sequence bound")
	minFailures := f.Int("min-failures", 2, "failures of one family that make a struggle")
	gap := f.Int("gap", 6, "maximum actions between related attempts")
	limit := f.Int("limit", 20, "maximum struggles shown")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *minFailures < 2 || *gap < 1 || *limit < 1 {
		return usage("loops takes no positional arguments; --min-failures >= 2, --gap and --limit >= 1")
	}
	actions, bound, err := a.analysisInput(ctx, f, sessions, *through)
	if err != nil {
		return err
	}
	all := analysis.Loops(actions, *minFailures, *gap)
	shown := all[:min(len(all), *limit)]
	var b strings.Builder
	fmt.Fprintf(&b, "%d struggles in %d actions (through=%d). A struggle is %d+ explicit failures of one family within %d actions.\n", len(all), len(actions), bound, *minFailures, *gap)
	for _, st := range shown {
		fmt.Fprintf(&b, "\n%s  failures=%d attempts=%d  session=%s agent=%s  sequences %d..%d\n", terminalText(st.Family, false), st.Failures, st.Attempts, st.SessionID, knownText(st.AgentID), st.FirstSeq, st.LastSeq)
		for i, p := range st.Failed {
			fmt.Fprintf(&b, "  ✗ %s  %s\n", st.FailedIDs[i], terminalText(p, false))
		}
		if st.Resolution != nil {
			fmt.Fprintf(&b, "  ✓ %s  %s   ← what finally worked\n", st.Resolution.ID, terminalText(st.Resolution.Preview, false))
		} else {
			b.WriteString("  ? unresolved: no later success of this family nearby\n")
		}
	}
	if len(all) > 0 {
		b.WriteString("\nInspect with: mnemo action --input --output ACTION_ID\n")
	}
	return a.print(map[string]any{"through_sequence": bound, "actions": len(actions), "struggles": shown, "total": len(all)}, b.String())
}

func (a *App) patterns(ctx context.Context, args []string) error {
	f := a.flags("patterns")
	var sessions executionFlags
	f.Var(&sessions, "session", "execution ID (repeatable; default all)")
	through := f.Int64("through", 0, "positive inclusive sequence bound")
	minSessions := f.Int("min-sessions", 2, "sessions a sequence must recur in")
	minLen := f.Int("min-length", 2, "shortest sequence")
	maxLen := f.Int("max-length", 5, "longest sequence")
	limit := f.Int("limit", 15, "maximum patterns shown")
	by := f.String("by", "family", "family (Bash:go test) or signature (arguments shaped)")
	gap := f.Int("gap", 3, "other steps allowed between consecutive pattern steps (0: contiguous)")
	exclude := executionFlags{"ToolSearch", "TodoWrite", "TodoRead", "mcp__ccd_turn__update_plan"}
	f.Var(&exclude, "exclude", "tool or family to ignore (repeatable; defaults: planning plumbing such as ToolSearch, TodoWrite, TodoRead)")
	primitives := f.Bool("include-primitives", false, "keep inspection commands (cat, sed, grep, ls, ...) as steps")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *minSessions < 1 || *minLen < 1 || *maxLen < *minLen || *maxLen > 12 || *limit < 1 || (*by != "family" && *by != "signature") || *gap < 0 || *gap > 20 {
		return usage("patterns takes no positional arguments; 1 <= --min-length <= --max-length <= 12; --by family|signature")
	}
	opts := analysis.PatternOptions{ByFamily: *by == "family", Exclude: map[string]bool{}, MaxGap: *gap}
	for _, tool := range exclude {
		opts.Exclude[tool] = true
	}
	if !*primitives {
		for _, family := range analysis.Primitives {
			opts.Exclude[family] = true
		}
	}
	actions, bound, err := a.analysisInput(ctx, f, sessions, *through)
	if err != nil {
		return err
	}
	all := analysis.Patterns(actions, *minLen, *maxLen, *minSessions, opts)
	shown := all[:min(len(all), *limit)]
	var b strings.Builder
	fmt.Fprintf(&b, "%d closed recurring %s sequences (gap ≤ %d) in %d actions (through=%d), each in %d+ sessions. Candidates for a deterministic tool:\n", len(all), *by, *gap, len(actions), bound, *minSessions)
	for i, p := range shown {
		fmt.Fprintf(&b, "\n%d. %d sessions, %d occurrences\n", i+1, p.Sessions, p.Count)
		for _, sig := range p.Signatures {
			fmt.Fprintf(&b, "   → %s\n", terminalText(sig, false))
		}
		fmt.Fprintf(&b, "   evidence: %s\n", strings.Join(p.Examples[0], " "))
		if len(p.Previews) > 0 && p.Previews[0] != "" {
			fmt.Fprintf(&b, "   e.g. %s\n", terminalText(p.Previews[0], false))
		}
	}
	return a.print(map[string]any{"through_sequence": bound, "actions": len(actions), "patterns": shown, "total": len(all)}, b.String())
}

func (a *App) targets(ctx context.Context, args []string) error {
	f := a.flags("targets")
	var sessions executionFlags
	f.Var(&sessions, "session", "execution ID (repeatable; default all)")
	through := f.Int64("through", 0, "positive inclusive sequence bound")
	scopePath := f.String("scope", "", "rules-of-engagement JSON {\"allow\":[...],\"deny\":[...]}")
	failOnViolation := f.Bool("fail-on-violation", false, "exit 5 if any target is out of scope or denied")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || (*failOnViolation && *scopePath == "") {
		return usage("targets takes no positional arguments; --fail-on-violation requires --scope")
	}
	var scope *analysis.Scope
	if *scopePath != "" {
		data, err := os.ReadFile(*scopePath)
		if err != nil {
			return err
		}
		parsed, err := analysis.ParseScope(data)
		if err != nil {
			return fmt.Errorf("%w: %w", model.ErrInvalid, err)
		}
		scope = &parsed
	}
	actions, bound, err := a.analysisInput(ctx, f, sessions, *through)
	if err != nil {
		return err
	}
	found := analysis.Targets(actions)
	if scope != nil {
		found = scope.Classify(found)
	}
	violations := 0
	var b strings.Builder
	fmt.Fprintf(&b, "%d network targets in %d actions (through=%d)\n", len(found), len(actions), bound)
	for _, t := range found {
		mark := " "
		switch t.Scope {
		case "denied":
			mark, violations = "⛔", violations+1
		case "out_of_scope":
			mark, violations = "⚠", violations+1
		case "in_scope":
			mark = "✓"
		}
		ports := ""
		if len(t.Ports) > 0 {
			ports = ":" + strings.Join(t.Ports, ",")
		}
		fmt.Fprintf(&b, "%s %-40s %-9s x%-4d sessions=%d via %s  first=%s\n", mark, terminalText(t.Host+ports, false), t.Kind, t.Occurrences, t.Sessions, strings.Join(t.Programs, ","), t.FirstAction)
		if t.Scope == "denied" || t.Scope == "out_of_scope" {
			fmt.Fprintf(&b, "    %s %s\n", t.Scope, terminalText(t.Preview, false))
		}
	}
	if scope != nil {
		fmt.Fprintf(&b, "Scope violations: %d\n", violations)
	} else {
		b.WriteString("No --scope given: inventory only.\n")
	}
	b.WriteString("Coverage: targets named in recorded tool inputs only; a script's own connections are not observed.\n")
	if err := a.print(map[string]any{"through_sequence": bound, "actions": len(actions), "targets": found, "violations": violations, "scoped": scope != nil}, b.String()); err != nil {
		return err
	}
	if *failOnViolation && violations > 0 {
		return fmt.Errorf("%d targets outside the engagement scope: %w", violations, model.ErrConflict)
	}
	return nil
}

func (a *App) diff(ctx context.Context, args []string) error {
	f := a.flags("diff")
	through := f.Int64("through", 0, "positive inclusive sequence bound")
	by := f.String("by", "family", "family or signature")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 2 || (*by != "family" && *by != "signature") {
		return usage("diff requires SESSION_A SESSION_B; --by family|signature")
	}
	actions, bound, err := a.analysisInput(ctx, f, executionFlags{f.Arg(0), f.Arg(1)}, *through)
	if err != nil {
		return err
	}
	var sideA, sideB []analysis.Action
	for _, act := range actions {
		switch act.SessionID {
		case f.Arg(0):
			sideA = append(sideA, act)
		case f.Arg(1):
			sideB = append(sideB, act)
		}
	}
	r := analysis.Diff(sideA, sideB, *by == "signature")
	r.SideA.SessionID, r.SideB.SessionID = f.Arg(0), f.Arg(1)
	var b strings.Builder
	fmt.Fprintf(&b, "A %s: %d actions, %d steps, %d failures\nB %s: %d actions, %d steps, %d failures\n", r.SideA.SessionID, r.SideA.Actions, r.SideA.Steps, r.SideA.Failures, r.SideB.SessionID, r.SideB.Actions, r.SideB.Steps, r.SideB.Failures)
	fmt.Fprintf(&b, "Outcome changes on shared steps: %d fixed in B, %d broke in B (through=%d)\n", r.Fixed, r.Broke, bound)
	if len(r.OnlyFamiliesA) > 0 {
		fmt.Fprintf(&b, "Only in A: %s\n", terminalText(strings.Join(r.OnlyFamiliesA, ", "), false))
	}
	if len(r.OnlyFamiliesB) > 0 {
		fmt.Fprintf(&b, "Only in B: %s\n", terminalText(strings.Join(r.OnlyFamiliesB, ", "), false))
	}
	if !r.Aligned {
		b.WriteString("Executions too long to align step by step; compared by family sets only.\n")
	} else {
		b.WriteString("\n")
		outcome := func(s *analysis.Step) string {
			switch {
			case s == nil:
				return ""
			case s.Failed:
				return " ✗"
			case s.Succeeded:
				return " ✓"
			}
			return ""
		}
		for _, s := range r.Steps {
			switch s.Op {
			case "same":
				note := ""
				if s.Change != "" {
					note = "   ← " + s.Change
				}
				fmt.Fprintf(&b, "  %s%s |%s%s\n", terminalText(s.Label, false), outcome(s.A), outcome(s.B), note)
			case "only_a":
				fmt.Fprintf(&b, "- %s%s   %s\n", terminalText(s.Label, false), outcome(s.A), terminalText(s.A.Preview, false))
			case "only_b":
				fmt.Fprintf(&b, "+ %s%s   %s\n", terminalText(s.Label, false), outcome(s.B), terminalText(s.B.Preview, false))
			}
		}
	}
	return a.print(map[string]any{"through_sequence": bound, "diff": r}, b.String())
}

func (a *App) errorsCmd(ctx context.Context, args []string) error {
	f := a.flags("errors")
	var sessions executionFlags
	f.Var(&sessions, "session", "execution ID (repeatable; default all)")
	through := f.Int64("through", 0, "positive inclusive sequence bound")
	limit := f.Int("limit", 20, "maximum clusters shown")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *limit < 1 {
		return usage("errors takes no positional arguments; --limit >= 1")
	}
	actions, bound, err := a.analysisInput(ctx, f, sessions, *through)
	if err != nil {
		return err
	}
	all := analysis.Errors(actions)
	shown := all[:min(len(all), *limit)]
	failures := 0
	for _, c := range all {
		failures += c.Count
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d root causes behind %d failures with captured errors (through=%d)\n", len(all), failures, bound)
	for i, c := range shown {
		fmt.Fprintf(&b, "\n%d. %d× in %s via %s\n   %s\n   e.g. %s\n   evidence: %s\n", i+1, c.Count, plural(c.Sessions, "session"),
			terminalText(strings.Join(c.Families, ", "), false), terminalText(c.Template, false), terminalText(c.Sample, false), strings.Join(c.Examples, " "))
	}
	return a.print(map[string]any{"through_sequence": bound, "failures": failures, "clusters": shown, "total": len(all)}, b.String())
}

func (a *App) anomalies(ctx context.Context, args []string) error {
	f := a.flags("anomalies")
	through := f.Int64("through", 0, "positive inclusive sequence bound")
	threshold := f.Float64("threshold", 3.5, "robust z-score that flags a feature")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *threshold <= 0 {
		return usage("anomalies takes no positional arguments; --threshold > 0")
	}
	actions, bound, err := a.analysisInput(ctx, f, nil, *through)
	if err != nil {
		return err
	}
	r := analysis.Anomalies(actions, *threshold)
	var b strings.Builder
	fmt.Fprintf(&b, "%d executions (through=%d). Robust z = 0.6745·(x−median)/MAD; |z| ≥ %.1f is flagged.\n", len(r.Sessions), bound, *threshold)
	if !r.Sufficient {
		fmt.Fprintf(&b, "Fewer than %d executions: statistics skipped, novelty still reported.\n", analysis.MinAnomalySessions)
	}
	shown := 0
	for _, s := range r.Sessions {
		if len(s.Flags) == 0 && len(s.NovelTargets) == 0 {
			continue
		}
		shown++
		fmt.Fprintf(&b, "\n%s  started %s  score %.1f\n", s.SessionID, knownText(s.Start), s.Score)
		for _, fl := range s.Flags {
			fmt.Fprintf(&b, "  %-18s %10.2f  (median %.2f, z %+.1f)\n", fl.Feature, fl.Value, fl.Median, fl.Z)
		}
		if len(s.NovelTargets) > 0 {
			fmt.Fprintf(&b, "  new hosts never contacted before: %s\n", terminalText(strings.Join(s.NovelTargets, ", "), false))
		}
		if len(s.NovelFamilies) > 0 {
			fmt.Fprintf(&b, "  new kinds of action: %s\n", terminalText(strings.Join(s.NovelFamilies, ", "), false))
		}
	}
	if shown == 0 {
		b.WriteString("Nothing unusual.\n")
	}
	return a.print(map[string]any{"through_sequence": bound, "report": r}, b.String())
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
