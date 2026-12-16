package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// costProjection is an allowlist: prompts, request headers, message content and
// terminal output never cross the database boundary. Even malformed metadata is
// represented by its JSON type, not by copying the unexpected value into Go.
func costProjection(scope string) string {
	fields := []string{}
	text := func(name, path string) {
		fields = append(fields, "'"+name+"',CASE WHEN json_type(body,'"+path+"') = 'text' AND length(json_extract(body,'"+path+"')) <= 512 THEN json_extract(body,'"+path+"') ELSE '' END")
	}
	number := func(name, path string) {
		fields = append(fields, "'"+name+"',CASE WHEN json_type(body,'"+path+"') IN ('integer','real') AND length(body -> '"+path+"') <= 128 THEN substr(body -> '"+path+"',1,128) END", "'"+name+"_type',coalesce(json_type(body,'"+path+"'),'missing')")
	}
	text("role", "$.message.role")
	text("provider", "$.message.provider")
	text("requested_model", "$.message.model")
	text("upstream_model", "$.message.upstreamModel")
	text("response_model", "$.message.responseModel")
	text("tier", "$.message.serviceTier")
	text("response_id", "$.message.responseId")
	text("stop", "$.message.stopReason")
	text("request_model", "$.payload.model")
	text("native_model", "$.model")
	text("native_provider", "$.provider")
	text("native_tier", "$.service_tier")
	for _, field := range []string{"input", "cacheRead", "cacheWrite", "output", "reasoningTokens", "reasoning", "totalTokens"} {
		number(field, "$.message.usage."+field)
	}
	for _, field := range []string{"input_tokens", "cached_input_tokens", "output_tokens"} {
		number(field, "$.usage."+field)
	}
	// Claude Code assistant_usage: Anthropic Messages API usage, verbatim.
	text("message_id", "$.message_id")
	text("claude_tier", "$.usage.service_tier")
	text("claude_speed", "$.usage.speed")
	text("claude_geo", "$.usage.inference_geo")
	for _, field := range []string{"cache_read_input_tokens", "cache_creation_input_tokens"} {
		number(field, "$.usage."+field)
	}
	number("ephemeral_5m", "$.usage.cache_creation.ephemeral_5m_input_tokens")
	number("ephemeral_1h", "$.usage.cache_creation.ephemeral_1h_input_tokens")
	number("thinking_tokens", "$.usage.output_tokens_details.thinking_tokens")
	// Gemini CLI gemini_usage: the chat recording's token counts.
	for _, field := range []string{"input", "output", "cached", "thoughts", "tool", "total"} {
		number("gemini_"+field, "$.tokens."+field)
	}
	// opencode assistant.usage: input and output arrive as gemini_input and
	// gemini_output (the same $.tokens paths); the rest is opencode's own.
	// Codex codex_usage: a rollout TokenUsageRecord; input_tokens,
	// cached_input_tokens and output_tokens share the native $.usage paths.
	text("codex_response_id", "$.response_id")
	text("codex_provider", "$.model_provider")
	number("codex_reasoning", "$.usage.reasoning_output_tokens")
	number("codex_cache_write", "$.usage.cache_write_input_tokens")
	number("codex_total", "$.usage.total_tokens")
	fields = append(fields, `'unknown_codex_usage',EXISTS (SELECT 1 FROM json_each(body,'$.usage') WHERE key NOT IN ('input_tokens','cached_input_tokens','cache_write_input_tokens','output_tokens','reasoning_output_tokens','total_tokens'))`)
	number("oc_reasoning", "$.tokens.reasoning")
	number("oc_cache_read", "$.tokens.cache.read")
	number("oc_cache_write", "$.tokens.cache.write")
	number("oc_cost", "$.cost")
	text("oc_provider", "$.providerID")
	text("oc_model", "$.modelID")
	text("oc_message", "$.messageID")
	fields = append(fields,
		`'claude_server_use',EXISTS (SELECT 1 FROM json_each(body,'$.usage.server_tool_use') WHERE NOT (type = 'integer' AND value = 0))`,
		`'claude_fallback_credit',coalesce(json_type(body,'$.usage.fallback_credit'),'null') <> 'null'`,
		`'unknown_claude_usage',EXISTS (SELECT 1 FROM json_each(body,'$.usage') WHERE key NOT IN ('input_tokens','output_tokens','cache_read_input_tokens','cache_creation_input_tokens','cache_creation','output_tokens_details','server_tool_use','service_tier','inference_geo','iterations','speed','fallback_credit'))`)
	for _, field := range []string{"orchestration", "server", "credits", "cttl", "premiumRequests"} {
		present := "json_type(body,'$.message.usage." + field + "') IS NOT NULL"
		if field == "premiumRequests" {
			// OMP initializes this count to zero even for ordinary API calls.
			present += " AND NOT (json_type(body,'$.message.usage.premiumRequests') = 'integer' AND json_extract(body,'$.message.usage.premiumRequests') = 0)"
		}
		fields = append(fields, "'"+field+"',"+present)
	}
	fields = append(fields,
		"'usage_type',coalesce(json_type(body,'$.message.usage'),'missing')",
		"'native_usage_type',coalesce(json_type(body,'$.usage'),'missing')",
		"'tokens_type',coalesce(json_type(body,'$.tokens'),'missing')",
		`'unknown_gemini_usage',EXISTS (SELECT 1 FROM json_each(body,'$.tokens') WHERE key NOT IN ('input','output','cached','thoughts','tool','total'))`,
		`'unknown_usage',EXISTS (SELECT 1 FROM json_each(body,'$.message.usage') WHERE key NOT IN ('input','output','cacheRead','cacheWrite','reasoningTokens','totalTokens','contextTokens','premiumRequests','orchestration','server','credits','cttl','cost')
 AND NOT (harness = 'pi' AND (key = 'reasoning' OR (key IN ('imageOutput','cacheWrite1h') AND type = 'integer' AND value = 0))))`,
		`'unknown_native_usage',EXISTS (SELECT 1 FROM json_each(body,'$.usage') WHERE key NOT IN ('input_tokens','cached_input_tokens','output_tokens'))`,
		"'reported_type',coalesce(json_type(body,'$.message.usage.cost'),'missing')",
		// Retain only numeric costs and Pi's explicit provider-billing flag.
		`'reported_cost',CASE WHEN json_type(body,'$.message.usage.cost') = 'object'
 AND length(body -> '$.message.usage.cost') <= 4096
 AND NOT EXISTS (SELECT 1 FROM json_each(body,'$.message.usage.cost')
 WHERE NOT ((key IN ('input','output','cacheRead','cacheWrite','total') AND type IN ('integer','real'))
 OR (harness = 'pi' AND key = 'totalFromProvider' AND type IN ('true','false'))))
 THEN substr(body -> '$.message.usage.cost',1,4096) ELSE '' END`)
	return `WITH native AS (
 SELECT sequence,id,received_at,session_id,harness,source_session_id,source_timestamp,
 agent_id,parent_agent_id,turn_id,type,
 ` + projectionBodySQL + ` AS body,
 sum(CASE WHEN type = 'turn.started' THEN 1 ELSE 0 END) OVER (
 PARTITION BY session_id,harness,source_session_id,agent_id ORDER BY sequence) AS generation,
 min(sequence) OVER (PARTITION BY session_id,harness) AS first_sequence
 FROM events WHERE sequence <= ?` + scope + `
 ) SELECT sequence,id,received_at,session_id,harness,source_session_id,source_timestamp,
 agent_id,parent_agent_id,turn_id,type,generation,CASE WHEN body IS NULL THEN NULL ELSE (
 -- Stored compactly: members that carry no information are dropped (empty
 -- text, null, boolean false, and "missing" type tags, which readers
 -- restore). Explicit zero counts are text ('0' = 0 is false) and kept.
 SELECT json_group_object(key, value) FROM json_each(json_object(` + strings.Join(fields, ",") + `))
 WHERE NOT (value IS NULL OR value = '' OR value = 0 OR (substr(key, -5) = '_type' AND value = 'missing'))
 ) END AS fields
 FROM native WHERE body IS NULL OR
 (harness = 'omp' AND ((type = 'message_end' AND coalesce(json_extract(body,'$.message.role'),'') NOT IN ('user','toolResult','developer'))
 OR type IN ('before_provider_request','after_provider_response')
 OR (type NOT IN ('message_start','message_update','turn_end','agent_end') AND (json_type(body,'$.usage') IS NOT NULL OR json_type(body,'$.message.usage') IS NOT NULL))
 OR (type IN ('turn_end','agent_end') AND json_type(body,'$.usage') IS NOT NULL)))
 OR (harness = 'codex' AND (type IN ('turn.started','turn.completed','turn.failed','turn.aborted') OR json_type(body,'$.usage') IS NOT NULL))
 OR (harness = 'pi' AND type = 'message_end' AND json_extract(body,'$.message.role') = 'assistant')
 OR (harness = 'claude' AND type = 'assistant_usage')
 OR (harness = 'gemini' AND type = 'gemini_usage')
 OR (harness = 'opencode' AND type = 'assistant.usage')
 OR (harness NOT IN ('omp','codex','pi','claude','gemini','opencode') AND (sequence = first_sequence OR json_type(body,'$.usage') IS NOT NULL OR json_type(body,'$.message.usage') IS NOT NULL))
 ORDER BY sequence`
}

