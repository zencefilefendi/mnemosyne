package store_test

import (
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Every Anthropic usage surface that changes the bill must either be priced
// or disclosed; none may be silently treated as standard usage.
func TestClaudeUsageRecordsDiscloseUnpricedSurfaces(t *testing.T) {
	ctx, _, s := project(t)
	cases := map[string]struct {
		usage  string
		state  string
		tier   string
		issues []string
	}{
		"msg_split":        {`{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":0,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":2,"ephemeral_1h_input_tokens":3},"service_tier":"standard"}`, "completed", "default", nil},
		"msg_inconsistent": {`{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":0,"cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":4,"ephemeral_1h_input_tokens":3},"service_tier":"standard"}`, "invalid", "default", []string{"inconsistent_cache_write_ttls"}},
		"msg_ttl_unknown":  {`{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":0,"cache_creation_input_tokens":5,"service_tier":"standard"}`, "completed", "default", []string{"unsupported_cache_ttl"}},
		"msg_geo_search":   {`{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"service_tier":"priority","inference_geo":"us","server_tool_use":{"web_search_requests":2}}`, "completed", "priority", []string{"unsupported_inference_geo", "unsupported_server_usage"}},
		"msg_unknown":      {`{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"service_tier":"standard","future_meter":7,"fallback_credit":{"id":"x"}}`, "completed", "default", []string{"unsupported_usage_fields", "unsupported_fallback_credit"}},
		"msg_thinking":     {`{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"service_tier":"standard","output_tokens_details":{"thinking_tokens":3}}`, "invalid", "default", []string{"reasoning_exceeds_output"}},
	}
	for id, c := range cases {
		in := model.Input{SessionID: "exec", Harness: "claude", AdapterVersion: "1", Type: "assistant_usage", SourceSessionID: "conv", SourceEventID: id,
			Payload: []byte(`{"type":"assistant_usage","message_id":"` + id + `","model":"claude-opus-5-5","usage":` + c.usage + `}`)}
		if _, err := s.Record(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	records, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"exec"}})
	if len(records) != len(cases) {
		t.Fatalf("records: %+v", records)
	}
	for _, r := range records {
		c := cases[r.ResponseID]
		if r.Provider != "anthropic" || r.Model != "claude-opus-5-5" || r.Scope != "response" || r.Identity != "stable" || r.State != c.state || r.ServiceTier != c.tier {
			t.Fatalf("%s: %+v", r.ResponseID, r)
		}
		for _, issue := range c.issues {
			if !hasCostIssue(r, issue) {
				t.Fatalf("%s: missing %s in %v", r.ResponseID, issue, r.Issues)
			}
		}
		if r.ResponseID == "msg_split" && (*r.Usage.CacheWrite != 2 || *r.Usage.CacheWrite1h != 3) {
			t.Fatalf("split: %+v", r.Usage)
		}
		if r.ResponseID == "msg_ttl_unknown" && (r.Usage.CacheWrite1h != nil || *r.Usage.CacheWrite != 5) {
			t.Fatalf("unknown TTL must not be guessed: %+v", r.Usage)
		}
	}
	catalog, err := cost.LoadCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range records {
		estimate := cost.Price(r, catalog)
		switch r.ResponseID {
		case "msg_split":
			if estimate.Status != "priced" {
				t.Fatalf("split TTLs should price fully: %+v", estimate)
			}
		case "msg_ttl_unknown", "msg_unknown":
			if estimate.Status != "partial" {
				t.Fatalf("%s should be partial: %+v", r.ResponseID, estimate)
			}
		case "msg_geo_search":
			if estimate.Status != "unpriced" { // No priority-tier rate is published in the catalog.
				t.Fatalf("priority tier priced: %+v", estimate)
			}
		}
	}
}

// Claude Code writes model "<synthetic>" with zero usage for messages it
// makes itself; they are not API responses. Any token keeps the record.
func TestClaudeSyntheticMessagesAreNotResponses(t *testing.T) {
	ctx, _, s := project(t)
	zero := `{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"service_tier":"standard"}`
	for id, c := range map[string][2]string{
		"local":       {"<synthetic>", zero},
		"synth_usage": {"<synthetic>", `{"input_tokens":7,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"service_tier":"standard"}`},
		"real_zero":   {"claude-opus-5-5", zero},
	} {
		in := model.Input{SessionID: "exec", Harness: "claude", AdapterVersion: "1", Type: "assistant_usage", SourceSessionID: "conv", SourceEventID: id,
			Payload: []byte(`{"type":"assistant_usage","message_id":"` + id + `","model":"` + c[0] + `","usage":` + c[1] + `}`)}
		if _, err := s.Record(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	records, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"exec"}})
	got := map[string]bool{}
	for _, r := range records {
		got[r.ResponseID] = true
	}
	if len(records) != 2 || got["local"] || !got["synth_usage"] || !got["real_zero"] {
		t.Fatalf("records: %+v", records)
	}
}
