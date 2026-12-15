package redact

// acMatcher is an Aho–Corasick automaton over ASCII-case-insensitive
// patterns, compiled to a full DFA: failure links are folded into the
// transition table, so scanning costs one table lookup per input byte
// whatever the number of patterns. It replaces one strings.Index pass per
// trigger (about 40 passes over every payload).
type acMatcher struct {
	delta    [][256]int32 // state × byte → next state
	out      [][]int32    // state → pattern IDs ending here (including via suffix links)
	patterns []string
}

func foldASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 32
	}
	return c
}

// newAC builds the automaton. Patterns must be lowercase ASCII.
func newAC(patterns []string) *acMatcher {
	m := &acMatcher{delta: make([][256]int32, 1), out: make([][]int32, 1), patterns: patterns}
	// Trie: -1 marks a missing edge until the BFS below fills it.
	for i := range m.delta[0] {
		m.delta[0][i] = -1
	}
	for id, p := range patterns {
		state := int32(0)
		for i := 0; i < len(p); i++ {
			c := p[i]
			next := m.delta[state][c]
			if next < 0 {
				next = int32(len(m.delta))
				var row [256]int32
				for k := range row {
					row[k] = -1
				}
				m.delta = append(m.delta, row)
				m.out = append(m.out, nil)
				m.delta[state][c] = next
			}
			state = next
		}
		m.out[state] = append(m.out[state], int32(id))
	}
	// BFS: fill missing edges from the failure state (DFA construction) and
	// inherit the outputs of each state's failure state.
	fail := make([]int32, len(m.delta))
	queue := make([]int32, 0, len(m.delta))
	for c := 0; c < 256; c++ {
		if next := m.delta[0][c]; next < 0 {
			m.delta[0][c] = 0
		} else {
			fail[next] = 0
			queue = append(queue, next)
		}
	}
	for len(queue) > 0 {
		state := queue[0]
		queue = queue[1:]
		m.out[state] = append(m.out[state], m.out[fail[state]]...)
		for c := 0; c < 256; c++ {
			next := m.delta[state][c]
			if next < 0 {
				m.delta[state][c] = m.delta[fail[state]][c]
				continue
			}
			fail[next] = m.delta[fail[state]][c]
			queue = append(queue, next)
		}
	}
	// Case folding: an uppercase byte follows its lowercase edge.
	for state := range m.delta {
		for c := byte('A'); c <= 'Z'; c++ {
			m.delta[state][c] = m.delta[state][c+32]
		}
	}
	return m
}

// scan calls fn(start, patternID) for every occurrence, in end order;
// returning false from fn stops the scan.
func (m *acMatcher) scan(s string, fn func(start int, id int32) bool) {
	state := int32(0)
	for i := 0; i < len(s); i++ {
		state = m.delta[state][s[i]]
		for _, id := range m.out[state] {
			if !fn(i+1-len(m.patterns[id]), id) {
				return
			}
		}
	}
}

// scanBytes is scan over a byte slice, avoiding a copy of large payloads.
func (m *acMatcher) scanBytes(b []byte, fn func(start int, id int32) bool) {
	state := int32(0)
	for i := 0; i < len(b); i++ {
		state = m.delta[state][b[i]]
		for _, id := range m.out[state] {
			if !fn(i+1-len(m.patterns[id]), id) {
				return
			}
		}
	}
}
