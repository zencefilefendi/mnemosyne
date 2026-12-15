package analysis

import (
	"fmt"
	"math"
	"math/rand"
	"testing"
)

func failed(session string, seq int64, command, errText string) Action {
	a := bash(session, seq, command, true)
	a.ErrorText = errText
	return a
}

func TestErrorTemplateNormalizesVariableParts(t *testing.T) {
	a := ErrorTemplate("open /Users/x/proj/internal/a.go: no such file or directory (after 1.5s, id 3f2a9c1b77)")
	b := ErrorTemplate("open /home/ci/work/cmd/main.go: no such file or directory (after 12ms, id 9e8d7c6b55)")
	if a != b {
		t.Fatalf("templates differ:\n%s\n%s", a, b)
	}
	if got := ErrorTemplate("dial tcp 10.0.0.9:443: connect: connection refused"); got != "dial tcp <ip>: connect: connection refused" {
		t.Fatalf("ip template %q", got)
	}
	if got := ErrorTemplate(`Error: "token" is required at 2026-12-15T10:00:00Z, see https://x.io/a?b=1`); got != "error: <q> is required at <time>, see <url>" {
		t.Fatalf("template %q", got)
	}
}

func TestErrorsClusterByRootCause(t *testing.T) {
	actions := []Action{
		failed("s1", 1, "go test ./a", "open /repo/a/x_test.go: no such file or directory"),
		failed("s1", 2, "cat /repo/b.txt", "cat: /repo/b.txt: No such file or directory"),
		failed("s2", 1, "go test ./b", "open /srv/b/y_test.go: no such file or directory"),
		failed("s2", 2, "ssh deploy@10.0.0.9", "deploy@10.0.0.9: Permission denied (publickey)."),
		failed("s3", 1, "ssh root@host", "root@host: Permission denied (publickey)."),
		failed("s3", 2, "pytest", "FAILED tests/test_a.py::test_x - AssertionError: assert 1 == 2"),
		bash("s3", 3, "ls", false), // successes never cluster
	}
	clusters := Errors(actions)
	byTemplate := map[string]ErrorCluster{}
	for _, c := range clusters {
		byTemplate[c.Template] = c
	}
	var noFile, denied *ErrorCluster
	for _, c := range clusters {
		c := c
		switch {
		case c.Template == "open <path>: no such file or directory":
			noFile = &c
		case c.Template == "<addr>: permission denied (publickey).":
			denied = &c
		}
	}
	// The same root cause reported by different tools (go test, cat) is
	// one cluster: clustering is by message, not by command family.
	if noFile == nil || noFile.Count != 3 || noFile.Sessions != 2 || len(noFile.Families) != 2 {
		t.Fatalf("no-such-file cluster: %+v\nall: %+v", noFile, clusters)
	}
	if denied == nil || denied.Count != 2 || denied.Sessions != 2 {
		t.Fatalf("permission cluster: %+v\nall: %+v", denied, clusters)
	}
	total := 0
	for _, c := range clusters {
		total += c.Count
	}
	if total != 6 {
		t.Fatalf("every failure belongs to exactly one cluster: %d", total)
	}
}

// MinHash estimates Jaccard similarity: the fraction of equal signature
// slots converges to the true value (error ~ 1/sqrt(k)).
func TestMinHashEstimatesJaccard(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	var totalErr float64
	trials := 200
	for trial := 0; trial < trials; trial++ {
		universe := 40 + rng.Intn(40)
		a, b := map[string]bool{}, map[string]bool{}
		for i := 0; i < universe; i++ {
			s := fmt.Sprint("x", i)
			switch rng.Intn(3) {
			case 0:
				a[s] = true
			case 1:
				b[s] = true
			default:
				a[s], b[s] = true, true
			}
		}
		sa, sb := minhash(a), minhash(b)
		equal := 0
		for i := range sa {
			if sa[i] == sb[i] {
				equal++
			}
		}
		totalErr += math.Abs(float64(equal)/minhashK - jaccard(a, b))
	}
	if mean := totalErr / float64(trials); mean > 0.05 {
		t.Fatalf("MinHash mean absolute error %.3f, want < 0.05", mean)
	}
}

func TestErrorTemplateRelativePaths(t *testing.T) {
	a := ErrorTemplate("internal/cli/x.go:12:3: body redeclared in this block")
	b := ErrorTemplate("cmd/mnemo/main.go:7:1: body redeclared in this block")
	if a != b || a != "<path>:<n>:<n>: body redeclared in this block" {
		t.Fatalf("%q vs %q", a, b)
	}
}