type costObservation struct {
	model.Evidence
	session, harness, source, agent, parent, turn string
	generation                                    int64
	fields                                        flatFields
}

func (o costObservation) text(key string) string {
	v, ok := o.fields.get(key)
	if !ok && strings.HasSuffix(key, "_type") {
		return "missing" // compact storage drops missing type tags
	}
	if v.isString {
		return v.str
	}
	return ""
}

func (o costObservation) present(key string) bool {
	v, _ := o.fields.get(key)
	raw := v.raw
	return raw == "1" || raw == "true"
}

func costIssue(r *cost.Record, issue string) {
	for _, existing := range r.Issues {
		if existing == issue {
			return
		}
	}
	r.Issues = append(r.Issues, issue)
}

func (o costObservation) counter(r *cost.Record, field, category string, required bool) *int64 {
	typ := o.text(field + "_type")
	if typ == "missing" || typ == "null" {
		if required {
			costIssue(r, "missing_"+category)
		}
		return nil
	}
	raw := o.text(field)
	value, err := strconv.ParseInt(raw, 10, 64)
	if (typ != "integer" && typ != "real") || err != nil || value < 0 {
		costIssue(r, "invalid_"+category)
		r.State = "invalid"
		return nil
	}
	return &value
}

// costKey is an injective map key: each part is type-tagged and strings are
// length-prefixed, so ("a","b") and ("ab",""), or 3 and "3", never collide.
// It replaced json.Marshal, a tenth of a project cost report (profiled).
func costKey(parts ...any) string {
	var b strings.Builder
	for _, part := range parts {
		switch v := part.(type) {
		case string:
			b.WriteByte('s')
			b.WriteString(strconv.Itoa(len(v)))
			b.WriteByte(':')
			b.WriteString(v)
		case int64:
			b.WriteByte('i')
			b.WriteString(strconv.FormatInt(v, 10))
			b.WriteByte(';')
		default:
			encoded, _ := json.Marshal(v)
			b.WriteByte('j')
			b.WriteString(strconv.Itoa(len(encoded)))
			b.WriteByte(':')
			b.Write(encoded)
		}
	}
	return b.String()
}

