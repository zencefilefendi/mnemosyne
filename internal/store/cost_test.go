package store_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

const costUsage = `{"input":100,"cacheRead":50,"cacheWrite":0,"output":10,"reasoningTokens":3,"totalTokens":160}`

func costMessage(response, usage string) string {
	if usage != "" {
		usage = `,"usage":` + usage
	}
	return `{"type":"message_end","sessionId":"source","agent_id":"main","message":{"role":"assistant","provider":"openai","model":"gpt-4.1-mini","upstreamModel":"gpt-4.1-mini","serviceTier":"default","responseId":"` + response + `","stopReason":"stop","content":[{"type":"text","text":"PRIVATE_TERMINAL_PAYLOAD"}]` + usage + `}}`
}

func costRecords(t *testing.T, ctx context.Context, s *store.Store, q cost.Selection) ([]cost.Record, int64) {
	t.Helper()
	snapshot, err := s.CostSnapshot(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot.Records, snapshot.ThroughSequence
}

func hasCostIssue(r cost.Record, issue string) bool {
	for _, value := range r.Issues {
		if value == issue {
			return true
		}
	}
	return false
}

func TestPiMessageAccountingBoundaries(t *testing.T) {
	ctx, _, s := project(t)
	add := func(raw string) model.Receipt { return actionEvent(t, ctx, s, "pi", "execution", raw) }
	add(`{"type":"message_end","message":{"role":"user","content":"PRIVATE_PROMPT"}}`)
	add(`{"type":"turn_end","message":{"role":"assistant","usage":{"input":900}}}`)
	message := `{"type":"message_end","message":{"role":"assistant","provider":"openai","model":"alias","responseModel":"gpt-4.1-mini","responseId":"r1","stopReason":"stop","usage":{"input":100,"output":10,"reasoning":3,"cacheRead":50,"cacheWrite":0,"totalTokens":160,"cost":{"total":0.001,"totalFromProvider":false}}}}`
	add(message)
	last := add(message)
	add(strings.Replace(message, `"reasoning":3`, `"reasoning":4`, 1))
	add(`{"type":"message_end","message":{"role":"assistant","model":"unknown","stopReason":"error"}}`)
	rows, _ := costRecords(t, ctx, s, cost.Selection{ThroughSequence: last.Sequence})
	if len(rows) != 1 || len(rows[0].Evidence) != 2 || rows[0].Model != "gpt-4.1-mini" || rows[0].RequestedModel != "alias" || rows[0].Usage == nil || rows[0].Usage.Reasoning == nil || *rows[0].Usage.Reasoning != 3 || hasCostIssue(rows[0], "unsupported_usage_fields") || rows[0].ReportedCost == "" {
		t.Fatalf("incorrect Pi response: %+v", rows)
	}
	rows, _ = costRecords(t, ctx, s, cost.Selection{})
	if len(rows) != 2 || rows[0].State != "conflict" || !hasCostIssue(rows[0], "conflicting_reasoning") || rows[1].State != "failed" || !hasCostIssue(rows[1], "missing_usage") {
		t.Fatalf("conflict or failed response lost: %+v", rows)
	}
}

func TestCostOMPReconcilesStableResponsesAndDistinctRetries(t *testing.T) {
	ctx, _, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "execution", costMessage("response-1", costUsage))
	duplicate := actionEvent(t, ctx, s, "omp", "execution", costMessage("response-1", costUsage))
	retry := actionEvent(t, ctx, s, "omp", "execution", strings.Replace(costMessage("response-2", costUsage), `"stopReason":"stop"`, `"stopReason":"error"`, 1))
	interrupted := actionEvent(t, ctx, s, "omp", "execution", strings.Replace(costMessage("response-3", costUsage), `"stopReason":"stop"`, `"stopReason":"aborted"`, 1))
	rows, watermark := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 3 || watermark != interrupted.Sequence {
		t.Fatalf("responses: %+v watermark=%d", rows, watermark)
	}
	if rows[0].ID != first.ID || rows[0].Identity != "stable" || len(rows[0].Evidence) != 2 || rows[0].Evidence[1].ID != duplicate.ID {
		t.Fatalf("duplicate evidence: %+v", rows[0])
	}
	if *rows[0].Usage.Input != 100 || *rows[0].Usage.CacheRead != 50 || *rows[0].Usage.CacheWrite != 0 || *rows[0].Usage.Output != 10 || *rows[0].Usage.Reasoning != 3 {
		t.Fatalf("OMP categories are already disjoint: %+v", rows[0].Usage)
	}
	if rows[1].ID != retry.ID || rows[1].State != "failed" || rows[1].Usage == nil || rows[2].State != "interrupted" || rows[2].Usage == nil {
		t.Fatalf("failed usage lost: %+v", rows)
	}
	encoded, _ := json.Marshal(rows)
	if strings.Contains(string(encoded), "PRIVATE_TERMINAL_PAYLOAD") || strings.Contains(string(encoded), "content") {
		t.Fatalf("terminal payload leaked: %s", encoded)
	}
}

