package cost

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// GPT-4.1 mini's launch announcement explicitly keeps long-context rates flat.
// Sol's pricing/model references specify inclusive 272K short-context pricing
// and whole-request long-context multipliers. They do not establish an effective
// date, so Sol is known only from retrieval onward, never backdated to launch.
// Sol cache writes have distinct 30m/12h prices; usage without TTL is unpriced.
// https://openai.com/index/gpt-4-1/
// https://developers.openai.com/api/docs/models/gpt-4.1-mini
// https://developers.openai.com/api/docs/pricing
// https://developers.openai.com/api/docs/models/gpt-6.1-sol
// https://developers.openai.com/api/reference/resources/responses/methods/create
// Anthropic rates are copied from the pricing page on retrieval and, like Sol,
// are known only from retrieval onward. Long context is flat except Haiku 5.5,
// whose prompts over 100,000 tokens (input + cache reads + cache writes) use
// the higher row. 1-hour cache writes have their own rate.
// https://platform.claude.com/docs/en/about-claude/pricing
// Gemini Developer API standard (paid) text rates, copied on retrieval and
// known from then on; output includes thinking tokens. 3.8/3.6 Flash rates
// change on 2027-01-01 as the page announces. 3.1 Pro's prompt tier counts
// the prompt (input + cache reads; the page does not define it further).
// Gemini 4 caching is implicit only (no write charge observed by Gemini CLI).
// https://aistudio.google.com/docs/pricing (ai.google.dev redirects there)
// OpenAI GPT-5 standard text rates (Codex's default is gpt-5.5), copied on
// retrieval: "Short" up to 272,000 input tokens, "Long" above. Pro models list
// no cached-input price, so cached usage of them stays unpriced. Models the
// page does not list (e.g. a gpt-5.5-codex) are not added.
// https://developers.openai.com/api/docs/pricing
const embeddedCatalog = `{
  "version": "standard-known-2026-12-16",
  "rates": [
    {
      "id": "openai-gpt-4.1-mini-default-2025-04-14",
      "provider": "openai",
      "model": "gpt-4.1-mini",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2025-04-14T00:00:00Z",
      "source": "https://openai.com/index/gpt-4-1/",
      "retrieved_at": "2026-11-16T22:22:08Z",
      "input_per_million": "0.40",
      "cache_read_per_million": "0.10",
      "cache_write_per_million": null,
      "output_per_million": "1.60"
    },
    {
      "id": "openai-gpt-4.1-mini-snapshot-default-2025-04-14",
      "provider": "openai",
      "model": "gpt-4.1-mini-2025-04-14",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2025-04-14T00:00:00Z",
      "source": "https://openai.com/index/gpt-4-1/",
      "retrieved_at": "2026-11-16T22:22:08Z",
      "input_per_million": "0.40",
      "cache_read_per_million": "0.10",
      "cache_write_per_million": null,
      "output_per_million": "1.60"
    },
    {
      "id": "openai-gpt-6.1-sol-default-short-known-2026-11-17",
      "provider": "openai",
      "model": "gpt-6.1-sol",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-11-17T02:08:38Z",
      "context_max_tokens": 272000,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-11-17T02:08:38Z",
      "input_per_million": "2",
      "cache_read_per_million": "0.10",
      "cache_write_per_million": null,
      "output_per_million": "10"
    },
    {
      "id": "openai-gpt-6.1-sol-default-long-known-2026-11-17",
      "provider": "openai",
      "model": "gpt-6.1-sol",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-11-17T02:08:38Z",
      "context_min_tokens": 272001,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-11-17T02:08:38Z",
      "input_per_million": "4",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": null,
      "output_per_million": "15"
    },
    {
      "id": "anthropic-claude-fable-5-2-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-fable-5-2",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "8",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": "10",
      "cache_write_1h_per_million": "16",
      "output_per_million": "40"
    },
    {
      "id": "anthropic-claude-mythos-5-2-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-mythos-5-2",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "8",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": "10",
      "cache_write_1h_per_million": "16",
      "output_per_million": "40"
    },
    {
      "id": "anthropic-claude-fable-5-1-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-fable-5-1",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "10",
      "cache_read_per_million": "0.25",
      "cache_write_per_million": "12.50",
      "cache_write_1h_per_million": "20",
      "output_per_million": "50"
    },
    {
      "id": "anthropic-claude-mythos-5-1-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-mythos-5-1",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "10",
      "cache_read_per_million": "0.25",
      "cache_write_per_million": "12.50",
      "cache_write_1h_per_million": "20",
      "output_per_million": "50"
    },
    {
      "id": "anthropic-claude-fable-5-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-fable-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "10",
      "cache_read_per_million": "1",
      "cache_write_per_million": "12.50",
      "cache_write_1h_per_million": "20",
      "output_per_million": "50"
    },
    {
      "id": "anthropic-claude-mythos-5-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-mythos-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "10",
      "cache_read_per_million": "1",
      "cache_write_per_million": "12.50",
      "cache_write_1h_per_million": "20",
      "output_per_million": "50"
    },
    {
      "id": "anthropic-claude-opus-5-5-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-opus-5-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "4",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": "5",
      "cache_write_1h_per_million": "8",
      "output_per_million": "20"
    },
    {
      "id": "anthropic-claude-opus-5-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-opus-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "5",
      "cache_read_per_million": "0.50",
      "cache_write_per_million": "6.25",
      "cache_write_1h_per_million": "10",
      "output_per_million": "25"
    },
    {
      "id": "anthropic-claude-opus-4-8-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-opus-4-8",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "5",
      "cache_read_per_million": "0.50",
      "cache_write_per_million": "6.25",
      "cache_write_1h_per_million": "10",
      "output_per_million": "25"
    },
    {
      "id": "anthropic-claude-opus-4-7-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-opus-4-7",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "5",
      "cache_read_per_million": "0.50",
      "cache_write_per_million": "6.25",
      "cache_write_1h_per_million": "10",
      "output_per_million": "25"
    },
    {
      "id": "anthropic-claude-opus-4-6-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-opus-4-6",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "5",
      "cache_read_per_million": "0.50",
      "cache_write_per_million": "6.25",
      "cache_write_1h_per_million": "10",
      "output_per_million": "25"
    },
    {
      "id": "anthropic-claude-sonnet-5-5-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-sonnet-5-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "2",
      "cache_read_per_million": "0.10",
      "cache_write_per_million": "2.50",
      "cache_write_1h_per_million": "4",
      "output_per_million": "10"
    },
    {
      "id": "anthropic-claude-sonnet-5-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-sonnet-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "2",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": "2.50",
      "cache_write_1h_per_million": "4",
      "output_per_million": "10"
    },
    {
      "id": "anthropic-claude-sonnet-4-6-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-sonnet-4-6",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "3",
      "cache_read_per_million": "0.30",
      "cache_write_per_million": "3.75",
      "cache_write_1h_per_million": "6",
      "output_per_million": "15"
    },
    {
      "id": "anthropic-claude-haiku-4-5-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-haiku-4-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "1",
      "cache_read_per_million": "0.10",
      "cache_write_per_million": "1.25",
      "cache_write_1h_per_million": "2",
      "output_per_million": "5"
    },
    {
      "id": "anthropic-claude-haiku-4-5-20251001-default-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-haiku-4-5-20251001",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "1",
      "cache_read_per_million": "0.10",
      "cache_write_per_million": "1.25",
      "cache_write_1h_per_million": "2",
      "output_per_million": "5"
    },
    {
      "id": "anthropic-claude-haiku-5-5-default-short-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-haiku-5-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "context_max_tokens": 100000,
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "0.10",
      "cache_read_per_million": "0.01",
      "cache_write_per_million": "0.125",
      "cache_write_1h_per_million": "0.20",
      "output_per_million": "0.50"
    },
    {
      "id": "anthropic-claude-haiku-5-5-default-long-known-2026-12-15",
      "provider": "anthropic",
      "model": "claude-haiku-5-5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T14:06:20Z",
      "context_min_tokens": 100001,
      "source": "https://platform.claude.com/docs/en/about-claude/pricing",
      "retrieved_at": "2026-12-15T14:06:20Z",
      "input_per_million": "0.50",
      "cache_read_per_million": "0.05",
      "cache_write_per_million": "0.625",
      "cache_write_1h_per_million": "1",
      "output_per_million": "2.50"
    },
    {
      "id": "google-gemini-4-carbon-default-known-2026-12-15",
      "provider": "google",
      "model": "gemini-4-carbon",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "4.00",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": null,
      "output_per_million": "20.00"
    },
    {
      "id": "google-gemini-4-neon-default-known-2026-12-15",
      "provider": "google",
      "model": "gemini-4-neon",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "3.00",
      "cache_read_per_million": "0.15",
      "cache_write_per_million": null,
      "output_per_million": "15.00"
    },
    {
      "id": "google-gemini-4-hydrogen-default-known-2026-12-15",
      "provider": "google",
      "model": "gemini-4-hydrogen",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "1.50",
      "cache_read_per_million": "0.075",
      "cache_write_per_million": null,
      "output_per_million": "7.50"
    },
    {
      "id": "google-gemini-3.8-flash-default-until-2027-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.8-flash",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "effective_until": "2027-01-01T00:00:00Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "0.75",
      "cache_read_per_million": "0.075",
      "cache_write_per_million": null,
      "output_per_million": "3.75"
    },
    {
      "id": "google-gemini-3.8-flash-default-from-2027-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.8-flash",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2027-01-01T00:00:00Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "1.50",
      "cache_read_per_million": "0.15",
      "cache_write_per_million": null,
      "output_per_million": "7.50"
    },
    {
      "id": "google-gemini-3.6-flash-default-until-2027-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.6-flash",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "effective_until": "2027-01-01T00:00:00Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "0.75",
      "cache_read_per_million": "0.075",
      "cache_write_per_million": null,
      "output_per_million": "3.75"
    },
    {
      "id": "google-gemini-3.6-flash-default-from-2027-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.6-flash",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2027-01-01T00:00:00Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "1.50",
      "cache_read_per_million": "0.15",
      "cache_write_per_million": null,
      "output_per_million": "7.50"
    },
    {
      "id": "google-gemini-3.5-flash-lite-default-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.5-flash-lite",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "0.30",
      "cache_read_per_million": "0.03",
      "cache_write_per_million": null,
      "output_per_million": "2.50"
    },
    {
      "id": "google-gemini-3.1-flash-lite-default-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.1-flash-lite",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "0.25",
      "cache_read_per_million": "0.025",
      "cache_write_per_million": null,
      "output_per_million": "1.50"
    },
    {
      "id": "google-gemini-3.1-pro-preview-default-short-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.1-pro-preview",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "context_max_tokens": 200000,
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "2.00",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": null,
      "output_per_million": "12.00"
    },
    {
      "id": "google-gemini-3.1-pro-preview-default-long-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.1-pro-preview",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "context_min_tokens": 200001,
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "4.00",
      "cache_read_per_million": "0.40",
      "cache_write_per_million": null,
      "output_per_million": "18.00"
    },
    {
      "id": "google-gemini-3.1-pro-preview-customtools-default-short-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.1-pro-preview-customtools",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "context_max_tokens": 200000,
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "2.00",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": null,
      "output_per_million": "12.00"
    },
    {
      "id": "google-gemini-3.1-pro-preview-customtools-default-long-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3.1-pro-preview-customtools",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "context_min_tokens": 200001,
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "4.00",
      "cache_read_per_million": "0.40",
      "cache_write_per_million": null,
      "output_per_million": "18.00"
    },
    {
      "id": "google-gemini-3-flash-preview-default-known-2026-12-15",
      "provider": "google",
      "model": "gemini-3-flash-preview",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "0.50",
      "cache_read_per_million": "0.05",
      "cache_write_per_million": null,
      "output_per_million": "3.00"
    },
    {
      "id": "google-gemini-2.5-flash-lite-default-known-2026-12-15",
      "provider": "google",
      "model": "gemini-2.5-flash-lite",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-15T23:18:49Z",
      "source": "https://aistudio.google.com/docs/pricing",
      "retrieved_at": "2026-12-15T23:18:49Z",
      "input_per_million": "0.10",
      "cache_read_per_million": "0.01",
      "cache_write_per_million": null,
      "output_per_million": "0.40"
    },
    {
      "id": "openai-gpt-5.5-default-short-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_max_tokens": 272000,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "5.00",
      "cache_read_per_million": "0.50",
      "cache_write_per_million": null,
      "output_per_million": "30.00"
    },
    {
      "id": "openai-gpt-5.5-default-long-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.5",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_min_tokens": 272001,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "10.00",
      "cache_read_per_million": "1.00",
      "cache_write_per_million": null,
      "output_per_million": "45.00"
    },
    {
      "id": "openai-gpt-5.5-pro-default-short-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.5-pro",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_max_tokens": 272000,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "30.00",
      "cache_read_per_million": null,
      "cache_write_per_million": null,
      "output_per_million": "180.00"
    },
    {
      "id": "openai-gpt-5.5-pro-default-long-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.5-pro",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_min_tokens": 272001,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "60.00",
      "cache_read_per_million": null,
      "cache_write_per_million": null,
      "output_per_million": "270.00"
    },
    {
      "id": "openai-gpt-5.4-default-short-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.4",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_max_tokens": 272000,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "2.50",
      "cache_read_per_million": "0.25",
      "cache_write_per_million": null,
      "output_per_million": "15.00"
    },
    {
      "id": "openai-gpt-5.4-default-long-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.4",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_min_tokens": 272001,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "5.00",
      "cache_read_per_million": "0.50",
      "cache_write_per_million": null,
      "output_per_million": "22.50"
    },
    {
      "id": "openai-gpt-5.4-pro-default-short-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.4-pro",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_max_tokens": 272000,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "30.00",
      "cache_read_per_million": null,
      "cache_write_per_million": null,
      "output_per_million": "180.00"
    },
    {
      "id": "openai-gpt-5.4-pro-default-long-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.4-pro",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_min_tokens": 272001,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "60.00",
      "cache_read_per_million": null,
      "cache_write_per_million": null,
      "output_per_million": "270.00"
    },
    {
      "id": "openai-gpt-5.4-mini-default-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.4-mini",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "0.75",
      "cache_read_per_million": "0.075",
      "cache_write_per_million": null,
      "output_per_million": "4.50"
    },
    {
      "id": "openai-gpt-5.4-nano-default-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.4-nano",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "0.20",
      "cache_read_per_million": "0.02",
      "cache_write_per_million": null,
      "output_per_million": "1.25"
    },
    {
      "id": "openai-gpt-5.2-default-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.2",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "1.75",
      "cache_read_per_million": "0.175",
      "cache_write_per_million": null,
      "output_per_million": "14.00"
    },
    {
      "id": "openai-gpt-5.2-pro-default-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.2-pro",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "21.00",
      "cache_read_per_million": null,
      "cache_write_per_million": null,
      "output_per_million": "168.00"
    },
    {
      "id": "openai-gpt-5.1-default-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.1",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "1.25",
      "cache_read_per_million": "0.125",
      "cache_write_per_million": null,
      "output_per_million": "10.00"
    },
    {
      "id": "openai-gpt-5.6-sol-default-short-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.6-sol",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_max_tokens": 272000,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "5.00",
      "cache_read_per_million": "0.50",
      "cache_write_per_million": null,
      "output_per_million": "30.00"
    },
    {
      "id": "openai-gpt-5.6-sol-default-long-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.6-sol",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_min_tokens": 272001,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "10.00",
      "cache_read_per_million": "1.00",
      "cache_write_per_million": null,
      "output_per_million": "45.00"
    },
    {
      "id": "openai-gpt-5.6-terra-default-short-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.6-terra",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_max_tokens": 272000,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "2.00",
      "cache_read_per_million": "0.20",
      "cache_write_per_million": null,
      "output_per_million": "12.00"
    },
    {
      "id": "openai-gpt-5.6-terra-default-long-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.6-terra",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_min_tokens": 272001,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "4.00",
      "cache_read_per_million": "0.40",
      "cache_write_per_million": null,
      "output_per_million": "18.00"
    },
    {
      "id": "openai-gpt-5.6-luna-default-short-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.6-luna",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_max_tokens": 272000,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "0.20",
      "cache_read_per_million": "0.02",
      "cache_write_per_million": null,
      "output_per_million": "1.20"
    },
    {
      "id": "openai-gpt-5.6-luna-default-long-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.6-luna",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "context_min_tokens": 272001,
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "0.40",
      "cache_read_per_million": "0.04",
      "cache_write_per_million": null,
      "output_per_million": "1.80"
    },
    {
      "id": "openai-gpt-5.3-codex-default-known-2026-12-16",
      "provider": "openai",
      "model": "gpt-5.3-codex",
      "service_tier": "default",
      "currency": "USD",
      "effective_from": "2026-12-16T01:26:49Z",
      "source": "https://developers.openai.com/api/docs/pricing",
      "retrieved_at": "2026-12-16T01:26:49Z",
      "input_per_million": "1.75",
      "cache_read_per_million": "0.175",
      "cache_write_per_million": null,
      "output_per_million": "14.00"
    }
  ]
}`