func (o costObservation) record() cost.Record {
	r := cost.Record{ID: o.ID, SessionID: o.session, Harness: o.harness, SourceSessionID: o.source,
		AgentID: o.agent, ParentAgentID: o.parent, ObservedAt: o.ReceivedAt, Scope: "request_observation",
		State: "unresolved", Identity: "observation", Issues: []string{}, Evidence: []model.Evidence{o.Evidence}}
	if (o.harness == "omp" || o.harness == "pi") && o.Type == "message_end" {
		r.Scope, r.State = "response", "completed"
		servedModel, reasoning := "upstream_model", "reasoningTokens"
		if o.harness == "pi" {
			servedModel, reasoning = "response_model", "reasoning"
		}
		r.Provider, r.RequestedModel, r.Model = o.text("provider"), o.text("requested_model"), o.text(servedModel)
		if r.Provider == "cursor" {
			// Cursor's server-side tool loop can aggregate several model calls.
			r.Scope = "turn"
			costIssue(&r, "aggregate_turn_usage_not_requests")
		}
		if r.Model == "" {
			r.Model = r.RequestedModel
			costIssue(&r, "served_model_unconfirmed")
		}
		r.ServiceTier, r.ResponseID = o.text("tier"), o.text("response_id")
		if r.ResponseID != "" && r.Provider != "" {
			r.Identity = "stable"
		} else {
			costIssue(&r, "uncertain_response_identity")
		}
		if r.Provider == "" {
			costIssue(&r, "missing_provider")
		}
		if r.Model == "" {
			costIssue(&r, "missing_model")
		}
		if r.ServiceTier == "" {
			costIssue(&r, "missing_service_tier")
		}
		switch o.text("stop") {
		case "error":
			r.State = "failed"
		case "aborted":
			r.State = "interrupted"
		}
		if o.text("role") != "assistant" {
			r.State = "invalid"
			costIssue(&r, "invalid_assistant_role")
		}
		if o.text("usage_type") != "object" {
			costIssue(&r, "missing_usage")
			if o.text("usage_type") != "missing" && o.text("usage_type") != "null" {
				r.State = "invalid"
				costIssue(&r, "invalid_usage")
			}
			return r
		}
		if o.present("unknown_usage") {
			costIssue(&r, "unsupported_usage_fields")
		}
		costIssue(&r, "producer_normalized_usage")
		r.Usage = &cost.Tokens{Input: o.counter(&r, "input", "input", true), CacheRead: o.counter(&r, "cacheRead", "cache_read", true),
			CacheWrite: o.counter(&r, "cacheWrite", "cache_write", true), Output: o.counter(&r, "output", "output", true),
			Reasoning: o.counter(&r, reasoning, "reasoning", false)}
		if r.Usage.Input != nil && r.Usage.CacheRead != nil && r.Usage.CacheWrite != nil && r.Usage.Output != nil &&
			*r.Usage.Input == 0 && *r.Usage.CacheRead == 0 && *r.Usage.CacheWrite == 0 && *r.Usage.Output == 0 {
			// Streaming reducers initialize these buckets to zero and do not
			// persist whether a provider usage envelope ever replaced them.
			costIssue(&r, "usage_authority_unconfirmed")
		}
		if r.Usage.Reasoning != nil && r.Usage.Output != nil && *r.Usage.Reasoning > *r.Usage.Output {
			r.State = "invalid"
			costIssue(&r, "reasoning_exceeds_output")
		}
		for _, extra := range []struct{ field, issue string }{
			{"orchestration", "unsupported_orchestration"}, {"server", "unsupported_server_usage"},
			{"credits", "unsupported_credits"}, {"cttl", "unsupported_cache_ttl"},
			{"premiumRequests", "unsupported_premium_requests"},
		} {
			if o.present(extra.field) {
				costIssue(&r, extra.issue)
			}
		}
		total := o.counter(&r, "totalTokens", "total_tokens", false)
		if total != nil && !o.present("orchestration") && r.Usage.Input != nil && r.Usage.Output != nil && r.Usage.CacheRead != nil && r.Usage.CacheWrite != nil {
			remaining := *total
			for _, value := range []*int64{r.Usage.Input, r.Usage.Output, r.Usage.CacheRead, r.Usage.CacheWrite} {
				if *value > remaining {
					remaining = -1
					break
				}
				remaining -= *value
			}
			if remaining != 0 {
				r.State = "invalid"
				costIssue(&r, "inconsistent_total_tokens")
			}
		}
		r.ReportedCost = o.text("reported_cost")
		if r.ReportedCost != "" {
			costIssue(&r, "reported_cost_currency_unknown")
		} else if o.text("reported_type") != "missing" {
			costIssue(&r, "invalid_reported_cost")
		}
		return r
	}
	if o.harness == "codex" && o.Type == "codex_usage" {
		return o.codexUsageRecord(r)
	}
	if o.harness == "codex" && (o.Type == "turn.completed" || o.Type == "turn.failed" || o.Type == "turn.aborted") {
		r.Scope, r.State, r.Provider = "turn", "completed", o.text("native_provider")
		r.Model, r.ServiceTier = o.text("native_model"), o.text("native_tier")
		if o.Type == "turn.failed" {
			r.State = "failed"
		}
		if o.Type == "turn.aborted" {
			r.State = "interrupted"
		}
		if o.generation > 0 || o.turn != "" {
			r.Identity = "stable"
		} else {
			costIssue(&r, "uncertain_turn_identity")
		}
		costIssue(&r, "aggregate_turn_usage_not_requests")
		if r.Provider == "" {
			costIssue(&r, "missing_provider")
		}
		if o.present("unknown_native_usage") {
			costIssue(&r, "unsupported_usage_fields")
		}
		if r.Model == "" {
			costIssue(&r, "missing_model")
		}
		if r.ServiceTier == "" {
			costIssue(&r, "missing_service_tier")
		}
		if o.text("native_usage_type") != "object" {
			costIssue(&r, "missing_usage")
			if o.text("native_usage_type") != "missing" && o.text("native_usage_type") != "null" {
				r.State = "invalid"
				costIssue(&r, "invalid_usage")
			}
			return r
		}
		input := o.counter(&r, "input_tokens", "input", true)
		cached := o.counter(&r, "cached_input_tokens", "cache_read", true)
		r.Usage = &cost.Tokens{CacheRead: cached, Output: o.counter(&r, "output_tokens", "output", true)}
		if input != nil && cached != nil {
			if *cached > *input {
				r.State = "invalid"
				costIssue(&r, "cache_read_exceeds_input")
			} else {
				value := *input - *cached
				r.Usage.Input = &value
			}
		}
		// This native schema has no cache-creation category. Unlike a missing
		// counter on an OMP usage object, its absence is defined by the schema.
		zero := int64(0)
		r.Usage.CacheWrite = &zero
		return r
	}
	if o.harness == "claude" && o.Type == "assistant_usage" {
		return o.claudeRecord(r)
	}
	if o.harness == "gemini" && o.Type == "gemini_usage" {
		return o.geminiRecord(r)
	}
	if o.harness == "opencode" && o.Type == "assistant.usage" {
		return o.opencodeRecord(r)
	}
	if o.harness == "omp" && (o.Type == "before_provider_request" || o.Type == "after_provider_response") {
		r.RequestedModel = o.text("request_model")
		costIssue(&r, "unresolved_request_observation")
		costIssue(&r, "shared_request_response_identity_not_captured")
		costIssue(&r, "request_observation_not_usage")
		return r
	}
	costIssue(&r, "unsupported_accounting_surface")
	if o.harness == "codex" {
		costIssue(&r, "codex_hook_usage_unsupported")
	}
	if o.harness != "omp" && o.harness != "codex" && o.harness != "pi" && o.harness != "claude" && o.harness != "gemini" && o.harness != "opencode" {
		costIssue(&r, "unsupported_harness")
	}
	return r
}