func TestCostConflictingDuplicateCannotBePriced(t *testing.T) {
	for _, test := range []struct{ name, old, new, issue string }{
		{"input", `"input":100`, `"input":101`, "conflicting_input"},
		{"model", `"upstreamModel":"gpt-4.1-mini"`, `"upstreamModel":"different"`, "conflicting_model"},
		{"tier", `"serviceTier":"default"`, `"serviceTier":"priority"`, "conflicting_service_tier"},
		{"cost", `"cost":{"total":0.0000012300}`, `"cost":{"total":0.0000012400}`, "conflicting_reported_cost"},
		{"total", `"totalTokens":160`, `"totalTokens":161`, "conflicting_total_tokens"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, _, s := project(t)
			usage := strings.TrimSuffix(costUsage, "}") + `,"cost":{"total":0.0000012300}}`
			raw := costMessage("same", usage)
			actionEvent(t, ctx, s, "omp", "execution", raw)
			actionEvent(t, ctx, s, "omp", "execution", strings.Replace(raw, test.old, test.new, 1))
			rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
			if len(rows) != 1 || rows[0].State != "conflict" || !hasCostIssue(rows[0], test.issue) || len(rows[0].Evidence) != 2 {
				t.Fatalf("conflict not surfaced: %+v", rows)
			}
			if estimate := cost.Price(rows[0], cost.Catalog{}); estimate.Status != "conflict" || estimate.Amount != nil {
				t.Fatalf("conflict priced: %+v", estimate)
			}
		})
	}
}

func TestCostMissingIdentityNeverTimestampOrHashDeduplicates(t *testing.T) {
	ctx, _, s := project(t)
	raw := strings.Replace(costMessage("", costUsage), `"type":"message_end"`, `"type":"message_end","timestamp":"2026-11-16T01:00:00Z"`, 1)
	first := actionEvent(t, ctx, s, "omp", "execution", raw)
	second := actionEvent(t, ctx, s, "omp", "execution", raw)
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 2 || rows[0].ID != first.ID || rows[1].ID != second.ID || rows[0].Identity != "observation" || !hasCostIssue(rows[0], "uncertain_response_identity") {
		t.Fatalf("uncertain observations collapsed: %+v", rows)
	}
	if rows[0].ObservedAt != rows[0].Evidence[0].ReceivedAt || rows[0].Evidence[0].SourceTimestamp != "2026-11-16T01:00:00Z" {
		t.Fatalf("receipt/source time lost: %+v", rows[0])
	}
}

