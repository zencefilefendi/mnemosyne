package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

// A realistic large tool result: 1 MiB of ordinary build output, no secrets.
func BenchmarkJSONLargeCleanPayload(b *testing.B) {
	line := "ok  \tgithub.com/example/project/internal/pkg\t0.523s\tcoverage: 84.0% of statements\n"
	payload, _ := json.Marshal(map[string]any{"tool_response": map[string]string{"stdout": strings.Repeat(line, 1<<20/len(line))}})
	r, _ := New(key, nil)
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		if _, f, err := r.JSON(payload); err != nil || len(f) != 0 {
			b.Fatal(err, f)
		}
	}
}
