package cost

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func pricingString(value string) *string { return &value }
func pricingCount(value int64) *int64    { return &value }

func pricingTestRate() Rate {
	return Rate{
		ID: "test-rate", Provider: "vendor", Model: "model", ServiceTier: "default",
		Currency: "USD", EffectiveFrom: "2025-01-01T00:00:00Z",
		Source: "https://vendor.example/pricing", RetrievedAt: "2025-01-02T00:00:00Z",
		Input: pricingString("0.125"), CacheRead: pricingString("0.0125"),
		CacheWrite: pricingString("0.15625"), Output: pricingString("0.375"),
	}
}

func pricingTestRecord() Record {
	return Record{
		ID: "response", Provider: "vendor", Model: "model", ServiceTier: "default",
		ObservedAt: "2025-06-01T00:00:00Z", Scope: "response", State: "complete", Identity: "stable",
		Usage: &Tokens{Input: pricingCount(1), CacheRead: pricingCount(0), CacheWrite: pricingCount(0), Output: pricingCount(0)},
	}
}

func pricingTestCatalog(t *testing.T, rates ...Rate) Catalog {
	t.Helper()
	data, err := json.Marshal(struct {
		Version string `json:"version"`
		Rates   []Rate `json:"rates"`
	}{Version: "test", Rates: rates})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := ParseCatalog(data)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func TestPriceExactFractionalCategories(t *testing.T) {
	record := pricingTestRecord()
	record.Usage = &Tokens{Input: pricingCount(3), CacheRead: pricingCount(7), CacheWrite: pricingCount(11), Output: pricingCount(13), Reasoning: pricingCount(12)}
	record.ReportedCost = `{"total":999999,"currency":"not-authoritative"}`
	catalog := pricingTestCatalog(t, pricingTestRate())
	estimate := Price(record, catalog)
	// 3*.125 + 7*.0125 + 11*.15625 + 13*.375 = 7.05625 per million.
	if estimate.Status != "priced" || estimate.RateID != "test-rate" || estimate.Amount == nil || *estimate.Amount != (Amount{Currency: "USD", Value: "0.00000705625"}) || len(estimate.Issues) != 0 {
		t.Fatalf("incorrect exact category accounting: %+v", estimate)
	}
	if *record.Usage.Output != 13 || *record.Usage.Reasoning != 12 {
		t.Fatal("pricing mutated immutable evidence")
	}
	fractional := Price(pricingTestRecord(), catalog)
	if fractional.Amount == nil || fractional.Amount.Value != "0.000000125" {
		t.Fatalf("fractional cents rounded: %+v", fractional)
	}
}

func TestPriceUnknownZeroAndPartial(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Record, *Rate)
		status string
		value  string
		issue  string
	}{
		{"unknown cache", func(r *Record, _ *Rate) { r.Usage.CacheRead = nil }, "partial", "0.000000125", "unknown_cache_read"},
		{"unpriced nonzero cache", func(r *Record, rate *Rate) { r.Usage.CacheWrite = pricingCount(2); rate.CacheWrite = nil }, "partial", "0.000000125", "unpriced_cache_write"},
		{"known zero needs no rate", func(_ *Record, rate *Rate) { rate.CacheWrite = nil }, "priced", "0.000000125", ""},
		{"no rates", func(_ *Record, rate *Rate) {
			rate.Input = nil
			rate.CacheRead = nil
			rate.CacheWrite = nil
			rate.Output = nil
		}, "unpriced", "", "unpriced_input"},
		{"all known zero", func(r *Record, rate *Rate) {
			r.Usage.Input = pricingCount(0)
			rate.Input = nil
			rate.CacheRead = nil
			rate.CacheWrite = nil
			rate.Output = nil
		}, "priced", "0", ""},
		{"zero cannot support partial", func(r *Record, _ *Rate) { r.Usage.Input = pricingCount(0); r.Usage.Output = nil }, "unpriced", "", "unknown_output"},
		{"zero priced nonzero supports partial", func(r *Record, rate *Rate) { rate.Input = pricingString("0"); r.Usage.Output = nil }, "partial", "0", "unknown_output"},
		{"missing usage", func(r *Record, _ *Rate) { r.Usage = nil; r.ReportedCost = "123" }, "unpriced", "", "missing_usage"},
		{"all usage unknown", func(r *Record, _ *Rate) { r.Usage = &Tokens{} }, "unpriced", "", "unknown_input"},
		{"reasoning unknown informational", func(r *Record, _ *Rate) { r.Usage.Reasoning = nil }, "priced", "0.000000125", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record, rate := pricingTestRecord(), pricingTestRate()
			test.change(&record, &rate)
			estimate := Price(record, pricingTestCatalog(t, rate))
			if estimate.Status != test.status {
				t.Fatalf("status = %s, want %s: %+v", estimate.Status, test.status, estimate)
			}
			if test.value == "" {
				if estimate.Amount != nil {
					t.Fatalf("unexpected subtotal: %+v", estimate.Amount)
				}
			} else if estimate.Amount == nil || estimate.Amount.Value != test.value {
				t.Fatalf("amount = %+v, want %s", estimate.Amount, test.value)
			}
			if test.issue != "" && !slices.Contains(estimate.Issues, test.issue) {
				t.Fatalf("missing issue %s: %+v", test.issue, estimate)
			}
		})
	}
}