func TestCostResponseIdentityIsScoped(t *testing.T) {
	ctx, _, s := project(t)
	base := costMessage("reused", costUsage)
	for _, raw := range []string{base, strings.Replace(base, `"sessionId":"source"`, `"sessionId":"other"`, 1), strings.Replace(base, `"agent_id":"main"`, `"agent_id":"child"`, 1), strings.Replace(base, `"provider":"openai"`, `"provider":"other"`, 1)} {
		actionEvent(t, ctx, s, "omp", "execution", raw)
	}
	actionEvent(t, ctx, s, "omp", "other-execution", base)
	rows, _ := costRecords(t, ctx, s, cost.Selection{})
	if len(rows) != 5 {
		t.Fatalf("response identities escaped scope: %+v", rows)
	}
}

func TestCostMissingUsageVersusExplicitZeroAndInvalidSemantics(t *testing.T) {
	for _, test := range []struct {
		name, usage, issue string
		invalid            bool
	}{
		{"missing", "", "missing_usage", false},
		{"null", "null", "missing_usage", false},
		{"zero", `{"input":0,"cacheRead":0,"cacheWrite":0,"output":0}`, "", false},
		{"partial", `{"input":0,"output":0}`, "missing_cache_read", false},
		{"negative", `{"input":-1,"cacheRead":0,"cacheWrite":0,"output":0}`, "invalid_input", true},
		{"string", `{"input":"SECRET","cacheRead":0,"cacheWrite":0,"output":0}`, "invalid_input", true},
		{"overflow", `{"input":9223372036854775808,"cacheRead":0,"cacheWrite":0,"output":0}`, "invalid_input", true},
		{"reasoning", `{"input":0,"cacheRead":0,"cacheWrite":0,"output":2,"reasoningTokens":3}`, "reasoning_exceeds_output", true},
		{"total", `{"input":1,"cacheRead":2,"cacheWrite":3,"output":4,"totalTokens":8}`, "inconsistent_total_tokens", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, _, s := project(t)
			actionEvent(t, ctx, s, "omp", "execution", costMessage("response", test.usage))
			rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
			r := rows[0]
			if test.issue != "" && !hasCostIssue(r, test.issue) {
				t.Fatalf("missing issue %s: %+v", test.issue, r)
			}
			if test.invalid && r.State != "invalid" {
				t.Fatalf("invalid semantics accepted: %+v", r)
			}
			if test.name == "missing" || test.name == "null" {
				if r.Usage != nil {
					t.Fatalf("missing became zero: %+v", r)
				}
			}
			if test.name == "zero" && (r.Usage == nil || r.Usage.Input == nil || *r.Usage.Input != 0 || r.Usage.Reasoning != nil || hasCostIssue(r, "missing_usage")) {
				t.Fatalf("explicit zero lost: %+v", r)
			}
			encoded, _ := json.Marshal(r)
			if strings.Contains(string(encoded), "SECRET") {
				t.Fatal("malformed metadata leaked")
			}
		})
	}
}

func TestCostReportedCostAndUnsupportedCategories(t *testing.T) {
	ctx, _, s := project(t)
	usage := strings.TrimSuffix(costUsage, "}") + `,"cost":{"total":0.0000012300123456789},"orchestration":{"input":9},"server":{"webSearch":1},"credits":{"cost":2},"cttl":{"ephemeral5m":0},"futurePrivateField":{"prompt":"SECRET"}}`
	actionEvent(t, ctx, s, "omp", "execution", costMessage("response", usage))
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	r := rows[0]
	if r.ReportedCost != `{"total":0.0000012300123456789}` {
		t.Fatalf("reported cost lost exact spelling: %s", r.ReportedCost)
	}
	for _, issue := range []string{"reported_cost_currency_unknown", "unsupported_orchestration", "unsupported_server_usage", "unsupported_credits", "unsupported_cache_ttl", "unsupported_usage_fields"} {
		if !hasCostIssue(r, issue) {
			t.Fatalf("missing %s: %+v", issue, r)
		}
	}
	encoded, _ := json.Marshal(r)
	if strings.Contains(string(encoded), "SECRET") || strings.Contains(string(encoded), "futurePrivateField") {
		t.Fatalf("unknown payload leaked: %s", encoded)
	}
}

