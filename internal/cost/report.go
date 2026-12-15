package cost

import (
	"math/big"
	"sort"
)

// Coverage describes observed evidence, not the percentage of actual spending captured.
type Coverage struct {
	RawOnly             int `json:"raw_only,omitempty"`
	Responses           int `json:"responses"`
	AggregateTurns      int `json:"aggregate_turns"`
	RequestObservations int `json:"request_observations"`
	WithUsage           int `json:"with_usage"`
	MissingUsage        int `json:"missing_usage"`
	Priced              int `json:"priced"`
	Assumed             int `json:"assumed"`
	Partial             int `json:"partial"`
	Unpriced            int `json:"unpriced"`
	Conflicts           int `json:"conflicts"`
	UncertainIdentity   int `json:"uncertain_identity"`
	ReportedCostRecords int `json:"reported_cost_records"`
}

// TokenSubtotal includes only known usage from non-conflicting response/turn
// records. Decimal strings avoid overflow when aggregating large evidence sets.
type TokenSubtotal struct {
	Input      string `json:"input"`
	CacheRead  string `json:"cache_read"`
	CacheWrite string `json:"cache_write"`
	// CacheWrite1h counts 1-hour writes reported separately from CacheWrite.
	CacheWrite1h string `json:"cache_write_1h"`
	Output       string `json:"output"`
}

type IssueCount struct {
	Issue   string `json:"issue"`
	Records int    `json:"records"`
}

type Group struct {
	SessionID   string        `json:"session_id,omitempty"`
	AgentID     string        `json:"agent_id,omitempty"`
	Provider    string        `json:"provider,omitempty"`
	Model       string        `json:"model,omitempty"`
	ServiceTier string        `json:"service_tier,omitempty"`
	Coverage    Coverage      `json:"coverage"`
	KnownTokens TokenSubtotal `json:"known_tokens"`
	Calculated  []Amount      `json:"calculated_api_equivalent"`
	Issues      []IssueCount  `json:"issues"`
	Assumptions []IssueCount  `json:"assumptions"`
}

type PricedRecord struct {
	Record
	Estimate Estimate `json:"estimate"`
}

type Report struct {
	SessionID         string          `json:"session_id"`
	ThroughSequence   int64           `json:"through_sequence"`
	AccountingVersion string          `json:"accounting_version"`
	PricingVersion    string          `json:"pricing_version"`
	PricingHash       string          `json:"pricing_hash"`
	AppliedRates      []Rate          `json:"applied_rates"`
	TimeBasis         string          `json:"time_basis"`
	PricingBasis      string          `json:"pricing_basis"`
	PricingAt         string          `json:"pricing_at,omitempty"`
	GroupBy           string          `json:"group_by"`
	Summary           Group           `json:"summary"`
	Groups            []Group         `json:"groups"`
	Records           *[]PricedRecord `json:"records,omitempty"`
	Limitations       []string        `json:"limitations"`
}

type groupKey struct{ session, agent, provider, model, tier string }

// Totals accumulates reconciled usage and estimates without repricing records.
// Construct it with NewTotals; Summary returns a deterministic value.
type Totals struct {
	group       Group
	tokens      [5]big.Int
	amounts     map[string]*big.Rat
	issues      map[string]int
	assumptions map[string]int
}

func NewTotals() *Totals {
	return &Totals{amounts: make(map[string]*big.Rat), issues: make(map[string]int), assumptions: make(map[string]int)}
}

func (a *Totals) Add(r Record, e Estimate) {
	c := &a.group.Coverage
	switch r.Scope {
	case "raw_only":
		c.RawOnly++
		a.issues["unprojectable_payload"]++
		return
	case "request_observation":
		c.RequestObservations++
	case "turn":
		c.AggregateTurns++
	default:
		c.Responses++
	}
	if r.Scope != "request_observation" {
		if r.Usage == nil {
			c.MissingUsage++
		} else {
			c.WithUsage++
		}
		if r.Identity != "stable" {
			c.UncertainIdentity++
		}
		switch e.Status {
		case "priced":
			c.Priced++
		case "partial":
			c.Partial++
		case "conflict":
			c.Conflicts++
		default:
			c.Unpriced++
		}
		if r.Usage != nil && e.Status != "conflict" && r.State != "invalid" {
			for i, n := range []*int64{r.Usage.Input, r.Usage.CacheRead, r.Usage.CacheWrite, r.Usage.Output, r.Usage.CacheWrite1h} {
				if n != nil && *n >= 0 {
					a.tokens[i].Add(&a.tokens[i], big.NewInt(*n))
				}
			}
		}
	}
	if r.ReportedCost != "" {
		c.ReportedCostRecords++
	}
	if e.Amount != nil {
		v, ok := new(big.Rat).SetString(e.Amount.Value)
		if ok {
			if a.amounts[e.Amount.Currency] == nil {
				a.amounts[e.Amount.Currency] = new(big.Rat)
			}
			a.amounts[e.Amount.Currency].Add(a.amounts[e.Amount.Currency], v)
		}
	}
	seen := make(map[string]bool, len(r.Issues)+len(e.Issues)+len(e.Assumptions))
	assumed := false
	for source, issues := range [][]string{r.Issues, e.Issues, e.Assumptions} {
		for _, issue := range issues {
			if seen[issue] {
				continue
			}
			seen[issue] = true
			if source == 2 || valuationAssumption(issue) {
				if r.Scope != "request_observation" {
					a.assumptions[issue]++
					assumed = true
				}
				continue
			}
			a.issues[issue]++
		}
	}
	if assumed {
		c.Assumed++
	}
}

