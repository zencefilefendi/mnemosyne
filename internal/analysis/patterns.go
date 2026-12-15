package analysis

import (
	"sort"
	"strings"
)

// Pattern is a sequence of steps recurring across sessions.
type Pattern struct {
	Signatures []string   `json:"signatures"`
	Sessions   int        `json:"sessions"`
	Count      int        `json:"occurrences"`
	Examples   [][]string `json:"example_action_ids"`
	Previews   []string   `json:"example_previews"`
	score      int
}

// Primitives are inspection commands every session interleaves with real
// work; mined as workflow steps they drown it (seen on real history).
var Primitives = []string{"Bash:cat", "Bash:sed", "Bash:grep", "Bash:rg", "Bash:head", "Bash:tail", "Bash:ls", "Bash:find", "Bash:echo", "Bash:wc", "Bash:pwd", "Bash:which", "Bash:file", "Bash:stat", "Bash:tree", "Bash:sort", "Bash:uniq", "Bash:awk", "Bash:diff", "Bash:jq"}

// PatternOptions selects the granularity, gaps and the tools to ignore.
type PatternOptions struct {
	// ByFamily mines coarse families (Bash:go test) instead of signatures;
	// real shell commands rarely repeat verbatim, workflows do.
	ByFamily bool
	// Exclude drops tools or families that are plumbing, not work.
	Exclude map[string]bool
	// MaxGap allows up to this many other steps between consecutive pattern
	// steps (0: contiguous). Real workflows are interleaved with reads.
	MaxGap int
	// Limit caps mined patterns so pathological inputs stay bounded.
	Limit int
}

type sequence struct {
	session string
	steps   []Step
	labels  []int // interned labels
}

// projection holds, per sequence, the positions where an embedding of the
// current prefix can end (gap constraints need every end, not the first).
type projection map[int][]int

