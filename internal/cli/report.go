package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/outcomes"
	"github.com/zencefilefendi/mnemosyne/internal/projectreport"
	"github.com/zencefilefendi/mnemosyne/internal/scopes"
)

type executionFlags []string

func (s *executionFlags) String() string { return strings.Join(*s, ",") }
func (s *executionFlags) Set(value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("execution ID must not be empty")
	}
	*s = append(*s, value)
	return nil
}

func (a *App) report(ctx context.Context, args []string) error {
	f := a.flags("report")
	var sessions executionFlags
	f.Var(&sessions, "session", "execution ID; repeat to select several (default whole project)")
	through := f.Int64("through", 0, "inclusive evidence snapshot sequence")
	pricing := f.String("pricing", "", "authoritative replacement pricing catalog")
	pricingAt := f.String("pricing-at", "", "reference timestamp (default catalog known-as-of)")
	details := f.Bool("details", false, "include reconciled evidence and linked outcome details")
	scopeName := f.String("scope", "", "immutable named analysis scope")
	unit := f.String("unit", "outcome", "outcome noun, e.g. finding or fix; display only")
	inventoryOptions := outcomes.Options{}
	f.StringVar(&inventoryOptions.Path, "outcomes", "", "existing local JSON outcome artifact")
	f.StringVar(&inventoryOptions.Pointer, "items", "", "JSON pointer to outcome array (default root)")
	f.StringVar(&inventoryOptions.IDField, "id-field", "id", "stable identity field in each object")
	f.StringVar(&inventoryOptions.StatusField, "status-field", "status", "status field in each object")
	f.StringVar(&inventoryOptions.AcceptedStatus, "accepted-status", "accepted", "exact status counted in denominator")
	if err := parse(f, args); err != nil {
		return err
	}
	provided := make(map[string]bool)
	f.Visit(func(v *flag.Flag) { provided[v.Name] = true })
	if f.NArg() != 0 || *through < 0 || (provided["through"] && *through == 0) || (provided["pricing"] && *pricing == "") || (provided["outcomes"] && inventoryOptions.Path == "") || strings.TrimSpace(*unit) == "" {
		return usage("report accepts flags only; --through must be positive and supplied paths/unit nonempty")
	}
	if provided["scope"] {
		if *scopeName == "" {
			return usage("report: --scope requires NAME")
		}
		for _, name := range []string{"session", "through", "pricing", "pricing-at", "outcomes", "items", "id-field", "status-field", "accepted-status"} {
			if provided[name] {
				return usage("report: a frozen scope cannot be combined with selection, pricing, or outcome overrides")
			}
		}
	}
	if provided["pricing-at"] {
		if _, err := time.Parse(time.RFC3339Nano, *pricingAt); err != nil {
			return usage("report: --pricing-at requires an RFC3339 timestamp")
		}
	}
	for _, name := range []string{"items", "id-field", "status-field", "accepted-status"} {
		if provided[name] && inventoryOptions.Path == "" {
			return usage("report: outcome selectors require --outcomes FILE")
		}
	}
	var catalog cost.Catalog
	var inventory *outcomes.Inventory
	if *scopeName == "" {
		var err error
		catalog, err = cost.LoadCatalog(*pricing)
		if err != nil {
			return err
		}
		if inventoryOptions.Path != "" {
			loaded, err := outcomes.Load(inventoryOptions)
			if err != nil {
				return err
			}
			inventory = &loaded
		}
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	project, err := s.Project(ctx)
	if err != nil {
		return err
	}
	var snapshot cost.Snapshot
	mode, scopeHash := "project", ""
	if *scopeName != "" {
		loaded, err := scopes.Load(project.Root, *scopeName, project.ID)
		if err != nil {
			return err
		}
		m := loaded.Manifest
		catalog, inventory, *pricingAt = loaded.Catalog, m.Outcomes, m.PricingAt
		if !provided["unit"] {
			*unit = m.Unit
		}
		mode, scopeHash = "named", loaded.Hash
		// The evidence must still be the evidence the scope froze.
		if v, err := s.Verify(ctx); err != nil {
			return err
		} else if v.Break != "" {
			return fmt.Errorf("log does not verify (sequence %d: %s): %w", v.BreakSequence, v.Break, model.ErrConflict)
		}
		if head, err := s.HeadAt(ctx, m.ThroughSequence); err != nil {
			return err
		} else if head.Size != m.TreeSize || head.RootHex() != m.TreeRoot {
			return fmt.Errorf("log differs from the tree head frozen in scope %s: evidence was rewritten after the scope was created: %w", m.Name, model.ErrConflict)
		}
		if m.ThroughSequence == 0 || len(m.SessionIDs) == 0 {
			snapshot = cost.Snapshot{SessionIDs: m.SessionIDs, ThroughSequence: m.ThroughSequence, Records: []cost.Record{}}
		} else {
			snapshot, err = s.CostSnapshot(ctx, cost.Selection{SessionIDs: m.SessionIDs, ThroughSequence: m.ThroughSequence})
			if err != nil {
				return err
			}
			if snapshot.ThroughSequence != m.ThroughSequence {
				return fmt.Errorf("frozen scope evidence boundary is no longer present: %w", model.ErrConflict)
			}
		}
	} else {
		snapshot, err = s.CostSnapshot(ctx, cost.Selection{SessionIDs: sessions, ThroughSequence: *through})
		if err != nil {
			return err
		}
		if len(sessions) > 0 {
			mode = "selected_executions"
		}
	}
	r, err := projectreport.Build(project, snapshot, catalog, inventory, projectreport.Options{Unit: *unit, ScopeMode: mode, ScopeName: *scopeName, ScopeHash: scopeHash, PricingAt: *pricingAt, Details: *details})
	if err != nil {
		return err
	}
	if a.json {
		return a.print(r, "")
	}
	if !*details {
		return a.print(r, projectReportOverview(r))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Project: %s\nDirectory: %s\n", terminalText(r.ProjectID, false), terminalText(r.ProjectRoot, false))
	fmt.Fprintf(&b, "Scope: %s  executions=%d  through=%d\n", r.Scope.Mode, len(r.Scope.SessionIDs), r.Scope.ThroughSequence)
	fmt.Fprintf(&b, "Pricing: Standard API-equivalent  at=%s\nCatalog: %s  %s  accounting=%s\n", knownText(r.Cost.PricingAt), terminalText(r.Cost.PricingVersion, false), r.Cost.PricingHash, r.Cost.AccountingVersion)
	if r.Scope.Name != "" {
		fmt.Fprintf(&b, "Named scope: %s %s\n", terminalText(r.Scope.Name, false), r.Scope.ManifestHash)
	}
	writeCostGroup(&b, "Project", r.Cost.Summary)
	for _, execution := range r.Cost.Groups {
		writeCostGroup(&b, "Execution "+terminalText(execution.SessionID, false), execution)
	}
	if r.Outcomes == nil {
		b.WriteString("Accepted outcomes: unknown (no artifact supplied)\nAverage cost per accepted outcome: unavailable\n")
	} else {
		i := r.Outcomes
		fmt.Fprintf(&b, "Accepted outcomes (%s): %d  distinct_total=%d  duplicate_rows=%d  accepted_status=%s\n", terminalText(r.Unit, false), i.Accepted, i.Total, i.DuplicateRows, terminalText(i.Source.AcceptedStatus, false))
		fmt.Fprintf(&b, "Artifact: %s  %s  items=%s\n", terminalText(i.Source.Path, false), i.Source.Hash, terminalText(i.Source.Pointer, false))
		for _, status := range i.Statuses {
			fmt.Fprintf(&b, "  status=%s count=%d\n", terminalText(status.Status, false), status.Count)
		}
		fmt.Fprintf(&b, "Average cost per accepted %s: ", terminalText(r.Unit, false))
		if len(r.Average) == 0 {
			fmt.Fprintf(&b, "unavailable (%s)\n", r.AverageStatus)
		} else {
			for index, v := range r.Average {
				if index > 0 {
					b.WriteString("; ")
				}
				fmt.Fprintf(&b, "%s %s", v.Currency, v.Value)
			}
			fmt.Fprintf(&b, " (%s; rounded to 8 decimal places)\n", r.AverageStatus)
		}
		if r.Attribution != nil {
			writeProjectAmounts(&b, "Shared linked work", r.Attribution.Shared.Calculated)
			writeProjectAmounts(&b, "Unallocated work", r.Attribution.Unallocated.Calculated)
			for _, issue := range r.Attribution.Issues {
				fmt.Fprintf(&b, "Attribution issue: %s\n", terminalText(issue, false))
			}
		}
	}
	if *details {
		for _, id := range r.Scope.SessionIDs {
			fmt.Fprintf(&b, "Execution: %s\n", terminalText(id, false))
		}
		for _, rate := range r.Cost.AppliedRates {
			fmt.Fprintf(&b, "Rate: %s provider=%s model=%s tier=%s source=%s retrieved=%s\n", terminalText(rate.ID, false), terminalText(rate.Provider, false), terminalText(rate.Model, false), terminalText(rate.ServiceTier, false), terminalText(rate.Source, false), terminalText(rate.RetrievedAt, false))
		}
		if r.Attribution != nil {
			for _, row := range r.Attribution.Outcomes {
				fmt.Fprintf(&b, "Outcome: %s status=%s session=%s agent=%s\n", terminalText(row.ID, false), terminalText(row.Status, false), knownText(row.SessionID), knownText(row.AgentID))
				writeCostGroup(&b, "  Linked work", row.Work)
			}
		}
		if r.Cost.Records != nil {
			for _, row := range *r.Cost.Records {
				fmt.Fprintf(&b, "Evidence record: %s session=%s agent=%s scope=%s state=%s pricing=%s\n", terminalText(row.ID, false), terminalText(row.SessionID, false), knownText(row.AgentID), row.Scope, row.State, row.Estimate.Status)
				for _, ref := range row.Evidence {
					writeActionEvidence(&b, "Source", &ref)
				}
			}
		}
	}
	b.WriteString("Average includes shared and unsuccessful work; it is not an individual outcome's cost. Artifact acceptance is not independently validated. Missing evidence can hide additional cost.\n")
	_, err = fmt.Fprint(a.out, b.String())
	return err
}

func writeProjectAmounts(b *strings.Builder, label string, amounts []cost.Amount) {
	fmt.Fprintf(b, "%s:", label)
	if len(amounts) == 0 {
		b.WriteString(" no priced usage")
	}
	for _, v := range amounts {
		fmt.Fprintf(b, " %s %s", terminalText(v.Currency, false), terminalText(v.Value, false))
	}
	b.WriteByte('\n')
}
