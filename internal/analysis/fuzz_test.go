package analysis

import (
	"encoding/json"
	"testing"
)

// Agents type anything; the shell splitter and target extractor must never
// panic and must only return well-formed hosts.
func FuzzDescribeAndTargets(f *testing.F) {
	for _, s := range []string{
		`cd a && sudo -E timeout 3 curl -x proxy:8080 "https://u:p@h.example.com:8443/x?y" 2>&1 | tee o`,
		`ssh -J 'a@b' [::1]:22 $(echo x) \` + "\n" + `nmap -p- 10.0.0.0/24`, `"'\`, `$((`, `a>>&2<b|&c;;||&&`,
		"postgres://admin:[REDACTED:url_password:57e355132d5d]@db.internal/app",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, command string) {
		input, _ := json.Marshal(map[string]string{"command": command})
		a := Action{ID: "x", Sequence: 1, SessionID: "s", Tool: "Bash", Input: input}
		Describe(a)
		for _, target := range Targets([]Action{a}) {
			if _, kind, ok := normalizeHost(target.Host, true); !ok || kind != target.Kind {
				t.Fatalf("malformed target %+v from %q", target, command)
			}
		}
		Loops([]Action{a, a}, 2, 3)
		Patterns([]Action{a, a}, 1, 2, 1)
	})
}
