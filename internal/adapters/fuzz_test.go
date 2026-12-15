package adapters

import (
	"bytes"
	"encoding/json"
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
	} {
		for _, harness := range []string{"pi", "omp", "codex", "custom"} {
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
