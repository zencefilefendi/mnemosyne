package analysis

import (
	"math"
	"sort"
	"time"
)

// AnomalyFlag is one feature of a session far from the project's norm.
type AnomalyFlag struct {
	Feature string  `json:"feature"`
	Value   float64 `json:"value"`
	Median  float64 `json:"median"`
	Z       float64 `json:"robust_z"`
}

// SessionAnomaly describes how unusual one execution is.
type SessionAnomaly struct {
	SessionID     string             `json:"session_id"`
	Start         string             `json:"start"`
	Features      map[string]float64 `json:"features"`
	Flags         []AnomalyFlag      `json:"flags"`
	NovelTargets  []string           `json:"novel_targets"`
	NovelFamilies []string           `json:"novel_families"`
	Score         float64            `json:"score"`
}

// AnomalyReport is the result over a project's executions.
type AnomalyReport struct {
	Sessions   []SessionAnomaly `json:"sessions"`
	Threshold  float64          `json:"threshold"`
	Sufficient bool             `json:"enough_sessions_for_statistics"`
}

// robustZ is the Iglewicz–Hoaglin modified z-score 0.6745·(x−median)/MAD.
// Median and MAD ignore outliers, so one extreme session cannot hide
// another as a mean and standard deviation would. When over half the values
// are equal (MAD = 0) it falls back to the mean absolute deviation
// (scaled by 1.2533, its ratio to σ under normality).
//
// The score is scale-free, so differences far below what matters (seconds
// between sub-minute runs) would look extreme: the spread used never drops
// below minScale, the smallest difference worth a unit of z.
func robustZ(values []float64, minScale float64) []float64 {
	n := len(values)
	z := make([]float64, n)
	if n == 0 {
		return z
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	med := median(sorted)
	dev := make([]float64, n)
	for i, v := range values {
		dev[i] = math.Abs(v - med)
	}
	sortedDev := append([]float64(nil), dev...)
	sort.Float64s(sortedDev)
	// σ estimates: MAD/0.6745, else 1.2533 × mean absolute deviation.
	scale := median(sortedDev) / 0.6745
	if scale == 0 {
		mean := 0.0
		for _, d := range dev {
			mean += d
		}
		scale = 1.2533 * mean / float64(n)
	}
	scale = math.Max(scale, minScale)
	if scale == 0 {
		return z
	}
	for i, v := range values {
		z[i] = (v - med) / scale
	}
	return z
}

func median(sorted []float64) float64 {
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

// MinAnomalySessions is how many executions robust statistics need.
const MinAnomalySessions = 5

// Anomalies scores each execution against the others. Features: actions,
// failure rate, distinct families and targets, families and targets never
// seen in any earlier execution, and duration. Executions are ordered by
// start; the first is the baseline for novelty. A feature with |z| ≥ 3.5 is
// flagged; new targets are always listed, whatever the statistics say.
func Anomalies(actions []Action, threshold float64) AnomalyReport {
	type agg struct {
		id                   string
		start, end           time.Time
		startText            string
		actions, failures    int
		families, targets    map[string]bool
		familyOrder, targetO []string
	}
	bySession := map[string]*agg{}
	for _, a := range actions {
		s := bySession[a.SessionID]
		if s == nil {
			s = &agg{id: a.SessionID, families: map[string]bool{}, targets: map[string]bool{}}
			bySession[a.SessionID] = s
		}
		step := Describe(a)
		s.actions++
		if a.Failed {
			s.failures++
		}
		if !s.families[step.Family] {
			s.families[step.Family] = true
			s.familyOrder = append(s.familyOrder, step.Family)
		}
		if at, err := time.Parse(time.RFC3339Nano, a.ReceivedAt); err == nil {
			if s.start.IsZero() || at.Before(s.start) {
				s.start, s.startText = at, a.ReceivedAt
			}
			if at.After(s.end) {
				s.end = at
			}
		}
	}
	// Targets per session: extraction runs per execution to attribute hosts.
	perSession := map[string][]Action{}
	for _, a := range actions {
		perSession[a.SessionID] = append(perSession[a.SessionID], a)
	}
	for id, acts := range perSession {
		for _, t := range Targets(acts) {
			s := bySession[id]
			if !s.targets[t.Host] {
				s.targets[t.Host] = true
				s.targetO = append(s.targetO, t.Host)
			}
		}
	}
	ordered := make([]*agg, 0, len(bySession))
	for _, s := range bySession {
		ordered = append(ordered, s)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if !ordered[i].start.Equal(ordered[j].start) {
			return ordered[i].start.Before(ordered[j].start)
		}
		return ordered[i].id < ordered[j].id
	})
	features := []string{"actions", "failure_rate", "distinct_families", "novel_families", "distinct_targets", "novel_targets", "duration_minutes"}
	// The smallest difference that is worth one unit of z, per feature.
	minScale := map[string]float64{"actions": 1, "failure_rate": 0.05, "distinct_families": 1, "novel_families": 1,
		"distinct_targets": 1, "novel_targets": 1, "duration_minutes": 1}
	report := AnomalyReport{Threshold: threshold, Sufficient: len(ordered) >= MinAnomalySessions, Sessions: []SessionAnomaly{}}
	seenFamilies, seenTargets := map[string]bool{}, map[string]bool{}
	values := map[string][]float64{}
	for i, s := range ordered {
		out := SessionAnomaly{SessionID: s.id, Start: s.startText, Features: map[string]float64{}, Flags: []AnomalyFlag{}, NovelTargets: []string{}, NovelFamilies: []string{}}
		for _, f := range s.familyOrder {
			if !seenFamilies[f] && i > 0 {
				out.NovelFamilies = append(out.NovelFamilies, f)
			}
		}
		for _, h := range s.targetO {
			if !seenTargets[h] && i > 0 {
				out.NovelTargets = append(out.NovelTargets, h)
			}
		}
		sort.Strings(out.NovelTargets)
		sort.Strings(out.NovelFamilies)
		for _, f := range s.familyOrder {
			seenFamilies[f] = true
		}
		for _, h := range s.targetO {
			seenTargets[h] = true
		}
		rate := 0.0
		if s.actions > 0 {
			rate = float64(s.failures) / float64(s.actions)
		}
		duration := 0.0
		if !s.start.IsZero() {
			duration = s.end.Sub(s.start).Minutes()
		}
		for name, v := range map[string]float64{"actions": float64(s.actions), "failure_rate": rate, "distinct_families": float64(len(s.families)),
			"novel_families": float64(len(out.NovelFamilies)), "distinct_targets": float64(len(s.targets)), "novel_targets": float64(len(out.NovelTargets)), "duration_minutes": duration} {
			out.Features[name] = v
			values[name] = append(values[name], v)
		}
		report.Sessions = append(report.Sessions, out)
	}
	if report.Sufficient {
		for _, name := range features {
			z := robustZ(values[name], minScale[name])
			sorted := append([]float64(nil), values[name]...)
			sort.Float64s(sorted)
			med := median(sorted)
			for i := range report.Sessions {
				if math.Abs(z[i]) >= threshold {
					s := &report.Sessions[i]
					s.Flags = append(s.Flags, AnomalyFlag{Feature: name, Value: values[name][i], Median: med, Z: math.Round(z[i]*100) / 100})
					s.Score = math.Max(s.Score, math.Abs(z[i]))
				}
			}
		}
	}
	sort.SliceStable(report.Sessions, func(i, j int) bool {
		a, b := report.Sessions[i], report.Sessions[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return len(a.NovelTargets) > len(b.NovelTargets)
	})
	return report
}