func TestPriceRequiresExactHistoricalIdentity(t *testing.T) {
	first := pricingTestRate()
	first.EffectiveUntil = "2025-07-01T00:00:00Z"
	second := pricingTestRate()
	second.ID, second.EffectiveFrom, second.Input = "later-rate", first.EffectiveUntil, pricingString("2")
	catalog := pricingTestCatalog(t, first, second)
	tests := []struct {
		name   string
		change func(*Record)
		rateID string
		value  string
	}{
		{"historical", func(r *Record) { r.ObservedAt = "2025-01-01T00:00:00Z" }, "test-rate", "0.000000125"},
		{"just before boundary", func(r *Record) { r.ObservedAt = "2025-06-30T23:59:59.999999999Z" }, "test-rate", "0.000000125"},
		{"boundary", func(r *Record) { r.ObservedAt = "2025-07-01T00:00:00Z" }, "later-rate", "0.000002"},
		{"timezone equivalent", func(r *Record) { r.ObservedAt = "2025-06-30T20:00:00-04:00" }, "later-rate", "0.000002"},
		{"before first", func(r *Record) { r.ObservedAt = "2024-12-31T23:59:59Z" }, "", ""},
		{"unknown provider", func(r *Record) { r.Provider = "another" }, "", ""},
		{"provider case exact", func(r *Record) { r.Provider = "Vendor" }, "", ""},
		{"unknown model", func(r *Record) { r.Model = "model-alias" }, "", ""},
		{"requested not served", func(r *Record) { r.Model = ""; r.RequestedModel = "model" }, "", ""},
		{"missing tier", func(r *Record) { r.ServiceTier = "" }, "", ""},
		{"auto not default", func(r *Record) { r.ServiceTier = "auto" }, "", ""},
		{"priority not default", func(r *Record) { r.ServiceTier = "priority" }, "", ""},
		{"invalid timestamp", func(r *Record) { r.ObservedAt = "2025-06-01" }, "", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			record := pricingTestRecord()
			test.change(&record)
			estimate := Price(record, catalog)
			if test.rateID == "" {
				if estimate.Status != "unpriced" || estimate.Amount != nil {
					t.Fatalf("unsafe match: %+v", estimate)
				}
			} else if estimate.Status != "priced" || estimate.RateID != test.rateID || estimate.Amount == nil || estimate.Amount.Value != test.value {
				t.Fatalf("wrong historical match: %+v", estimate)
			}
		})
	}
	first.EffectiveUntil = "2025-06-01T00:00:00Z"
	if got := Price(pricingTestRecord(), pricingTestCatalog(t, first, second)); got.Status != "unpriced" {
		t.Fatalf("schedule gap borrowed newer rate: %+v", got)
	}
}

func TestPriceRejectsContradictionsAndUnsupportedSemantics(t *testing.T) {
	catalog := pricingTestCatalog(t, pricingTestRate())
	for _, test := range []struct {
		name   string
		change func(*Record)
		status string
	}{
		{"conflict", func(r *Record) { r.State = "conflict" }, "conflict"},
		{"invalid", func(r *Record) { r.State = "invalid" }, "unpriced"},
		{"request observation", func(r *Record) { r.Scope = "request_observation" }, "unpriced"},
		{"unknown scope", func(r *Record) { r.Scope = "unknown" }, "unpriced"},
		{"negative input", func(r *Record) { r.Usage.Input = pricingCount(-1) }, "unpriced"},
		{"negative cache", func(r *Record) { r.Usage.CacheWrite = pricingCount(-1) }, "unpriced"},
		{"negative reasoning", func(r *Record) { r.Usage.Reasoning = pricingCount(-1) }, "unpriced"},
		{"reasoning exceeds output", func(r *Record) { r.Usage.Reasoning = pricingCount(1) }, "unpriced"},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := pricingTestRecord()
			test.change(&record)
			got := Price(record, catalog)
			if got.Status != test.status || got.Amount != nil {
				t.Fatalf("priced unsupported record: %+v", got)
			}
		})
	}
	for _, issue := range []string{"unsupported_orchestration", "unsupported_server_usage", "unsupported_credits", "unsupported_cache_ttl", "unsupported_usage_fields", "unsupported_premium_requests"} {
		t.Run(issue, func(t *testing.T) {
			record := pricingTestRecord()
			record.Issues = []string{issue}
			got := Price(record, catalog)
			if got.Status != "partial" || got.Amount == nil || !slices.Contains(got.Issues, issue) {
				t.Fatalf("hid unsupported pricing dimension: %+v", got)
			}
		})
	}
	for _, identity := range []string{"", "observation"} {
		record := pricingTestRecord()
		record.Identity = identity
		got := Price(record, catalog)
		if got.Status != "partial" || got.Amount == nil || !slices.Contains(got.Issues, "identity_unconfirmed") {
			t.Fatalf("unconfirmed identity priced as complete: %+v", got)
		}
	}
	record := pricingTestRecord()
	record.Scope, record.Issues = "turn", []string{"producer_normalized_usage"}
	if got := Price(record, catalog); got.Status != "priced" {
		t.Fatalf("rejected supported turn: %+v", got)
	}
	ambiguous := Catalog{Rates: []Rate{pricingTestRate(), pricingTestRate()}}
	if got := Price(record, ambiguous); got.Status != "unpriced" || !slices.Contains(got.Issues, "ambiguous_rates") {
		t.Fatalf("manually constructed ambiguous catalog priced: %+v", got)
	}
}