// geminiRecord accounts one Gemini response from Gemini CLI's recording,
// in the Gemini API's usageMetadata terms: the prompt count includes cached
// tokens, tool-use prompt tokens are further input, and thinking tokens are
// billed as output beside the candidates. Implicit cache hits have no write
// charge; explicit cache storage is billed by time and is not observed here.
func (o costObservation) geminiRecord(r cost.Record) cost.Record {
	r.Scope, r.State, r.Provider = "response", "completed", "google"
	r.Model, r.ResponseID = o.text("native_model"), o.text("message_id")
	// Valued at the standard paid tier: an API-equivalent figure, even for
	// free-tier or subscription use, as for every harness.
	r.ServiceTier = "default"
	if r.ResponseID != "" {
		r.Identity = "stable"
	} else {
		costIssue(&r, "uncertain_response_identity")
	}
	if r.Model == "" {
		costIssue(&r, "missing_model")
	}
	if o.text("tokens_type") != "object" {
		costIssue(&r, "missing_usage")
		return r
	}
	if o.present("unknown_gemini_usage") {
		costIssue(&r, "unsupported_usage_fields")
	}
	prompt := o.counter(&r, "gemini_input", "input", true)
	cached := o.counter(&r, "gemini_cached", "cache_read", false)
	tool := o.counter(&r, "gemini_tool", "input", false)
	candidates := o.counter(&r, "gemini_output", "output", true)
	thoughts := o.counter(&r, "gemini_thoughts", "reasoning", false)
	total := o.counter(&r, "gemini_total", "total", false)
	value := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	zero := int64(0)
	r.Usage = &cost.Tokens{CacheWrite: &zero}
	if prompt != nil {
		if value(cached) > *prompt {
			r.State = "invalid"
			costIssue(&r, "cache_read_exceeds_input")
		} else {
			input := *prompt - value(cached) + value(tool)
			cacheRead := value(cached)
			r.Usage.Input, r.Usage.CacheRead = &input, &cacheRead
		}
	}
	if candidates != nil {
		output := *candidates + value(thoughts)
		r.Usage.Output = &output
		if thoughts != nil {
			r.Usage.Reasoning = thoughts
		}
	}
	if total != nil && *total > 0 && prompt != nil && candidates != nil &&
		*total != *prompt+*candidates+value(thoughts)+value(tool) {
		r.State = "invalid"
		costIssue(&r, "inconsistent_total_tokens")
	}
	return r
}

