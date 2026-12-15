package analysis

import "sort"

// DiffStep is one aligned step: in both executions, or only one.
type DiffStep struct {
	Op     string `json:"op"` // same, only_a, only_b
	Label  string `json:"label"`
	A      *Step  `json:"a,omitempty"`
	B      *Step  `json:"b,omitempty"`
	Change string `json:"change,omitempty"` // fixed, broke: outcome differs on a shared step
}

// DiffSide summarises one execution.
type DiffSide struct {
	SessionID string `json:"session_id"`
	Actions   int    `json:"actions"`
	Steps     int    `json:"steps"`
	Failures  int    `json:"failures"`
}

// DiffResult compares two executions step by step.
type DiffResult struct {
	SideA         DiffSide   `json:"a"`
	SideB         DiffSide   `json:"b"`
	Aligned       bool       `json:"aligned"`
	Steps         []DiffStep `json:"steps,omitempty"`
	OnlyFamiliesA []string   `json:"families_only_in_a"`
	OnlyFamiliesB []string   `json:"families_only_in_b"`
	Fixed         int        `json:"fixed"`
	Broke         int        `json:"broke"`
}

// maxAlignWork bounds alignment time (cells visited, O(n·m)); memory is
// O(n+m) with Hirschberg, so only time limits the size of what aligns.
const maxAlignWork = 400_000_000

func collapse(steps []Step, label func(Step) string) []Step {
	var out []Step
	for _, s := range steps {
		if len(out) > 0 && label(out[len(out)-1]) == label(s) {
			// Keep the last attempt: it carries the final outcome.
			out[len(out)-1] = s
			continue
		}
		out = append(out, s)
	}
	return out
}

// Diff aligns two executions' steps (consecutive repeats collapsed to their
// last attempt) with a longest common subsequence over families, or over
// signatures when bySignature. Very long executions are compared by family
// sets only, and Aligned is false.
func Diff(a, b []Action, bySignature bool) DiffResult {
	label := func(s Step) string {
		if bySignature {
			return s.Signature
		}
		return s.Family
	}
	describe := func(actions []Action) ([]Step, DiffSide) {
		steps := make([]Step, 0, len(actions))
		side := DiffSide{Actions: len(actions)}
		for _, act := range actions {
			steps = append(steps, Describe(act))
			if act.Failed {
				side.Failures++
			}
			side.SessionID = act.SessionID
		}
		sort.SliceStable(steps, func(i, j int) bool { return steps[i].Sequence < steps[j].Sequence })
		steps = collapse(steps, label)
		side.Steps = len(steps)
		return steps, side
	}
	sa, sideA := describe(a)
	sb, sideB := describe(b)
	r := DiffResult{SideA: sideA, SideB: sideB, OnlyFamiliesA: []string{}, OnlyFamiliesB: []string{}}
	fa, fb := map[string]bool{}, map[string]bool{}
	for _, s := range sa {
		fa[s.Family] = true
	}
	for _, s := range sb {
		fb[s.Family] = true
	}
	for f := range fa {
		if !fb[f] {
			r.OnlyFamiliesA = append(r.OnlyFamiliesA, f)
		}
	}
	for f := range fb {
		if !fa[f] {
			r.OnlyFamiliesB = append(r.OnlyFamiliesB, f)
		}
	}
	sort.Strings(r.OnlyFamiliesA)
	sort.Strings(r.OnlyFamiliesB)
	n, m := len(sa), len(sb)
	if n*m > maxAlignWork {
		return r
	}
	r.Aligned = true
	ids := map[string]int{}
	intern := func(steps []Step) []int {
		out := make([]int, len(steps))
		for i, s := range steps {
			l := label(s)
			id, ok := ids[l]
			if !ok {
				id = len(ids)
				ids[l] = id
			}
			out[i] = id
		}
		return out
	}
	pairs := lcsPairs(intern(sa), intern(sb))
	i, j := 0, 0
	emitGap := func(untilA, untilB int) {
		for ; i < untilA; i++ {
			r.Steps = append(r.Steps, DiffStep{Op: "only_a", Label: label(sa[i]), A: &sa[i]})
		}
		for ; j < untilB; j++ {
			r.Steps = append(r.Steps, DiffStep{Op: "only_b", Label: label(sb[j]), B: &sb[j]})
		}
	}
	for _, p := range pairs {
		emitGap(p[0], p[1])
		step := DiffStep{Op: "same", Label: label(sa[i]), A: &sa[i], B: &sb[j]}
		switch {
		case sa[i].Failed && sb[j].Succeeded:
			step.Change, r.Fixed = "fixed", r.Fixed+1
		case sa[i].Succeeded && sb[j].Failed:
			step.Change, r.Broke = "broke", r.Broke+1
		}
		r.Steps = append(r.Steps, step)
		i, j = i+1, j+1
	}
	emitGap(n, m)
	return r
}

// lcsPairs returns the matched index pairs of a longest common subsequence
// in increasing order, by Hirschberg's divide and conquer: O(n·m) time and
// O(n+m) memory, where the classic table needs O(n·m) memory.
func lcsPairs(a, b []int) [][2]int {
	var out [][2]int
	hirschberg(a, b, 0, 0, &out)
	return out
}

func hirschberg(a, b []int, aOff, bOff int, out *[][2]int) {
	switch {
	case len(a) == 0 || len(b) == 0:
		return
	case len(a) == 1:
		for j, x := range b {
			if x == a[0] {
				*out = append(*out, [2]int{aOff, bOff + j})
				return
			}
		}
		return
	}
	mid := len(a) / 2
	forward := lcsLengths(a[:mid], b, false)
	backward := lcsLengths(a[mid:], b, true)
	split, best := 0, -1
	for k := 0; k <= len(b); k++ {
		if v := forward[k] + backward[k]; v > best {
			split, best = k, v
		}
	}
	hirschberg(a[:mid], b[:split], aOff, bOff, out)
	hirschberg(a[mid:], b[split:], aOff+mid, bOff+split, out)
}

// lcsLengths returns, for every k, LCS(a, b[:k]) or, reversed,
// LCS(a, b[k:]), keeping two rows only.
func lcsLengths(a, b []int, reversed bool) []int {
	m := len(b)
	prev, cur := make([]int, m+1), make([]int, m+1)
	if !reversed {
		for _, x := range a {
			for k := 1; k <= m; k++ {
				if x == b[k-1] {
					cur[k] = prev[k-1] + 1
				} else {
					cur[k] = max(prev[k], cur[k-1])
				}
			}
			prev, cur = cur, prev
		}
		return prev
	}
	for i := len(a) - 1; i >= 0; i-- {
		cur[m] = 0
		for k := m - 1; k >= 0; k-- {
			if a[i] == b[k] {
				cur[k] = prev[k+1] + 1
			} else {
				cur[k] = max(prev[k], cur[k+1])
			}
		}
		prev, cur = cur, prev
	}
	return prev
}
