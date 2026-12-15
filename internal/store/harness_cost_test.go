package store

import (
	"context"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func costOf(t *testing.T, harness, typ, payload string) cost.Record {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Record(ctx, model.Input{SessionID: "x", Harness: harness, AdapterVersion: "1", Type: typ, Payload: []byte(payload)}); err != nil {
		t.Fatal(err)
	}
	snap, err := s.CostSnapshot(ctx, cost.Selection{SessionIDs: []string{"x"}})
	if err != nil || len(snap.Records) != 1 {
		t.Fatalf("%v %+v", err, snap.Records)
	}
	return snap.Records[0]
}

func has(r cost.Record, issue string) bool {
	for _, i := range r.Issues {
		if i == issue {
			return true
		}
	}
	return false
}

func TestOpencodeAndGeminiAccounting(t *testing.T) {
	r := costOf(t, "opencode", "assistant.usage", `{"type":"assistant.usage","messageID":"a1","providerID":"openai","modelID":"gpt-5","cost":0.5,"tokens":{"input":10,"output":4,"reasoning":6,"cache":{"read":2,"write":0}}}`)
	if r.Provider != "openai" || r.Identity != "stable" || *r.Usage.Output != 10 || *r.Usage.Input != 10 || *r.Usage.CacheRead != 2 || r.ReportedCost != `{"total":0.5}` {
		t.Fatalf("opencode: %+v", r)
	}
	r = costOf(t, "opencode", "assistant.usage", `{"type":"assistant.usage","tokens":"bad"}`)
	if !has(r, "missing_usage") || !has(r, "missing_model") || !has(r, "missing_provider") || !has(r, "uncertain_response_identity") {
		t.Fatalf("opencode without metadata: %+v", r)
	}
	r = costOf(t, "gemini", "gemini_usage", `{"type":"gemini_usage","message_id":"m","model":"gemini-2.5-pro","tokens":{"input":10,"output":5,"cached":20,"total":15}}`)
	if r.State != "invalid" || !has(r, "cache_read_exceeds_input") {
		t.Fatalf("gemini cache > prompt: %+v", r)
	}
	r = costOf(t, "gemini", "gemini_usage", `{"type":"gemini_usage","message_id":"m","model":"g","tokens":{"input":10,"output":5,"total":99,"extra":1}}`)
	if r.State != "invalid" || !has(r, "inconsistent_total_tokens") || !has(r, "unsupported_usage_fields") {
		t.Fatalf("gemini total: %+v", r)
	}
	r = costOf(t, "gemini", "gemini_usage", `{"type":"gemini_usage"}`)
	if !has(r, "missing_usage") || !has(r, "missing_model") {
		t.Fatalf("gemini empty: %+v", r)
	}
}