// codexUsageRecord accounts one Codex response from its rollout. In Codex's
// TokenUsage (as in the Responses API) input includes cached input and
// output includes reasoning. The rollout does not record the service tier:
// standard valuation prices it at the default tier and says so
// (service_tier_revalued); observed valuation leaves it unpriced.
func (o costObservation) codexUsageRecord(r cost.Record) cost.Record {
	r.Scope, r.State, r.Provider = "response", "completed", o.text("codex_provider")
	r.Model, r.ResponseID = o.text("native_model"), o.text("codex_response_id")
	if r.ResponseID != "" {
		r.Identity = "stable"
	} else {
		costIssue(&r, "uncertain_response_identity")
	}
	if r.Provider == "" {
		costIssue(&r, "missing_provider")
	}
	if r.Model == "" {
		costIssue(&r, "missing_model")
	}
	if o.text("native_usage_type") != "object" {
		costIssue(&r, "missing_usage")
		return r
	}
	if o.present("unknown_codex_usage") {
		costIssue(&r, "unsupported_usage_fields")
	}
	input := o.counter(&r, "input_tokens", "input", true)
	cached := o.counter(&r, "cached_input_tokens", "cache_read", false)
	written := o.counter(&r, "codex_cache_write", "cache_write", false)
	value := func(p *int64) int64 {
		if p == nil {
			return 0
		}
		return *p
	}
	r.Usage = &cost.Tokens{Output: o.counter(&r, "output_tokens", "output", true), Reasoning: o.counter(&r, "codex_reasoning", "reasoning", false)}
	cacheRead, cacheWrite := value(cached), value(written)
	r.Usage.CacheRead, r.Usage.CacheWrite = &cacheRead, &cacheWrite
	if cacheWrite > 0 {
		costIssue(&r, "unsupported_cache_write") // none of the catalog's Codex models charge writes
	}
	if input != nil {
		if cacheRead+cacheWrite > *input {
			r.State = "invalid"
			costIssue(&r, "cache_read_exceeds_input")
		} else {
			uncached := *input - cacheRead - cacheWrite
			r.Usage.Input = &uncached
		}
	}
	if r.Usage.Reasoning != nil && r.Usage.Output != nil && *r.Usage.Reasoning > *r.Usage.Output {
		r.State = "invalid"
		costIssue(&r, "reasoning_exceeds_output")
	}
	return r
}

// opencodeRecord accounts one completed assistant message. opencode 1.19
// stores input without cache reads or writes and output without reasoning
// (Session.getUsage); reasoning is billed as output. Its own cost estimate,
// from models.dev rates, is kept as the reported cost.
func (o costObservation) opencodeRecord(r cost.Record) cost.Record {
	r.Scope, r.State, r.Provider = "response", "completed", o.text("oc_provider")
	r.Model, r.ResponseID = o.text("oc_model"), o.text("oc_message")
	if r.ResponseID != "" {
		r.Identity = "stable"
	} else {
		costIssue(&r, "uncertain_response_identity")
	}
	if r.Model == "" {
		costIssue(&r, "missing_model")
	}
	if r.Provider == "" {
		costIssue(&r, "missing_provider")
	}
	if o.text("tokens_type") != "object" {
		costIssue(&r, "missing_usage")
		return r
	}
	r.Usage = &cost.Tokens{Input: o.counter(&r, "gemini_input", "input", true),
		CacheRead:  o.counter(&r, "oc_cache_read", "cache_read", true),
		CacheWrite: o.counter(&r, "oc_cache_write", "cache_write", true),
		Reasoning:  o.counter(&r, "oc_reasoning", "reasoning", false)}
	if output := o.counter(&r, "gemini_output", "output", true); output != nil {
		billed := *output
		if r.Usage.Reasoning != nil {
			billed += *r.Usage.Reasoning
		}
		r.Usage.Output = &billed
	}
	if reported := o.text("oc_cost"); reported != "" && o.text("oc_cost_type") != "missing" {
		r.ReportedCost = `{"total":` + reported + `}`
	}
	return r
}