func TestLoadCatalogAuthoritativeAndHashed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rates.json")
	data := []byte(`{"version":"explicit-empty","rates":[]}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	catalog, err := LoadCatalog(path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	if catalog.Version != "explicit-empty" || catalog.Hash != "sha256:"+hex.EncodeToString(digest[:]) || catalog.Document != string(data) || len(catalog.Rates) != 0 {
		t.Fatalf("catalog identity mismatch: %+v", catalog)
	}
	record := pricingTestRecord()
	record.Provider, record.Model = "openai", "gpt-4.1-mini"
	if got := Price(record, catalog); got.Status != "unpriced" || got.Amount != nil {
		t.Fatalf("hidden fallback: %+v", got)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	changed, err := LoadCatalog(path)
	if err != nil || changed.Hash == catalog.Hash {
		t.Fatalf("hash not content-derived: %+v %v", changed, err)
	}
	if _, err := LoadCatalog(path + ".missing"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("missing catalog: %v", err)
	}
}

func TestLoadCatalogEmbeddedVerifiedRatesOnly(t *testing.T) {
	catalog, err := LoadCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Version == "" || catalog.Hash == "" || len(catalog.Rates) == 0 {
		t.Fatalf("missing embedded provenance: %+v", catalog)
	}
	for _, model := range []string{"gpt-4.1-mini", "gpt-4.1-mini-2025-04-14"} {
		record := pricingTestRecord()
		record.Provider, record.Model, record.ObservedAt = "openai", model, "2025-04-14T00:00:00Z"
		got := Price(record, catalog)
		if got.Status != "priced" || got.Amount == nil || got.Amount.Value != "0.0000004" {
			t.Fatalf("verified model %s: %+v", model, got)
		}
		// The cited launch policy explicitly has no long-context surcharge.
		record.Usage.Input = pricingCount(900000)
		if got := Price(record, catalog); got.Status != "priced" || got.Amount == nil || got.Amount.Value != "0.36" {
			t.Fatalf("long context: %+v", got)
		}
		record.ServiceTier = ""
		if got := Price(record, catalog); got.Status != "unpriced" {
			t.Fatalf("guessed missing tier: %+v", got)
		}
	}
}

func TestCatalogRejectsInvalidDocuments(t *testing.T) {
	for _, document := range []string{
		``, `null`, `[]`, `true`, `{`, `{} {}`, `{"version":"v","rates":[]} true`,
		`{"version":"v","rates":[],"unexpected":1}`,
		`{"version":"v","version":"other","rates":[]}`,
		`{"version":"v","Version":"other","rates":[]}`,
		`{"VERSION":"v","rates":[]}`,
		`{"version":"","rates":[]}`, `{"version":"v"}`, `{"version":"v","rates":null}`,
		`{"version":"v","rates":[null]}`,
		`{"version":"v","rates":[],"hash":"supplied"}`,
		`{"version":"v","rates":[],"as_of":"2025-01-01T00:00:00Z"}`,
	} {
		t.Run(document, func(t *testing.T) {
			if _, err := ParseCatalog([]byte(document)); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("accepted invalid catalog %q: %v", document, err)
			}
		})
	}
	valid, err := json.Marshal(struct {
		Version string `json:"version"`
		Rates   []Rate `json:"rates"`
	}{"v", []Rate{pricingTestRate()}})
	if err != nil {
		t.Fatal(err)
	}
	for _, document := range []string{
		strings.Replace(string(valid), `"input_per_million":"0.125"`, `"input_per_million":0.125`, 1),
		strings.Replace(string(valid), `"input_per_million":"0.125"`, `"input_per_million":"0.125","input_per_million":"1"`, 1),
		strings.Replace(string(valid), `"id":"test-rate"`, `"id":"test-rate","context_threshold":100`, 1),
	} {
		if _, err := ParseCatalog([]byte(document)); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("accepted malformed rate: %s: %v", document, err)
		}
	}
}

func TestCatalogRejectsInvalidRateFields(t *testing.T) {
	changes := map[string]func(*Rate){
		"missing id":               func(r *Rate) { r.ID = "" },
		"missing provider":         func(r *Rate) { r.Provider = "" },
		"wildcard provider":        func(r *Rate) { r.Provider = "*" },
		"missing model":            func(r *Rate) { r.Model = "" },
		"space model":              func(r *Rate) { r.Model = " model" },
		"missing tier":             func(r *Rate) { r.ServiceTier = "" },
		"missing currency":         func(r *Rate) { r.Currency = "" },
		"lowercase currency":       func(r *Rate) { r.Currency = "usd" },
		"missing source":           func(r *Rate) { r.Source = "" },
		"relative source":          func(r *Rate) { r.Source = "/pricing" },
		"credential source":        func(r *Rate) { r.Source = "https://user:secret@vendor.example" },
		"missing retrieval":        func(r *Rate) { r.RetrievedAt = "" },
		"bad retrieval":            func(r *Rate) { r.RetrievedAt = "2025-01-01" },
		"missing from":             func(r *Rate) { r.EffectiveFrom = "" },
		"date only":                func(r *Rate) { r.EffectiveFrom = "2025-01-01" },
		"invalid until":            func(r *Rate) { r.EffectiveUntil = "tomorrow" },
		"empty interval":           func(r *Rate) { r.EffectiveUntil = r.EffectiveFrom },
		"backwards interval":       func(r *Rate) { r.EffectiveUntil = "2024-01-01T00:00:00Z" },
		"negative context minimum": func(r *Rate) { r.ContextMin = -1 },
		"negative context maximum": func(r *Rate) { r.ContextMax = pricingCount(-1) },
		"backwards context":        func(r *Rate) { r.ContextMin = 10; r.ContextMax = pricingCount(9) },
	}
	for _, value := range []string{"", "-1", "+1", "1e3", "1E-3", "NaN", "Inf", "1/3", ".1", "1.", "1..2", "01", "00.1", " 1", "1 ", "1,2"} {
		changes["decimal "+value] = func(r *Rate) { r.Output = pricingString(value) }
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			rate := pricingTestRate()
			change(&rate)
			data, err := json.Marshal(struct {
				Version string `json:"version"`
				Rates   []Rate `json:"rates"`
			}{"v", []Rate{rate}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseCatalog(data); !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("accepted invalid rate: %+v: %v", rate, err)
			}
		})
	}
}

func TestCatalogRejectsAmbiguousSchedules(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*Rate, *Rate)
		valid  bool
	}{
		{"duplicate id", func(_ *Rate, second *Rate) { second.Model = "other" }, false},
		{"unbounded overlap", func(_ *Rate, second *Rate) { second.ID = "second" }, false},
		{"bounded overlap", func(first *Rate, second *Rate) {
			first.EffectiveUntil = "2025-09-01T00:00:00Z"
			second.ID = "second"
			second.EffectiveFrom = "2025-08-01T00:00:00Z"
		}, false},
		{"different currencies still ambiguous", func(_ *Rate, second *Rate) { second.ID = "second"; second.Currency = "EUR" }, false},
		{"equivalent timezones overlap", func(_ *Rate, second *Rate) { second.ID = "second"; second.EffectiveFrom = "2024-12-31T19:00:00-05:00" }, false},
		{"touching boundaries", func(first *Rate, second *Rate) {
			first.EffectiveUntil = "2025-09-01T00:00:00Z"
			second.ID = "second"
			second.EffectiveFrom = first.EffectiveUntil
		}, true},
		{"distinct tier", func(_ *Rate, second *Rate) { second.ID = "second"; second.ServiceTier = "priority" }, true},
		{"distinct model", func(_ *Rate, second *Rate) { second.ID = "second"; second.Model = "model-2" }, true},
		{"distinct provider", func(_ *Rate, second *Rate) { second.ID = "second"; second.Provider = "vendor-2" }, true},
		{"disjoint inclusive contexts", func(first *Rate, second *Rate) {
			first.ContextMax = pricingCount(272000)
			second.ID, second.ContextMin = "long", 272001
		}, true},
		{"touching inclusive contexts overlap", func(first *Rate, second *Rate) {
			first.ContextMax = pricingCount(272000)
			second.ID, second.ContextMin = "long", 272000
		}, false},
		{"nested context overlap", func(_ *Rate, second *Rate) {
			second.ID, second.ContextMin, second.ContextMax = "nested", 100, pricingCount(200)
		}, false},
		{"same contexts disjoint dates", func(first *Rate, second *Rate) {
			first.ContextMin, first.ContextMax = 10, pricingCount(20)
			first.EffectiveUntil = "2025-07-01T00:00:00Z"
			second.ID, second.EffectiveFrom = "later", first.EffectiveUntil
			second.ContextMin, second.ContextMax = 10, pricingCount(20)
		}, true},
		{"disjoint dates and contexts", func(first *Rate, second *Rate) {
			first.ContextMax = pricingCount(10)
			first.EffectiveUntil = "2025-07-01T00:00:00Z"
			second.ID, second.EffectiveFrom, second.ContextMin = "later", first.EffectiveUntil, 11
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			first, second := pricingTestRate(), pricingTestRate()
			test.change(&first, &second)
			data, err := json.Marshal(struct {
				Version string `json:"version"`
				Rates   []Rate `json:"rates"`
			}{"v", []Rate{second, first}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = ParseCatalog(data)
			if test.valid && err != nil {
				t.Fatalf("rejected valid schedule: %v", err)
			}
			if !test.valid && !errors.Is(err, model.ErrInvalid) {
				t.Fatalf("accepted ambiguous schedule: %v", err)
			}
		})
	}
}

func TestPriceSeparatesExactTiersAndCurrencies(t *testing.T) {
	standard := pricingTestRate()
	priority := pricingTestRate()
	priority.ID, priority.ServiceTier, priority.Currency, priority.Input = "priority", "priority", "EUR", pricingString("1.25")
	custom := pricingTestRate()
	custom.ID, custom.Provider, custom.Model = "explicit-contract", "openai-codex", "gpt-6.1-sol"
	catalog := pricingTestCatalog(t, standard, priority, custom)
	record := pricingTestRecord()
	first := Price(record, catalog)
	record.ServiceTier = "priority"
	second := Price(record, catalog)
	if first.RateID != standard.ID || first.Amount == nil || first.Amount.Currency != "USD" || first.Amount.Value != "0.000000125" {
		t.Fatalf("standard tier mismatch: %+v", first)
	}
	if second.RateID != priority.ID || second.Amount == nil || second.Amount.Currency != "EUR" || second.Amount.Value != "0.00000125" {
		t.Fatalf("priority tier mismatch: %+v", second)
	}
	record.Provider, record.Model, record.ServiceTier = "openai-codex", "gpt-6.1-sol", "default"
	if got := Price(record, catalog); got.Status != "priced" || got.RateID != "explicit-contract" {
		t.Fatalf("explicit verified custom contract not authoritative: %+v", got)
	}
}

func TestPriceKeepsMeasuredFailedAndInterruptedUsage(t *testing.T) {
	catalog := pricingTestCatalog(t, pricingTestRate())
	for _, state := range []string{"failed", "interrupted"} {
		record := pricingTestRecord()
		record.State = state
		got := Price(record, catalog)
		if got.Status != "priced" || got.Amount == nil || got.Amount.Value != "0.000000125" {
			t.Fatalf("measured %s usage discarded: %+v", state, got)
		}
	}
}

func TestPriceNeverTreatsPlaceholderZerosAsFreeUsage(t *testing.T) {
	catalog := pricingTestCatalog(t, pricingTestRate())
	for _, state := range []string{"complete", "failed", "interrupted"} {
		record := pricingTestRecord()
		record.State = state
		record.Usage.Input = pricingCount(0)
		record.Issues = []string{"usage_authority_unconfirmed"}
		got := Price(record, catalog)
		if got.Status != "unpriced" || got.Amount != nil || !slices.Contains(got.Issues, "usage_authority_unconfirmed") {
			t.Fatalf("producer placeholder zeros became free %s usage: %+v", state, got)
		}
	}
}

func TestEmbeddedSolStandardContextBoundaries(t *testing.T) {
	catalog, err := LoadCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name               string
		input, read, write int64
		status, amount     string
	}{
		{"inclusive short boundary", 272000, 0, 0, "priced", "0.5441"},
		{"first long token", 272001, 0, 0, "priced", "1.088154"},
		{"cached tokens reach short boundary", 271999, 1, 0, "priced", "0.5440981"},
		{"cached tokens cross boundary", 271999, 2, 0, "priced", "1.0881464"},
		{"write tokens cross boundary without guessed TTL", 272000, 0, 1, "partial", "1.08815"},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := pricingTestRecord()
			record.Provider, record.Model, record.ServiceTier = "openai-codex", "gpt-6.1-sol", "fast"
			record.Usage = &Tokens{Input: pricingCount(test.input), CacheRead: pricingCount(test.read), CacheWrite: pricingCount(test.write), Output: pricingCount(10)}
			got := PriceStandard(record, catalog, catalog.AsOf)
			if got.Status != test.status || got.Amount == nil || got.Amount.Value != test.amount {
				t.Fatalf("context valuation: %+v, want %s %s", got, test.status, test.amount)
			}
			if test.write > 0 && !slices.Contains(got.Issues, "unpriced_cache_write") {
				t.Fatalf("guessed cache-write TTL: %+v", got)
			}
		})
	}
}

func TestPriceContextUsesOneWholeRequestRectangle(t *testing.T) {
	short := pricingTestRate()
	short.ContextMax = pricingCount(10)
	short.Input, short.CacheRead, short.CacheWrite, short.Output = pricingString("1"), pricingString("2"), pricingString("3"), pricingString("4")
	long := short
	long.ID, long.ContextMin, long.ContextMax = "long", 11, nil
	long.Input, long.CacheRead, long.CacheWrite, long.Output = pricingString("10"), pricingString("20"), pricingString("30"), pricingString("40")
	catalog := pricingTestCatalog(t, long, short)
	// One catalog/report can contain mixed contexts. Neither output nor a
	// cached category independently chooses a different short/long schedule.
	for _, test := range []struct {
		input, write int64
		rate, amount string
	}{
		{3, 5, short.ID, "0.00005"}, // context 3+2+5=10, plus 7 output
		{3, 6, long.ID, "0.00053"},  // context 3+2+6=11, plus 7 output
	} {
		record := pricingTestRecord()
		record.Usage = &Tokens{Input: pricingCount(test.input), CacheRead: pricingCount(2), CacheWrite: pricingCount(test.write), Output: pricingCount(7)}
		got := PriceStandard(record, catalog, record.ObservedAt)
		if got.Status != "priced" || got.RateID != test.rate || got.Amount == nil || got.Amount.Value != test.amount {
			t.Fatalf("mixed context selected inconsistent rates: %+v", got)
		}
	}
}

func TestTieredContextMustBeCompleteAndOverflowSafe(t *testing.T) {
	short := pricingTestRate()
	short.ContextMax = pricingCount(272000)
	long := short
	long.ID, long.ContextMin, long.ContextMax = "long", 272001, nil
	catalog := pricingTestCatalog(t, short, long)
	for _, test := range []struct {
		name     string
		change   func(*Tokens)
		overflow bool
	}{
		{"missing uncached input", func(u *Tokens) { u.Input = nil }, false},
		{"missing cached input", func(u *Tokens) { u.CacheRead = nil }, false},
		{"missing cache write", func(u *Tokens) { u.CacheWrite = nil }, false},
		{"known long minimum still incomplete", func(u *Tokens) { u.Input = pricingCount(300000); u.CacheRead = nil }, false},
		{"overflow cached", func(u *Tokens) { u.Input = pricingCount(math.MaxInt64); u.CacheRead = pricingCount(1) }, true},
		{"overflow write", func(u *Tokens) {
			u.Input = pricingCount(math.MaxInt64 - 1)
			u.CacheRead = pricingCount(1)
			u.CacheWrite = pricingCount(1)
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := pricingTestRecord()
			record.Usage.Output = pricingCount(50)
			test.change(record.Usage)
			got := Price(record, catalog)
			if got.Status != "unpriced" || got.Amount != nil || !slices.Contains(got.Issues, "unknown_context") {
				t.Fatalf("guessed tier from incomplete/overflowing context: %+v", got)
			}
			if test.overflow && !slices.Contains(got.Issues, "context_overflow") {
				t.Fatalf("context overflow not explicit: %+v", got)
			}
		})
	}
	record := pricingTestRecord()
	record.Usage.Input = pricingCount(math.MaxInt64)
	got := Price(record, catalog)
	if got.Status != "priced" || got.RateID != long.ID {
		t.Fatalf("largest representable context rejected: %+v", got)
	}
	// Flat categories remain independently valuable when context is unknown.
	record.Usage.Input = nil
	record.Usage.Output = pricingCount(1)
	got = Price(record, pricingTestCatalog(t, pricingTestRate()))
	if got.Status != "partial" || got.Amount == nil || slices.Contains(got.Issues, "unknown_context") {
		t.Fatalf("flat rate unnecessarily requires context: %+v", got)
	}
}

func TestPriceStandardExplicitIdentityAndReferenceTime(t *testing.T) {
	standard := pricingTestRate()
	standard.Provider, standard.Model = "openai", "gpt-6.1-sol"
	priority := standard
	priority.ID, priority.ServiceTier, priority.Input = "priority", "priority", pricingString("2")
	catalog := pricingTestCatalog(t, standard, priority)
	for _, test := range []struct {
		name, provider, model, tier string
		issues                      []string
		status, amount              string
	}{
		{"observed default", "openai", "gpt-6.1-sol", "default", nil, "priced", "0.000000125"},
		{"intentional priority repricing", "openai", "gpt-6.1-sol", "priority", nil, "priced", "0.000000125"},
		{"intentional missing tier repricing", "openai", "gpt-6.1-sol", "", nil, "priced", "0.000000125"},
		{"Codex API equivalent", "openai-codex", "gpt-6.1-sol", "fast", nil, "priced", "0.000000125"},
		{"other provider not mapped", "other", "gpt-6.1-sol", "default", nil, "unpriced", ""},
		{"missing provider not inferred", "", "gpt-6.1-sol", "default", nil, "unpriced", ""},
		{"missing served model not inferred", "openai", "", "default", nil, "unpriced", ""},
		{"served model remains unconfirmed", "openai-codex", "gpt-6.1-sol", "auto", []string{"served_model_unconfirmed"}, "priced", "0.000000125"},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := pricingTestRecord()
			record.Provider, record.Model, record.ServiceTier, record.Issues = test.provider, test.model, test.tier, test.issues
			record.RequestedModel = "gpt-6.1-sol"
			before, _ := json.Marshal(record)
			got := PriceStandard(record, catalog, record.ObservedAt)
			after, _ := json.Marshal(record)
			if string(before) != string(after) {
				t.Fatal("counterfactual valuation mutated evidence")
			}
			if got.Status != test.status || !slices.Contains(got.Assumptions, "standard_api_equivalent") {
				t.Fatalf("Standard valuation: %+v", got)
			}
			if test.amount == "" {
				if got.Amount != nil {
					t.Fatalf("guessed missing identity: %+v", got)
				}
			} else if got.Amount == nil || got.Amount.Value != test.amount {
				t.Fatalf("Standard amount: %+v", got)
			}
			if slices.Contains(got.Assumptions, "provider_api_equivalent") != (test.provider == "openai-codex") ||
				slices.Contains(got.Assumptions, "service_tier_revalued") != (test.tier != "default") {
				t.Fatalf("incorrect valuation assumptions: %+v", got)
			}
			if len(test.issues) > 0 && !slices.Contains(got.Assumptions, test.issues[0]) {
				t.Fatalf("lost explicit valuation assumption: %+v", got)
			}
			for _, issue := range got.Issues {
				if valuationAssumption(issue) {
					t.Fatalf("valuation assumption leaked into evidence gaps: %+v", got)
				}
			}
			observed := Price(record, catalog)
			if test.provider == "openai-codex" && observed.Status != "unpriced" {
				t.Fatalf("strict pricing guessed provider equivalence: %+v", observed)
			}
			if test.provider == "openai" && test.tier == "priority" &&
				(observed.Amount == nil || observed.Amount.Value != "0.000002") {
				t.Fatalf("strict pricing revalued observed tier: %+v", observed)
			}
		})
	}
	record := pricingTestRecord()
	record.Provider, record.Model, record.ObservedAt = "openai", standard.Model, "2024-01-01T00:00:00Z"
	if got := Price(record, catalog); got.Status != "unpriced" {
		t.Fatalf("historical pricing borrowed future rate: %+v", got)
	}
	if got := PriceStandard(record, catalog, catalog.AsOf); got.Status != "priced" || record.ObservedAt != "2024-01-01T00:00:00Z" {
		t.Fatalf("explicit reference valuation unavailable or mutates capture: %+v", got)
	}
	for _, reference := range []string{"", "not-a-timestamp", "2024-01-01T00:00:00Z"} {
		if got := PriceStandard(record, catalog, reference); got.Status != "unpriced" || got.Amount != nil {
			t.Fatalf("guessed invalid or out-of-schedule reference %q: %+v", reference, got)
		}
	}
}

func TestEmbeddedSolProvenanceAndNoHistoricalInvention(t *testing.T) {
	catalog, err := LoadCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	asOf, err := time.Parse(time.RFC3339Nano, catalog.AsOf)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, rate := range catalog.Rates {
		source, err := url.Parse(rate.Source)
		if err != nil || source.Scheme != "https" || source.Host == "" {
			t.Fatalf("missing usable source provenance: %+v", rate)
		}
		if rate.Model != "gpt-6.1-sol" && rate.Provider != "anthropic" {
			continue
		}
		if rate.Model == "gpt-6.1-sol" {
			count++
		}
		retrieved, err := time.Parse(time.RFC3339Nano, rate.RetrievedAt)
		if err != nil || rate.EffectiveFrom != rate.RetrievedAt || retrieved.After(asOf) {
			t.Fatalf("Sol schedule invents history rather than known-as-of pricing: %+v", rate)
		}
		record := pricingTestRecord()
		record.Provider, record.Model = rate.Provider, rate.Model
		record.ObservedAt = retrieved.Add(-time.Nanosecond).Format(time.RFC3339Nano)
		if got := Price(record, catalog); got.Status != "unpriced" {
			t.Fatalf("unverified historical Sol rate used: %+v", got)
		}
		if got := PriceStandard(record, catalog, catalog.AsOf); got.Status != "priced" {
			t.Fatalf("verified reference pricing not usable for older evidence: %+v", got)
		}
	}
	if count != 2 {
		t.Fatalf("expected short and long sourced schedules, got %d", count)
	}
}

func TestStandardCustomCatalogAuthoritativeAndAsOfDerived(t *testing.T) {
	rate := pricingTestRate()
	rate.Provider, rate.Model, rate.Input = "openai", "gpt-6.1-sol", pricingString("123")
	rate.RetrievedAt = "2025-01-02T03:00:00+03:00"
	older := pricingTestRate()
	older.ID, older.Model, older.RetrievedAt = "older", "another", "2025-01-01T00:00:00Z"
	catalog := pricingTestCatalog(t, rate, older)
	if catalog.AsOf != "2025-01-02T00:00:00Z" {
		t.Fatalf("reference time not normalized latest retrieval: %+v", catalog)
	}
	record := pricingTestRecord()
	record.Provider, record.Model = "openai-codex", rate.Model
	got := PriceStandard(record, catalog, catalog.AsOf)
	if got.Status != "priced" || got.RateID != rate.ID || got.Amount == nil || got.Amount.Value != "0.000123" {
		t.Fatalf("custom API-equivalent catalog overridden: %+v", got)
	}
	empty, err := ParseCatalog([]byte(`{"version":"empty","rates":[]}`))
	if err != nil || empty.AsOf != "" {
		t.Fatalf("empty catalog invented reference time: %+v, %v", empty, err)
	}
	if got := PriceStandard(record, empty, catalog.AsOf); got.Status != "unpriced" || got.Amount != nil {
		t.Fatalf("Standard valuation fell back to embedded catalog: %+v", got)
	}
}

func TestPriceRequestedModelAssumptionDoesNotHideGaps(t *testing.T) {
	catalog := pricingTestCatalog(t, pricingTestRate())
	for _, test := range []struct {
		name   string
		change func(*Record)
		status string
		issue  string
		value  string
	}{
		{"complete usage", func(*Record) {}, "priced", "", "0.000000125"},
		{"unknown usage", func(r *Record) { r.Usage.CacheRead = nil }, "partial", "unknown_cache_read", "0.000000125"},
		{"missing usage", func(r *Record) { r.Usage = nil }, "unpriced", "missing_usage", ""},
		{"unknown cache TTL", func(r *Record) { r.Issues = append(r.Issues, "unsupported_cache_ttl") }, "partial", "unsupported_cache_ttl", "0.000000125"},
		{"uncertain identity", func(r *Record) { r.Identity = "observation" }, "partial", "identity_unconfirmed", "0.000000125"},
		{"unsupported charge", func(r *Record) { r.Issues = append(r.Issues, "unsupported_credits") }, "partial", "unsupported_credits", "0.000000125"},
		{"unconfirmed usage authority", func(r *Record) { r.Issues = append(r.Issues, "usage_authority_unconfirmed") }, "unpriced", "usage_authority_unconfirmed", ""},
		{"invalid usage", func(r *Record) { r.Usage.Input = pricingCount(-1) }, "unpriced", "invalid_usage", ""},
		{"conflict", func(r *Record) { r.State = "conflict" }, "conflict", "conflicting_evidence", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := pricingTestRecord()
			record.RequestedModel = record.Model
			record.Issues = []string{"served_model_unconfirmed", "producer_normalized_usage"}
			test.change(&record)
			before, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			got := Price(record, catalog)
			if got.Status != test.status || !slices.Equal(got.Assumptions, []string{"served_model_unconfirmed"}) {
				t.Fatalf("requested-model valuation lost assumption or changed completeness: %+v", got)
			}
			if slices.Contains(got.Issues, "served_model_unconfirmed") || (test.issue != "" && !slices.Contains(got.Issues, test.issue)) {
				t.Fatalf("assumptions and actual gaps mixed: %+v", got)
			}
			if test.value == "" {
				if got.Amount != nil {
					t.Fatalf("unsafe estimate: %+v", got)
				}
			} else if got.Amount == nil || got.Amount.Value != test.value {
				t.Fatalf("requested-model valuation changed exact money: %+v", got)
			}
			after, err := json.Marshal(record)
			if err != nil || string(after) != string(before) {
				t.Fatalf("source interpretation mutated: %s, %v", after, err)
			}
		})
	}
}

func TestCatalogDocumentRoundTrip(t *testing.T) {
	rate := pricingTestRate()
	rate.RetrievedAt = "2025-01-02T03:00:00+03:00"
	source := "\n " + pricingTestCatalog(t, rate).Document + "\n"
	catalog, err := ParseCatalog([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(source))
	if catalog.Document != source || catalog.Hash != "sha256:"+hex.EncodeToString(digest[:]) || catalog.AsOf != "2025-01-02T00:00:00Z" {
		t.Fatalf("catalog did not preserve exact source and derived identity: %+v", catalog)
	}
	replayed, err := ParseCatalog([]byte(catalog.Document))
	if err != nil {
		t.Fatal(err)
	}
	before, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(replayed)
	if err != nil || string(before) != string(after) || replayed.Document != source {
		t.Fatalf("catalog replay changed rates, hash, or reference time: %s, %v", after, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(before, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["Document"]; exists {
		t.Fatalf("raw catalog source leaked into JSON: %s", before)
	}
	if _, exists := fields["document"]; exists {
		t.Fatalf("raw catalog source leaked into JSON: %s", before)
	}
	record := pricingTestRecord()
	original := PriceStandard(record, catalog, catalog.AsOf)
	restored := PriceStandard(record, replayed, replayed.AsOf)
	if original.Status != "priced" || restored.Status != original.Status || restored.RateID != original.RateID || restored.Amount == nil || original.Amount == nil || *restored.Amount != *original.Amount {
		t.Fatalf("catalog replay changed valuation: before=%+v, after=%+v", original, restored)
	}
}
