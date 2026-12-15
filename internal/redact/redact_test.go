package redact

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// Fake credentials are assembled at run time so that no credential-shaped
// literal is committed (secret scanners and push protection would flag it).
func fake(parts ...string) string { return strings.Join(parts, "") }

var key = []byte("0123456789abcdef0123456789abcdef")

func redactor(t *testing.T) *Redactor {
	t.Helper()
	r, err := New(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestDetectsKnownCredentialFormats(t *testing.T) {
	r := redactor(t)
	cases := map[string]string{
		"anthropic_key":         "export ANTHROPIC_API_KEY=" + fake("sk-", "ant-", "api03-", strings.Repeat("Ab3_", 12)),
		"openai_key":            "key " + fake("sk-", "proj-", strings.Repeat("Zx9", 12)),
		"github_token":          "git clone https://x-access-token:" + fake("gh", "p_", strings.Repeat("A1b2", 9)) + "@github.com/o/r",
		"gitlab_token":          fake("gl", "pat-", strings.Repeat("abC1", 6)),
		"aws_access_key":        "aws configure set aws_access_key_id " + fake("AK", "IA", "Q3EGZ4KJ2M7N5P6R"),
		"google_api_key":        "?key=" + fake("AI", "za", strings.Repeat("Sy9_", 8), "abc"),
		"slack_token":           fake("xo", "xb-", "1234567890-", "abcdefghijKL"),
		"stripe_key":            fake("sk", "_live_", strings.Repeat("4eC3", 6)),
		"npm_token":             "//registry.npmjs.org/:_authToken=" + fake("npm", "_", strings.Repeat("aB3d", 9)),
		"huggingface_token":     fake("hf", "_", strings.Repeat("QwErTy12", 4)),
		"jwt":                   fake("ey", "JhbGciOiJIUzI1NiJ9", ".", "ey", "JzdWIiOiIxMjM0NTY3ODkwIn0", ".", "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"),
		"bearer_token":          "curl -H 'Authorization: Bearer " + fake("a8F2kL9q", "Zx7mN3pR4tV6") + "' https://api",
		"url_password":          "postgres://admin:" + fake("S3cr", "etPass99") + "@db.internal:5432/app",
		"credential_assignment": "DB_PASSWORD=" + fake("hunter", "2-Prod-77") + " ./run.sh",
		"private_key":           fake("-----BEGIN ", "OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAA\n-----END ", "OPENSSH PRIVATE KEY-----"),
	}
	// Agents retype tokens imperfectly; a truncated token is still a secret.
	cases["github_token"+" (truncated)"] = "echo " + fake("gh", "p_", strings.Repeat("Kq7Z", 8))
	for name, text := range cases {
		want, _, _ := strings.Cut(name, " ")
		out, findings := r.Text(text)
		if len(findings) != 1 || findings[0].Detector != want {
			t.Errorf("%s: findings %+v in %q -> %q", name, findings, text, out)
			continue
		}
		if !strings.Contains(out, "[REDACTED:"+want+":"+findings[0].Fingerprint+"]") {
			t.Errorf("%s: marker missing in %q", want, out)
		}
	}
}

// Precision matters more than recall here: each of these is ordinary
// evidence that a careless detector would destroy.
func TestLeavesOrdinaryContentAlone(t *testing.T) {
	r := redactor(t)
	for _, text := range []string{
		"token = generate_token_for_user(user)",
		"password: ${DB_PASSWORD}",
		"api_key: <your-api-key>",
		`"max_tokens": 128000000`,
		"input_tokens=12345678 output_tokens=99",
		"git log --oneline -n 20 && go test ./internal/... -run TestToken",
		"export SECRET_NAME=prod-database",
		"task-runner build --skip-tests",
		"See https://docs.example.com/auth for the Bearer scheme.",
		"func (s *Store) Token() string { return s.tokenSource.Current() }",
		"commit 4372465ab12cd34ef56789abcdef0123456789ab",
		"sha256:a3f34ce99c960f1d416f3bac038a0c156f787064b2c9ef0c8a2c7c81a0df8f78",
		"[REDACTED:github_token:3f9a2b1c0d4e]",
	} {
		if out, findings := r.Text(text); len(findings) != 0 {
			t.Errorf("false positive %+v: %q -> %q", findings, text, out)
		}
	}
}

func TestFingerprintsAreStablePerKeyAndUnrecoverable(t *testing.T) {
	secret := fake("gh", "p_", strings.Repeat("Z9y8", 9))
	a1, f1 := redactor(t).Text("first " + secret)
	_, f2 := redactor(t).Text("second use: " + secret)
	other, _ := New([]byte("another-project-key-0123456789ab"), nil)
	_, f3 := other.Text(secret)
	if f1[0].Fingerprint != f2[0].Fingerprint {
		t.Fatal("same secret, different fingerprint within a project")
	}
	if f1[0].Fingerprint == f3[0].Fingerprint {
		t.Fatal("fingerprint does not depend on the project key")
	}
	if strings.Contains(a1, secret) || strings.Contains(a1, secret[4:20]) {
		t.Fatalf("secret leaked: %q", a1)
	}
}

func TestJSONEditsOnlyAffectedLiteralsAndIsIdempotent(t *testing.T) {
	r := redactor(t)
	secret := fake("sk-", "ant-", strings.Repeat("Qw3_", 10))
	raw := []byte("{\"b\" : 1.50, \"a\":\"keep <&> \\u00e7\",\n \"cmd\": \"ANTHROPIC_API_KEY=" + secret + " claude\", \"a\": 2,\"n\":[true,null]}")
	out, findings, err := r.JSON(raw)
	if err != nil || len(findings) != 1 {
		t.Fatalf("%v %+v", err, findings)
	}
	want := bytes.Replace(raw, []byte(secret), []byte("[REDACTED:anthropic_key:"+findings[0].Fingerprint+"]"), 1)
	if !bytes.Equal(out, want) {
		t.Fatalf("bytes outside the secret changed:\n got %s\nwant %s", out, want)
	}
	if !json.Valid(out) {
		t.Fatal("invalid JSON after redaction")
	}
	again, more, _ := r.JSON(out)
	if len(more) != 0 || !bytes.Equal(again, out) {
		t.Fatal("redaction is not idempotent")
	}
	clean := []byte(`{"x" :  "nothing here", "y":[1,2]}`)
	if same, f, _ := r.JSON(clean); len(f) != 0 || &same[0] != &clean[0] {
		t.Fatal("clean payload was copied or changed")
	}
	// Secrets in keys and with escapes are found too.
	escaped := []byte(`{"` + secret + `":"x\"y ` + fake("AK", "IA", "ZXCVBNMASDFGHJKL") + `"}`)
	if out, f, _ := r.JSON(escaped); len(f) != 2 || !json.Valid(out) || bytes.Contains(out, []byte(secret)) {
		t.Fatalf("keys/escapes: %s %+v", out, f)
	}
}

func TestConfiguration(t *testing.T) {
	if _, err := New([]byte("short"), nil); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := New(key, []string{"nope"}); err == nil {
		t.Fatal("unknown detector accepted")
	}
	r, _ := New(key, []string{"credential_assignment"})
	if _, f := r.Text("DB_PASSWORD=" + fake("hunter", "2-Prod-77")); len(f) != 0 {
		t.Fatal("disabled detector ran")
	}
	if _, _, err := r.JSON([]byte("{bad")); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func FuzzJSON(f *testing.F) {
	f.Add([]byte(`{"a":"DB_PASSWORD=` + fake("hunter", "2-Prod-77") + `"}`))
	f.Add([]byte(`["\u0000\\\"", 1e9, {"k":{"k":"v"}}]`))
	r, _ := New(key, nil)
	f.Fuzz(func(t *testing.T, raw []byte) {
		out, findings, err := r.JSON(raw)
		if err != nil {
			return
		}
		if !json.Valid(out) {
			t.Fatalf("redaction produced invalid JSON from %q: %q", raw, out)
		}
		if len(findings) == 0 && !bytes.Equal(out, raw) {
			t.Fatal("changed bytes without findings")
		}
		if again, more, _ := r.JSON(out); len(more) != 0 || !bytes.Equal(again, out) {
			t.Fatalf("not idempotent: %q -> %q -> %q", raw, out, again)
		}
	})
}
