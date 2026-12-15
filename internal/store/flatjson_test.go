package store

import (
	"encoding/json"
	"reflect"
	"testing"
)

// reference is the encoding/json behaviour parseFlat must reproduce.
func reference(b []byte) (flatFields, error) {
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(b, &generic); err != nil {
		return nil, err
	}
	out := flatFields{}
	for k, raw := range generic {
		v := flatValue{raw: string(raw)}
		if json.Unmarshal(raw, &v.str) == nil {
			v.isString = true
		}
		out = append(out, flatMember{k, v})
	}
	return out, nil
}

// Compare decoded meaning, not raw spelling: the fast path keeps the
// producer's raw text, encoding/json the same; strings must decode equal.
func sameMeaning(a, b flatFields) bool {
	if len(a) != len(b) {
		return false
	}
	for _, m := range a {
		va := m.flatValue
		vb, ok := b.get(m.key)
		if !ok || va.isString != vb.isString || va.str != vb.str || (!va.isString && va.raw != vb.raw) {
			return false
		}
	}
	return true
}

func TestParseFlatMatchesEncodingJSON(t *testing.T) {
	for _, in := range []string{
		`{}`, ` { "a" : "x" , "b":1,"c":null,"d":true,"e":-1.5e3 } `,
		`{"esc":"a\"b\\cç\n","n":"123"}`, `{"nested":{"x":1}}`, `{"arr":[1,2]}`, `{"a":1,"a":2}`,
		`{"a":"unterminated}`, `[1]`, `{"a":1}x`, `{"kA":"v"}`,
	} {
		got, err := parseFlat([]byte(in))
		want, wantErr := reference([]byte(in))
		if (err != nil) != (wantErr != nil) || (err == nil && !sameMeaning(got, want)) {
			t.Errorf("%s: got %v %v, want %v %v", in, got, err, want, wantErr)
		}
	}
	if !reflect.DeepEqual(func() flatFields { f, _ := parseFlatFast(`{"a":"b"}`, nil, nil); return f }(), flatFields{{"a", flatValue{raw: `"b"`, str: "b", isString: true}}}) {
		t.Fatal("fast path not taken for a plain object")
	}
}

func FuzzParseFlat(f *testing.F) {
	f.Add([]byte(`{"a":"x","b":1,"c":null,"d":false}`))
	f.Add([]byte(`{"e":"ç\\\"","f":-0.5}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		got, err := parseFlat(b)
		want, wantErr := reference(b)
		if (err != nil) != (wantErr != nil) {
			t.Fatalf("%q: error mismatch %v vs %v", b, err, wantErr)
		}
		if err == nil && !sameMeaning(got, want) {
			t.Fatalf("%q: %v vs %v", b, got, want)
		}
	})
}

func TestValidLiteralMatchesJSONValid(t *testing.T) {
	for _, v := range []string{"0", "-0", "1", "-12.5", "1e9", "1E+9", "2.5e-3", "true", "false", "null",
		"01", "-", "1.", ".5", "1e", "+1", "NaN", "tru", "nul", "1x", "--1", "0x10", ""} {
		if got, want := validLiteral(v), json.Valid([]byte(v)) && v != "" && v[0] != '"' && v[0] != '{' && v[0] != '['; got != want {
			t.Errorf("%q: %v, want %v", v, got, want)
		}
	}
}

func TestCostKeyIsInjective(t *testing.T) {
	keys := map[string][]any{}
	for _, parts := range [][]any{
		{"a", "b"}, {"ab", ""}, {"", "ab"}, {"a", int64(3)}, {"a", "3"}, {"a", int64(3), ""}, {"s1:a"}, {"a"},
	} {
		k := costKey(parts...)
		if prev, dup := keys[k]; dup {
			t.Fatalf("%v and %v collide as %q", prev, parts, k)
		}
		keys[k] = parts
	}
}
