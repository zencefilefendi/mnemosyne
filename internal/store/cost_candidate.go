package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// costCandidate reports whether an event can yield a cost row. It is a
// superset of costProjection's filter, so materializeCost skips only events
// the projection would reject anyway: evaluating that projection (its JSON
// validity and duplicate-key checks over the whole payload) for every event
// was 42% of importing a real 25k-event history (profiled). Unprojectable
// payloads become raw-only cost rows whatever their type, so anything not
// plainly valid JSON with unique keys always goes to SQL, as do unknown
// harnesses and payloads whose usage keys might be spelled with escapes.
// maxPlainDepth is well inside SQLite's 1000-level JSON nesting limit.
const maxPlainDepth = 500

func costCandidate(in model.Input) bool {
	p := in.Payload
	if !utf8.Valid(p) || !json.Valid(p) || duplicateKeys(p) {
		return true
	}
	mayHaveUsage := bytes.Contains(p, []byte(`"usage"`)) || bytes.Contains(p, []byte(`\u`))
	switch in.Harness {
	case "claude":
		return in.Type == "assistant_usage"
	case "gemini":
		return in.Type == "gemini_usage"
	case "opencode":
		return in.Type == "assistant.usage"
	case "pi":
		return in.Type == "message_end"
	case "omp":
		return in.Type == "message_end" || in.Type == "before_provider_request" || in.Type == "after_provider_response" || mayHaveUsage
	case "codex":
		switch in.Type {
		case "turn.started", "turn.completed", "turn.failed", "turn.aborted", "codex_usage":
			return true
		}
		return mayHaveUsage
	}
	return true
}

// duplicateKeys reports a member name repeated within one object, the
// condition SQLite's projection treats as unprojectable. It also reports
// nesting deeper than maxPlainDepth: SQLite's JSON parser rejects documents
// nested beyond 1000 levels (json_valid is false) where Go accepts 10000,
// so a deep document must be judged by SQLite, not skipped.
func duplicateKeys(p []byte) bool {
	d := json.NewDecoder(bytes.NewReader(p))
	type frame struct {
		object bool
		keys   map[string]bool
		key    bool // the next string token in this object is a key
	}
	var stack []frame
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil {
			return true // let SQLite judge what Go cannot tokenize
		}
		top := len(stack) - 1
		switch v := tok.(type) {
		case json.Delim:
			switch v {
			case '{':
				if top >= 0 && stack[top].object {
					stack[top].key = true
				}
				stack = append(stack, frame{object: true, keys: map[string]bool{}, key: true})
				if len(stack) > maxPlainDepth {
					return true
				}
			case '[':
				if top >= 0 && stack[top].object {
					stack[top].key = true
				}
				stack = append(stack, frame{})
				if len(stack) > maxPlainDepth {
					return true
				}
			default:
				stack = stack[:top]
			}
		case string:
			if top >= 0 && stack[top].object && stack[top].key {
				if stack[top].keys[v] {
					return true
				}
				stack[top].keys[v] = true
				stack[top].key = false
				continue
			}
			if top >= 0 && stack[top].object {
				stack[top].key = true
			}
		default:
			if top >= 0 && stack[top].object {
				stack[top].key = true
			}
		}
	}
}
