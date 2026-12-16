package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type rpcReply struct {
	ID     json.RawMessage `json:"id"`
	Result struct {
		ProtocolVersion string `json:"protocolVersion"`
		Tools           []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"inputSchema"`
			Annotations map[string]any `json:"annotations"`
		} `json:"tools"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured map[string]any `json:"structuredContent"`
		IsError    bool           `json:"isError"`
	} `json:"result"`
	Error *rpcError `json:"error"`
}

// A scripted stdio session against a real project.
func mcpSession(t *testing.T, root string, lines ...string) []rpcReply {
	t.Helper()
	var out bytes.Buffer
	a := &App{in: strings.NewReader(strings.Join(lines, "\n") + "\n"), out: &out, err: &bytes.Buffer{}, version: "test", project: root}
	if err := a.serveMCP(context.Background(), a.in, &out); err != nil {
		t.Fatal(err)
	}
	var replies []rpcReply
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var r rpcReply
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("not one JSON message per line: %q", line)
		}
		replies = append(replies, r)
	}
	return replies
}

func TestMCPServesReadOnlyTools(t *testing.T) {
	root := analysisProject(t)
	replies := mcpSession(t, root,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sessions","arguments":{"limit":10}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"search_actions","arguments":{"search":"curl"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"summary","arguments":{"session_id":"--help"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"summary","arguments":{"session_id":"no-such-execution"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"sessions","arguments":{"limit":"ten"}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"sessions","arguments":{"project":"/etc"}}}`,
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"ingest"}}`,
		`{"jsonrpc":"2.0","id":10,"method":"resources/list"}`,
		`not json`,
		`{"jsonrpc":"2.0","id":11,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"verify"}}`,
		`{"jsonrpc":"2.0","id":13,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`,
	)
	if len(replies) != 14 { // the notification gets no reply
		t.Fatalf("%d replies", len(replies))
	}
	if replies[0].Result.ProtocolVersion != "2025-06-18" || replies[13].Result.ProtocolVersion != mcpLatestProtocol {
		t.Fatalf("version negotiation: %+v %+v", replies[0].Result, replies[13].Result)
	}
	tools := map[string]bool{}
	for _, tool := range replies[1].Result.Tools {
		tools[tool.Name] = true
		if tool.Annotations["readOnlyHint"] != true || tool.InputSchema["type"] != "object" {
			t.Fatalf("tool %s: %+v", tool.Name, tool)
		}
	}
	for _, want := range []string{"sessions", "search_actions", "action", "patterns", "errors", "anomalies", "verify"} {
		if !tools[want] {
			t.Fatalf("missing tool %s", want)
		}
	}
	if tools["ingest"] || tools["prune"] || tools["checkpoint"] {
		t.Fatal("a writing command is exposed")
	}
	if r := replies[2].Result; r.IsError || r.Structured == nil || !strings.Contains(r.Content[0].Text, "conv-") {
		t.Fatalf("sessions: %+v", r)
	}
	if r := replies[3].Result; r.IsError || !strings.Contains(r.Content[0].Text, "api.target.com") {
		t.Fatalf("search: %+v", r)
	}
	if replies[4].Error == nil || replies[4].Error.Code != -32602 {
		t.Fatalf("flag-like positional must be rejected: %+v", replies[4])
	}
	if r := replies[5].Result; !r.IsError || !strings.Contains(r.Content[0].Text, "not found") {
		t.Fatalf("missing execution is a tool error the model can read: %+v", r)
	}
	for i, code := range map[int]int{6: -32602, 7: -32602, 8: -32602, 9: -32601, 10: -32700} {
		if replies[i].Error == nil || replies[i].Error.Code != code {
			t.Fatalf("reply %d: want %d, got %+v", i, code, replies[i])
		}
	}
	if string(replies[10].ID) != "null" || replies[11].Error != nil {
		t.Fatalf("parse error id / ping: %+v %+v", replies[10], replies[11])
	}
	if r := replies[12].Result; r.IsError || r.Structured["tree_size"] == nil {
		t.Fatalf("verify: %+v", r)
	}
}

func TestMCPRejectsOversizedMessages(t *testing.T) {
	root := analysisProject(t)
	huge := `{"jsonrpc":"2.0","id":1,"method":"ping","params":{"x":"` + strings.Repeat("a", mcpMaxLine) + `"}}`
	replies := mcpSession(t, root, huge, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if len(replies) != 2 || replies[0].Error == nil || replies[0].Error.Code != -32600 || replies[1].Error != nil {
		t.Fatalf("%+v", replies)
	}
}

// targets reads only the project's own scope file; a model cannot name one.
func TestMCPTargetsUsesOnlyTheProjectScope(t *testing.T) {
	root := analysisProject(t)
	secret := filepath.Join(t.TempDir(), "creds.json")
	os.WriteFile(secret, []byte(`{"aws_secret_access_key":"x"}`), 0600)
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"targets","arguments":{"scope":"` + secret + `"}}}`
	if r := mcpSession(t, root, call); r[0].Error == nil || r[0].Error.Code != -32602 || strings.Contains(r[0].Error.Message, "aws") {
		t.Fatalf("scope path accepted: %+v", r[0])
	}
	plain := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"targets","arguments":{}}}`
	if r := mcpSession(t, root, plain); r[0].Result.IsError || strings.Contains(r[0].Result.Content[0].Text, "out_of_scope") {
		t.Fatalf("without a project scope: %+v", r[0].Result)
	}
	os.WriteFile(filepath.Join(root, ".mnemo", "scope.json"), []byte(`{"allow":["api.target.com"]}`), 0600)
	if r := mcpSession(t, root, plain); r[0].Result.IsError || !strings.Contains(r[0].Result.Content[0].Text, "out_of_scope") {
		t.Fatalf("project scope not applied: %+v", r[0].Result.Content)
	}
}
