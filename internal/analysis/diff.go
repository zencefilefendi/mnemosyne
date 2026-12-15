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

// maxAlignCells bounds the alignment table (int32 cells): about 16 MiB.
const maxAlignCells = 4_000_000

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
	if (n+1)*(m+1) > maxAlignCells {
		return r
	}
	r.Aligned = true
	// lcs[i][j] = LCS length of sa[i:], sb[j:].
	width := m + 1
	lcs := make([]int32, (n+1)*width)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if label(sa[i]) == label(sb[j]) {
				lcs[i*width+j] = lcs[(i+1)*width+j+1] + 1
			} else {
				lcs[i*width+j] = max(lcs[(i+1)*width+j], lcs[i*width+j+1])
			}
		}
	}
	for i, j := 0, 0; i < n || j < m; {
		switch {
		case i < n && j < m && label(sa[i]) == label(sb[j]):
			step := DiffStep{Op: "same", Label: label(sa[i]), A: &sa[i], B: &sb[j]}
			switch {
			case sa[i].Failed && sb[j].Succeeded:
				step.Change, r.Fixed = "fixed", r.Fixed+1
			case sa[i].Succeeded && sb[j].Failed:
				step.Change, r.Broke = "broke", r.Broke+1
			}
			r.Steps = append(r.Steps, step)
			i, j = i+1, j+1
		case j < m && (i == n || lcs[i*width+j+1] >= lcs[(i+1)*width+j]):
			r.Steps = append(r.Steps, DiffStep{Op: "only_b", Label: label(sb[j]), B: &sb[j]})
			j++
		default:
			r.Steps = append(r.Steps, DiffStep{Op: "only_a", Label: label(sa[i]), A: &sa[i]})
			i++
		}
	}
	return r
}
