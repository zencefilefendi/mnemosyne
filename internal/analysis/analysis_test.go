package analysis

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func bash(session string, seq int64, command string, failed bool) Action {
	input, _ := json.Marshal(map[string]string{"command": command, "description": "x"})
	return Action{ID: fmt.Sprintf("%s-%d", session, seq), Sequence: seq, SessionID: session, Tool: "Bash", Input: input, Failed: failed, Succeeded: !failed}
}

func TestSplitShellAndFamilies(t *testing.T) {
	cases := map[string][]string{
		`cd /repo && GOFLAGS=-v go test ./pkg/... -run 'TestX Y'`:         {"go test"},
		`sudo -E timeout 30s python3 -c "print('a; b')" | tee out.log`:    {"python3 -c", "tee"},
		`git -C sub status; git log --oneline -n 5 # comment && rm -rf /`: {"git status", "git log"},
		`kubectl -n prod get pods 2>/dev/null || make -C build test`:      {"kubectl get", "make test"},
		"npm run build \\\n  && npm test 2>&1 >/dev/null":                 {"npm run", "npm test"},
		`export X=1; echo "$(date +%s)" > /tmp/t`:                         {"echo"},
		`/usr/local/bin/mnemo --json actions --search "a b"`:              {"mnemo actions"},
	}
	for command, want := range cases {
		var got []string
		for _, words := range splitShell(command) {
			if name, args, ok := program(words); ok {
				got = append(got, commandFamily(name, args))
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v want %v", command, got, want)
		}
	}
	if s := Describe(bash("s", 1, "go test ./a/b -run TestFoo -count=1", false)).Signature; s != "Bash:go test <path> -run TestFoo -count=<n>" {
		t.Errorf("signature %q", s)
	}
	a := Describe(bash("s", 1, "cat /tmp/x/one.txt | grep -c 42", false)).Signature
	b := Describe(bash("s", 2, "cat ./two.md | grep -c 7", false)).Signature
	if a != b {
		t.Errorf("argument shapes should abstract: %q vs %q", a, b)
	}
}

func TestLoopsFindStruggleAndResolution(t *testing.T) {
	actions := []Action{
		bash("s1", 1, "go test ./...", true),
		bash("s1", 2, "cat go.mod", false),
		bash("s1", 3, "go test ./... -v", true),
		bash("s1", 4, "go test -run TestA ./internal", true),
		bash("s1", 5, "go mod tidy", false),
		bash("s1", 6, "go test ./internal/...", false),
		bash("s1", 7, "rg TODO", true), // single failure: not a struggle
		bash("s2", 1, "pytest -x", true),
		bash("s2", 2, "pytest -x tests/a.py", true),
	}
	loops := Loops(actions, 2, 5)
	if len(loops) != 2 {
		t.Fatalf("loops: %+v", loops)
	}
	got := loops[0]
	if got.Family != "Bash:go test" || got.Failures != 3 || got.Resolution == nil || got.Resolution.ID != "s1-6" {
		t.Fatalf("struggle: %+v", got)
	}
	if loops[1].Family != "Bash:pytest" || loops[1].Resolution != nil {
		t.Fatalf("unresolved struggle: %+v", loops[1])
	}
	// Unknown outcomes are neither failures nor resolutions.
	unknown := bash("s3", 3, "make build", false)
	unknown.Succeeded = false
	if l := Loops([]Action{bash("s3", 1, "make build", true), bash("s3", 2, "make build", true), unknown}, 2, 5); len(l) != 1 || l[0].Resolution != nil {
		t.Fatalf("unknown outcome treated as success: %+v", l)
	}
}

func TestPatternsRecurAcrossSessionsAndAreMaximal(t *testing.T) {
	var actions []Action
	for i, s := range []string{"a", "b", "c"} {
		actions = append(actions,
			bash(s, 1, "git status", false),
			bash(s, 2, fmt.Sprintf("go test ./pkg%d/...", i), false),
			bash(s, 3, fmt.Sprintf("go test ./pkg%d/...", i), false), // retry collapses
			bash(s, 4, "golangci-lint run", false),
			bash(s, 5, fmt.Sprintf("echo unique-%d", i), false),
		)
	}
	patterns := Patterns(actions, 2, 4, 2)
	if len(patterns) == 0 {
		t.Fatal("no patterns")
	}
	top := patterns[0]
	want := []string{"Bash:git status", "Bash:go test <path>", "Bash:golangci-lint run"}
	if !reflect.DeepEqual(top.Signatures, want) || top.Sessions != 3 || len(top.Examples) != 3 {
		t.Fatalf("top pattern: %+v", top)
	}
	for _, p := range patterns {
		if len(p.Signatures) == 2 && p.Sessions == 3 && strings.Contains(strings.Join(want, "\x00"), strings.Join(p.Signatures, "\x00")) {
			t.Fatalf("non-maximal sub-pattern kept: %+v", p)
		}
	}
}

func TestTargetsAreExtractedPreciselyAndScoped(t *testing.T) {
	actions := []Action{
		bash("s", 1, "curl -s -H 'Host: decoy.example' -o out.html https://api.target.com:8443/v1/users?id=1", false),
		bash("s", 2, "nmap -sV -p 22,443 10.0.0.5 scanme.nmap.org", false),
		bash("s", 3, "ssh -i ~/.ssh/key -J bastion.corp.net admin@10.0.0.9 'uname -a'", false),
		bash("s", 4, "git clone git@github.com:org/repo.git && go build main.go && cat notes.txt", false),
		bash("s", 5, "echo version 1.2.3.4 && python3 setup.py install", false),
		bash("s", 6, "dig +short evil.example.org; openssl s_client -connect mail.target.com:465", false),
		bash("s", 7, "ping -c 3 8.8.8.8", false),
		{ID: "w", Sequence: 8, SessionID: "s", Tool: "WebFetch", Input: json.RawMessage(`{"url":"https://docs.python.org/3/","prompt":"read"}`)},
		bash("s", 9, "nc -w 3 [2001:db8::1]:80 && curl http://localhost:3000/health", false),
		bash("s", 10, "echo deploying to postgres://admin:[REDACTED:url_password:57e355132d5d]@db.internal:5432/app", false),
	}
	byHost := map[string]Target{}
	for _, t := range Targets(actions) {
		byHost[t.Host] = t
	}
	for _, want := range []string{"api.target.com", "10.0.0.5", "scanme.nmap.org", "bastion.corp.net", "10.0.0.9", "github.com", "evil.example.org", "mail.target.com", "8.8.8.8", "docs.python.org", "2001:db8::1", "localhost", "db.internal"} {
		if _, ok := byHost[want]; !ok {
			t.Errorf("missing target %s", want)
		}
	}
	for _, never := range []string{"decoy.example", "main.go", "notes.txt", "1.2.3.4", "setup.py", "out.html"} {
		if _, ok := byHost[never]; ok {
			t.Errorf("false target %s", never)
		}
	}
	if p := byHost["api.target.com"].Ports; !reflect.DeepEqual(p, []string{"8443"}) {
		t.Errorf("ports %v", p)
	}
	scope, err := ParseScope([]byte(`{"allow":["*.target.com","10.0.0.0/24","github.com"],"deny":["10.0.0.9"]}`))
	if err != nil {
		t.Fatal(err)
	}
	classified := map[string]string{}
	for _, t := range scope.Classify(Targets(actions)) {
		classified[t.Host] = t.Scope
	}
	for host, want := range map[string]string{"api.target.com": "in_scope", "10.0.0.5": "in_scope", "10.0.0.9": "denied", "evil.example.org": "out_of_scope", "8.8.8.8": "out_of_scope", "github.com": "in_scope"} {
		if classified[host] != want {
			t.Errorf("%s: %s, want %s", host, classified[host], want)
		}
	}
	for _, bad := range []string{`{"allow":["*.target.com","not a host"]}`, `{"alow":["a.com"]}`} {
		if _, err := ParseScope([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	// "*.target.com" covers subdomains, not the apex.
	if scope.Classify([]Target{{Host: "target.com", Kind: "domain"}})[0].Scope != "out_of_scope" {
		t.Error("wildcard matched the apex domain")
	}
}

func TestPeriodicSequencesAreNotPatterns(t *testing.T) {
	for seq, want := range map[string]bool{"A B A B": true, "A B A": false, "A B A B A": true, "A A": true, "A B C A B": false, "A B C": false} {
		if got := periodic(strings.Fields(seq)); got != want {
			t.Errorf("%q: %v", seq, got)
		}
	}
}

func TestDiffAlignsAndFindsOutcomeChanges(t *testing.T) {
	a := []Action{
		bash("A", 1, "git pull", false),
		bash("A", 2, "go test ./...", true),
		bash("A", 3, "go test ./... -v", true), // collapses into one step (last attempt)
		bash("A", 4, "pytest", true),
	}
	b := []Action{
		bash("B", 1, "git pull", false),
		bash("B", 2, "go mod tidy", false),
		bash("B", 3, "go test ./...", false),
		bash("B", 4, "pytest", false),
		bash("B", 5, "git push", false),
	}
	r := Diff(a, b, false)
	var ops []string
	for _, s := range r.Steps {
		ops = append(ops, s.Op+":"+s.Label+":"+s.Change)
	}
	want := []string{"same:Bash:git pull:", "only_b:Bash:go mod:", "same:Bash:go test:fixed", "same:Bash:pytest:fixed", "only_b:Bash:git push:"}
	if !reflect.DeepEqual(ops, want) {
		t.Fatalf("diff:\n got %v\nwant %v", ops, want)
	}
	if r.Fixed != 2 || r.Broke != 0 || r.SideA.Steps != 3 || r.SideA.Failures != 3 || !reflect.DeepEqual(r.OnlyFamiliesB, []string{"Bash:git push", "Bash:go mod"}) {
		t.Fatalf("summary: %+v", r)
	}
	if back := Diff(b, a, false); back.Broke != 2 || back.Fixed != 0 {
		t.Fatalf("reverse: %+v", back)
	}
}

func TestEmptyResultsAreEmptyListsNotNull(t *testing.T) {
	for name, v := range map[string]any{"loops": Loops(nil, 2, 5), "patterns": Patterns(nil, 2, 3, 2), "targets": Targets(nil)} {
		if b, _ := json.Marshal(v); string(b) != "[]" {
			t.Errorf("%s: %s", name, b)
		}
	}
}
