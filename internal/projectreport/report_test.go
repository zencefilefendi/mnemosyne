package projectreport

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/outcomes"
)

func count(v int64) *int64   { return &v }
func price(v string) *string { return &v }
func catalog() cost.Catalog {
	return cost.Catalog{Version: "test", AsOf: "2026-11-17T00:00:00Z", Rates: []cost.Rate{{ID: "standard", Provider: "test", Model: "model", ServiceTier: "default", Currency: "USD", EffectiveFrom: "2020-01-01T00:00:00Z", Input: price("1"), Output: price("0"), CacheRead: price("0"), CacheWrite: price("0")}}}
}
func record(id, session, agent, parent string, dollars int64) cost.Record {
	return cost.Record{ID: id, SessionID: session, AgentID: agent, ParentAgentID: parent, Provider: "test", Model: "model", ServiceTier: "default", Scope: "response", State: "completed", Identity: "stable", ObservedAt: "2026-01-01T00:00:00Z", Issues: []string{}, Evidence: []model.Evidence{}, Usage: &cost.Tokens{Input: count(dollars * 1000000), Output: count(0), CacheRead: count(0), CacheWrite: count(0)}}
}
func inventory(items ...outcomes.Item) *outcomes.Inventory {
	i := &outcomes.Inventory{Items: items, Total: len(items), Source: outcomes.Source{AcceptedStatus: "accepted"}}
	for _, item := range items {
		if item.Status == "accepted" {
			i.Accepted++
		}
	}
	return i
}
func build(t *testing.T, s cost.Snapshot, i *outcomes.Inventory) Report {
	t.Helper()
	r, err := Build(model.Project{ID: "project", Root: "/project"}, s, catalog(), i, Options{Unit: "outcome", ScopeMode: "project"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func amount(t *testing.T, g cost.Group, want string) {
	t.Helper()
	if len(g.Calculated) != 1 || g.Calculated[0].Currency != "USD" || g.Calculated[0].Value != want {
		t.Fatalf("got %+v, want USD %s", g.Calculated, want)
	}
}

func TestAverageIncludesSharedAndRejectedResearch(t *testing.T) {
	items := []outcomes.Item{}
	for n := 0; n < 10; n++ {
		items = append(items, outcomes.Item{ID: fmt.Sprint(n), Status: "accepted"})
	}
	items = append(items, outcomes.Item{ID: "rejected", Status: "rejected", SessionID: "b"})
	rejected := record("failed", "b", "worker", "", 2)
	rejected.State = "failed"
	r := build(t, cost.Snapshot{SessionIDs: []string{"a", "b", "c"}, ThroughSequence: 3, Records: []cost.Record{record("a", "a", "worker", "", 1), rejected, record("c", "c", "worker", "", 3)}}, inventory(items...))
	amount(t, r.Cost.Summary, "6")
	if len(r.Cost.Groups) != 3 {
		t.Fatalf("executions sharing an agent/model were merged: %+v", r.Cost.Groups)
	}
	for index, execution := range r.Cost.Groups {
		if execution.SessionID != []string{"a", "b", "c"}[index] {
			t.Fatalf("wrong execution identity: %+v", execution)
		}
		amount(t, execution, fmt.Sprint(index+1))
	}
	if len(r.Average) != 1 || r.Average[0].Value != "0.60000000" || r.Average[0].Denominator != 10 || r.Average[0].Numerator != "6" {
		t.Fatalf("incorrect assessment-wide denominator: %+v", r.Average)
	}
	if r.Cost.Records != nil || r.Attribution == nil || !slices.Contains(r.Attribution.Issues, "outcome_scope_unverified") {
		t.Fatalf("unlinked findings presented as exact attribution: %+v", r)
	}
	amount(t, r.Attribution.Outcomes[10].Work, "2")
	amount(t, r.Attribution.Unallocated, "4")
}

func TestOverlappingOutcomeLinksShareWorkExactlyOnce(t *testing.T) {
	s := cost.Snapshot{SessionIDs: []string{"s"}, Records: []cost.Record{record("root", "s", "root", "", 1), record("child", "s", "child", "root", 2), record("leaf", "s", "leaf", "child", 3), record("other", "s", "other", "", 4)}}
	i := inventory(outcomes.Item{ID: "A", Status: "accepted", SessionID: "s", AgentID: "root"}, outcomes.Item{ID: "B", Status: "accepted", SessionID: "s", AgentID: "child"})
	r := build(t, s, i)
	amount(t, r.Cost.Summary, "10")
	amount(t, r.Attribution.Outcomes[0].Work, "1")
	amount(t, r.Attribution.Shared, "5")
	amount(t, r.Attribution.Unallocated, "4")
	if len(r.Attribution.Outcomes[1].Work.Calculated) != 0 || r.Average[0].Value != "5.00000000" {
		t.Fatalf("shared work duplicated into findings: %+v", r.Attribution)
	}
}

func TestBrokenLineageDoesNotGuessAncestorAttribution(t *testing.T) {
	for _, cycle := range []bool{false, true} {
		records := []cost.Record{record("a", "s", "child", "root", 1)}
		if cycle {
			records = append(records, record("b", "s", "root", "child", 2))
		} else {
			records = append(records, record("b", "s", "child", "different-root", 2))
		}
		r := build(t, cost.Snapshot{SessionIDs: []string{"s"}, Records: records}, inventory(outcomes.Item{ID: "A", Status: "accepted", SessionID: "s", AgentID: "root"}))
		if cycle {
			amount(t, r.Attribution.Outcomes[0].Work, "2")
			amount(t, r.Attribution.Unallocated, "1")
		} else {
			if len(r.Attribution.Outcomes[0].Work.Calculated) != 0 {
				t.Fatal("ambiguous ancestry attributed")
			}
			amount(t, r.Attribution.Unallocated, "3")
		}
		issue := "ambiguous_agent_lineage"
		if cycle {
			issue = "cyclic_agent_lineage"
		}
		if !slices.Contains(r.Attribution.Issues, issue) {
			t.Fatalf("missing %s", issue)
		}
	}
}

func TestMissingDenominatorsAndUsageAreNotZero(t *testing.T) {
	s := cost.Snapshot{SessionIDs: []string{"s"}, Records: []cost.Record{record("r", "s", "a", "", 1)}}
	if r := build(t, s, nil); r.Outcomes != nil || r.AverageStatus != "outcome_inventory_not_supplied" || len(r.Average) != 0 {
		t.Fatal("missing inventory became zero outcomes")
	}
	if r := build(t, s, inventory()); r.AverageStatus != "no_accepted_outcomes" || len(r.Average) != 0 {
		t.Fatal("zero denominator divided")
	}
	s.Records[0].Usage = nil
	if r := build(t, s, inventory(outcomes.Item{ID: "a", Status: "accepted"})); r.AverageStatus != "no_priced_usage" || len(r.Average) != 0 {
		t.Fatal("unknown charges became a free finding")
	}
	if _, err := Build(model.Project{}, s, catalog(), inventory(outcomes.Item{ID: "a", Status: "accepted", SessionID: "outside"}), Options{Unit: "finding"}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("out-of-scope findings accepted: %v", err)
	}
}

func TestAveragePreservesExactQuotientAndCurrencies(t *testing.T) {
	c := catalog()
	second := c.Rates[0]
	second.ID = "euro"
	second.Provider = "euro"
	second.Currency = "EUR"
	c.Rates = append(c.Rates, second)
	usd := record("usd", "s", "a", "", 1)
	eur := record("eur", "s", "b", "", 2)
	eur.Provider = "euro"
	i := inventory(outcomes.Item{ID: "a", Status: "accepted"}, outcomes.Item{ID: "b", Status: "accepted"}, outcomes.Item{ID: "c", Status: "accepted"})
	r, err := Build(model.Project{}, cost.Snapshot{SessionIDs: []string{"s"}, Records: []cost.Record{usd, eur}}, c, i, Options{Unit: "outcome"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Average) != 2 || r.Average[0].Currency != "EUR" || r.Average[0].Value != "0.66666667" || r.Average[0].Numerator != "2" || r.Average[1].Currency != "USD" || r.Average[1].Value != "0.33333333" || r.Average[1].Denominator != 3 {
		t.Fatalf("average precision/currency lost: %+v", r.Average)
	}
}

func TestReusedAgentAcrossConversationsStaysUnallocated(t *testing.T) {
	first, second := record("first", "s", "main", "", 1), record("second", "s", "main", "", 2)
	first.SourceSessionID = "conversation-a"
	second.SourceSessionID = "conversation-b"
	r := build(t, cost.Snapshot{SessionIDs: []string{"s"}, Records: []cost.Record{first, second}}, inventory(outcomes.Item{ID: "finding", Status: "accepted", SessionID: "s", AgentID: "main"}))
	if len(r.Attribution.Outcomes[0].Work.Calculated) != 0 || !slices.Contains(r.Attribution.Issues, "ambiguous_agent_identity") {
		t.Fatalf("reused agent name was treated as one research runtime: %+v", r.Attribution)
	}
	amount(t, r.Attribution.Unallocated, "3")
}
