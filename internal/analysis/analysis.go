package analysis

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// Action is the evidence an analysis needs about one correlated action.
// Failed is true only for an explicit tool error or nonzero exit; unknown
// outcomes are not failures.
type Action struct {
	ID        string          `json:"id"`
	Sequence  int64           `json:"sequence"`
	SessionID string          `json:"session_id"`
	AgentID   string          `json:"agent_id,omitempty"`
	Tool      string          `json:"tool"`
	Input     json.RawMessage `json:"-"`
	Failed    bool            `json:"failed"`
	Succeeded bool            `json:"succeeded"`
}

// Step is an action described for analysis.
type Step struct {
	Action
	// Family is coarse (what was attempted): "Bash:go test", "Edit".
	Family string `json:"family"`
	// Signature also abstracts argument shapes: "Bash:go test <path> -run <arg>".
	Signature string `json:"signature"`
	Preview   string `json:"preview"`
	commands  [][]string
}

var (
	urlRe  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)
	hexRe  = regexp.MustCompile(`^[0-9a-fA-F]{7,}$`)
	numRe  = regexp.MustCompile(`^-?[0-9][0-9._:]*$`)
	pathRe = regexp.MustCompile(`^(?:\.{0,2}/|~/|[A-Za-z0-9_.-]+/)|\.[A-Za-z0-9]{1,8}$`)
)

func shape(arg string) string {
	switch {
	case strings.HasPrefix(arg, "-"):
		if eq := strings.IndexByte(arg, '='); eq > 0 {
			return arg[:eq] + "=" + shape(arg[eq+1:])
		}
		return arg
	case urlRe.MatchString(arg):
		return "<url>"
	case hexRe.MatchString(arg):
		return "<hex>"
	case numRe.MatchString(arg):
		return "<n>"
	case !strings.ContainsAny(arg, " \n\t") && pathRe.MatchString(arg):
		return "<path>" // before the length rule: absolute paths are long
	case strings.ContainsAny(arg, " \n\t") || len(arg) > 40:
		return "<text>"
	case len(arg) > 24:
		return "<arg>"
	}
	return arg
}

func inputCommand(input json.RawMessage) (string, bool) {
	var v struct {
		Command json.RawMessage `json:"command"`
	}
	if json.Unmarshal(input, &v) != nil || len(v.Command) == 0 {
		return "", false
	}
	var s string
	if json.Unmarshal(v.Command, &s) == nil {
		return s, true
	}
	var argv []string // Codex sometimes records argv.
	if json.Unmarshal(v.Command, &argv) == nil && len(argv) > 0 {
		return strings.Join(argv, " "), true
	}
	return "", false
}

func preview(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return s
}

// Describe derives family and signature from an action's effective input.
func Describe(a Action) Step {
	tool := a.Tool
	switch strings.ToLower(tool) {
	case "bash", "shell", "command_execution", "exec_command", "local_shell":
		tool = "Bash"
	}
	step := Step{Action: a, Family: tool, Signature: tool}
	if command, ok := inputCommand(a.Input); ok {
		step.Preview = preview(command)
		step.commands = splitShell(command)
		var families, signatures []string
		for _, words := range step.commands {
			name, args, ok := program(words)
			if !ok {
				continue
			}
			families = append(families, commandFamily(name, args))
			sig := []string{commandFamily(name, args)}
			consumed := strings.Count(commandFamily(name, args), " ")
			for i, arg := range args {
				if i < consumed {
					continue
				}
				if len(sig) > 6 {
					sig = append(sig, "…")
					break
				}
				sig = append(sig, shape(arg))
			}
			signatures = append(signatures, strings.Join(sig, " "))
		}
		if len(families) > 0 {
			// A pipeline is named by its first real program; the signature
			// keeps every stage so different pipelines stay distinct.
			step.Family = "Bash:" + families[0]
			step.Signature = "Bash:" + strings.Join(signatures, " | ")
		}
		return step
	}
	// Other tools: name plus the shape of their identifying argument.
	var fields map[string]json.RawMessage
	if json.Unmarshal(a.Input, &fields) == nil {
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range []string{"file_path", "path", "url", "pattern", "query"} {
			var v string
			if json.Unmarshal(fields[k], &v) == nil && v != "" {
				step.Preview = preview(v)
				step.Signature = tool + " " + shape(v)
				break
			}
		}
		if step.Preview == "" {
			step.Preview = preview(string(a.Input))
		}
	}
	return step
}

