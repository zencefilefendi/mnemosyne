package store

import (
	"encoding/json"
	"unicode/utf8"
)

// flatValue is one member of a flat JSON object: the raw JSON text, and the
// decoded value when it is a string.
type flatValue struct {
	raw      string
	str      string
	isString bool
}

// flatFields decodes the flat objects SQLite's json_object builds for cost
// observations (string, number, boolean and null members) without
// reflection: decoding them with encoding/json was three quarters of a
// project-wide cost report (profiled). Anything else falls back to
// encoding/json, member by member or for the whole object.
type flatFields map[string]flatValue

func parseFlat(b []byte) (flatFields, error) { return parseFlatInterned(b, nil) }

// parseFlatInterned shares key strings across objects: the cost rows of a
// snapshot all have the same ~60 keys.
func parseFlatInterned(b []byte, keys map[string]string) (flatFields, error) {
	if out, ok := parseFlatFast(b, keys); ok {
		return out, nil
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(b, &generic); err != nil {
		return nil, err
	}
	out := make(flatFields, len(generic))
	for k, raw := range generic {
		v := flatValue{raw: string(raw)}
		if json.Unmarshal(raw, &v.str) == nil {
			v.isString = true
		}
		out[k] = v
	}
	return out, nil
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\t' || b[i] == '\r') {
		i++
	}
	return i
}

// scanString returns the end (exclusive) of the string literal at b[i] and
// whether it contains escapes.
func scanString(b []byte, i int) (int, bool, bool) {
	if i >= len(b) || b[i] != '"' {
		return 0, false, false
	}
	escaped := false
	for j := i + 1; j < len(b); j++ {
		switch {
		case b[j] == '\\':
			escaped = true
			j++
		case b[j] == '"':
			return j + 1, escaped, true
		case b[j] < 0x20:
			return 0, false, false
		}
	}
	return 0, false, false
}

// validLiteral accepts exactly the JSON number grammar and true/false/null,
// replacing a general decoder call per value.
func validLiteral(v []byte) bool {
	switch string(v) {
	case "true", "false", "null":
		return true
	}
	i := 0
	if i < len(v) && v[i] == '-' {
		i++
	}
	switch {
	case i < len(v) && v[i] == '0':
		i++
	case i < len(v) && v[i] >= '1' && v[i] <= '9':
		for i < len(v) && v[i] >= '0' && v[i] <= '9' {
			i++
		}
	default:
		return false
	}
	if i < len(v) && v[i] == '.' {
		i++
		start := i
		for i < len(v) && v[i] >= '0' && v[i] <= '9' {
			i++
		}
		if i == start {
			return false
		}
	}
	if i < len(v) && (v[i] == 'e' || v[i] == 'E') {
		i++
		if i < len(v) && (v[i] == '+' || v[i] == '-') {
			i++
		}
		start := i
		for i < len(v) && v[i] >= '0' && v[i] <= '9' {
			i++
		}
		if i == start {
			return false
		}
	}
	return i == len(v)
}

func parseFlatFast(b []byte, keys map[string]string) (flatFields, bool) {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, false
	}
	out := make(flatFields, 16)
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		return out, skipSpace(b, i+1) == len(b)
	}
	for {
		end, escaped, ok := scanString(b, i)
		if !ok || escaped || !utf8.Valid(b[i+1:end-1]) { // let encoding/json decide
			return nil, false
		}
		key, seen := keys[string(b[i+1:end-1])] // lookup does not allocate
		if !seen {
			key = string(b[i+1 : end-1])
			if keys != nil {
				keys[key] = key
			}
		}
		i = skipSpace(b, end)
		if i >= len(b) || b[i] != ':' {
			return nil, false
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return nil, false
		}
		var v flatValue
		switch c := b[i]; {
		case c == '"':
			end, escaped, ok := scanString(b, i)
			if !ok {
				return nil, false
			}
			v.raw, v.isString = string(b[i:end]), true
			// encoding/json resolves escapes and replaces invalid UTF-8.
			if escaped || !utf8.Valid(b[i+1:end-1]) {
				if json.Unmarshal(b[i:end], &v.str) != nil {
					return nil, false
				}
			} else {
				v.str = string(b[i+1 : end-1])
			}
			i = end
		case c == '{' || c == '[':
			return nil, false // not flat
		default:
			start := i
			for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ' ' && b[i] != '\n' && b[i] != '\t' && b[i] != '\r' {
				i++
			}
			if !validLiteral(b[start:i]) {
				return nil, false
			}
			v.raw = string(b[start:i])
			// encoding/json decodes null into a string as a no-op success.
			v.isString = v.raw == "null"
		}
		if _, dup := out[key]; dup {
			return nil, false // duplicate member: keep encoding/json semantics
		}
		out[key] = v
		i = skipSpace(b, i)
		if i >= len(b) {
			return nil, false
		}
		if b[i] == '}' {
			return out, skipSpace(b, i+1) == len(b)
		}
		if b[i] != ',' {
			return nil, false
		}
		i = skipSpace(b, i+1)
	}
}
