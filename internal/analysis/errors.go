package analysis

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"sort"
	"strings"
)

// ErrorCluster groups failures whose error messages share a root cause.
type ErrorCluster struct {
	Template string   `json:"template"`
	Count    int      `json:"count"`
	Sessions int      `json:"sessions"`
	Families []string `json:"families"`
	FirstSeq int64    `json:"first_sequence"`
	LastSeq  int64    `json:"last_sequence"`
	Examples []string `json:"example_action_ids"`
	Sample   string   `json:"sample"`
}

var (
	uuidRe   = regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	timeRe   = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[t ]\d{2}:\d{2}(:\d{2}(\.\d+)?)?(z|[+-]\d{2}:?\d{2})?\b`)
	urlTplRe = regexp.MustCompile(`\b[a-z][a-z0-9+.-]*://\S+`)
	addrRe   = regexp.MustCompile(`\b[\w.-]+@[\w.:-]+[\w]`)
	ipTplRe  = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b|\[[0-9a-f:]+\](?::\d+)?`)
	pathTpl  = regexp.MustCompile(`(?:~|\.{1,2}|[\w.@+-]+)?(?:/[\w.@+-]+)+/?|\b[\w.-]+\.(?:go|py|ts|js|rs|java|rb|c|h|cpp|json|yaml|yml|toml|md|txt|sh|sql)\b`)
	quoteRe  = regexp.MustCompile(`"[^"\n]{0,200}"|'[^'\n]{0,200}'|` + "`[^`\\n]{0,200}`")
	hexTpl   = regexp.MustCompile(`\b(?:0x)?[0-9a-f]{6,}\b`)
	numTpl   = regexp.MustCompile(`\b\d+(?:\.\d+)?(?:ms|s|m|h|kb|mb|gb|b|%)?\b`)
	spaceRe  = regexp.MustCompile(`\s+`)
)

// ErrorTemplate reduces an error message to its stable shape: identifiers,
// times, URLs, paths, quoted values, hashes and numbers become placeholders,
// so "open /a/b.go: no such file" and "open /c/d.go: no such file" match.
func ErrorTemplate(text string) string {
	t := strings.ToLower(text)
	if len(t) > 2000 {
		t = t[:2000]
	}
	for _, r := range []struct {
		re  *regexp.Regexp
		rep string
	}{{uuidRe, "<id>"}, {timeRe, "<time>"}, {urlTplRe, "<url>"}, {addrRe, "<addr>"}, {ipTplRe, "<ip>"}, {quoteRe, "<q>"}, {pathTpl, "<path>"}, {hexTpl, "<hex>"}, {numTpl, "<n>"}} {
		t = r.re.ReplaceAllString(t, r.rep)
	}
	t = strings.TrimSpace(spaceRe.ReplaceAllString(t, " "))
	if len(t) > 300 {
		t = t[:300]
	}
	return t
}

// shingles are the token 1-, 2- and 3-grams of a template. Trigrams alone
// make short messages fragile (one differing token of four leaves Jaccard
// 1/3); the union keeps short messages comparable and long ones specific.
func shingles(template string) map[string]bool {
	tokens := strings.Fields(template)
	set := map[string]bool{}
	for n := 1; n <= 3; n++ {
		for i := 0; i+n <= len(tokens); i++ {
			set[fmt.Sprint(n, ":", strings.Join(tokens[i:i+n], " "))] = true
		}
	}
	return set
}

const (
	minhashK  = 128
	lshBands  = 32
	lshRows   = minhashK / lshBands
	jaccardOK = 0.6
)

// splitmix64 derives the k independent hash functions from one base hash.
func splitmix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func minhash(set map[string]bool) [minhashK]uint64 {
	var sig [minhashK]uint64
	for i := range sig {
		sig[i] = ^uint64(0)
	}
	for s := range set {
		h := fnv.New64a()
		h.Write([]byte(s))
		base := h.Sum64()
		for i := range sig {
			if v := splitmix64(base ^ splitmix64(uint64(i)+1)); v < sig[i] {
				sig[i] = v
			}
		}
	}
	return sig
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	inter := 0
	for s := range a {
		if b[s] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

type unionFind []int

func (u unionFind) find(x int) int {
	for u[x] != x {
		u[x] = u[u[x]]
		x = u[x]
	}
	return x
}

func (u unionFind) union(a, b int) {
	if ra, rb := u.find(a), u.find(b); ra != rb {
		if ra < rb {
			u[rb] = ra
		} else {
			u[ra] = rb
		}
	}
}

// Errors clusters failed actions by root cause. Identical templates merge
// first; distinct templates become candidates through MinHash LSH (128
// permutations, 32 bands of 4: a pair with Jaccard 0.6 is a candidate with
// probability 1-(1-0.6^4)^32 ≈ 0.988) and merge, via union-find, only when
// their exact shingle Jaccard similarity is at least 0.6.
func Errors(actions []Action) []ErrorCluster {
	type member struct {
		step     Step
		template string
	}
	byTemplate := map[string][]member{}
	var templates []string
	for _, a := range actions {
		if !a.Failed || strings.TrimSpace(a.ErrorText) == "" {
			continue
		}
		tpl := ErrorTemplate(a.ErrorText)
		if tpl == "" {
			continue
		}
		if _, ok := byTemplate[tpl]; !ok {
			templates = append(templates, tpl)
		}
		byTemplate[tpl] = append(byTemplate[tpl], member{Describe(a), tpl})
	}
	sort.Strings(templates)
	sets := make([]map[string]bool, len(templates))
	buckets := map[[2]uint64][]int{}
	for i, tpl := range templates {
		sets[i] = shingles(tpl)
		sig := minhash(sets[i])
		for band := 0; band < lshBands; band++ {
			h := uint64(band)
			for r := 0; r < lshRows; r++ {
				h = splitmix64(h ^ sig[band*lshRows+r])
			}
			key := [2]uint64{uint64(band), h}
			buckets[key] = append(buckets[key], i)
		}
	}
	uf := make(unionFind, len(templates))
	for i := range uf {
		uf[i] = i
	}
	checked := map[[2]int]bool{}
	for _, members := range buckets {
		for x := 0; x < len(members); x++ {
			for y := x + 1; y < len(members); y++ {
				pair := [2]int{members[x], members[y]}
				if checked[pair] {
					continue
				}
				checked[pair] = true
				if jaccard(sets[pair[0]], sets[pair[1]]) >= jaccardOK {
					uf.union(pair[0], pair[1])
				}
			}
		}
	}
	groups := map[int][]int{}
	for i := range templates {
		root := uf.find(i)
		groups[root] = append(groups[root], i)
	}
	out := []ErrorCluster{}
	for _, idx := range groups {
		c := ErrorCluster{Families: []string{}, Examples: []string{}}
		sessions, families := map[string]bool{}, map[string]bool{}
		best := 0
		for _, i := range idx {
			ms := byTemplate[templates[i]]
			if len(ms) > best { // the most frequent template names the cluster
				best, c.Template = len(ms), templates[i]
			}
			for _, m := range ms {
				c.Count++
				sessions[m.step.SessionID] = true
				families[m.step.Family] = true
				if c.FirstSeq == 0 || m.step.Sequence < c.FirstSeq {
					c.FirstSeq = m.step.Sequence
					c.Sample = strings.TrimSpace(m.step.ErrorText)
					if len(c.Sample) > 240 {
						c.Sample = c.Sample[:240] + "…"
					}
				}
				c.LastSeq = max(c.LastSeq, m.step.Sequence)
				if len(c.Examples) < 5 {
					c.Examples = append(c.Examples, m.step.ID)
				}
			}
		}
		c.Sessions = len(sessions)
		for f := range families {
			c.Families = append(c.Families, f)
		}
		sort.Strings(c.Families)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Template < out[j].Template
	})
	return out
}
