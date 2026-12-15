package cli

import (
	"context"
	"flag"
	"fmt"
	"strconv"
	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/report"
)

func flagProvided(f *flag.FlagSet, name string) bool {
	found := false
	f.Visit(func(v *flag.Flag) {
		if v.Name == name {
			found = true
		}
	})
	return found
}

func (a *App) summary(ctx context.Context, args []string) error {
	f := a.flags("summary")
	q := report.Query{IncludeUsage: true}
	f.Int64Var(&q.ThroughSequence, "through", 0, "positive inclusive snapshot sequence")
	f.BoolVar(&q.IncludePreviews, "previews", false, "include bounded action input previews")
	pricing := f.String("pricing", "", "explicit replacement pricing catalog JSON")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 1 || strings.TrimSpace(f.Arg(0)) == "" || q.ThroughSequence < 0 || (flagProvided(f, "through") && q.ThroughSequence == 0) || (flagProvided(f, "pricing") && *pricing == "") {
		return usage("summary requires SESSION_ID; --through must be positive and --pricing must name a file when supplied")
	}
	q.SessionID = f.Arg(0)
	q.IncludeEntries = q.IncludePreviews // Previews are read from timeline entries.
	catalog, err := cost.LoadCatalog(*pricing)
	if err != nil {
		return err
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	snapshot, err := s.SessionReport(ctx, q)
	if err != nil {
		return err
	}
	value := report.Summary{Snapshot: snapshot, Usage: cost.BuildReport(cost.ReportOptions{
		SessionID: q.SessionID, ThroughSequence: snapshot.ThroughSequence, GroupBy: "agent", Basis: "standard", Details: false,
	}, catalog, snapshot.UsageRecords)}
	if q.IncludePreviews {
		for _, entry := range snapshot.Entries {
			if entry.Preview != "" {
				value.ActionPreviews = append(value.ActionPreviews, entry)
			}
		}
	}
	if a.json {
		return a.print(value, "")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  through=%d  projection=%s\n", terminalText(q.SessionID, false), snapshot.ThroughSequence, terminalText(snapshot.ProjectionVersion, false))
	e := snapshot.Execution
	fmt.Fprintf(&b, "Execution: harness=%s source_session=%s\n", knownText(e.Harness), knownText(e.SourceSessionID))
	first, last := "", ""
	if snapshot.FirstObserved != nil {
		first = snapshot.FirstObserved.ReceivedAt
	}
	if snapshot.LastObserved != nil {
		last = snapshot.LastObserved.ReceivedAt
	}
	fmt.Fprintf(&b, "  Observed receipt range: first=%s last=%s\n", knownText(first), knownText(last))
	fmt.Fprintf(&b, "  Capture receipts: start=%s end=%s exit=", knownText(e.StartedAt), knownText(e.EndedAt))
	if e.ExitCode == nil {
		b.WriteString("unknown\n")
	} else {
		fmt.Fprintf(&b, "%d\n", *e.ExitCode)
	}
	b.WriteString("Receipt range is not actual process duration; actual process duration is unknown. Missing end or result evidence means unknown, not running or success. Times are recorder receipts, not proof of causal order.\n")
	writeActionEvidence(&b, "First observed", snapshot.FirstObserved)
	writeActionEvidence(&b, "Last observed", snapshot.LastObserved)
	b.WriteString("Agents (observed identities; missing parent is unknown):\n")
	for _, agent := range snapshot.Agents {
		parents := make([]string, len(agent.ParentIDs))
		for i, parent := range agent.ParentIDs {
			parents[i] = terminalText(parent, false)
		}
		parent := "unknown"
		if len(parents) != 0 {
			parent = strings.Join(parents, ", ")
		}
		fmt.Fprintf(&b, "  %s source_session=%s parents=%s events=%d\n", knownText(agent.ID), knownText(agent.SourceSessionID), parent, agent.Events)
		writeReportCounts(&b, "    Actions", agent.ActionCounts)
	}
	writeReportCounts(&b, "Actions", snapshot.Actions)
	for _, tool := range snapshot.Tools {
		writeReportCounts(&b, "  Tool "+knownText(tool.Name), tool.ActionCounts)
	}
	b.WriteString("Observations (bounded evidence samples, not exhaustive event lists):\n")
	for _, observation := range snapshot.Observations {
		fmt.Fprintf(&b, "  %s count=%d action_state=%s event_type=%s\n", terminalText(observation.Kind, false), observation.Count, knownText(observation.ActionState), knownText(observation.EventType))
		for i := range observation.Evidence {
			writeActionEvidence(&b, "Evidence", &observation.Evidence[i])
		}
	}
	fmt.Fprintf(&b, "  Drill down: %s\n", terminalText("mnemo timeline --session "+reportShellArg(q.SessionID)+" --through "+strconv.FormatInt(snapshot.ThroughSequence, 10), false))
	fmt.Fprintf(&b, "  Action detail: mnemo action ACTION_ID; full payload: %s\n", terminalText("mnemo events --session "+reportShellArg(q.SessionID), false))
	b.WriteString("Unsupported event types (counted, not interpreted):\n")
	for _, unsupported := range snapshot.Unsupported {
		fmt.Fprintf(&b, "  %s: %d\n", terminalText(unsupported.Type, false), unsupported.Count)
	}
	if q.IncludePreviews {
		b.WriteString("Bounded action previews:\n")
		for _, entry := range snapshot.Entries {
			if entry.Preview != "" {
				fmt.Fprintf(&b, "  event=%s action=%s %s\n", terminalText(entry.ID, false), knownText(entry.ActionID), terminalText(actionPreview(entry.Preview), false))
			}
		}
	}
	u := value.Usage
	fmt.Fprintf(&b, "Usage: accounting=%s pricing=%s hash=%s basis=%s pricing_at=%s time_basis=%s\n", terminalText(u.AccountingVersion, false), terminalText(u.PricingVersion, false), terminalText(u.PricingHash, false), terminalText(u.PricingBasis, false), knownText(u.PricingAt), terminalText(u.TimeBasis, false))
	for _, rate := range u.AppliedRates {
		fmt.Fprintf(&b, "  Rate %s: %s/%s tier=%s %s per million input=%s cache_read=%s cache_write=%s cache_write_1h=%s output=%s\n", terminalText(rate.ID, false), terminalText(rate.Provider, false), terminalText(rate.Model, false), terminalText(rate.ServiceTier, false), terminalText(rate.Currency, false), costRate(rate.Input), costRate(rate.CacheRead), costRate(rate.CacheWrite), costRate(rate.CacheWrite1h), costRate(rate.Output))
		fmt.Fprintf(&b, "    Effective=%s until=%s source=%s retrieved=%s\n", terminalText(rate.EffectiveFrom, false), knownText(rate.EffectiveUntil), terminalText(rate.Source, false), terminalText(rate.RetrievedAt, false))
	}
	writeCostGroup(&b, "Session", u.Summary)
	if len(u.Groups) > 1 {
		b.WriteString("Usage by agent (known subtotals):\n")
		for _, group := range u.Groups {
			fmt.Fprintf(&b, "  %s: input=%s cache_read=%s cache_write=%s cache_write_1h=%s output=%s", knownText(group.AgentID), group.KnownTokens.Input, group.KnownTokens.CacheRead, group.KnownTokens.CacheWrite, group.KnownTokens.CacheWrite1h, group.KnownTokens.Output)
			for _, amount := range group.Calculated {
				fmt.Fprintf(&b, "  %s %s", terminalText(amount.Currency, false), terminalText(amount.Value, false))
			}
			if len(group.Calculated) == 0 {
				b.WriteString("  subtotal=unavailable")
			}
			fmt.Fprintf(&b, "  priced=%d partial=%d unpriced=%d conflicts=%d\n", group.Coverage.Priced, group.Coverage.Partial, group.Coverage.Unpriced, group.Coverage.Conflicts)
		}
	}
	for _, limitation := range u.Limitations {
		fmt.Fprintf(&b, "%s\n", terminalText(limitation, false))
	}
	_, err = fmt.Fprint(a.out, b.String())
	return err
}

func writeReportCounts(b *strings.Builder, label string, c report.ActionCounts) {
	fmt.Fprintf(b, "%s: total=%d proposed=%d denied=%d started=%d result_observed=%d explicit_errors=%d unresolved=%d\n", label, c.Total, c.Proposed, c.Denied, c.Started, c.ResultObserved, c.ExplicitErrors, c.Unresolved)
}

func reportShellArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func (a *App) timeline(ctx context.Context, args []string) error {
	f := a.flags("timeline")
	q := report.Query{IncludeEntries: true}
	f.StringVar(&q.SessionID, "session", "", "capture execution ID (required)")
	f.Int64Var(&q.ThroughSequence, "through", 0, "positive inclusive snapshot sequence")
	f.BoolVar(&q.IncludePreviews, "previews", false, "include bounded action previews")
	after := f.Int64("after", 0, "exclusive event sequence")
	limit := f.Int("limit", 50, "maximum entries, 1..10000")
	agent := f.String("agent", "", "exact source agent ID")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || strings.TrimSpace(q.SessionID) == "" || q.ThroughSequence < 0 || (flagProvided(f, "through") && q.ThroughSequence == 0) || *after < 0 || *limit < 1 || *limit > 10000 {
		return usage("timeline requires --session ID and no positional arguments; --through must be positive, --after nonnegative, and --limit 1..10000")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	snapshot, err := s.SessionReport(ctx, q)
	if err != nil {
		return err
	}
	value := report.Timeline{ProjectionVersion: snapshot.ProjectionVersion, SessionID: q.SessionID, ThroughSequence: snapshot.ThroughSequence, Entries: []report.Entry{}, NextAfter: *after}
	filterAgent := flagProvided(f, "agent")
	for _, entry := range snapshot.Entries {
		if entry.Sequence <= *after || (filterAgent && entry.AgentID != *agent) {
			continue
		}
		if len(value.Entries) == *limit {
			value.HasMore = true
			break
		}
		value.Entries = append(value.Entries, entry)
		value.NextAfter = entry.Sequence
	}
	if a.json {
		return a.print(value, "")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s  through=%d projection=%s\n", terminalText(q.SessionID, false), value.ThroughSequence, terminalText(value.ProjectionVersion, false))
	b.WriteString("Event stages in recorder-receipt sequence; not proof of causal order. Result observed does not imply success.\n")
	for _, entry := range value.Entries {
		writeActionEvidence(&b, terminalText(entry.Kind, false), &entry.Evidence)
		fmt.Fprintf(&b, "    agent=%s parent=%s source_session=%s turn=%s action=%s tool=%s", knownText(entry.AgentID), knownText(entry.ParentAgentID), knownText(entry.SourceSessionID), knownText(entry.TurnID), knownText(entry.ActionID), knownText(entry.ToolName))
		if entry.ExitCode != nil {
			fmt.Fprintf(&b, " exit=%d", *entry.ExitCode)
		}
		if entry.ToolError != nil {
			fmt.Fprintf(&b, " tool_error=%t", *entry.ToolError)
		}
		b.WriteByte('\n')
		if q.IncludePreviews && entry.Preview != "" {
			fmt.Fprintf(&b, "    %s\n", terminalText(actionPreview(entry.Preview), false))
		}
	}
	if len(value.Entries) == 0 {
		b.WriteString("No matching timeline entries.\n")
	}
	fmt.Fprintf(&b, "has_more=%t next_after=%d; continue with --through %d --after %d (retain filters)\n", value.HasMore, value.NextAfter, value.ThroughSequence, value.NextAfter)
	_, err = fmt.Fprint(a.out, b.String())
	return err
}
