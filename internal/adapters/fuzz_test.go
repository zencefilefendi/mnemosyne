package adapters

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Normalize indexes producer metadata but must never alter or drop the payload.
func FuzzNormalize(f *testing.F) {
	for _, seed := range []string{
		`{"type":"tool_call","toolCallId":"a","toolName":"bash","input":{"command":"ls"}}`,
		`{"hook_event_name":"PreToolUse","session_id":"s","tool_use_id":"t","tool_name":"Bash"}`,
		`{"event":{"type":"message_end"},"source_session_id":"x","agent_id":"y"}`,
		`{"type":"item.started","item":{"type":"command_execution","id":"i","command":"pwd"}}`,
		`{"timestamp":"not-a-time","type":1}`, `[]`, `null`, `{}`,
		`{"hook_event_name":"AfterTool","session_id":"g","tool_name":"read_file","tool_input":{},"tool_response":{"error":{"message":"x"}}}`,
		`{"type":"tool.execute.before","sessionID":"o","callID":"c","tool":"bash","args":{"command":"ls"}}`,
	} {
		for _, harness := range []string{"pi", "omp", "codex", "claude", "gemini", "opencode", "custom"} {
			f.Add(harness, seed)
		}
	}
	f.Fuzz(func(t *testing.T, harness, raw string) {
		in, err := Normalize(harness, "session", []byte(raw))
		if err != nil {
			return
		}
		if !bytes.Equal(in.Payload, []byte(raw)) {
			t.Fatalf("payload changed: %q -> %q", raw, in.Payload)
		}
		if !json.Valid(in.Payload) {
			t.Fatalf("accepted invalid JSON %q", raw)
		}
	})
}

// Hook merging must preserve foreign handlers and remain idempotent.
func FuzzCleanGroups(f *testing.F) {
	for _, seed := range []string{
		`[]`, `[{"hooks":[]}]`,
		`[{"matcher":"x","hooks":[{"type":"command","command":"echo hi"}]}]`,
		`[{"hooks":[{"type":"command","command":": mnemo-adapter=1; x"},{"type":"command","command":"keep"}]}]`,
		`[{"hooks":null}]`, `[null]`, `{}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		once, err := cleanGroups(json.RawMessage(raw))
		if err != nil {
			return
		}
		encoded, err := json.Marshal(once)
		if err != nil {
			t.Fatal(err)
		}
		twice, err := cleanGroups(encoded)
		if err != nil {
			t.Fatalf("cleaned output rejected: %v", err)
		}
		again, _ := json.Marshal(twice)
		if !bytes.Equal(encoded, again) {
			t.Fatalf("not idempotent: %s -> %s", encoded, again)
		}
		var groups []map[string]json.RawMessage
		_ = json.Unmarshal(again, &groups)
		for _, g := range groups {
			var handlers []map[string]json.RawMessage
			_ = json.Unmarshal(g["hooks"], &handlers)
			for _, h := range handlers {
				if ownedHook(h) {
					t.Fatalf("owned hook survived cleaning: %s", again)
				}
			}
		}
	})
}

// A recording of any shape must import without panicking, as events the
// recorder accepts, with each call ID started and finished at most once.
func FuzzGeminiRecording(f *testing.F) {
	for _, seed := range []string{
		`{"sessionId":"s"}` + "\n" + `{"id":"u","timestamp":"2026-12-10T10:00:00Z","type":"user","content":"hi"}`,
		`{"sessionId":"s"}` + "\n" + `{"id":"m","timestamp":"2026-12-10T10:00:00Z","type":"gemini","toolCalls":[{"id":"c","name":"t","args":{},"status":"error","result":[{"functionResponse":{"response":{"error":"x"}}}]}],"tokens":{"input":1}}`,
		`{"$set":{"a":1}}`, `not json`, "",
		`{"sessionId":"s"}` + "\n" + `{"id":"m1","timestamp":"2026-12-10T10:00:00Z","type":"gemini","toolCalls":[{"id":"dup","name":"t","status":"success"}]}` +
			"\n" + `{"id":"m2","timestamp":"2026-12-10T10:00:01Z","type":"gemini","toolCalls":[{"id":"dup","name":"t","status":"error"}]}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data string) {
		path := filepath.Join(t.TempDir(), "session-x.jsonl")
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		rec, err := ReadGeminiRecording(path)
		if err != nil {
			return
		}
		seen := map[string]bool{}
		for _, in := range rec.Inputs {
			if _, err := Normalize("gemini", "session", in.Payload); err != nil {
				t.Fatalf("imported event rejected: %v %s", err, in.Payload)
			}
			if in.ToolCallID != "" {
				key := in.Type + "\x00" + in.ToolCallID
				if seen[key] {
					t.Fatalf("call %q has two %s events", in.ToolCallID, in.Type)
				}
				seen[key] = true
			}
		}
	})
}
