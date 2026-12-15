// Package redact removes credentials from captured payloads before storage.
//
// Payload bytes are evidence, so the redactor edits only the JSON string
// literals that contain a detected secret and splices the re-encoded literal
// back; key order, whitespace, number spelling and duplicate keys are kept.
// A payload without findings is returned unchanged, byte for byte.
//
// Each secret is replaced by [REDACTED:<detector>:<fingerprint>], where the
// fingerprint is a truncated HMAC-SHA256 under a per-project key: equal
// secrets get equal fingerprints within a project (so reuse stays
// queryable), and the value cannot be recovered or brute-forced without the
// key. Detectors favour precision: a false positive destroys evidence.
package redact

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"sort"
	"strings"
)

// Finding is one redacted secret. It never contains the secret.
type Finding struct {
	Detector    string `json:"detector"`
	Fingerprint string `json:"fingerprint"`
}

type detector struct {
	name string
	re   *regexp.Regexp
	// group selects the secret within the match; 0 is the whole match.
	group int
	// generic detectors match by context, not format: the value must also
	// look machine-generated, so code like token = makeToken() survives.
	generic bool
}

// Ordered from most to least specific; overlapping matches keep the first.
// Distinctive prefixes use a lower length bound than the official format:
// agents retype credentials imperfectly, and a truncated real token is
// still most of a secret (seen in a real Claude Code session).
var detectors = []detector{
	{"private_key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`), 0, false},
	{"anthropic_key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`), 0, false},
	{"openai_key", regexp.MustCompile(`\bsk-(?:proj-|svcacct-|admin-)?[A-Za-z0-9_-]{20,}`), 0, false},
	{"github_token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,255}|github_pat_[A-Za-z0-9_]{20,255})\b`), 0, false},
	{"gitlab_token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`), 0, false},
	{"aws_access_key", regexp.MustCompile(`\b(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b`), 0, false},
	{"google_api_key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`), 0, false},
	{"slack_token", regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), 0, false},
	{"stripe_key", regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`), 0, false},
	{"npm_token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{20,}\b`), 0, false},
	{"huggingface_token", regexp.MustCompile(`\bhf_[A-Za-z0-9]{20,}\b`), 0, false},
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{16,}`), 0, false},
	{"bearer_token", regexp.MustCompile(`(?i)\b(?:authorization:\s*)?bearer\s+([A-Za-z0-9._~+/=-]{20,})`), 1, true},
	{"url_password", regexp.MustCompile(`\b[a-zA-Z][a-zA-Z0-9+.-]{1,15}://[^\s:/@"']{1,64}:([^\s@/"']{1,128})@`), 1, false},
	// key=value / key: value for credential-named keys, value 8+ chars,
	// not a placeholder or a shell/template reference.
	{"credential_assignment", regexp.MustCompile(`(?i)\b[A-Z0-9_.-]*(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|client[_-]?secret)[A-Z0-9_]*["']?\s*(?:=|:)\s*["']?([^\s"'&;,}{)(]{8,})`), 1, true},
}

var marker = regexp.MustCompile(`\[REDACTED:[a-z0-9_]+:[0-9a-f]{12}\]`)

// placeholder values are documentation, not credentials.
var placeholder = regexp.MustCompile(`(?i)^(?:\$\{?[A-Z_][A-Z0-9_]*\}?|<[^>]*>|\{\{.*\}\}|x{6,}|\*{6,}|changeme|example|password|secret|token|redacted|\[redacted.*|true|false|null|none|undefined)$`)

// Redactor applies detectors under one project key.
type Redactor struct {
	key      []byte
	disabled map[string]bool
}

// New returns a redactor; disabled names detectors to skip.
func New(key []byte, disabled []string) (*Redactor, error) {
	if len(key) < 16 {
		return nil, errors.New("redaction key must be at least 16 bytes")
	}
	r := &Redactor{key: append([]byte(nil), key...), disabled: map[string]bool{}}
	known := map[string]bool{}
	for _, d := range detectors {
		known[d.name] = true
	}
	for _, name := range disabled {
		if !known[name] {
			return nil, errors.New("unknown detector " + name)
		}
		r.disabled[name] = true
	}
	return r, nil
}

// Detectors lists detector names.
func Detectors() []string {
	names := make([]string, len(detectors))
	for i, d := range detectors {
		names[i] = d.name
	}
	return names
}

func (r *Redactor) fingerprint(secret string) string {
	mac := hmac.New(sha256.New, r.key)
	mac.Write([]byte(secret))
	return hex.EncodeToString(mac.Sum(nil)[:6])
}

type span struct {
	start, end int
	detector   string
}

// Text redacts secrets in one decoded string.
func (r *Redactor) Text(s string) (string, []Finding) {
	// Existing markers are protected spans: redaction must be idempotent.
	var protected []span
	for _, m := range marker.FindAllStringIndex(s, -1) {
		protected = append(protected, span{m[0], m[1], ""})
	}
	spans := append([]span(nil), protected...)
	for _, d := range detectors {
		if r.disabled[d.name] {
			continue
		}
		for _, m := range d.re.FindAllStringSubmatchIndex(s, -1) {
			start, end := m[2*d.group], m[2*d.group+1]
			if start < 0 || placeholder.MatchString(s[start:end]) || strings.HasPrefix(s[start:end], "[REDACTED:") {
				continue
			}
			if d.generic && !looksGenerated(s[start:end]) {
				continue
			}
			overlaps := false
			for _, existing := range spans {
				if start < existing.end && existing.start < end {
					overlaps = true
					break
				}
			}
			if !overlaps {
				spans = append(spans, span{start, end, d.name})
			}
		}
	}
	spans = spans[len(protected):]
	if len(spans) == 0 {
		return s, nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var b strings.Builder
	findings := make([]Finding, 0, len(spans))
	last := 0
	for _, sp := range spans {
		f := Finding{Detector: sp.detector, Fingerprint: r.fingerprint(s[sp.start:sp.end])}
		findings = append(findings, f)
		b.WriteString(s[last:sp.start])
		b.WriteString("[REDACTED:" + f.Detector + ":" + f.Fingerprint + "]")
		last = sp.end
	}
	b.WriteString(s[last:])
	return b.String(), findings
}

// JSON redacts every string literal of a valid JSON document, keys included,
// leaving all other bytes untouched. Invalid JSON is returned unchanged with
// an error: the caller decides whether raw evidence may be stored.
func (r *Redactor) JSON(raw []byte) ([]byte, []Finding, error) {
	if !json.Valid(raw) {
		return raw, nil, errors.New("payload is not valid JSON")
	}
	var out []byte
	var findings []Finding
	copied := 0
	for i := 0; i < len(raw); i++ {
		if raw[i] != '"' {
			continue
		}
		// In valid JSON a quote outside a string always opens one.
		end := i + 1
		for end < len(raw) && raw[end] != '"' {
			if raw[end] == '\\' {
				end++
			}
			end++
		}
		literal := raw[i : end+1]
		var value string
		if err := json.Unmarshal(literal, &value); err != nil {
			return raw, nil, err
		}
		if redacted, found := r.Text(value); len(found) > 0 {
			encoded, err := encodeString(redacted)
			if err != nil {
				return raw, nil, err
			}
			out = append(out, raw[copied:i]...)
			out = append(out, encoded...)
			copied = end + 1
			findings = append(findings, found...)
		}
		i = end
	}
	if findings == nil {
		return raw, nil, nil
	}
	out = append(out, raw[copied:]...)
	return out, findings, nil
}

func encodeString(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// looksGenerated accepts values that mix letters and digits, or long values
// with high per-character entropy; identifiers and prose are rejected.
func looksGenerated(v string) bool {
	var letters, digits int
	counts := map[rune]int{}
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
			letters++
		}
		counts[r]++
	}
	if letters == 0 {
		return false // Numbers, such as token counts, are not credentials.
	}
	if digits > 0 && len(v) >= 8 {
		return true
	}
	if len(v) < 20 {
		return false
	}
	entropy := 0.0
	for _, c := range counts {
		p := float64(c) / float64(len(v))
		entropy -= p * math.Log2(p)
	}
	return entropy >= 4.0
}
