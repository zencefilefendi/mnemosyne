package redact

import (
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// bruteForce lists (start, id) of every case-insensitive occurrence.
func bruteForce(patterns []string, s string) [][2]int {
	lower := strings.ToLower(s) // inputs are ASCII here
	var out [][2]int
	for id, p := range patterns {
		for i := 0; i+len(p) <= len(lower); i++ {
			if lower[i:i+len(p)] == p {
				out = append(out, [2]int{i, id})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

func acMatches(m *acMatcher, s string) [][2]int {
	var out [][2]int
	m.scan(s, func(start int, id int32) bool { out = append(out, [2]int{start, int(id)}); return true })
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

func TestAhoCorasickMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	alphabet := "abAB_-:"
	word := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alphabet[rng.Intn(len(alphabet))]
		}
		return string(b)
	}
	for trial := 0; trial < 2000; trial++ {
		var patterns []string
		for range 1 + rng.Intn(8) {
			patterns = append(patterns, strings.ToLower(word(1+rng.Intn(4))))
		}
		text := word(rng.Intn(60))
		if got, want := acMatches(newAC(patterns), text), bruteForce(patterns, text); !reflect.DeepEqual(got, want) {
			t.Fatalf("patterns %q text %q:\n got %v\nwant %v", patterns, text, got, want)
		}
	}
	// The real trigger set, overlapping triggers included (sk- / sk-ant-).
	text := "export SK-ANT-key and a GitHub_PAT_x, Bearer y, password=z [REDACTED:jwt:000000000000]"
	if got, want := acMatches(triggerAC, text), bruteForce(triggerAC.patterns, text); !reflect.DeepEqual(got, want) {
		t.Fatalf("triggers:\n got %v\nwant %v", got, want)
	}
}

func FuzzAhoCorasick(f *testing.F) {
	f.Add("sk-ant-xx password BEARER://ghp_", "sk-|pass|://")
	f.Fuzz(func(t *testing.T, text, joined string) {
		var patterns []string
		for _, p := range strings.Split(strings.ToLower(joined), "|") {
			if p != "" && len(p) < 16 && isASCII(p) {
				patterns = append(patterns, p)
			}
		}
		if len(patterns) == 0 || len(patterns) > 20 || !isASCII(text) {
			return
		}
		if got, want := acMatches(newAC(patterns), text), bruteForce(patterns, text); !reflect.DeepEqual(got, want) {
			t.Fatalf("mismatch for %q in %q", patterns, text)
		}
	})
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