// LoadCatalog loads an authoritative replacement, never a merge or fallback.
// The file contains version and rates; hash is derived from the exact file bytes.
// All timestamps are RFC3339; schedules are half-open [effective_from, until).
// Context bounds are inclusive over all three non-overlapping input categories;
// absent bounds describe a flat rate. Schedules cannot overlap in both date and
// context for the same exact billing identity.
func LoadCatalog(path string) (Catalog, error) {
	data := []byte(embeddedCatalog)
	if path != "" {
		var err error
		data, err = os.ReadFile(path)
		if err != nil {
			return Catalog{}, fmt.Errorf("%w: read pricing catalog: %w", model.ErrInvalid, err)
		}
	}
	return ParseCatalog(data)
}

// ParseCatalog validates a complete catalog and preserves its exact source bytes.
// Hash and AsOf are derived from the document, never accepted as input.
func ParseCatalog(data []byte) (Catalog, error) {
	if err := uniqueJSONFields(json.NewDecoder(bytes.NewReader(data))); err != nil {
		return Catalog{}, fmt.Errorf("%w: pricing catalog JSON: %v", model.ErrInvalid, err)
	}
	var document struct {
		Version string `json:"version"`
		Rates   []Rate `json:"rates"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		return Catalog{}, fmt.Errorf("%w: pricing catalog JSON: %v", model.ErrInvalid, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return Catalog{}, fmt.Errorf("%w: pricing catalog must contain one object", model.ErrInvalid)
	}
	if !exactName(document.Version) || document.Rates == nil {
		return Catalog{}, fmt.Errorf("%w: pricing catalog requires version and rates array", model.ErrInvalid)
	}
	catalog := Catalog{Version: document.Version, Rates: document.Rates}
	if err := validateCatalog(catalog); err != nil {
		return Catalog{}, fmt.Errorf("%w: pricing catalog: %v", model.ErrInvalid, err)
	}
	var latest time.Time
	for index, rate := range catalog.Rates {
		retrieved, _ := time.Parse(time.RFC3339Nano, rate.RetrievedAt)
		if index == 0 || retrieved.After(latest) {
			latest = retrieved
		}
	}
	if len(catalog.Rates) > 0 {
		catalog.AsOf = latest.UTC().Format(time.RFC3339Nano)
	}
	digest := sha256.Sum256(data)
	catalog.Hash = "sha256:" + hex.EncodeToString(digest[:])
	catalog.Document = string(data)
	return catalog, nil
}

// encoding/json otherwise accepts duplicate object keys by overwriting them.
func uniqueJSONFields(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]bool)
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] || name != strings.ToLower(name) {
				return fmt.Errorf("duplicate or invalid object field")
			}
			seen[name] = true
			if err := uniqueJSONFields(decoder); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := uniqueJSONFields(decoder); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter")
	}
	_, err = decoder.Token()
	return err
}

func exactName(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && value != "*"
}

func validateCatalog(catalog Catalog) error {
	ids := make(map[string]bool, len(catalog.Rates))
	type rectangle struct {
		from, until time.Time
		min         int64
		max         *int64
	}
	type identity struct{ provider, model, tier string }
	schedules := make(map[identity][]rectangle)
	for index := range catalog.Rates {
		rate := &catalog.Rates[index]
		if !exactName(rate.ID) || ids[rate.ID] {
			return fmt.Errorf("rate %d requires a unique nonempty id", index)
		}
		ids[rate.ID] = true
		if !exactName(rate.Provider) || !exactName(rate.Model) || !exactName(rate.ServiceTier) {
			return fmt.Errorf("rate %d requires exact provider, model, and service_tier", index)
		}
		if len(rate.Currency) != 3 || strings.IndexFunc(rate.Currency, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
			return fmt.Errorf("rate %d requires a three-letter uppercase currency", index)
		}
		source, err := url.Parse(rate.Source)
		if err != nil || source.Host == "" || (source.Scheme != "https" && source.Scheme != "http") || source.User != nil {
			return fmt.Errorf("rate %d requires an HTTP(S) source URL without credentials", index)
		}
		if _, err := time.Parse(time.RFC3339Nano, rate.RetrievedAt); err != nil {
			return fmt.Errorf("rate %d requires RFC3339 retrieved_at", index)
		}
		from, err := time.Parse(time.RFC3339Nano, rate.EffectiveFrom)
		if err != nil {
			return fmt.Errorf("rate %d requires RFC3339 effective_from", index)
		}
		var until time.Time
		if rate.EffectiveUntil != "" {
			until, err = time.Parse(time.RFC3339Nano, rate.EffectiveUntil)
			if err != nil || !until.After(from) {
				return fmt.Errorf("rate %d requires effective_until after effective_from", index)
			}
		}
		if rate.ContextMin < 0 || (rate.ContextMax != nil && (*rate.ContextMax < 0 || *rate.ContextMax < rate.ContextMin)) {
			return fmt.Errorf("rate %d requires nonnegative inclusive context bounds with min <= max", index)
		}
		for _, value := range []*string{rate.Input, rate.CacheRead, rate.CacheWrite, rate.CacheWrite1h, rate.Output} {
			if value != nil {
				if _, ok := decimal(*value); !ok {
					return fmt.Errorf("rate %d has invalid nonnegative decimal price", index)
				}
			}
		}
		key := identity{rate.Provider, rate.Model, rate.ServiceTier}
		current := rectangle{from, until, rate.ContextMin, rate.ContextMax}
		for _, previous := range schedules[key] {
			datesOverlap := (previous.until.IsZero() || current.from.Before(previous.until)) &&
				(current.until.IsZero() || previous.from.Before(current.until))
			contextsOverlap := (previous.max == nil || current.min <= *previous.max) &&
				(current.max == nil || previous.min <= *current.max)
			if datesOverlap && contextsOverlap {
				return fmt.Errorf("overlapping date/context schedules for the same provider, model, and service_tier")
			}
		}
		schedules[key] = append(schedules[key], current)
	}
	return nil
}

// valuationAssumption distinguishes explicit valuation choices from evidence or
// charge gaps. The original source interpretation remains on Record.Issues.
func valuationAssumption(issue string) bool {
	switch issue {
	case "served_model_unconfirmed", "standard_api_equivalent", "provider_api_equivalent", "service_tier_revalued":
		return true
	default:
		return false
	}
}

// PriceStandard intentionally values observed usage as published Standard API
// usage, not an actual bill. Only the Codex provider identity is mapped to its
// published-model API equivalent. Evidence, including an unconfirmed served
// model, is left unchanged; missing provider/model are never inferred. pricingAt
// explicitly selects the reference schedule rather than the capture's date.
func PriceStandard(record Record, catalog Catalog, pricingAt string) Estimate {
	if record.Scope == "request_observation" || record.Scope == "raw_only" {
		return Price(record, catalog)
	}
	pricingRecord := record
	pricingRecord.ObservedAt = pricingAt
	pricingRecord.ServiceTier = "default"
	if record.Provider == "openai-codex" {
		pricingRecord.Provider = "openai"
	}
	estimate := Price(pricingRecord, catalog)
	estimate.Assumptions = append(estimate.Assumptions, "standard_api_equivalent")
	if pricingRecord.Provider != record.Provider {
		estimate.Assumptions = append(estimate.Assumptions, "provider_api_equivalent")
	}
	if record.ServiceTier != pricingRecord.ServiceTier {
		estimate.Assumptions = append(estimate.Assumptions, "service_tier_revalued")
	}
	return estimate
}

// Price values the four non-overlapping categories; reasoning is already part
// of output. ReportedCost is never interpreted as a price or currency.
func Price(record Record, catalog Catalog) Estimate {
	estimate := Estimate{Status: "unpriced", Issues: []string{}, Assumptions: []string{}}
	if record.Scope == "response" || record.Scope == "turn" {
		for _, issue := range record.Issues {
			if valuationAssumption(issue) {
				estimate.Assumptions = append(estimate.Assumptions, issue)
			}
		}
	}
	if record.State == "conflict" {
		estimate.Status = "conflict"
		estimate.Issues = append(estimate.Issues, "conflicting_evidence")
		return estimate
	}
	if record.State == "invalid" || record.Scope == "request_observation" || (record.Scope != "response" && record.Scope != "turn") {
		estimate.Issues = append(estimate.Issues, "unsupported_record_semantics")
		return estimate
	}
	for _, issue := range record.Issues {
		if issue == "usage_authority_unconfirmed" {
			estimate.Issues = append(estimate.Issues, issue)
			return estimate
		}
	}
	if record.Usage == nil {
		estimate.Issues = append(estimate.Issues, "missing_usage")
		return estimate
	}
	usage := record.Usage
	for _, count := range []*int64{usage.Input, usage.CacheRead, usage.CacheWrite, usage.CacheWrite1h, usage.Output, usage.Reasoning} {
		if count != nil && *count < 0 {
			estimate.Issues = append(estimate.Issues, "invalid_usage")
			return estimate
		}
	}
	if usage.Reasoning != nil && usage.Output != nil && *usage.Reasoning > *usage.Output {
		estimate.Issues = append(estimate.Issues, "invalid_usage")
		return estimate
	}
	if record.Provider == "" || record.Model == "" || record.ServiceTier == "" {
		estimate.Issues = append(estimate.Issues, "missing_pricing_identity")
		return estimate
	}
	observed, err := time.Parse(time.RFC3339Nano, record.ObservedAt)
	if err != nil {
		estimate.Issues = append(estimate.Issues, "invalid_observed_at")
		return estimate
	}
	// A tier applies to the entire request, including output. Never choose a
	// short tier from only the known portion of input, or wrap an integer sum.
	var context int64
	contextKnown, contextOverflow := true, false
	contextParts := []*int64{usage.Input, usage.CacheRead, usage.CacheWrite}
	if usage.CacheWrite1h != nil {
		contextParts = append(contextParts, usage.CacheWrite1h)
	}
	for _, count := range contextParts {
		if count == nil {
			contextKnown = false
			continue
		}
		if *count > math.MaxInt64-context {
			contextKnown, contextOverflow = false, true
			break
		}
		context += *count
	}
	var selected *Rate
	for index := range catalog.Rates {
		rate := &catalog.Rates[index]
		if rate.Provider != record.Provider || rate.Model != record.Model || rate.ServiceTier != record.ServiceTier {
			continue
		}
		from, err := time.Parse(time.RFC3339Nano, rate.EffectiveFrom)
		if err != nil || observed.Before(from) {
			continue
		}
		if rate.EffectiveUntil != "" {
			until, err := time.Parse(time.RFC3339Nano, rate.EffectiveUntil)
			if err != nil || !observed.Before(until) {
				continue
			}
		}
		if rate.ContextMin != 0 || rate.ContextMax != nil {
			if !contextKnown {
				estimate.Issues = append(estimate.Issues, "unknown_context")
				if contextOverflow {
					estimate.Issues = append(estimate.Issues, "context_overflow")
				}
				return estimate
			}
			if context < rate.ContextMin || (rate.ContextMax != nil && context > *rate.ContextMax) {
				continue
			}
		}
		if selected != nil {
			estimate.Issues = append(estimate.Issues, "ambiguous_rates")
			return estimate
		}
		selected = rate
	}
	if selected == nil {
		estimate.Issues = append(estimate.Issues, "no_matching_rate")
		return estimate
	}
	estimate.RateID = selected.ID
	total := new(big.Rat)
	complete, valued := true, false
	if record.Identity != "stable" {
		complete = false
		estimate.Issues = append(estimate.Issues, "identity_unconfirmed")
	}
	for _, issue := range record.Issues {
		switch issue {
		case "unsupported_orchestration", "unsupported_server_usage", "unsupported_credits", "unsupported_cache_ttl", "unsupported_usage_fields", "unsupported_premium_requests",
			"unsupported_speed_premium", "unsupported_inference_geo", "unsupported_fallback_credit":
			complete = false
			estimate.Issues = append(estimate.Issues, issue)
		}
	}
	categories := []struct {
		name  string
		count *int64
		rate  *string
	}{
		{"input", usage.Input, selected.Input},
		{"cache_read", usage.CacheRead, selected.CacheRead},
		{"cache_write", usage.CacheWrite, selected.CacheWrite},
		{"output", usage.Output, selected.Output},
	}
	if usage.CacheWrite1h != nil {
		// Absent means the producer does not split TTLs, not unknown usage.
		categories = append(categories, struct {
			name  string
			count *int64
			rate  *string
		}{"cache_write_1h", usage.CacheWrite1h, selected.CacheWrite1h})
	}
	million := big.NewRat(1000000, 1)
	for _, category := range categories {
		if category.count == nil {
			complete = false
			estimate.Issues = append(estimate.Issues, "unknown_"+category.name)
			continue
		}
		if *category.count == 0 {
			continue
		}
		if category.rate == nil {
			complete = false
			estimate.Issues = append(estimate.Issues, "unpriced_"+category.name)
			continue
		}
		price, ok := decimal(*category.rate)
		if !ok {
			estimate.Issues = append(estimate.Issues, "invalid_catalog_rate")
			return estimate
		}
		component := new(big.Rat).Mul(price, new(big.Rat).SetInt64(*category.count))
		total.Add(total, component.Quo(component, million))
		valued = true
	}
	if complete {
		estimate.Status = "priced"
	} else if valued {
		estimate.Status = "partial"
	} else {
		return estimate
	}
	estimate.Amount = &Amount{Currency: selected.Currency, Value: decimalString(total)}
	return estimate
}

// decimal accepts only unsigned base-10 fixed-point notation, never JSON
// numbers, signs, exponents, fractions, whitespace, or special float values.
func decimal(text string) (*big.Rat, bool) {
	if text == "" {
		return nil, false
	}
	dot := -1
	for index := range len(text) {
		if text[index] == '.' && dot < 0 && index > 0 && index < len(text)-1 {
			dot = index
			continue
		}
		if text[index] < '0' || text[index] > '9' {
			return nil, false
		}
	}
	integerLength := len(text)
	if dot >= 0 {
		integerLength = dot
	}
	if integerLength > 1 && text[0] == '0' {
		return nil, false
	}
	value, ok := new(big.Rat).SetString(text)
	return value, ok
}

// Every value originates from decimals divided by one million, so its reduced
// denominator has only factors two and five. FloatString at that exact scale
// cannot round; trimming removes representation-only trailing zeros.
func decimalString(value *big.Rat) string {
	denominator := new(big.Int).Set(value.Denom())
	counts := [2]int{}
	for index, factor := range []int64{2, 5} {
		divisor := big.NewInt(factor)
		quotient, remainder := new(big.Int), new(big.Int)
		for {
			quotient.QuoRem(denominator, divisor, remainder)
			if remainder.Sign() != 0 {
				break
			}
			denominator.Set(quotient)
			counts[index]++
		}
	}
	if denominator.Cmp(big.NewInt(1)) != 0 {
		panic("cost: nonterminating decimal amount")
	}
	places := max(counts[0], counts[1])
	text := value.FloatString(places)
	if places > 0 {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text
}