// Patterns mines closed, gap-constrained sequential patterns with PrefixSpan
// over pseudo-projections: support is the number of distinct sessions, which
// is anti-monotone, so the search prunes any prefix below minSessions.
// Immediate repeats collapse first (retries are loops, not workflow),
// periodic patterns (ABAB) are dropped, and a pattern is closed when no
// super-pattern has the same support. Consecutive steps differ (a step
// repeated within the gap is a loop). Ranked by sessions × distinct steps.
func Patterns(actions []Action, minLen, maxLen, minSessions int, opts ...PatternOptions) []Pattern {
	var o PatternOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	if o.Limit <= 0 {
		o.Limit = 20000
	}
	label := func(s Step) string {
		if o.ByFamily {
			return s.Family
		}
		return s.Signature
	}
	ids := map[string]int{}
	var names []string
	var db []sequence
	for _, stream := range streams(actions) {
		seq := sequence{}
		for _, s := range stream {
			if o.Exclude[s.Tool] || o.Exclude[s.Family] {
				continue
			}
			l := label(s)
			id, ok := ids[l]
			if !ok {
				id = len(names)
				ids[l] = id
				names = append(names, l)
			}
			if n := len(seq.labels); n > 0 && seq.labels[n-1] == id {
				seq.steps[n-1] = s // keep the latest attempt
				continue
			}
			seq.session = s.SessionID
			seq.steps, seq.labels = append(seq.steps, s), append(seq.labels, id)
		}
		if len(seq.labels) > 0 {
			db = append(db, seq)
		}
	}
	support := func(p projection) int {
		sessions := map[string]bool{}
		for seq := range p {
			sessions[db[seq].session] = true
		}
		return len(sessions)
	}
	type mined struct {
		labels  []int
		support int
		count   int
	}
	var found []mined
	var grow func(prefix []int, proj projection)
	grow = func(prefix []int, proj projection) {
		if len(found) >= o.Limit {
			return
		}
		if len(prefix) >= minLen {
			count := 0
			for _, ends := range proj {
				count += len(ends)
			}
			found = append(found, mined{append([]int(nil), prefix...), support(proj), count})
		}
		if len(prefix) == maxLen {
			return
		}
		// Extensions within the gap window after each possible end.
		next := map[int]projection{}
		for seq, ends := range proj {
			labels := db[seq].labels
			seen := map[[2]int]bool{}
			for _, end := range ends {
				for pos := end + 1; pos < len(labels) && pos <= end+1+o.MaxGap; pos++ {
					key := [2]int{labels[pos], pos}
					if seen[key] {
						continue
					}
					seen[key] = true
					if next[labels[pos]] == nil {
						next[labels[pos]] = projection{}
					}
					next[labels[pos]][seq] = append(next[labels[pos]][seq], pos)
				}
			}
		}
		items := make([]int, 0, len(next))
		for item := range next {
			items = append(items, item)
		}
		sort.Ints(items)
		for _, item := range items {
			// A step followed (within the gap) by itself is a loop, which
			// loops reports; workflows advance.
			if item != prefix[len(prefix)-1] && support(next[item]) >= minSessions {
				grow(append(prefix, item), next[item])
			}
		}
	}
	first := map[int]projection{}
	for seq, sq := range db {
		for pos, l := range sq.labels {
			if first[l] == nil {
				first[l] = projection{}
			}
			first[l][seq] = append(first[l][seq], pos)
		}
	}
	items := make([]int, 0, len(first))
	for item := range first {
		items = append(items, item)
	}
	sort.Ints(items)
	for _, item := range items {
		if support(first[item]) >= minSessions {
			grow([]int{item}, first[item])
		}
	}

	// Closedness: drop p when a longer pattern containing p as a
	// subsequence has the same support. Longer candidates are bucketed by
	// support, so each check scans only equal-support patterns.
	bySupport := map[int][]int{}
	for i, m := range found {
		bySupport[m.support] = append(bySupport[m.support], i)
	}
	isSub := func(short, long []int) bool {
		j := 0
		for _, x := range long {
			if j < len(short) && short[j] == x {
				j++
			}
		}
		return j == len(short)
	}
	toStrings := func(ls []int) []string {
		out := make([]string, len(ls))
		for i, l := range ls {
			out[i] = names[l]
		}
		return out
	}
	out := []Pattern{}
	for i, m := range found {
		sigs := toStrings(m.labels)
		if periodic(sigs) {
			continue
		}
		closed := true
		for _, j := range bySupport[m.support] {
			if j != i && len(found[j].labels) > len(m.labels) && isSub(m.labels, found[j].labels) {
				closed = false
				break
			}
		}
		if !closed {
			continue
		}
		distinct := map[int]bool{}
		for _, l := range m.labels {
			distinct[l] = true
		}
		out = append(out, Pattern{Signatures: sigs, Sessions: m.support, Count: m.count, score: m.support * len(distinct)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return strings.Join(out[i].Signatures, "\x00") < strings.Join(out[j].Signatures, "\x00")
	})
	// Evidence for the patterns people will read: the first embedding per
	// session, found greedily under the same gap constraint.
	for i := range out {
		if i >= 200 {
			break
		}
		want := make([]int, len(out[i].Signatures))
		for k, sig := range out[i].Signatures {
			want[k] = ids[sig]
		}
		sessions := map[string]bool{}
		for _, sq := range db {
			if sessions[sq.session] || len(out[i].Examples) >= 3 {
				continue
			}
			if positions := embed(sq.labels, want, o.MaxGap); positions != nil {
				sessions[sq.session] = true
				ex := make([]string, len(positions))
				for k, pos := range positions {
					ex[k] = sq.steps[pos].ID
				}
				out[i].Examples = append(out[i].Examples, ex)
				out[i].Previews = append(out[i].Previews, sq.steps[positions[0]].Preview)
			}
		}
	}
	return out
}

// embed finds the leftmost embedding of want in labels with at most gap
// steps between consecutive matches, by depth-first search.
func embed(labels, want []int, gap int) []int {
	positions := make([]int, len(want))
	var try func(k, from, until int) bool
	try = func(k, from, until int) bool {
		if k == len(want) {
			return true
		}
		for pos := from; pos < len(labels) && pos <= until; pos++ {
			if labels[pos] == want[k] {
				positions[k] = pos
				if try(k+1, pos+1, pos+1+gap) {
					return true
				}
			}
		}
		return false
	}
	if try(0, 0, len(labels)) {
		return positions
	}
	return nil
}