// streams groups steps by session and agent, each ordered by sequence.
func streams(actions []Action) [][]Step {
	byKey := map[string][]Step{}
	var keys []string
	for _, a := range actions {
		key := a.SessionID + "\x00" + a.AgentID
		if _, ok := byKey[key]; !ok {
			keys = append(keys, key)
		}
		byKey[key] = append(byKey[key], Describe(a))
	}
	sort.Strings(keys)
	out := make([][]Step, 0, len(keys))
	for _, k := range keys {
		s := byKey[k]
		sort.Slice(s, func(i, j int) bool { return s[i].Sequence < s[j].Sequence })
		out = append(out, s)
	}
	return out
}

// Struggle is a cluster of failures of the same family in one agent's work.
type Struggle struct {
	SessionID  string   `json:"session_id"`
	AgentID    string   `json:"agent_id,omitempty"`
	Family     string   `json:"family"`
	Attempts   int      `json:"attempts"`
	Failures   int      `json:"failures"`
	FirstSeq   int64    `json:"first_sequence"`
	LastSeq    int64    `json:"last_sequence"`
	FailedIDs  []string `json:"failed_action_ids"`
	Failed     []string `json:"failed_previews"`
	Resolution *Step    `json:"resolution,omitempty"`
}

// Loops finds where an agent failed the same family of action repeatedly:
// at least minFailures failures, each within gap actions of the previous
// one. The resolution is the first later success of that family within gap
// actions; without one the struggle is unresolved.
func Loops(actions []Action, minFailures, gap int) []Struggle {
	out := []Struggle{} // never nil: JSON consumers read [] not null
	for _, stream := range streams(actions) {
		used := map[int]bool{}
		for i, s := range stream {
			if !s.Failed || used[i] {
				continue
			}
			st := Struggle{SessionID: s.SessionID, AgentID: s.AgentID, Family: s.Family, FirstSeq: s.Sequence}
			last := i
			for j := i; j < len(stream) && j-last <= gap; j++ {
				if stream[j].Family != s.Family {
					continue
				}
				if stream[j].Failed {
					used[j] = true
					st.Failures++
					st.Attempts++
					st.LastSeq = stream[j].Sequence
					st.FailedIDs = append(st.FailedIDs, stream[j].ID)
					if len(st.Failed) < 5 {
						st.Failed = append(st.Failed, stream[j].Preview)
					}
					last = j
				} else {
					st.Attempts++
					if stream[j].Succeeded {
						resolution := stream[j]
						st.Resolution = &resolution
						st.LastSeq = stream[j].Sequence
						break
					}
				}
			}
			if st.Failures >= minFailures {
				out = append(out, st)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Failures > out[j].Failures })
	return out
}

// Pattern is a sequence of action signatures recurring across sessions.
type Pattern struct {
	Signatures []string   `json:"signatures"`
	Sessions   int        `json:"sessions"`
	Count      int        `json:"occurrences"`
	Examples   [][]string `json:"example_action_ids"`
	Previews   []string   `json:"example_previews"`
	score      int
	sessionSet map[string]bool
}

// Primitives are inspection commands every session interleaves with real
// work; mined as workflow steps they drown it (seen on real history).
var Primitives = []string{"Bash:cat", "Bash:sed", "Bash:grep", "Bash:rg", "Bash:head", "Bash:tail", "Bash:ls", "Bash:find", "Bash:echo", "Bash:wc", "Bash:pwd", "Bash:which", "Bash:file", "Bash:stat", "Bash:tree", "Bash:sort", "Bash:uniq", "Bash:awk", "Bash:diff", "Bash:jq"}

// PatternOptions selects the granularity and the tools to ignore.
type PatternOptions struct {
	// ByFamily mines coarse families (Bash:go test) instead of signatures;
	// real shell commands rarely repeat verbatim, workflows do.
	ByFamily bool
	// Exclude drops tools that are harness plumbing, not work (ToolSearch).
	Exclude map[string]bool
}

// Patterns mines contiguous sequences of length minLen..maxLen that occur in
// at least minSessions sessions. Immediate repeats are collapsed first
// (retries are loops, not workflow), and a pattern is dropped when a longer
// one covers it in as many sessions.
func Patterns(actions []Action, minLen, maxLen, minSessions int, opts ...PatternOptions) []Pattern {
	var o PatternOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	label := func(s Step) string {
		if o.ByFamily {
			return s.Family
		}
		return s.Signature
	}
	grams := map[string]*Pattern{}
	for _, stream := range streams(actions) {
		var collapsed []Step
		for _, s := range stream {
			if o.Exclude[s.Tool] || o.Exclude[s.Family] {
				continue
			}
			if len(collapsed) > 0 && label(collapsed[len(collapsed)-1]) == label(s) {
				continue
			}
			collapsed = append(collapsed, s)
		}
		for n := minLen; n <= maxLen; n++ {
			for i := 0; i+n <= len(collapsed); i++ {
				window := collapsed[i : i+n]
				sigs := make([]string, n)
				ids := make([]string, n)
				for k, s := range window {
					sigs[k], ids[k] = label(s), s.ID
				}
				if periodic(sigs) {
					continue // ABAB is AB repeated; AB is counted on its own.
				}
				key := strings.Join(sigs, "\x00")
				p := grams[key]
				if p == nil {
					p = &Pattern{Signatures: sigs, sessionSet: map[string]bool{}}
					grams[key] = p
				}
				p.Count++
				if !p.sessionSet[window[0].SessionID] {
					p.sessionSet[window[0].SessionID] = true
					if len(p.Examples) < 3 {
						p.Examples = append(p.Examples, ids)
						p.Previews = append(p.Previews, window[0].Preview)
					}
				}
			}
		}
	}
	var out []*Pattern
	for _, p := range grams {
		p.Sessions = len(p.sessionSet)
		if p.Sessions >= minSessions {
			// Distinct steps, not length: a varied workflow outranks one
			// step alternating with another.
			distinct := map[string]bool{}
			for _, s := range p.Signatures {
				distinct[s] = true
			}
			p.score = p.Sessions * len(distinct)
			out = append(out, p)
		}
	}
	// Maximality: a pattern inside a longer one with equal support adds nothing.
	contains := func(long, short []string) bool {
		for i := 0; i+len(short) <= len(long); i++ {
			if strings.Join(long[i:i+len(short)], "\x00") == strings.Join(short, "\x00") {
				return true
			}
		}
		return false
	}
	kept := []Pattern{}
	for _, p := range out {
		covered := false
		for _, q := range out {
			if len(q.Signatures) > len(p.Signatures) && q.Sessions >= p.Sessions && contains(q.Signatures, p.Signatures) {
				covered = true
				break
			}
		}
		if !covered {
			kept = append(kept, *p)
		}
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].score != kept[j].score {
			return kept[i].score > kept[j].score
		}
		return strings.Join(kept[i].Signatures, "\x00") < strings.Join(kept[j].Signatures, "\x00")
	})
	return kept
}

// periodic reports whether seq is a shorter sequence repeated: some period
// p < len(seq) with seq[i] == seq[i-p] throughout and at least two periods.
func periodic(seq []string) bool {
	for p := 1; 2*p <= len(seq); p++ {
		ok := true
		for i := p; i < len(seq); i++ {
			if seq[i] != seq[i-p] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
