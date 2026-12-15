// Package projectreport joins passive usage evidence to an independently
// supplied outcome inventory. It never changes research-agent behavior.
package projectreport

import (
	"fmt"
	"math/big"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/outcomes"
)

type Options struct {
	Unit      string
	ScopeMode string
	PricingAt string
	Details   bool
	ScopeName string
	ScopeHash string
}

type Scope struct {
	Mode            string   `json:"mode"`
	Name            string   `json:"name,omitempty"`
	ManifestHash    string   `json:"manifest_hash,omitempty"`
	SessionIDs      []string `json:"session_ids"`
	ThroughSequence int64    `json:"through_sequence"`
}

// Average preserves the exact quotient inputs. Only the displayed value is
// rounded to eight decimal places, half away from zero.
type Average struct {
	Currency      string `json:"currency"`
	Value         string `json:"value"`
	Numerator     string `json:"numerator"`
	Denominator   int    `json:"denominator"`
	DecimalPlaces int    `json:"decimal_places"`
	Rounding      string `json:"rounding"`
}

type LinkedOutcome struct {
	ID        string     `json:"id"`
	Status    string     `json:"status"`
	SessionID string     `json:"session_id,omitempty"`
	AgentID   string     `json:"agent_id,omitempty"`
	Work      cost.Group `json:"linked_work"`
}

type Attribution struct {
	Basis       string          `json:"basis"`
	Outcomes    []LinkedOutcome `json:"outcomes"`
	Shared      cost.Group      `json:"shared_work"`
	Unallocated cost.Group      `json:"unallocated_work"`
	Issues      []string        `json:"issues"`
}

type Report struct {
	ProjectID     string              `json:"project_id"`
	ProjectRoot   string              `json:"project_root"`
	Unit          string              `json:"unit"`
	Scope         Scope               `json:"scope"`
	Cost          cost.Report         `json:"cost"`
	Outcomes      *outcomes.Inventory `json:"outcomes"`
	AverageStatus string              `json:"average_status"`
	Average       []Average           `json:"average_cost_per_accepted_outcome"`
	Attribution   *Attribution        `json:"attribution,omitempty"`
	Limitations   []string            `json:"limitations"`
}

func Build(project model.Project, snapshot cost.Snapshot, catalog cost.Catalog, inventory *outcomes.Inventory, opts Options) (Report, error) {
	if opts.Unit == "" {
		return Report{}, fmt.Errorf("outcome unit is required: %w", model.ErrInvalid)
	}
	r := Report{ProjectID: project.ID, ProjectRoot: project.Root, Unit: opts.Unit,
		Scope:    Scope{Mode: opts.ScopeMode, Name: opts.ScopeName, ManifestHash: opts.ScopeHash, SessionIDs: snapshot.SessionIDs, ThroughSequence: snapshot.ThroughSequence},
		Outcomes: inventory, Average: []Average{}, AverageStatus: "outcome_inventory_not_supplied",
		Limitations: []string{
			"API-equivalent model cost is not subscription spend, a verified bill, or total operating cost.",
			"Accepted outcomes are declarations in the selected artifact, not independent validation by mnemo.",
			"The average includes shared research and unsuccessful work; it is not an individual outcome's measured cost.",
			"Artifact membership must match the selected execution scope; unlinked outcomes cannot be scope-verified.",
			"Linked work follows explicit artifact session/agent identifiers and captured descendants, not semantic or causal inference.",
			"Missing usage, unsupported charges, and unobserved operations can hide additional cost.",
		}}
	// Retain priced records transiently for attribution instead of repricing each
	// request for every output bucket. They are exposed only with --details.
	r.Cost = cost.BuildReport(cost.ReportOptions{ThroughSequence: snapshot.ThroughSequence, GroupBy: "execution", Basis: "standard", PricingAt: opts.PricingAt, Details: inventory != nil || opts.Details}, catalog, snapshot.Records)
	if inventory != nil {
		attribution, err := attribute(snapshot.SessionIDs, *r.Cost.Records, inventory.Items)
		if err != nil {
			return Report{}, err
		}
		r.Attribution = &attribution
		switch {
		case inventory.Accepted == 0:
			r.AverageStatus = "no_accepted_outcomes"
		case len(r.Cost.Summary.Calculated) == 0:
			r.AverageStatus = "no_priced_usage"
		default:
			r.AverageStatus = "known_usage_subtotal"
			c := r.Cost.Summary.Coverage
			if c.RawOnly > 0 || c.Partial > 0 || c.Unpriced > 0 || c.Conflicts > 0 || c.MissingUsage > 0 {
				r.AverageStatus = "partial_usage_subtotal"
			}
			for _, amount := range r.Cost.Summary.Calculated {
				n, ok := new(big.Rat).SetString(amount.Value)
				if !ok {
					panic("projectreport: invalid calculated amount")
				}
				n.Quo(n, new(big.Rat).SetInt64(int64(inventory.Accepted)))
				r.Average = append(r.Average, Average{Currency: amount.Currency, Value: n.FloatString(8), Numerator: amount.Value, Denominator: inventory.Accepted, DecimalPlaces: 8, Rounding: "half_away_from_zero"})
			}
		}
	}
	if !opts.Details {
		r.Cost.Records = nil
	}
	return r, nil
}