// claudeRecord prices one Anthropic response from Claude Code's transcript.
// The message ID is the provider's response identity. Cache writes are split
// by lifetime only when the per-TTL breakdown adds up to the reported total;
// otherwise their lifetime, and so their price, is unknown.
func (o costObservation) claudeRecord(r cost.Record) cost.Record {
	r.Scope, r.State, r.Provider = "response", "completed", "anthropic"
	r.Model, r.ResponseID = o.text("native_model"), o.text("message_id")
	if r.ResponseID != "" {
		r.Identity = "stable"
	} else {
		costIssue(&r, "uncertain_response_identity")
	}
	if r.Model == "" {
		costIssue(&r, "missing_model")
	}
	switch tier := o.text("claude_tier"); tier {
	case "standard":
		r.ServiceTier = "default" // Anthropic's undiscounted, unprioritized tier.
	case "":
		costIssue(&r, "missing_service_tier")
	default:
		r.ServiceTier = tier
	}
	if o.text("native_usage_type") != "object" {
		costIssue(&r, "missing_usage")
		if o.text("native_usage_type") != "missing" && o.text("native_usage_type") != "null" {
			r.State = "invalid"
			costIssue(&r, "invalid_usage")
		}
		return r
	}
	if o.present("unknown_claude_usage") {
		costIssue(&r, "unsupported_usage_fields")
	}
	if speed := o.text("claude_speed"); speed != "" && speed != "standard" {
		costIssue(&r, "unsupported_speed_premium")
	}
	if geo := o.text("claude_geo"); geo != "" && geo != "global" && geo != "not_available" {
		costIssue(&r, "unsupported_inference_geo")
	}
	if o.present("claude_server_use") {
		costIssue(&r, "unsupported_server_usage")
	}
	if o.present("claude_fallback_credit") {
		costIssue(&r, "unsupported_fallback_credit")
	}
	r.Usage = &cost.Tokens{Input: o.counter(&r, "input_tokens", "input", true),
		CacheRead: o.counter(&r, "cache_read_input_tokens", "cache_read", true),
		Output:    o.counter(&r, "output_tokens", "output", true),
		Reasoning: o.counter(&r, "thinking_tokens", "reasoning", false)}
	written := o.counter(&r, "cache_creation_input_tokens", "cache_write", true)
	short := o.counter(&r, "ephemeral_5m", "cache_write", false)
	long := o.counter(&r, "ephemeral_1h", "cache_write", false)
	switch {
	case written == nil:
	case short != nil && long != nil && *short <= *written && *long == *written-*short:
		r.Usage.CacheWrite, r.Usage.CacheWrite1h = short, long
	case short != nil && long != nil:
		r.State = "invalid"
		costIssue(&r, "inconsistent_cache_write_ttls")
	case *written == 0:
		r.Usage.CacheWrite = written
	default:
		r.Usage.CacheWrite = written
		costIssue(&r, "unsupported_cache_ttl")
	}
	if r.Usage.Reasoning != nil && r.Usage.Output != nil && *r.Usage.Reasoning > *r.Usage.Output {
		r.State = "invalid"
		costIssue(&r, "reasoning_exceeds_output")
	}
	return r
}

// mergeCostRecord combines only observations carrying the same proven response
// or turn identity. Missing fields are not zero and are not contradictions.
func mergeCostRecord(dst *cost.Record, src cost.Record) {
	for _, evidence := range src.Evidence {
		// The turn start anchors every completion, but is evidence only once.
		if len(dst.Evidence) > 0 && evidence.ID == dst.Evidence[0].ID {
			continue
		}
		dst.Evidence = append(dst.Evidence, evidence)
	}
	conflict := func(issue string) { costIssue(dst, issue); dst.State = "conflict" }
	dstProvisional := slices.Contains(dst.Issues, "served_model_unconfirmed")
	srcProvisional := slices.Contains(src.Issues, "served_model_unconfirmed")
	servedConfirmed := (!dstProvisional && dst.Model != "") || (!srcProvisional && src.Model != "")
	if dstProvisional && !srcProvisional && src.Model != "" {
		dst.Model = src.Model
	} else if !dstProvisional && srcProvisional && dst.Model != "" {
		src.Model = dst.Model
	}
	for _, pair := range []struct {
		name string
		dst  *string
		src  string
	}{
		{"model", &dst.Model, src.Model}, {"requested_model", &dst.RequestedModel, src.RequestedModel},
		{"service_tier", &dst.ServiceTier, src.ServiceTier},
	} {
		if *pair.dst != "" && pair.src != "" && *pair.dst != pair.src {
			conflict("conflicting_" + pair.name)
		} else if *pair.dst == "" {
			*pair.dst = pair.src
		}
	}
	if dst.ReportedCost == "" {
		dst.ReportedCost = src.ReportedCost
	}
	if dst.Usage == nil {
		dst.Usage = src.Usage
	} else if src.Usage != nil {
		for _, pair := range []struct {
			name string
			dst  **int64
			src  *int64
		}{
			{"input", &dst.Usage.Input, src.Usage.Input}, {"cache_read", &dst.Usage.CacheRead, src.Usage.CacheRead},
			{"cache_write", &dst.Usage.CacheWrite, src.Usage.CacheWrite}, {"output", &dst.Usage.Output, src.Usage.Output},
			{"reasoning", &dst.Usage.Reasoning, src.Usage.Reasoning},
			{"cache_write_1h", &dst.Usage.CacheWrite1h, src.Usage.CacheWrite1h},
		} {
			if *pair.dst != nil && pair.src != nil && **pair.dst != *pair.src {
				conflict("conflicting_" + pair.name)
			} else if *pair.dst == nil {
				*pair.dst = pair.src
			}
		}
	}
	for _, issue := range src.Issues {
		costIssue(dst, issue)
	}
	if src.State == "invalid" && dst.State != "conflict" {
		dst.State = "invalid"
	}
	dst.Issues = slices.DeleteFunc(dst.Issues, func(issue string) bool {
		switch issue {
		case "served_model_unconfirmed":
			return servedConfirmed
		case "missing_usage":
			return dst.Usage != nil
		case "missing_model":
			return dst.Model != ""
		case "missing_service_tier":
			return dst.ServiceTier != ""
		case "missing_input":
			return dst.Usage != nil && dst.Usage.Input != nil
		case "missing_cache_read":
			return dst.Usage != nil && dst.Usage.CacheRead != nil
		case "missing_cache_write":
			return dst.Usage != nil && dst.Usage.CacheWrite != nil
		case "missing_output":
			return dst.Usage != nil && dst.Usage.Output != nil
		}
		return false
	})
}