func TestCostEquivalentReportedCostIsNotAConflict(t *testing.T) {
	ctx, _, s := project(t)
	usage := strings.TrimSuffix(costUsage, "}") + `,"cost":{"input":0.001,"total":0.00200}}`
	first := actionEvent(t, ctx, s, "omp", "execution", costMessage("same", usage))
	actionEvent(t, ctx, s, "omp", "execution", costMessage("same", strings.Replace(usage, `{"input":0.001,"total":0.00200}`, `{"total":2e-3,"input":0.0010}`, 1)))
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 1 || rows[0].State == "conflict" || rows[0].ID != first.ID {
		t.Fatalf("numeric formatting became a billing contradiction: %+v", rows)
	}
}

func TestCostZeroPremiumRequestsDoNotHidePricedUsage(t *testing.T) {
	ctx, _, s := project(t)
	usage := strings.TrimSuffix(costUsage, "}") + `,"premiumRequests":0}`
	actionEvent(t, ctx, s, "omp", "execution", costMessage("zero-premium", usage))
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	catalog, err := cost.LoadCatalog("")
	if err != nil {
		t.Fatal(err)
	}
	if got := cost.Price(rows[0], catalog); got.Status != "priced" {
		t.Fatalf("known-zero premium category made token estimate incomplete: %+v", got)
	}
}

func TestCostOMPEnvelopeAndRequestedVersusServedModel(t *testing.T) {
	ctx, _, s := project(t)
	raw := strings.Replace(costMessage("response", costUsage), `"upstreamModel":"gpt-4.1-mini"`, `"upstreamModel":"concrete-model"`, 1)
	actionEvent(t, ctx, s, "omp", "execution", `{"source_session_id":"outer-source","agent_id":"outer-agent","event":`+raw+`}`)
	actionEvent(t, ctx, s, "omp", "execution", strings.Replace(strings.Replace(raw, `"responseId":"response"`, `"responseId":"fallback"`, 1), `"upstreamModel":"concrete-model",`, "", 1))
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 2 || rows[0].RequestedModel != "gpt-4.1-mini" || rows[0].Model != "concrete-model" || hasCostIssue(rows[0], "served_model_unconfirmed") || !hasCostIssue(rows[1], "served_model_unconfirmed") {
		t.Fatalf("model semantics: %+v", rows)
	}
}

func TestCostLaterEvidenceResolvesUnknownModelAndUsage(t *testing.T) {
	ctx, _, s := project(t)
	unknown := strings.Replace(costMessage("same", ""), `"upstreamModel":"gpt-4.1-mini",`, "", 1)
	known := strings.Replace(costMessage("same", costUsage), `"upstreamModel":"gpt-4.1-mini"`, `"upstreamModel":"concrete-model"`, 1)
	actionEvent(t, ctx, s, "omp", "execution", unknown)
	actionEvent(t, ctx, s, "omp", "execution", known)
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 1 || rows[0].State == "conflict" || rows[0].Model != "concrete-model" || rows[0].Usage == nil || hasCostIssue(rows[0], "missing_usage") || hasCostIssue(rows[0], "served_model_unconfirmed") {
		t.Fatalf("unknown evidence became a contradiction or hid resolved usage: %+v", rows)
	}
}

func TestCostReportedFieldsRemainConflictCheckedAcrossEnrichment(t *testing.T) {
	ctx, _, s := project(t)
	for _, reported := range []string{`{"total":0.1}`, `{"total":0.1,"input":0.01}`, `{"total":0.1,"input":0.02}`} {
		usage := strings.TrimSuffix(costUsage, "}") + `,"cost":` + reported + `}`
		actionEvent(t, ctx, s, "omp", "execution", costMessage("same", usage))
	}
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 1 || rows[0].State != "conflict" || !hasCostIssue(rows[0], "conflicting_reported_cost") {
		t.Fatalf("enriched cost fields escaped contradiction checks: %+v", rows)
	}
}

