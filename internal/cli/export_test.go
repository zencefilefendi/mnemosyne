package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
)

func writeExport(t *testing.T, root string, args ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "export")
	mustInvoke(t, root, "", append([]string{"export", "--output", path}, args...)...)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("export file: %v %v", info, err)
	}
	return path
}

func TestJSONLExportVerifiesOfflineThroughPruneAndTamper(t *testing.T) {
	root := checkpointProject(t)
	mustInvoke(t, root, "", "checkpoint")
	signed, _ := filepath.Glob(filepath.Join(checkpoint.Dir(root), "*"))
	path := writeExport(t, root)
	if code, _, _ := invoke(t, root, "", "export", "--output", path); code == 0 {
		t.Fatal("export overwrote an existing file")
	}
	// Offline: no project, no database.
	out := mustInvoke(t, t.TempDir(), "", "verify-export", "--checkpoint", signed[0], path)
	if !strings.Contains(out, "Export verified: 4 events (0 pruned)") || !strings.Contains(out, "is a prefix of this log") {
		t.Fatal(out)
	}
	// Erased payloads still verify: the leaves commit to digests.
	mustInvoke(t, root, "", "prune", "--session", "exec")
	pruned := writeExport(t, root)
	if out := mustInvoke(t, t.TempDir(), "", "verify-export", "--checkpoint", signed[0], pruned); !strings.Contains(out, "(4 pruned)") {
		t.Fatal(out)
	}
	data, _ := os.ReadFile(path)
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	tamper := func(name string, edit func(map[string]any)) {
		t.Helper()
		var ev map[string]any
		json.Unmarshal(lines[2], &ev)
		edit(ev)
		changed, _ := json.Marshal(ev)
		copied := append([][]byte{}, lines...)
		copied[2] = changed
		bad := filepath.Join(t.TempDir(), name)
		os.WriteFile(bad, append(bytes.Join(copied, []byte("\n")), '\n'), 0600)
		if code, _, stderr := invoke(t, t.TempDir(), "", "verify-export", bad); code == 0 {
			t.Fatalf("%s: tampered export verified", name)
		} else if !strings.Contains(stderr, "mnemo:") {
			t.Fatalf("%s: %s", name, stderr)
		}
	}
	tamper("payload", func(ev map[string]any) { ev["payload_base64"] = "e30=" })
	tamper("metadata", func(ev map[string]any) { ev["event"].(map[string]any)["tool_name"] = "other" })
	tamper("prune-claim", func(ev map[string]any) { ev["pruned"] = true; ev["payload_base64"] = "e30=" })
	tamper("order", func(ev map[string]any) { ev["leaf_index"] = 0 })
	truncated := filepath.Join(t.TempDir(), "truncated")
	os.WriteFile(truncated, bytes.Join(lines[:len(lines)-1], []byte("\n")), 0600)
	if code, _, _ := invoke(t, t.TempDir(), "", "verify-export", truncated); code == 0 {
		t.Fatal("truncated export verified")
	}
	if code, _, _ := invoke(t, root, "", "export", "--format", "jsonl", "--session", "exec"); code != 2 {
		t.Fatal("jsonl is the whole log; a session filter must be refused")
	}
}

func TestOTLPExportFollowsGenAIConventions(t *testing.T) {
	root := analysisProject(t)
	path := writeExport(t, root, "--format", "otlp")
	var doc struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []otlpSpan `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	spans := doc.ResourceSpans[0].ScopeSpans[0].Spans
	roots, tools, failed := map[string]string{}, 0, 0
	for _, s := range spans {
		if len(s.TraceID) != 32 || len(s.SpanID) != 16 || s.Start > s.End && len(s.Start) >= len(s.End) {
			t.Fatalf("malformed span %+v", s)
		}
		if strings.HasPrefix(s.Name, "invoke_agent ") {
			roots[s.TraceID] = s.SpanID
		}
	}
	for _, s := range spans {
		if !strings.HasPrefix(s.Name, "execute_tool ") {
			continue
		}
		tools++
		if s.ParentSpanID != roots[s.TraceID] {
			t.Fatalf("tool span not under its execution: %+v", s)
		}
		attrs := map[string]string{}
		for _, a := range s.Attributes {
			if v, ok := a.Value["stringValue"].(string); ok {
				attrs[a.Key] = v
			}
		}
		if attrs["gen_ai.operation.name"] != "execute_tool" || attrs["gen_ai.tool.name"] == "" {
			t.Fatalf("attributes: %+v", attrs)
		}
		if s.Status["code"] == float64(otlpError) {
			failed++
		}
	}
	if len(roots) < 2 || tools == 0 || failed == 0 {
		t.Fatalf("roots %d tools %d failed %d", len(roots), tools, failed)
	}
	again := writeExport(t, root, "--format", "otlp")
	second, _ := os.ReadFile(again)
	if !bytes.Equal(data, second) {
		t.Fatal("OTLP export is not reproducible")
	}
	if code, _, _ := invoke(t, root, "", "export", "--format", "otlp", "--session", "missing"); code != 4 {
		t.Fatal("unknown execution must be not found")
	}
}