type agentKey struct{ session, agent string }
type parentLink struct {
	parent    string
	ambiguous bool
}

func attribute(sessionIDs []string, records []cost.PricedRecord, items []outcomes.Item) (Attribution, error) {
	a := Attribution{Basis: "explicit_artifact_lineage", Outcomes: make([]LinkedOutcome, 0, len(items)), Issues: []string{}}
	sessions := make(map[string]bool, len(sessionIDs))
	for _, id := range sessionIDs {
		sessions[id] = true
	}
	bySession := make(map[string][]int)
	byAgent := make(map[agentKey][]int)
	totals := make([]*cost.Totals, len(items))
	unlinked := false
	for i, item := range items {
		totals[i] = cost.NewTotals()
		if item.SessionID == "" {
			unlinked = true
			continue
		}
		if !sessions[item.SessionID] {
			return Attribution{}, fmt.Errorf("outcome artifact links outside selected execution scope: %w", model.ErrConflict)
		}
		if item.AgentID == "" {
			bySession[item.SessionID] = append(bySession[item.SessionID], i)
		} else {
			key := agentKey{item.SessionID, item.AgentID}
			byAgent[key] = append(byAgent[key], i)
		}
	}
	if unlinked {
		a.Issues = append(a.Issues, "outcome_scope_unverified")
	}
	parents := make(map[agentKey]parentLink)
	sources := make(map[agentKey]string)
	ambiguousIDs := make(map[agentKey]bool)
	for _, r := range records {
		if r.AgentID == "" {
			continue
		}
		key := agentKey{r.SessionID, r.AgentID}
		if r.SourceSessionID != "" {
			if source := sources[key]; source != "" && source != r.SourceSessionID {
				ambiguousIDs[key] = true
			}
			sources[key] = r.SourceSessionID
		}
		if r.ParentAgentID == "" {
			continue
		}
		link := parents[key]
		if link.parent != "" && link.parent != r.ParentAgentID {
			link.ambiguous = true
		}
		link.parent = r.ParentAgentID
		parents[key] = link
	}
	shared, unallocated := cost.NewTotals(), cost.NewTotals()
	ambiguous, cyclic := false, false
	ambiguousIdentity := false
	for _, r := range records {
		matches := 0
		only := -1
		add := func(indices []int) {
			for _, index := range indices {
				matches++
				only = index
			}
		}
		add(bySession[r.SessionID])
		// Walk only captured parent edges. A cycle/contradiction never creates a
		// guessed assignment, and each request still enters one bucket exactly.
		if !ambiguousIDs[agentKey{r.SessionID, r.AgentID}] {
			add(byAgent[agentKey{r.SessionID, r.AgentID}])
		}
		visited := map[string]bool{r.AgentID: true}
		ancestorCount, ancestorOnly := 0, -1
		valid := true
		for agent := r.AgentID; agent != ""; {
			if ambiguousIDs[agentKey{r.SessionID, agent}] {
				ambiguousIdentity = true
				valid = false
				break
			}
			link := parents[agentKey{r.SessionID, agent}]
			if link.ambiguous {
				ambiguous = true
				valid = false
				break
			}
			agent = link.parent
			if agent == "" {
				break
			}
			if visited[agent] {
				cyclic = true
				valid = false
				break
			}
			visited[agent] = true
			for _, index := range byAgent[agentKey{r.SessionID, agent}] {
				ancestorCount++
				ancestorOnly = index
			}
		}
		if valid && ancestorCount > 0 {
			matches += ancestorCount
			only = ancestorOnly
		}
		switch {
		case matches == 0:
			unallocated.Add(r.Record, r.Estimate)
		case matches == 1:
			totals[only].Add(r.Record, r.Estimate)
		default:
			shared.Add(r.Record, r.Estimate)
		}
	}
	if ambiguous {
		a.Issues = append(a.Issues, "ambiguous_agent_lineage")
	}
	if cyclic {
		a.Issues = append(a.Issues, "cyclic_agent_lineage")
	}
	if ambiguousIdentity {
		a.Issues = append(a.Issues, "ambiguous_agent_identity")
	}
	for i, item := range items {
		a.Outcomes = append(a.Outcomes, LinkedOutcome{ID: item.ID, Status: item.Status, SessionID: item.SessionID, AgentID: item.AgentID, Work: totals[i].Summary()})
	}
	a.Shared = shared.Summary()
	a.Unallocated = unallocated.Summary()
	return a, nil
}