func TestCostRequestObservationsNeverAssignedByAdjacency(t *testing.T) {
	ctx, _, s := project(t)
	for range 13 {
		actionEvent(t, ctx, s, "omp", "execution", `{"type":"before_provider_request","payload":{"model":"gpt-4.1-mini","input":"PRIVATE_PROMPT","headers":{"authorization":"PRIVATE_CREDENTIAL"}}}`)
	}
	for i := range 9 {
		actionEvent(t, ctx, s, "omp", "execution", costMessage(fmt.Sprintf("response-%d", i), costUsage))
	}
	actionEvent(t, ctx, s, "omp", "execution", `{"type":"after_provider_response","requestId":"response-0","status":200,"headers":{"authorization":"PRIVATE_CREDENTIAL"}}`)
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	requests, responses := 0, 0
	for _, r := range rows {
		if r.Scope == "request_observation" {
			requests++
			if r.Usage != nil || r.ResponseID != "" || len(r.Evidence) != 1 || !hasCostIssue(r, "unresolved_request_observation") {
				t.Fatalf("hook inferred as response: %+v", r)
			}
		} else {
			responses++
			if len(r.Evidence) != 1 {
				t.Fatalf("adjacency attached hook: %+v", r)
			}
		}
	}
	if requests != 14 || responses != 9 {
		t.Fatalf("request count subtraction inferred: requests=%d responses=%d", requests, responses)
	}
	encoded, _ := json.Marshal(rows)
	if strings.Contains(string(encoded), "PRIVATE_") {
		t.Fatal("prompt/header/terminal leaked")
	}
}

func TestCostCodexPerTurnGenerationAndCacheSemantics(t *testing.T) {
	ctx, _, s := project(t)
	start := actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.started","turn_id":"reused"}`)
	completion := `{"type":"turn.completed","usage":{"input_tokens":120,"cached_input_tokens":100,"output_tokens":10},"output":"PRIVATE_TERMINAL_PAYLOAD"}`
	actionEvent(t, ctx, s, "codex", "execution", completion)
	duplicate := actionEvent(t, ctx, s, "codex", "execution", completion)
	actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.started","turn_id":"reused"}`)
	actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.completed","usage":{"input_tokens":90,"cached_input_tokens":50,"output_tokens":5}}`)
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 2 || rows[0].ID != start.ID || len(rows[0].Evidence) != 3 || rows[0].Evidence[2].ID != duplicate.ID {
		t.Fatalf("turn generations/evidence: %+v", rows)
	}
	if rows[0].Scope != "turn" || *rows[0].Usage.Input != 20 || *rows[0].Usage.CacheRead != 100 || *rows[1].Usage.Input != 40 || *rows[1].Usage.Output != 5 {
		t.Fatalf("native usage treated as cumulative or cache added: %+v", rows)
	}
	if rows[0].Model != "" || !hasCostIssue(rows[0], "missing_model") || !hasCostIssue(rows[0], "aggregate_turn_usage_not_requests") {
		t.Fatalf("invented model/request: %+v", rows[0])
	}
	if estimate := cost.Price(rows[0], cost.Catalog{}); estimate.Status != "unpriced" {
		t.Fatalf("missing model priced: %+v", estimate)
	}
}

func TestCostCodexInvalidCacheAndUnsupportedHooks(t *testing.T) {
	ctx, _, s := project(t)
	actionEvent(t, ctx, s, "codex", "execution", `{"type":"turn.completed","usage":{"input_tokens":2,"cached_input_tokens":3,"output_tokens":0}}`)
	actionEvent(t, ctx, s, "codex", "execution", `{"hook_event_name":"Stop","session_id":"source","usage":{"input_tokens":123},"last_assistant_message":"PRIVATE_TERMINAL_PAYLOAD"}`)
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 2 || rows[0].State != "invalid" || rows[0].Identity != "observation" || !hasCostIssue(rows[0], "cache_read_exceeds_input") || rows[1].Usage != nil || !hasCostIssue(rows[1], "codex_hook_usage_unsupported") {
		t.Fatalf("unknown codex surface guessed: %+v", rows)
	}
}

