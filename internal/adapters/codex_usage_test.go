package adapters

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Codex 0.15x writes token_usage_record without a model; the model is the
// one its turn_context selected, also when that context was read by an
// earlier harvest (kept with the cursor).
func TestCodexUsageTakesTheTurnModel(t *testing.T) {
	dir := t.TempDir()
	rollout := filepath.Join(dir, "rollout-x.jsonl")
	write := func(lines ...string) {
		f, _ := os.OpenFile(rollout, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		f.WriteString(strings.Join(lines, "\n") + "\n")
		f.Close()
	}
	write(`{"timestamp":"2026-12-10T10:00:00Z","type":"session_meta","payload":{"id":"th","model_provider":"openai","cwd":"/w"}}`,
		`{"timestamp":"2026-12-10T10:00:01Z","type":"turn_context","payload":{"turn_id":"t1","cwd":"/w","model":"gpt-5.6-terra"}}`)
	cursors := filepath.Join(dir, "cursors")
	inputs, commit, err := HarvestCodexUsage(rollout, cursors)
	if err != nil || len(inputs) != 0 {
		t.Fatal(inputs, err)
	}
	commit()
	write(`{"timestamp":"2026-12-10T10:00:02Z","type":"token_usage_record","payload":{"thread_id":"th","turn_id":"t1","response_id":"r1","usage":{"input_tokens":10,"cached_input_tokens":0,"output_tokens":1,"total_tokens":11}}}`)
	inputs, _, err = HarvestCodexUsage(rollout, cursors)
	if err != nil || len(inputs) != 1 {
		t.Fatal(inputs, err)
	}
	var u codexUsage
	json.Unmarshal(inputs[0].Payload, &u)
	if u.Model != "gpt-5.6-terra" || u.ModelSource != "turn_context" || u.Provider != "openai" {
		t.Fatalf("harvest: %+v", u)
	}
	rec, err := ReadCodexRollout(rollout)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, in := range rec.Inputs {
		if in.Type == CodexUsageType {
			json.Unmarshal(in.Payload, &u)
			found = u.Model == "gpt-5.6-terra" && u.ModelSource == "turn_context"
		}
	}
	if !found {
		t.Fatalf("import: %+v", rec.Inputs)
	}
}
