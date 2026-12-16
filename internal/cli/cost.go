package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
)

func (a *App) cost(ctx context.Context, args []string) error {
	f := a.flags("cost")
	q := cost.Selection{}
	session := f.String("session", "", "capture execution ID (omit for the whole project)")
	f.Int64Var(&q.ThroughSequence, "through", 0, "inclusive snapshot sequence")
	group := f.String("group-by", "session", "session (totals only), execution, agent, or model")
	pricing := f.String("pricing", "", "explicit replacement pricing catalog JSON")
	details := f.Bool("details", false, "include usage and evidence references")
	basis := f.String("basis", "standard", "standard or observed API-equivalent pricing")
	pricingAt := f.String("pricing-at", "", "Standard reference RFC3339 time; defaults to catalog as-of")
	if err := parse(f, args); err != nil {
		return err
	}
	throughSet, pricingSet := false, false
	f.Visit(func(v *flag.Flag) {
		if v.Name == "through" {
			throughSet = true
		}
		if v.Name == "pricing" {
			pricingSet = true
		}
	})
	sessionSet := false
	f.Visit(func(v *flag.Flag) { sessionSet = sessionSet || v.Name == "session" })
	if f.NArg() != 0 || (sessionSet && strings.TrimSpace(*session) == "") || q.ThroughSequence < 0 || (throughSet && q.ThroughSequence == 0) || (pricingSet && *pricing == "") {
		return usage("cost takes no positional arguments, a non-empty --session ID when given (omit it for the whole project), and a positive --through sequence when supplied")
	}
	if *group != "session" && *group != "execution" && *group != "agent" && *group != "model" {
		return usage("cost: --group-by must be session, execution, agent, or model")
	}
	if *basis != "standard" && *basis != "observed" {
		return usage("cost: --basis must be standard or observed")
	}
	if *pricingAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, *pricingAt); err != nil || *basis != "standard" {
			return usage("cost: --pricing-at requires standard basis and RFC3339 time")
		}
	}
	if *session != "" {
		q.SessionIDs = []string{*session} // empty: every execution in the project
	}
	catalog, err := cost.LoadCatalog(*pricing)
	if err != nil {
		return err
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	snapshot, err := s.CostSnapshot(ctx, q)
	if err != nil {
		return err
	}
	report := cost.BuildReport(cost.ReportOptions{SessionID: *session, ThroughSequence: snapshot.ThroughSequence, GroupBy: *group, Basis: *basis, PricingAt: *pricingAt, Details: *details}, catalog, snapshot.Records)
	if a.json {
		return a.print(report, "")
	}
	var b strings.Builder
	scope := "project"
	if report.SessionID != "" {
		scope = terminalText(report.SessionID, false)
	}
	fmt.Fprintf(&b, "%s  through=%d  accounting=%s\n", scope, report.ThroughSequence, report.AccountingVersion)
	fmt.Fprintf(&b, "Pricing: %s  %s  date basis=%s\n", terminalText(report.PricingVersion, false), report.PricingHash, report.TimeBasis)
	fmt.Fprintf(&b, "Valuation: %s  pricing_at=%s\n", report.PricingBasis, knownText(report.PricingAt))
	b.WriteString("API-equivalent estimate, not a verified bill or subscription spend.\n")
	for _, rate := range report.AppliedRates {
		fmt.Fprintf(&b, "Rate %s: %s/%s tier=%s %s per million input=%s cache_read=%s cache_write=%s cache_write_1h=%s output=%s\n", terminalText(rate.ID, false), terminalText(rate.Provider, false), terminalText(rate.Model, false), terminalText(rate.ServiceTier, false), terminalText(rate.Currency, false), costRate(rate.Input), costRate(rate.CacheRead), costRate(rate.CacheWrite), costRate(rate.CacheWrite1h), costRate(rate.Output))
		fmt.Fprintf(&b, "  Effective: %s until=%s source=%s retrieved=%s\n", terminalText(rate.EffectiveFrom, false), knownText(rate.EffectiveUntil), terminalText(rate.Source, false), terminalText(rate.RetrievedAt, false))
		fmt.Fprintf(&b, "  Input context: min=%d max=%s (inclusive)\n", rate.ContextMin, costToken(rate.ContextMax))
	}
	total := "Session"
	if report.SessionID == "" {
		total = "Project"
	}
	writeCostGroup(&b, total, report.Summary)
	for _, row := range report.Groups {
		label := "Agent " + knownText(row.AgentID)
		if *group == "execution" {
			label = "Execution " + terminalText(row.SessionID, false)
		}
		if *group == "model" {
			label = fmt.Sprintf("Model %s/%s tier=%s", knownText(row.Provider), knownText(row.Model), knownText(row.ServiceTier))
		}
		writeCostGroup(&b, label, row)
	}
	if report.Records != nil {
		for _, row := range *report.Records {
			fmt.Fprintf(&b, "%s  scope=%s state=%s identity=%s agent=%s model=%s/%s tier=%s\n", terminalText(row.ID, false), terminalText(row.Scope, false), terminalText(row.State, false), terminalText(row.Identity, false), knownText(row.AgentID), knownText(row.Provider), knownText(row.Model), knownText(row.ServiceTier))
			fmt.Fprintf(&b, "  Estimate: %s", terminalText(row.Estimate.Status, false))
			if row.Estimate.Amount != nil {
				fmt.Fprintf(&b, " %s %s", terminalText(row.Estimate.Amount.Currency, false), terminalText(row.Estimate.Amount.Value, false))
			}
			if row.Estimate.RateID != "" {
				fmt.Fprintf(&b, " rate=%s", terminalText(row.Estimate.RateID, false))
			}
			b.WriteByte('\n')
			if row.Usage != nil {
				fmt.Fprintf(&b, "  Tokens: input=%s cache_read=%s cache_write=%s cache_write_1h=%s output=%s reasoning=%s (subset, not added)\n", costToken(row.Usage.Input), costToken(row.Usage.CacheRead), costToken(row.Usage.CacheWrite), costToken(row.Usage.CacheWrite1h), costToken(row.Usage.Output), costToken(row.Usage.Reasoning))
			}
			if row.ReportedCost != "" {
				fmt.Fprintf(&b, "  Producer-reported cost: %s (currency/authority unverified)\n", terminalText(row.ReportedCost, false))
			}
			if row.ResponseID != "" {
				fmt.Fprintf(&b, "  Response: %s\n", terminalText(row.ResponseID, false))
			}
			if row.RequestedModel != "" {
				fmt.Fprintf(&b, "  Requested model: %s\n", terminalText(row.RequestedModel, false))
			}
			for _, issue := range row.Issues {
				fmt.Fprintf(&b, "  Issue: %s\n", terminalText(issue, false))
			}
			for _, issue := range row.Estimate.Issues {
				fmt.Fprintf(&b, "  Pricing issue: %s\n", terminalText(issue, false))
			}
			for _, assumption := range row.Estimate.Assumptions {
				fmt.Fprintf(&b, "  Valuation assumption: %s\n", terminalText(assumption, false))
			}
			for _, ref := range row.Evidence {
				writeActionEvidence(&b, "Evidence", &ref)
			}
		}
	}
	b.WriteString("Coverage is observed evidence only; request observations are not request counts. Missing evidence can hide additional usage.\n")
	_, err = fmt.Fprint(a.out, b.String())
	return err
}