func TestCostSnapshotBoundUsesGlobalWatermarkBeforeReconciliation(t *testing.T) {
	ctx, root, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "execution", costMessage("same", costUsage))
	other := actionEvent(t, ctx, s, "omp", "other", costMessage("other", costUsage))
	late := actionEvent(t, ctx, s, "omp", "execution", strings.Replace(costMessage("same", costUsage), `"input":100`, `"input":999`, 1))
	reader, err := store.Open(ctx, root, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	rows, watermark := costRecords(t, ctx, reader, cost.Selection{SessionIDs: []string{"execution"}, ThroughSequence: other.Sequence})
	if watermark != other.Sequence || len(rows) != 1 || rows[0].ID != first.ID || len(rows[0].Evidence) != 1 || rows[0].State == "conflict" {
		t.Fatalf("later evidence crossed snapshot: %+v watermark=%d", rows, watermark)
	}
	current, currentWatermark := costRecords(t, ctx, reader, cost.Selection{SessionIDs: []string{"execution"}, ThroughSequence: late.Sequence + 100})
	if currentWatermark != late.Sequence || current[0].State != "conflict" {
		t.Fatalf("watermark not actual maximum: %+v watermark=%d", current, currentWatermark)
	}
	if _, err := reader.CostSnapshot(ctx, cost.Selection{SessionIDs: []string{"missing"}}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	if _, err := reader.CostSnapshot(ctx, cost.Selection{ThroughSequence: -1}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("negative sequence: %v", err)
	}
}

func TestCostMoreThanTenThousandEventsAreNotTruncated(t *testing.T) {
	ctx, root, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "execution", costMessage("", costUsage))
	db, err := sql.Open("sqlite", filepath.Join(root, ".mnemo", "events.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Copy only test evidence in one SQL statement, avoiding 10,000 durable
	// commits while exercising the production projection without a page limit.
	_, err = db.ExecContext(ctx, `WITH RECURSIVE n(value) AS (SELECT 1 UNION ALL SELECT value+1 FROM n WHERE value<10001)
 INSERT INTO events(id,received_at,session_id,harness,source_session_id,harness_version,adapter_version,type,source_event_id,source_timestamp,agent_id,parent_agent_id,turn_id,tool_call_id,tool_name,working_directory,payload)
 SELECT 'bulk-'||n.value,e.received_at,e.session_id,e.harness,e.source_session_id,e.harness_version,e.adapter_version,e.type,'',e.source_timestamp,e.agent_id,e.parent_agent_id,e.turn_id,e.tool_call_id,e.tool_name,e.working_directory,e.payload FROM n CROSS JOIN events e WHERE e.id=?`, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Cost rows are derived at ingest; give the bulk copies the row the
	// recorder derives for an identical event (same payload, no turn markers).
	_, err = db.ExecContext(ctx, `INSERT INTO cost_observations (sequence, session_id, generation, fields)
 SELECT e.sequence, c.session_id, c.generation, c.fields FROM events e CROSS JOIN cost_observations c
 WHERE e.id LIKE 'bulk-%' AND c.sequence = ?`, first.Sequence)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE cost_observations SET (event_id, received_at, harness, source_session_id,
 source_timestamp, agent_id, parent_agent_id, turn_id, type) = (SELECT e.id, e.received_at, e.harness, e.source_session_id,
 e.source_timestamp, e.agent_id, e.parent_agent_id, e.turn_id, e.type FROM events e WHERE e.sequence = cost_observations.sequence)
 WHERE event_id = ''`); err != nil {
		t.Fatal(err)
	}
	rows, watermark := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if rows[10001].Evidence[0].ID == "" || rows[10001].Evidence[0].ReceivedAt == "" {
		t.Fatalf("cost row lost its event identity: %+v", rows[10001].Evidence[0])
	}
	if len(rows) != 10002 || watermark != first.Sequence+10001 || rows[10001].Evidence[0].Sequence != watermark {
		t.Fatalf("cost evidence truncated: records=%d watermark=%d", len(rows), watermark)
	}
}

func TestCostZeroFilledOMPUsageDoesNotProveFreeRequest(t *testing.T) {
	for _, stop := range []string{"error", "aborted", "stop"} {
		t.Run(stop, func(t *testing.T) {
			ctx, _, s := project(t)
			raw := strings.Replace(costMessage("response", `{"input":0,"cacheRead":0,"cacheWrite":0,"output":0,"totalTokens":0}`), `"stopReason":"stop"`, `"stopReason":"`+stop+`"`, 1)
			actionEvent(t, ctx, s, "omp", "execution", raw)
			rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
			if rows[0].Usage == nil || rows[0].Usage.Input == nil || !hasCostIssue(rows[0], "usage_authority_unconfirmed") {
				t.Fatalf("zero defaults treated as measured free: %+v", rows)
			}
			if estimate := cost.Price(rows[0], cost.Catalog{}); estimate.Amount != nil || estimate.Status != "unpriced" {
				t.Fatalf("placeholder usage priced: %+v", estimate)
			}
		})
	}
}

func TestCostUnsupportedHarnessDoesNotLookLikeSupportedEmptyUsage(t *testing.T) {
	ctx, _, s := project(t)
	actionEvent(t, ctx, s, "custom", "execution", `{"type":"started","prompt":"PRIVATE_PROMPT"}`)
	actionEvent(t, ctx, s, "custom", "execution", `{"type":"tool_result","output":"PRIVATE_OUTPUT"}`)
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 1 || rows[0].Scope != "request_observation" || rows[0].Usage != nil || !hasCostIssue(rows[0], "unsupported_harness") {
		t.Fatalf("unsupported harness disappeared: %+v", rows)
	}
}

func TestCostOMPServerSideAggregateIsNotAProviderRequest(t *testing.T) {
	ctx, _, s := project(t)
	raw := strings.Replace(costMessage("response", costUsage), `"provider":"openai"`, `"provider":"cursor"`, 1)
	actionEvent(t, ctx, s, "omp", "execution", raw)
	actionEvent(t, ctx, s, "omp", "execution", raw)
	rows, _ := costRecords(t, ctx, s, cost.Selection{SessionIDs: []string{"execution"}})
	if len(rows) != 1 || rows[0].Scope != "turn" || !hasCostIssue(rows[0], "aggregate_turn_usage_not_requests") || len(rows[0].Evidence) != 2 {
		t.Fatalf("aggregate presented as request: %+v", rows)
	}
}

func TestCostSnapshotProjectScopeAndSelectedExecutions(t *testing.T) {
	ctx, _, s := project(t)
	first := actionEvent(t, ctx, s, "omp", "a", costMessage("same", costUsage))
	second := actionEvent(t, ctx, s, "omp", "b", costMessage("same", costUsage))
	actionEvent(t, ctx, s, "omp", "c", costMessage("same", costUsage))
	selected, err := s.CostSnapshot(ctx, cost.Selection{SessionIDs: []string{"b", "a", "a"}, ThroughSequence: second.Sequence})
	if err != nil {
		t.Fatal(err)
	}
	if len(selected.SessionIDs) != 2 || selected.SessionIDs[0] != "a" || selected.SessionIDs[1] != "b" || len(selected.Records) != 2 || selected.ThroughSequence != second.Sequence {
		t.Fatalf("wrong project selection: %+v", selected)
	}
	all, err := s.CostSnapshot(ctx, cost.Selection{ThroughSequence: first.Sequence})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.SessionIDs) != 1 || all.SessionIDs[0] != "a" || len(all.Records) != 1 {
		t.Fatalf("future execution leaked into scope: %+v", all)
	}
	if _, err := s.CostSnapshot(ctx, cost.Selection{SessionIDs: []string{"a", "missing"}}); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("partial missing scope silently narrowed: %v", err)
	}
}
