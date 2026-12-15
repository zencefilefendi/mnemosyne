package cli

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/outcomes"
	"github.com/zencefilefendi/mnemosyne/internal/scopes"
)

func (a *App) scope(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usage("scope requires create, list, or show")
	}
	switch args[0] {
	case "create":
		return a.scopeCreate(ctx, args[1:])
	case "list":
		return a.scopeList(ctx, args[1:])
	case "show":
		return a.scopeShow(ctx, args[1:])
	default:
		return usage("scope requires create, list, or show")
	}
}

func (a *App) scopeCreate(ctx context.Context, args []string) error {
	f := a.flags("scope create")
	var sessions executionFlags
	f.Var(&sessions, "session", "execution ID; repeat to select several")
	through := f.Int64("through", 0, "inclusive evidence watermark")
	pricing := f.String("pricing", "", "replacement pricing catalog")
	pricingAt := f.String("pricing-at", "", "reference timestamp; default catalog known-as-of")
	unit := f.String("unit", "outcome", "outcome display noun")
	o := outcomes.Options{}
	f.StringVar(&o.Path, "outcomes", "", "existing independent JSON inventory")
	f.StringVar(&o.Pointer, "items", "", "JSON pointer to outcome array")
	f.StringVar(&o.IDField, "id-field", "id", "outcome identity field")
	f.StringVar(&o.StatusField, "status-field", "status", "outcome status field")
	f.StringVar(&o.AcceptedStatus, "accepted-status", "accepted", "denominator status")
	if err := parse(f, args); err != nil {
		return err
	}
	provided := make(map[string]bool)
	f.Visit(func(v *flag.Flag) { provided[v.Name] = true })
	if f.NArg() != 1 || *through < 0 || (provided["through"] && *through == 0) || (provided["pricing"] && *pricing == "") || (provided["outcomes"] && o.Path == "") || strings.TrimSpace(*unit) == "" {
		return usage("scope create requires one NAME, positive --through if supplied, and nonempty supplied paths/unit; flags precede NAME")
	}
	if provided["pricing-at"] {
		if _, err := time.Parse(time.RFC3339Nano, *pricingAt); err != nil {
			return usage("scope create: --pricing-at requires RFC3339")
		}
	}
	for _, name := range []string{"items", "id-field", "status-field", "accepted-status"} {
		if provided[name] && o.Path == "" {
			return usage("scope create: outcome selectors require --outcomes FILE")
		}
	}
	catalog, err := cost.LoadCatalog(*pricing)
	if err != nil {
		return err
	}
	if *pricingAt == "" {
		*pricingAt = catalog.AsOf
	}
	var inventory *outcomes.Inventory
	if o.Path != "" {
		loaded, err := outcomes.Load(o)
		if err != nil {
			return err
		}
		inventory = &loaded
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
	snapshot, err := s.CostSnapshot(ctx, cost.Selection{SessionIDs: sessions, ThroughSequence: *through})
	if err != nil {
		return err
	}
	head, err := s.HeadAt(ctx, snapshot.ThroughSequence)
	if err != nil {
		return err
	}
	m := scopes.Manifest{Version: scopes.Version, Name: f.Arg(0), ProjectID: project.ID, CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), SessionIDs: snapshot.SessionIDs, ThroughSequence: snapshot.ThroughSequence, AccountingVersion: cost.AccountingVersion, PricingCatalog: catalog.Document, PricingHash: catalog.Hash, PricingAt: *pricingAt, Unit: *unit, Outcomes: inventory,
		TreeSize: head.Size, TreeRoot: head.RootHex()}
	hash, err := scopes.Save(project.Root, m)
	if err != nil {
		return err
	}
	view := scopes.Describe(m, hash)
	return a.print(view, fmt.Sprintf("Scope %s frozen: %d executions through %d\nPricing: %s at %s\nManifest: %s\nRead: mnemo report --scope %s\n", terminalText(m.Name, false), view.Executions, m.ThroughSequence, terminalText(catalog.Version, false), knownText(m.PricingAt), view.Hash, terminalText(m.Name, false)))
}

func (a *App) scopeList(ctx context.Context, args []string) error {
	f := a.flags("scope list")
	limit := f.Int("limit", 50, "maximum scope rows")
	after := f.String("after", "", "exclusive name cursor")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || *limit < 1 || *limit > 10000 {
		return usage("scope list accepts no positional arguments; --limit must be 1..10000")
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
	rows, err := scopes.List(project.Root, project.ID, *after, *limit)
	if err != nil {
		return err
	}
	var b strings.Builder
	if len(rows) == 0 {
		b.WriteString("No saved scopes.\n")
	}
	for _, v := range rows {
		fmt.Fprintf(&b, "%s  executions=%d through=%d created=%s\n", terminalText(v.Name, false), v.Executions, v.ThroughSequence, v.CreatedAt)
	}
	return a.print(rows, b.String())
}

func (a *App) scopeShow(ctx context.Context, args []string) error {
	f := a.flags("scope show")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 1 {
		return usage("scope show requires one NAME")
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
	loaded, err := scopes.Load(project.Root, f.Arg(0), project.ID)
	if err != nil {
		return err
	}
	m := loaded.Manifest
	if a.json {
		return a.print(m, "")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Scope %s\nCreated: %s\nExecutions: %d through=%d accounting=%s\nManifest: %s\nPricing: %s at=%s %s\n", terminalText(m.Name, false), m.CreatedAt, len(m.SessionIDs), m.ThroughSequence, m.AccountingVersion, loaded.Hash, terminalText(loaded.Catalog.Version, false), knownText(m.PricingAt), m.PricingHash)
	for _, id := range m.SessionIDs {
		fmt.Fprintf(&b, "  %s\n", terminalText(id, false))
	}
	if m.Outcomes == nil {
		b.WriteString("Outcomes: unknown (no frozen inventory)\n")
	} else {
		fmt.Fprintf(&b, "Outcomes: accepted=%d total=%d source=%s %s\n", m.Outcomes.Accepted, m.Outcomes.Total, terminalText(m.Outcomes.Source.Path, false), m.Outcomes.Source.Hash)
	}
	return a.print(m, b.String())
}
