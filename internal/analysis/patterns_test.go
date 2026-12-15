package analysis

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// bruteForcePatterns enumerates every label sequence up to maxLen and keeps
// those embedded (with the gap bound) in at least minSessions sessions.
func bruteForcePatterns(db [][]int, sessionOf []string, alphabet, minLen, maxLen, minSessions, gap int) map[string]int {
	out := map[string]int{}
	var rec func(prefix []int)
	rec = func(prefix []int) {
		if len(prefix) >= minLen {
			sessions := map[string]bool{}
			for i, seq := range db {
				if embed(seq, prefix, gap) != nil {
					sessions[sessionOf[i]] = true
				}
			}
			if len(sessions) < minSessions {
				return // anti-monotone: no extension can recover
			}
			out[key(prefix)] = len(sessions)
		}
		if len(prefix) == maxLen {
			return
		}
		for x := 0; x < alphabet; x++ {
			if len(prefix) > 0 && prefix[len(prefix)-1] == x {
				continue // the miner never repeats a step consecutively
			}
			rec(append(append([]int(nil), prefix...), x))
		}
	}
	rec(nil)
	return out
}

func key(ls []int) string {
	parts := make([]string, len(ls))
	for i, l := range ls {
		parts[i] = fmt.Sprint("L", l)
	}
	return strings.Join(parts, " ")
}

func isSubsequence(short, long []string) bool {
	j := 0
	for _, x := range long {
		if j < len(short) && short[j] == x {
			j++
		}
	}
	return j == len(short)
}

func TestPrefixSpanMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for trial := 0; trial < 300; trial++ {
		alphabet, gap := 2+rng.Intn(3), rng.Intn(3)
		var actions []Action
		var db [][]int
		var sessionOf []string
		for s := 0; s < 2+rng.Intn(4); s++ {
			session := fmt.Sprint("s", s)
			var seq []int
			for len(seq) < 1+rng.Intn(7) {
				x := rng.Intn(alphabet)
				if len(seq) > 0 && seq[len(seq)-1] == x {
					continue // the miner collapses immediate repeats
				}
				seq = append(seq, x)
			}
			for i, x := range seq {
				actions = append(actions, Action{ID: fmt.Sprint(session, "-", i), Sequence: int64(i + 1), SessionID: session, Tool: fmt.Sprint("L", x)})
			}
			db, sessionOf = append(db, seq), append(sessionOf, session)
		}
		minSessions := 1 + rng.Intn(2)
		want := bruteForcePatterns(db, sessionOf, alphabet, 1, 4, minSessions, gap)
		got := Patterns(actions, 1, 4, minSessions, PatternOptions{MaxGap: gap})
		gotBy := map[string]int{}
		for _, p := range got {
			gotBy[strings.Join(p.Signatures, " ")] = p.Sessions
		}
		// Every closed, non-periodic frequent pattern is reported with its support.
		for k, support := range want {
			sigs := strings.Fields(k)
			if periodic(sigs) {
				continue
			}
			closed := true
			for k2, s2 := range want {
				if s2 == support && len(strings.Fields(k2)) > len(sigs) && isSubsequence(sigs, strings.Fields(k2)) {
					closed = false
					break
				}
			}
			if closed && gotBy[k] != support {
				t.Fatalf("trial %d gap %d: closed pattern %q support %d reported as %d\ndb=%v", trial, gap, k, support, gotBy[k], db)
			}
			if !closed && gotBy[k] != 0 {
				t.Fatalf("trial %d: non-closed pattern %q reported", trial, k)
			}
		}
		for k, support := range gotBy {
			if want[k] != support {
				t.Fatalf("trial %d: reported %q support %d, brute force %d", trial, k, support, want[k])
			}
		}
	}
}

// Interleaved steps break contiguous mining but not gapped mining.
func TestGappedPatternsSurviveInterleavedReads(t *testing.T) {
	var actions []Action
	for i, session := range []string{"a", "b", "c"} {
		actions = append(actions,
			bash(session, 1, "go build ./...", false),
			bash(session, 2, fmt.Sprintf("python3 -c 'patch %d'", i), false),
			bash(session, 3, "go test ./...", false),
			bash(session, 4, fmt.Sprintf("make lint-%d", i), false), // differs per session
			bash(session, 5, "git commit -m x", false),
		)
	}
	contiguous := Patterns(actions, 3, 5, 3, PatternOptions{ByFamily: true})
	gapped := Patterns(actions, 3, 5, 3, PatternOptions{ByFamily: true, MaxGap: 2})
	for _, p := range contiguous {
		if strings.Join(p.Signatures, ">") == "Bash:go build>Bash:go test>Bash:git commit" {
			t.Fatal("contiguous mining should not see across the interleaved steps")
		}
	}
	if len(gapped) == 0 || strings.Join(gapped[0].Signatures, ">") != "Bash:go build>Bash:python3 -c>Bash:go test>Bash:git commit" || len(gapped[0].Examples) != 3 {
		t.Fatalf("gapped: %+v", gapped)
	}
}
