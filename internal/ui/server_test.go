package ui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/adapters"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

func fixture(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	if _, err := store.Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"hook_event_name":"UserPromptSubmit","session_id":"conv","prompt":"<script>alert(1)</script>"}`,
		`{"hook_event_name":"PreToolUse","session_id":"conv","tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"curl https://api.target.com/<img src=x onerror=alert(1)>"}}`,
		`{"hook_event_name":"PostToolUseFailure","session_id":"conv","tool_name":"Bash","tool_use_id":"t1","tool_input":{"command":"curl https://api.target.com/"},"error":"boom"}`,
	} {
		in, err := adapters.Normalize("claude", "", []byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.RecordSource(ctx, in, store.SourceLifecycle{}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	server, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	return server, ts
}

func get(t *testing.T, url, host, token string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if host != "" {
		req.Host = host
	}
	if token != "" {
		req.Header.Set("X-Mnemo-Token", token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res, string(body)
}

func TestUIRequiresTokenLoopbackHostAndGET(t *testing.T) {
	server, ts := fixture(t)
	if res, _ := get(t, ts.URL+"/api/sessions", "", ""); res.StatusCode != 401 {
		t.Fatalf("no token: %d", res.StatusCode)
	}
	if res, _ := get(t, ts.URL+"/api/sessions", "", "wrong"); res.StatusCode != 401 {
		t.Fatalf("wrong token: %d", res.StatusCode)
	}
	if res, _ := get(t, ts.URL+"/?token=", "", ""); res.StatusCode != 401 {
		t.Fatalf("page without token: %d", res.StatusCode)
	}
	if res, _ := get(t, ts.URL+"/api/sessions", "evil.example.com", server.Token()); res.StatusCode != 403 {
		t.Fatalf("DNS rebinding host accepted: %d", res.StatusCode)
	}
	res, err := http.Post(ts.URL+"/api/sessions?token="+server.Token(), "application/json", strings.NewReader("{}"))
	if err != nil || res.StatusCode != 405 {
		t.Fatalf("write method: %v %v", res.StatusCode, err)
	}
}

func TestUIPageNonceAndAPI(t *testing.T) {
	server, ts := fixture(t)
	res, page := get(t, ts.URL+"/?token="+server.Token(), "", "")
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	csp := res.Header.Get("Content-Security-Policy")
	nonce := regexp.MustCompile(`'nonce-([0-9a-f]+)'`).FindStringSubmatch(csp)
	if nonce == nil || strings.Contains(csp, "unsafe-inline'; connect") && strings.Contains(csp, "script-src 'unsafe-inline'") {
		t.Fatalf("csp: %s", csp)
	}
	if strings.Count(page, `<script nonce="`+nonce[1]+`">`) != 1 || strings.Count(page, "<script") != 1 {
		t.Fatal("page script does not carry the CSP nonce")
	}
	if !strings.Contains(page, "textContent only") {
		t.Fatal("unexpected page")
	}
	_, body := get(t, ts.URL+"/api/sessions", "", server.Token())
	var sessions []model.Session
	if err := json.Unmarshal([]byte(body), &sessions); err != nil || len(sessions) != 1 {
		t.Fatalf("sessions: %s", body)
	}
	id := sessions[0].ID
	for _, path := range []string{"/api/project", "/api/sessions/" + id + "/summary", "/api/sessions/" + id + "/timeline", "/api/actions?search=curl", "/api/loops", "/api/patterns", "/api/errors", "/api/anomalies", "/api/targets", "/api/verify"} {
		res, body := get(t, ts.URL+path, "", server.Token())
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/json" {
			t.Fatalf("%s: %d %s", path, res.StatusCode, body)
		}
		// Recorded markup is data: JSON-escaped, never served as HTML.
		if strings.Contains(body, "<script>") || strings.Contains(body, "<img") {
			t.Fatalf("%s returned raw markup: %s", path, body)
		}
	}
	_, body = get(t, ts.URL+"/api/targets", "", server.Token())
	if !strings.Contains(body, "api.target.com") {
		t.Fatalf("targets: %s", body)
	}
	// The failure's error text ("boom") is one root cause; the curl host is
	// new for the only execution, so it is listed even without statistics.
	_, body = get(t, ts.URL+"/api/errors", "", server.Token())
	if !strings.Contains(body, `"template":"boom"`) || !strings.Contains(body, `"failures":1`) {
		t.Fatalf("errors: %s", body)
	}
	_, body = get(t, ts.URL+"/api/anomalies", "", server.Token())
	if !strings.Contains(body, `"enough_sessions_for_statistics":false`) {
		t.Fatalf("anomalies: %s", body)
	}
	if res, _ := get(t, ts.URL+"/api/sessions/missing/summary", "", server.Token()); res.StatusCode != 404 {
		t.Fatalf("missing session: %d", res.StatusCode)
	}
}

func TestDashboardAggregates(t *testing.T) {
	server, ts := fixture(t)
	res, body := get(t, ts.URL+"/api/dashboard", "", server.Token())
	if res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	var d struct {
		Actions struct {
			Total, Failed int
		} `json:"actions"`
		Executions struct {
			Total     int            `json:"total"`
			ByHarness map[string]int `json:"by_harness"`
		} `json:"executions"`
		Activity  []map[string]any `json:"activity"`
		Tools     []map[string]any `json:"tools"`
		Errors    []map[string]any `json:"errors"`
		Integrity struct {
			Intact bool `json:"intact"`
			Events int  `json:"events"`
		} `json:"integrity"`
		Cost map[string]any `json:"cost"`
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	if d.Actions.Total != 1 || d.Actions.Failed != 1 || d.Executions.Total != 1 || d.Executions.ByHarness["claude"] != 1 ||
		len(d.Activity) != 1 || len(d.Tools) != 1 || len(d.Errors) != 1 || !d.Integrity.Intact || d.Integrity.Events != 3 || d.Cost["total"] == nil {
		t.Fatalf("dashboard: %s", body)
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "<img") {
		t.Fatalf("raw markup in dashboard JSON: %s", body)
	}
}

func TestDashboardScope(t *testing.T) {
	server, ts := fixture(t)
	for _, c := range []struct {
		query string
		code  int
		want  string
	}{
		{"?days=7&harness=claude", 200, `"total":1`},
		{"?days=7", 200, `"harnesses":["claude"]`},
		{"?harness=pi", 404, ""},
		{"?days=-1", 400, ""},
		{"?days=x", 400, ""},
	} {
		res, body := get(t, ts.URL+"/api/dashboard"+c.query, "", server.Token())
		if res.StatusCode != c.code || !strings.Contains(body, c.want) {
			t.Fatalf("%s: %d %s", c.query, res.StatusCode, body)
		}
	}
	_, body := get(t, ts.URL+"/api/dashboard", "", server.Token())
	if !strings.Contains(body, `"by_harness":[`) { // fixture has no usage: the list is present and empty
		t.Fatalf("cost by harness: %s", body)
	}
}