func costToken(v *int64) string {
	if v == nil {
		return "unknown"
	}
	return fmt.Sprint(*v)
}

func costRate(v *string) string {
	if v == nil {
		return "unpriced"
	}
	return terminalText(*v, false)
}

func writeCostGroup(b *strings.Builder, label string, g cost.Group) {
	fmt.Fprintf(b, "%s calculated subtotal:", label)
	if len(g.Calculated) == 0 {
		b.WriteString(" unavailable (no priced usage)")
	}
	for _, amount := range g.Calculated {
		fmt.Fprintf(b, " %s %s", terminalText(amount.Currency, false), terminalText(amount.Value, false))
	}
	b.WriteByte('\n')
	c := g.Coverage
	fmt.Fprintf(b, "  Coverage: responses=%d aggregate_turns=%d request_observations=%d with_usage=%d missing_usage=%d\n", c.Responses, c.AggregateTurns, c.RequestObservations, c.WithUsage, c.MissingUsage)
	fmt.Fprintf(b, "  Pricing: priced=%d partial=%d unpriced=%d conflicts=%d assumed=%d uncertain_identity=%d reported_cost_records=%d\n", c.Priced, c.Partial, c.Unpriced, c.Conflicts, c.Assumed, c.UncertainIdentity, c.ReportedCostRecords)
	fmt.Fprintf(b, "  Known token subtotals: input=%s cache_read=%s cache_write=%s cache_write_1h=%s output=%s (unknowns excluded)\n", g.KnownTokens.Input, g.KnownTokens.CacheRead, g.KnownTokens.CacheWrite, g.KnownTokens.CacheWrite1h, g.KnownTokens.Output)
	for _, assumption := range g.Assumptions {
		fmt.Fprintf(b, "  Valuation assumption %s: %d record(s)\n", terminalText(assumption.Issue, false), assumption.Records)
	}
	for _, issue := range g.Issues {
		fmt.Fprintf(b, "  %s: %d record(s)\n", terminalText(issue.Issue, false), issue.Records)
	}
}