func (a *Totals) Summary() Group {
	g := a.group
	g.KnownTokens = TokenSubtotal{Input: a.tokens[0].String(), CacheRead: a.tokens[1].String(), CacheWrite: a.tokens[2].String(), CacheWrite1h: a.tokens[4].String(), Output: a.tokens[3].String()}
	g.Calculated = make([]Amount, 0, len(a.amounts))
	for currency, value := range a.amounts {
		// A sum of terminating decimal estimates is also terminating. Exact
		// formatting is delegated to the same decimal summation as pricing.
		g.Calculated = append(g.Calculated, Amount{Currency: currency, Value: decimalString(value)})
	}
	sort.Slice(g.Calculated, func(i, j int) bool { return g.Calculated[i].Currency < g.Calculated[j].Currency })
	g.Issues = make([]IssueCount, 0, len(a.issues))
	for issue, count := range a.issues {
		g.Issues = append(g.Issues, IssueCount{issue, count})
	}
	sort.Slice(g.Issues, func(i, j int) bool { return g.Issues[i].Issue < g.Issues[j].Issue })
	g.Assumptions = make([]IssueCount, 0, len(a.assumptions))
	for assumption, count := range a.assumptions {
		g.Assumptions = append(g.Assumptions, IssueCount{assumption, count})
	}
	sort.Slice(g.Assumptions, func(i, j int) bool { return g.Assumptions[i].Issue < g.Assumptions[j].Issue })
	return g
}

type ReportOptions struct {
	SessionID       string
	ThroughSequence int64
	GroupBy         string
	Basis           string
	PricingAt       string
	Details         bool
}

// BuildReport projects a fixed evidence window with an explicit valuation basis.
// Callers validate GroupBy (session, execution, agent, model) and Basis (standard, observed).
func BuildReport(opts ReportOptions, catalog Catalog, records []Record) Report {
	pricingAt := opts.PricingAt
	if opts.Basis == "standard" && pricingAt == "" {
		pricingAt = catalog.AsOf
	}
	timeBasis := "recorder_receipt_time"
	if opts.Basis == "standard" {
		timeBasis = "reference_pricing_time"
	}
	report := Report{SessionID: opts.SessionID, ThroughSequence: opts.ThroughSequence, AccountingVersion: AccountingVersion,
		PricingVersion: catalog.Version, PricingHash: catalog.Hash, TimeBasis: timeBasis, GroupBy: opts.GroupBy,
		PricingBasis: opts.Basis, PricingAt: pricingAt, AppliedRates: []Rate{},
		Groups: []Group{}, Limitations: []string{
			"Calculated amounts are API-equivalent estimates, not verified bills or subscription spend.",
			"Reported cost has producer-defined currency and authority; it is not summed or substituted for calculated cost.",
			"Request observations and aggregate turns are not counts of billable provider requests.",
			"Missing evidence may hide additional usage; no completeness percentage or upper bound is inferred.",
		}}
	total := NewTotals()
	total.group.SessionID = opts.SessionID
	groups := make(map[groupKey]*Totals)
	if opts.Details {
		rows := make([]PricedRecord, 0, len(records))
		report.Records = &rows
	}
	applied := make(map[string]bool)
	for _, r := range records {
		var e Estimate
		if opts.Basis == "standard" {
			e = PriceStandard(r, catalog, pricingAt)
		} else {
			e = Price(r, catalog)
		}
		if e.RateID != "" {
			applied[e.RateID] = true
		}
		total.Add(r, e)
		if opts.Details {
			*report.Records = append(*report.Records, PricedRecord{Record: r, Estimate: e})
		}
		if opts.GroupBy == "session" {
			continue
		}
		key := groupKey{}
		if opts.GroupBy == "execution" {
			key.session = r.SessionID
		} else if opts.GroupBy == "agent" {
			key.agent = r.AgentID
		} else {
			key.provider = r.Provider
			key.model = r.Model
			key.tier = r.ServiceTier
		}
		a := groups[key]
		if a == nil {
			a = NewTotals()
			a.group.SessionID = key.session
			a.group.AgentID = key.agent
			a.group.Provider = key.provider
			a.group.Model = key.model
			a.group.ServiceTier = key.tier
			groups[key] = a
		}
		a.Add(r, e)
	}
	for _, rate := range catalog.Rates {
		if applied[rate.ID] {
			report.AppliedRates = append(report.AppliedRates, rate)
		}
	}
	sort.Slice(report.AppliedRates, func(i, j int) bool { return report.AppliedRates[i].ID < report.AppliedRates[j].ID })
	report.Summary = total.Summary()
	keys := make([]groupKey, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.session != b.session {
			return a.session < b.session
		}
		if a.agent != b.agent {
			return a.agent < b.agent
		}
		if a.provider != b.provider {
			return a.provider < b.provider
		}
		if a.model != b.model {
			return a.model < b.model
		}
		return a.tier < b.tier
	})
	for _, key := range keys {
		report.Groups = append(report.Groups, groups[key].Summary())
	}
	return report
}
