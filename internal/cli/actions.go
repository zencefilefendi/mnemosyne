package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"strconv"
	"strings"
	"time"
	"unicode"
)

func (a *App) actions(ctx context.Context, args []string) error {
	f := a.flags("actions")
	q := model.ActionQuery{}
	f.StringVar(&q.Search, "search", "", "literal case-insensitive action input substring")
	f.StringVar(&q.Command, "command", "", "exact full recorded shell command")
	f.StringVar(&q.SessionID, "session", "", "capture execution ID")
	f.StringVar(&q.AgentID, "agent", "", "exact source agent ID")
	f.StringVar(&q.ToolName, "tool", "", "exact tool name")
	f.Int64Var(&q.After, "after", 0, "exclusive first-observed sequence")
	f.Int64Var(&q.ThroughSequence, "through", 0, "positive inclusive snapshot sequence")
	f.IntVar(&q.Limit, "limit", 50, "maximum actions")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || q.Limit < 1 || q.Limit > 10000 || q.After < 0 || q.ThroughSequence < 0 || (flagProvided(f, "through") && q.ThroughSequence == 0) {
		return usage("actions: no positional arguments; --limit must be 1..10000; --after must be nonnegative; --through must be positive")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	rows, err := s.Actions(ctx, q)
	if err != nil {
		return err
	}
	if rows == nil {
		rows = []model.Action{}
	}
	if a.json {
		return json.NewEncoder(a.out).Encode(rows)
	}
	var b strings.Builder
	if len(rows) == 0 {
		b.WriteString("No actions.\n")
	}
	if len(rows) > 0 {
		b.WriteString("Times are recorder receipts in UTC; intervals include capture overhead.\n")
	}
	for _, row := range rows {
		writeActionSummary(&b, row)
	}
	_, err = fmt.Fprint(a.out, b.String())
	return err
}

func (a *App) action(ctx context.Context, args []string) error {
	f := a.flags("action")
	opts := model.ActionOptions{}
	f.BoolVar(&opts.IncludeInput, "input", false, "include effective and differing requested input")
	f.BoolVar(&opts.IncludeOutput, "output", false, "include bounded recorded output")
	f.IntVar(&opts.OutputLimit, "output-limit", 8192, "maximum output bytes, requires --output")
	f.Int64Var(&opts.ThroughSequence, "through", 0, "positive inclusive snapshot sequence")
	if err := parse(f, args); err != nil {
		return err
	}
	limitSet := false
	f.Visit(func(flag *flag.Flag) {
		if flag.Name == "output-limit" {
			limitSet = true
		}
	})
	if f.NArg() != 1 || f.Arg(0) == "" || opts.OutputLimit < 1 || opts.OutputLimit > 1048576 {
		return usage("action requires one ACTION_ID; --output-limit must be 1..1048576 bytes")
	}
	if opts.ThroughSequence < 0 || (flagProvided(f, "through") && opts.ThroughSequence == 0) {
		return usage("action: --through must be positive")
	}
	if limitSet && !opts.IncludeOutput {
		return usage("action: --output-limit requires --output")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	row, err := s.Action(ctx, f.Arg(0), opts)
	if err != nil {
		return err
	}
	if a.json {
		return json.NewEncoder(a.out).Encode(row)
	}
	var b strings.Builder
	writeAction(&b, row.Action)
	if opts.IncludeInput {
		writeActionInput(&b, "Effective input", row.InputEventID, row.Input)
		if len(row.RequestedInput) != 0 {
			writeActionInput(&b, "Differing requested input", row.RequestedInputEventID, row.RequestedInput)
		}
	}
	if opts.IncludeOutput {
		if row.Output == nil {
			b.WriteString("Output: not observed (unknown, not empty)\n")
		} else {
			o := row.Output
			fmt.Fprintf(&b, "Output: event=%s format=%s partial=%t truncated=%t captured_bytes=%d limit_bytes=%d\n", terminalText(o.EventID, false), terminalText(o.Format, false), o.Partial, o.Truncated, o.CapturedBytes, o.LimitBytes)
			fmt.Fprintf(&b, "%s\n", terminalText(o.Text, true))
		}
	}
	_, err = fmt.Fprint(a.out, b.String())
	return err
}

func writeActionSummary(b *strings.Builder, row model.Action) {
	fmt.Fprintf(b, "%s  sequence=%d  tool=%s  state=%s  agent=%s\n", terminalText(row.ID, false), row.Sequence, terminalText(row.ToolName, false), terminalText(row.State, false), knownText(row.AgentID))
	fmt.Fprintf(b, "  %s\n", terminalText(row.Preview, false))
	if row.Started != nil {
		fmt.Fprintf(b, "  start=%s", terminalText(row.Started.ReceivedAt, false))
	} else {
		fmt.Fprintf(b, "  start=not-observed first_observed=%s", terminalText(row.FirstObserved.ReceivedAt, false))
	}
	if row.Result != nil {
		fmt.Fprintf(b, "  result=%s", terminalText(row.Result.ReceivedAt, false))
	} else {
		b.WriteString("  result=not-observed")
	}
	if row.ObservationIntervalNS != nil {
		fmt.Fprintf(b, "  interval=%s", time.Duration(*row.ObservationIntervalNS))
	}
	if row.ExitCode != nil {
		fmt.Fprintf(b, "  exit=%d", *row.ExitCode)
	} else {
		b.WriteString("  exit=unknown")
	}
	b.WriteByte('\n')
}

func writeAction(b *strings.Builder, row model.Action) {
	fmt.Fprintf(b, "%s  sequence=%d  tool=%s  state=%s\n", terminalText(row.ID, false), row.Sequence, terminalText(row.ToolName, false), terminalText(row.State, false))
	fmt.Fprintf(b, "  Input preview: %s\n", terminalText(actionPreview(row.Preview), false))
	fmt.Fprintf(b, "  Session: %s  harness=%s  channel=%s\n", terminalText(row.SessionID, false), terminalText(row.Harness, false), terminalText(row.Channel, false))
	fmt.Fprintf(b, "  Source conversation: %s  agent=%s  parent_agent=%s  tool_call=%s\n", knownText(row.SourceSessionID), knownText(row.AgentID), knownText(row.ParentAgentID), knownText(row.ToolCallID))
	if !evidenceMatches(row.FirstObserved.ID, row.Proposed) && !evidenceMatches(row.FirstObserved.ID, row.Started) && !evidenceMatches(row.FirstObserved.ID, row.Result) {
		writeActionEvidence(b, "First observed", &row.FirstObserved)
	}
	writeActionEvidence(b, "Proposed", row.Proposed)
	writeActionEvidence(b, "Started", row.Started)
	writeActionEvidence(b, "First result", row.Result)
	b.WriteString("  Exit code: ")
	if row.ExitCode == nil {
		b.WriteString("unknown")
	} else {
		fmt.Fprint(b, *row.ExitCode)
	}
	b.WriteString("; tool_error: ")
	if row.ToolError == nil {
		b.WriteString("unknown")
	} else {
		fmt.Fprint(b, *row.ToolError)
	}
	b.WriteString(" (result observed does not imply success)\n")
	b.WriteString("  Recorder-receipt start-to-first-result interval: ")
	if row.ObservationIntervalNS == nil {
		b.WriteString("unknown\n")
	} else {
		fmt.Fprintf(b, "%s (includes capture overhead)\n", time.Duration(*row.ObservationIntervalNS))
	}
	b.WriteString("  Source-reported duration: ")
	if row.ReportedDurationMS == nil {
		b.WriteString("unknown\n")
	} else {
		fmt.Fprintf(b, "%.3f ms\n", *row.ReportedDurationMS)
	}
	for i := range row.Evidence {
		ref := &row.Evidence[i]
		if ref.ID != row.FirstObserved.ID && !evidenceMatches(ref.ID, row.Proposed) && !evidenceMatches(ref.ID, row.Started) && !evidenceMatches(ref.ID, row.Result) {
			writeActionEvidence(b, "Evidence", ref)
		}
	}
}

func evidenceMatches(id string, ref *model.Evidence) bool {
	return ref != nil && id == ref.ID
}

func writeActionEvidence(b *strings.Builder, label string, ref *model.Evidence) {
	if ref == nil {
		fmt.Fprintf(b, "  %s: not observed\n", label)
		return
	}
	received := ref.ReceivedAt
	if t, err := time.Parse(time.RFC3339Nano, received); err == nil {
		received = t.UTC().Format(time.RFC3339Nano)
	}
	fmt.Fprintf(b, "  %s: recorder-receipt UTC=%s event=%s sequence=%d type=%s", label, terminalText(received, false), terminalText(ref.ID, false), ref.Sequence, terminalText(ref.Type, false))
	if ref.SourceTimestamp != "" {
		fmt.Fprintf(b, " source_timestamp=%s", terminalText(ref.SourceTimestamp, false))
	}
	b.WriteByte('\n')
}

func writeActionInput(b *strings.Builder, label, eventID string, input json.RawMessage) {
	if len(input) == 0 {
		fmt.Fprintf(b, "%s: not observed\n", label)
		return
	}
	fmt.Fprintf(b, "%s: event=%s\n%s\n", label, terminalText(eventID, false), terminalText(string(input), true))
}

func knownText(value string) string {
	if value == "" {
		return "unknown"
	}
	return terminalText(value, false)
}

func actionPreview(value string) string {
	count := 0
	for i := range value {
		if count == 160 {
			return value[:i]
		}
		count++
	}
	return value
}

// Never let source-controlled strings issue terminal commands or conceal text.
// Explicit payload output may retain newlines and tabs, but not escape sequences.
func terminalText(value string, multiline bool) string {
	var b strings.Builder
	for _, r := range value {
		if multiline && (r == '\n' || r == '\t') {
			b.WriteRune(r)
		} else if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			quoted := strconv.QuoteRuneToASCII(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