// Cost object ordering and number spelling are not accounting contradictions.
// Compare overlapping observed fields; absent fields remain unknown. Retain the
// original object rather than manufacturing a merged producer observation.
func mergeReportedCost(left map[string]json.RawMessage, observed string) bool {
	var right map[string]json.RawMessage
	if json.Unmarshal([]byte(observed), &right) != nil {
		return true
	}
	for key, y := range right {
		x, present := left[key]
		if !present {
			left[key] = y
			continue
		}
		if string(x) == string(y) {
			continue
		}
		parse := func(raw json.RawMessage) (*big.Rat, bool) {
			// Bound exponent work, not numeric precision, before SetString.
			if i := strings.IndexAny(string(raw), "eE"); i >= 0 {
				e, err := strconv.ParseInt(string(raw[i+1:]), 10, 32)
				if err != nil || e < -4096 || e > 4096 {
					return nil, false
				}
			}
			return new(big.Rat).SetString(string(raw))
		}
		p, ok := parse(x)
		q, valid := parse(y)
		if !ok || !valid || p.Cmp(q) != 0 {
			return true
		}
	}
	return false
}

// CostSnapshot reads the execution scope, global watermark, and projected
// observations in one SQLite snapshot, without a display/page-size limit.
func (s *Store) CostSnapshot(ctx context.Context, q cost.Selection) (cost.Snapshot, error) {
	if q.ThroughSequence < 0 {
		return cost.Snapshot{}, fmt.Errorf("cost snapshot sequence must not be negative: %w", model.ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return cost.Snapshot{}, fmt.Errorf("begin cost snapshot: %w", err)
	}
	defer tx.Rollback()
	snapshot, err := costSnapshotTx(ctx, tx, q)
	if err != nil {
		return cost.Snapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return cost.Snapshot{}, fmt.Errorf("finish cost snapshot: %w", err)
	}
	return snapshot, nil
}

// costSnapshotTx keeps usage reconciliation inside the caller's read snapshot.
func costSnapshotTx(ctx context.Context, tx *sql.Tx, q cost.Selection) (cost.Snapshot, error) {
	selected := make(map[string]bool, len(q.SessionIDs))
	sessionIDs := make([]string, 0, len(q.SessionIDs))
	for _, id := range q.SessionIDs {
		if strings.TrimSpace(id) == "" {
			return cost.Snapshot{}, fmt.Errorf("empty execution selection: %w", model.ErrInvalid)
		}
		if selected[id] {
			continue
		}
		selected[id] = true
		var exists int
		err := tx.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id = ?", id).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return cost.Snapshot{}, fmt.Errorf("cost execution: %w", model.ErrNotFound)
		}
		if err != nil {
			return cost.Snapshot{}, fmt.Errorf("read cost execution: %w", err)
		}
		sessionIDs = append(sessionIDs, id)
	}
	var through int64
	watermark := "SELECT coalesce(max(sequence),0) FROM events"
	var watermarkArgs []any
	if q.ThroughSequence > 0 {
		watermark += " WHERE sequence <= ?"
		watermarkArgs = append(watermarkArgs, q.ThroughSequence)
	}
	if err := tx.QueryRowContext(ctx, watermark, watermarkArgs...).Scan(&through); err != nil {
		return cost.Snapshot{}, fmt.Errorf("read cost watermark: %w", err)
	}
	scope := ""
	args := []any{through}
	if len(sessionIDs) > 0 {
		scope = " AND c.session_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(sessionIDs)), ",") + ")"
		for _, id := range sessionIDs {
			args = append(args, id)
		}
	} else {
		// Executions with evidence under the watermark, found per session
		// through the (session_id, sequence) index rather than a log scan.
		executions, err := tx.QueryContext(ctx, "SELECT s.id FROM sessions s WHERE EXISTS (SELECT 1 FROM events e WHERE e.session_id = s.id AND e.sequence <= ?) ORDER BY s.id", through)
		if err != nil {
			return cost.Snapshot{}, fmt.Errorf("read cost scope: %w", err)
		}
		for executions.Next() {
			var id string
			if err := executions.Scan(&id); err != nil {
				executions.Close()
				return cost.Snapshot{}, fmt.Errorf("read cost scope: %w", err)
			}
			sessionIDs = append(sessionIDs, id)
		}
		if err := executions.Err(); err != nil {
			executions.Close()
			return cost.Snapshot{}, fmt.Errorf("finish cost scope: %w", err)
		}
		if err := executions.Close(); err != nil {
			return cost.Snapshot{}, fmt.Errorf("close cost scope: %w", err)
		}
	}
	sort.Strings(sessionIDs)
	// Size the result once: growing a slice of large records by doubling
	// was the biggest allocation of a project report (profiled).
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM cost_observations c WHERE c.sequence <= ?"+scope, args...).Scan(&count); err != nil {
		return cost.Snapshot{}, fmt.Errorf("count cost observations: %w", err)
	}
	records := make([]cost.Record, 0, count)
	keys := map[string]string{} // interned cost field names
	var fieldBuf flatFields
	identities := make(map[string]int, count)
	totals := make(map[string]string, count)
	rows, err := tx.QueryContext(ctx, costStoredSQL(scope), args...)
	if err != nil {
		return cost.Snapshot{}, fmt.Errorf("project cost observations: %w", err)
	}
	defer rows.Close()
	reported := map[string]map[string]json.RawMessage{}
	starts := map[string]model.Evidence{}
	for rows.Next() {
		var o costObservation
		var projected sql.NullString
		if err := rows.Scan(&o.Sequence, &o.ID, &o.ReceivedAt, &o.session, &o.harness, &o.source, &o.SourceTimestamp, &o.agent, &o.parent, &o.turn, &o.Type, &o.generation, &projected); err != nil {
			return cost.Snapshot{}, fmt.Errorf("read cost observation: %w", err)
		}
		if !projected.Valid {
			records = append(records, cost.Record{ID: o.ID, SessionID: o.session, Harness: o.harness,
				SourceSessionID: o.source, AgentID: o.agent, ParentAgentID: o.parent, ObservedAt: o.ReceivedAt,
				Scope: "raw_only", State: "invalid", Identity: "observation",
				Issues: []string{"unprojectable_payload"}, Evidence: []model.Evidence{o.Evidence}})
			continue
		}
		// fields are read only in this iteration: reuse their storage.
		if o.fields, err = parseFlatInterned(projected.String, keys, fieldBuf); err != nil {
			return cost.Snapshot{}, fmt.Errorf("decode projected cost metadata: %w", err)
		}
		fieldBuf = o.fields
		if o.Type == "turn.started" {
			starts[costKey(o.session, o.harness, o.source, o.agent, o.generation, "")] = o.Evidence
			continue
		}
		r := o.record()
		if localClaudeMessage(r) {
			continue
		}
		key := costKey(o.session, o.harness, o.source, o.agent, r.Provider, r.ResponseID)
		if r.Scope == "turn" && o.harness == "codex" {
			// A turn.started generation is authoritative even when completions omit
			// turn_id; never match a native turn to provider requests by adjacency.
			turnKey := costKey(o.session, o.harness, o.source, o.agent, o.generation, o.turn)
			if o.generation > 0 {
				turnKey = costKey(o.session, o.harness, o.source, o.agent, o.generation, "")
			}
			key = turnKey
			if start, ok := starts[turnKey]; ok {
				r.ID = start.ID
				r.Evidence = append([]model.Evidence{start}, r.Evidence...)
			}
		}
		if index, ok := identities[key]; ok && r.Identity == "stable" {
			mergeCostRecord(&records[index], r)
			if r.ReportedCost != "" {
				if reported[key] == nil {
					reported[key] = make(map[string]json.RawMessage)
				}
				if mergeReportedCost(reported[key], r.ReportedCost) {
					records[index].State = "conflict"
					costIssue(&records[index], "conflicting_reported_cost")
				}
			}
			if total := o.text("totalTokens"); total != "" && totals[key] != "" && total != totals[key] {
				records[index].State = "conflict"
				costIssue(&records[index], "conflicting_total_tokens")
			} else if total != "" {
				totals[key] = total
			}
			continue
		}
		if r.Identity == "stable" {
			identities[key] = len(records)
			totals[key] = o.text("totalTokens")
			if r.ReportedCost != "" {
				reported[key] = make(map[string]json.RawMessage)
				mergeReportedCost(reported[key], r.ReportedCost)
			}
		}
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return cost.Snapshot{}, fmt.Errorf("finish cost observations: %w", err)
	}
	if err := rows.Close(); err != nil {
		return cost.Snapshot{}, fmt.Errorf("close cost observations: %w", err)
	}
	sort.SliceStable(records, func(i, j int) bool { return records[i].Evidence[0].Sequence < records[j].Evidence[0].Sequence })
	return cost.Snapshot{Records: records, ThroughSequence: through, SessionIDs: sessionIDs}, nil
}

// localClaudeMessage reports a Claude Code transcript entry that no API call
// produced: Claude Code writes model "<synthetic>" with all-zero usage for
// messages it makes itself (interruptions, local errors). Counting them as
// responses would show an unpriced model that does not exist. One that
// carries any token stays a record, so real usage is never dropped.
func localClaudeMessage(r cost.Record) bool {
	if r.Provider != "anthropic" || r.Model != "<synthetic>" || r.Usage == nil {
		return false
	}
	u := r.Usage
	for _, v := range []*int64{u.Input, u.CacheRead, u.CacheWrite, u.CacheWrite1h, u.Output, u.Reasoning} {
		if v != nil && *v != 0 {
			return false
		}
	}
	return u.Input != nil && u.Output != nil
}
