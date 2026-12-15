package cost

import (
	"math"
	"slices"
	"testing"
)

func reportCount(v int64) *int64  { return &v }
func reportRate(v string) *string { return &v }

func TestReportSeparatesCurrenciesAndDoesNotOverflowUsage(t *testing.T) {
	catalog := Catalog{Version: "test", Hash: "test", Rates: []Rate{}}
	records := []Record{}
	for i, provider := range []string{"a", "b"} {
		currency := []string{"EUR", "USD"}[i]
		catalog.Rates = append(catalog.Rates, Rate{ID: provider, Provider: provider, Model: "m", ServiceTier: "default", Currency: currency, EffectiveFrom: "2020-01-01T00:00:00Z", Input: reportRate("0.1"), CacheRead: reportRate("0"), CacheWrite: reportRate("0"), Output: reportRate("0")})
		records = append(records, Record{ID: provider, Scope: "response", State: "completed", Identity: "stable", Provider: provider, Model: "m", ServiceTier: "default", ObservedAt: "2026-01-01T00:00:00Z", Usage: &Tokens{Input: reportCount(math.MaxInt64), CacheRead: reportCount(0), CacheWrite: reportCount(0), Output: reportCount(0)}})
	}
	r := BuildReport(ReportOptions{SessionID: "s", ThroughSequence: 2, GroupBy: "model", Basis: "observed"}, catalog, records)
	if r.Summary.KnownTokens.Input != "18446744073709551614" {
		t.Fatalf("token subtotal overflowed: %+v", r.Summary.KnownTokens)
	}
	if len(r.Summary.Calculated) != 2 || r.Summary.Calculated[0].Currency != "EUR" || r.Summary.Calculated[1].Currency != "USD" {
		t.Fatalf("currencies merged: %+v", r.Summary.Calculated)
	}
	for _, amount := range r.Summary.Calculated {
		if amount.Value != "922337203685.4775807" {
			t.Fatalf("precision lost: %+v", amount)
		}
	}
	if len(r.Groups) != 2 || len(r.AppliedRates) != 2 || r.Records != nil {
		t.Fatalf("report lost pricing/model provenance: %+v", r)
	}
}

func TestReportSeparatesAssumptionsFromGapsAndSkipsRequestValuation(t *testing.T) {
	rate := pricingTestRate()
	rate.Provider = "openai"
	catalog := pricingTestCatalog(t, rate)
	complete := pricingTestRecord()
	complete.Provider, complete.ServiceTier = "openai-codex", "fast"
	complete.RequestedModel = complete.Model
	complete.Issues = []string{"served_model_unconfirmed", "served_model_unconfirmed", "producer_normalized_usage"}
	unknown := complete
	unknown.ID, unknown.Scope = "unknown", "turn"
	unknown.Usage = &Tokens{Input: pricingCount(1), CacheWrite: pricingCount(0), Output: pricingCount(0)}
	ttl := complete
	ttl.ID = "ttl"
	ttl.Issues = []string{"served_model_unconfirmed", "producer_normalized_usage", "unsupported_cache_ttl"}
	conflict := complete
	conflict.ID, conflict.State = "conflict", "conflict"
	hook := complete
	hook.ID, hook.Scope, hook.Usage = "hook", "request_observation", nil
	hook.Issues = []string{"served_model_unconfirmed"}
	records := []Record{complete, unknown, ttl, conflict, hook}
	report := BuildReport(ReportOptions{SessionID: "session", GroupBy: "model", Basis: "standard", Details: true}, catalog, records)
	wantCoverage := Coverage{Responses: 3, AggregateTurns: 1, RequestObservations: 1, WithUsage: 4, Priced: 1, Assumed: 4, Partial: 2, Conflicts: 1}
	if report.Summary.Coverage != wantCoverage {
		t.Fatalf("assumptions changed completeness or hooks inflated valuation: %+v", report.Summary.Coverage)
	}
	wantAssumptions := []IssueCount{
		{"provider_api_equivalent", 4},
		{"served_model_unconfirmed", 4},
		{"service_tier_revalued", 4},
		{"standard_api_equivalent", 4},
	}
	if !slices.Equal(report.Summary.Assumptions, wantAssumptions) {
		t.Fatalf("assumptions were not counted once per non-request record: %+v", report.Summary.Assumptions)
	}
	wantIssues := []IssueCount{
		{"conflicting_evidence", 1},
		{"producer_normalized_usage", 4},
		{"unknown_cache_read", 1},
		{"unsupported_cache_ttl", 1},
		{"unsupported_record_semantics", 1},
	}
	if !slices.Equal(report.Summary.Issues, wantIssues) {
		t.Fatalf("assumptions leaked into gaps or real gaps hidden: %+v", report.Summary.Issues)
	}
	if !slices.Equal(report.Summary.Calculated, []Amount{{Currency: "USD", Value: "0.000000375"}}) {
		t.Fatalf("assumption classification changed exact subtotal: %+v", report.Summary.Calculated)
	}
	if len(report.Groups) != 1 || report.Groups[0].Coverage != wantCoverage ||
		!slices.Equal(report.Groups[0].Assumptions, wantAssumptions) || !slices.Equal(report.Groups[0].Issues, wantIssues) {
		t.Fatalf("group and summary semantics differ: %+v", report.Groups)
	}
	if report.Records == nil || len(*report.Records) != len(records) {
		t.Fatalf("missing source records: %+v", report.Records)
	}
	for index, row := range *report.Records {
		if !slices.Equal(row.Record.Issues, records[index].Issues) {
			t.Fatalf("source interpretation changed: %+v", row.Record)
		}
		for _, issue := range row.Estimate.Issues {
			if valuationAssumption(issue) {
				t.Fatalf("valuation assumption remains an estimate issue: %+v", row.Estimate)
			}
		}
	}
	hookEstimate := (*report.Records)[4].Estimate
	if len(hookEstimate.Assumptions) != 0 || hookEstimate.RateID != "" || hookEstimate.Amount != nil {
		t.Fatalf("request hook was valued: %+v", hookEstimate)
	}
}

func TestTotalsAssumptionsDoNotInflateRequestCoverage(t *testing.T) {
	totals := NewTotals()
	record := pricingTestRecord()
	record.Scope = "request_observation"
	record.Issues = []string{"served_model_unconfirmed", "missing_usage"}
	totals.Add(record, Estimate{
		Status:      "unpriced",
		Assumptions: []string{"served_model_unconfirmed", "standard_api_equivalent"},
	})
	group := totals.Summary()
	if group.Coverage.Assumed != 0 || len(group.Assumptions) != 0 || group.Coverage.RequestObservations != 1 {
		t.Fatalf("request assumptions counted as valued usage: %+v", group)
	}
	if !slices.Equal(group.Issues, []IssueCount{{"missing_usage", 1}}) {
		t.Fatalf("suppressing request assumptions hid actual source issues: %+v", group.Issues)
	}
}
