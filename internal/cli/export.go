package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/zencefilefendi/mnemosyne/internal/checkpoint"
	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/merkle"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/store"
)

// exportHead is the first line of a JSONL export.
type exportHead struct {
	Kind      string `json:"kind"`
	Version   int    `json:"version"`
	ProjectID string `json:"project_id"`
	TreeSize  uint64 `json:"tree_size"`
	Root      string `json:"root"`
}

// exportEvent is one event line. The payload travels as base64 of its exact
// bytes: re-encoding JSON (even compacting it) would change its digest.
type exportEvent struct {
	Kind          string      `json:"kind"`
	LeafIndex     uint64      `json:"leaf_index"`
	Event         model.Event `json:"event"`
	PayloadSHA256 string      `json:"payload_sha256"`
	Pruned        bool        `json:"pruned"`
	Payload       string      `json:"payload_base64"`
}

func (a *App) export(ctx context.Context, args []string) error {
	f := a.flags("export")
	format := f.String("format", "jsonl", "jsonl (verifiable log) or otlp (OpenTelemetry traces, JSON)")
	output := f.String("output", "-", "new file to write (created 0600, never overwritten) or - for stdout")
	var sessions executionFlags
	f.Var(&sessions, "session", "otlp: execution ID to export (repeatable; default all)")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 0 || (*format != "jsonl" && *format != "otlp") || (*format == "jsonl" && len(sessions) > 0) {
		return usage("export [--format jsonl|otlp] [--session ID ...] [--output FILE]; jsonl always exports the whole log")
	}
	s, err := a.open(ctx, false)
	if err != nil {
		return err
	}
	defer s.Close()
	var w io.Writer = a.out
	var file *os.File
	if *output != "-" {
		if file, err = os.OpenFile(*output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err != nil {
			return err
		}
		w = file
	}
	buf := bufio.NewWriterSize(w, 1<<20)
	switch *format {
	case "jsonl":
		err = exportJSONL(ctx, s, buf)
	case "otlp":
		err = exportOTLP(ctx, s, buf, sessions, a.version)
	}
	if err == nil {
		err = buf.Flush()
	}
	if file != nil {
		if err == nil {
			err = file.Sync()
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(*output)
		}
	}
	return err
}

func exportJSONL(ctx context.Context, s *store.Store, w *bufio.Writer) error {
	// The head is known only once the snapshot is read, but it is the first
	// line: events stream to a private spill file, then follow the head.
	spill, err := os.CreateTemp("", "mnemo-export-")
	if err != nil {
		return err
	}
	defer os.Remove(spill.Name())
	defer spill.Close()
	sw := bufio.NewWriterSize(spill, 1<<20)
	enc := json.NewEncoder(sw)
	projectID, head, err := s.ExportLog(ctx, func(le store.LeafEvent) error {
		payload := le.Event.Payload
		le.Event.Payload = nil
		return enc.Encode(exportEvent{Kind: "event", LeafIndex: le.LeafIndex, Event: le.Event, PayloadSHA256: le.PayloadSHA256,
			Pruned: le.Pruned, Payload: base64.StdEncoding.EncodeToString(payload)})
	})
	if err != nil {
		return err
	}
	if err := sw.Flush(); err != nil {
		return err
	}
	if err := json.NewEncoder(w).Encode(exportHead{Kind: "tree_head", Version: 1, ProjectID: projectID, TreeSize: head.Size, Root: head.RootHex()}); err != nil {
		return err
	}
	if _, err := spill.Seek(0, io.SeekStart); err != nil {
		return err
	}
	_, err = io.Copy(w, spill)
	return err
}

func (a *App) verifyExport(ctx context.Context, args []string) error {
	f := a.flags("verify-export")
	checkpointPath := f.String("checkpoint", "", "also check this signed tree head against the exported log")
	if err := parse(f, args); err != nil {
		return err
	}
	if f.NArg() != 1 {
		return usage("verify-export FILE [--checkpoint FILE]")
	}
	file, err := os.Open(f.Arg(0))
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 256<<20)
	invalid := func(format string, args ...any) error {
		return fmt.Errorf(format+": %w", append(args, model.ErrConflict)...)
	}
	if !scanner.Scan() {
		return invalid("export is empty")
	}
	var head exportHead
	if err := strictJSON(scanner.Bytes(), &head); err != nil || head.Kind != "tree_head" || head.Version != 1 {
		return invalid("export does not start with a version 1 tree head")
	}
	root, err := hexHash(head.Root)
	if err != nil {
		return err
	}
	var leaves []merkle.Hash
	pruned := 0
	for scanner.Scan() {
		var ev exportEvent
		if err := strictJSON(scanner.Bytes(), &ev); err != nil || ev.Kind != "event" {
			return invalid("line %d is not an event", len(leaves)+2)
		}
		if ev.LeafIndex != uint64(len(leaves)) {
			return invalid("leaf %d appears at position %d", ev.LeafIndex, len(leaves))
		}
		digest, err := hex.DecodeString(ev.PayloadSHA256)
		if err != nil || len(digest) != 32 {
			return invalid("event %s has a malformed payload digest", ev.Event.ID)
		}
		payload, err := base64.StdEncoding.DecodeString(ev.Payload)
		if err != nil {
			return invalid("event %s has a malformed payload", ev.Event.ID)
		}
		if ev.Pruned {
			// A pruned event can only hide its content, never replace it.
			if string(payload) != string(store.PrunedPayload) {
				return invalid("event %s is marked pruned but carries content", ev.Event.ID)
			}
			pruned++
		} else if sum := sha256.Sum256(payload); hex.EncodeToString(sum[:]) != ev.PayloadSHA256 {
			return invalid("event %s: payload does not match its committed digest", ev.Event.ID)
		}
		leaves = append(leaves, store.EventLeaf(head.ProjectID, ev.Event, digest))
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if uint64(len(leaves)) != head.TreeSize {
		return invalid("export has %d events, its tree head %d", len(leaves), head.TreeSize)
	}
	if merkle.Root(leaves) != root {
		return invalid("events do not hash to the exported root")
	}
	result := map[string]any{"verified": true, "tree_size": head.TreeSize, "root": head.Root, "project_id": head.ProjectID, "pruned": pruned}
	text := fmt.Sprintf("Export verified: %d events (%d pruned) hash to root %s\n", head.TreeSize, pruned, head.Root)
	if *checkpointPath != "" {
		data, err := os.ReadFile(*checkpointPath)
		if err != nil {
			return err
		}
		c, err := checkpoint.Parse(data)
		if err != nil {
			return err
		}
		if problem := checkHead(c, head.ProjectID, leaves, nil); problem != "" {
			return invalid("signed tree head: %s", problem)
		}
		result["checkpoint"] = map[string]any{"tree_size": c.TreeSize, "signer": c.PublicKey}
		text += fmt.Sprintf("Signed tree head of size %d is a prefix of this log (signer %s)\n", c.TreeSize, c.PublicKey)
	}
	return a.print(result, text)
}

func strictJSON(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}

// OpenTelemetry (OTLP/JSON) with the GenAI semantic conventions: each
// execution is a trace whose root span is invoke_agent; tool actions are
// execute_tool spans and model responses chat spans. IDs are derived from
// Mnemosyne IDs, so re-exporting yields the same trace.

type otlpValue map[string]any

type otlpAttr struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

type otlpSpan struct {
	TraceID      string         `json:"traceId"`
	SpanID       string         `json:"spanId"`
	ParentSpanID string         `json:"parentSpanId,omitempty"`
	Name         string         `json:"name"`
	Kind         int            `json:"kind"`
	Start        string         `json:"startTimeUnixNano"`
	End          string         `json:"endTimeUnixNano"`
	Attributes   []otlpAttr     `json:"attributes"`
	Status       map[string]any `json:"status,omitempty"`
}

const (
	otlpInternal = 1
	otlpClient   = 3
	otlpOK       = 1
	otlpError    = 2
)

func otlpID(kind, id string, size int) string {
	sum := sha256.Sum256([]byte("mnemosyne-otlp\x00" + kind + "\x00" + id))
	return hex.EncodeToString(sum[:size])
}

func str(key, v string) otlpAttr { return otlpAttr{key, otlpValue{"stringValue": v}} }
func integer(key string, v int64) otlpAttr {
	return otlpAttr{key, otlpValue{"intValue": strconv.FormatInt(v, 10)}}
}

func unixNano(t string) (int64, bool) {
	parsed, err := time.Parse(time.RFC3339Nano, t)
	if err != nil {
		return 0, false
	}
	return parsed.UnixNano(), true
}

func exportOTLP(ctx context.Context, s *store.Store, w *bufio.Writer, only executionFlags, version string) error {
	project, err := s.Project(ctx)
	if err != nil {
		return err
	}
	var all []model.Session
	for before := ""; ; {
		page, err := s.Sessions(ctx, 10000, before)
		if err != nil {
			return err
		}
		all = append(all, page...)
		if len(page) < 10000 {
			break
		}
		before = page[len(page)-1].ID
	}
	want := map[string]bool{}
	for _, id := range only {
		want[id] = true
	}
	spans := []otlpSpan{}
	found := 0
	for _, session := range all {
		if len(want) > 0 && !want[session.ID] {
			continue
		}
		found++
		trace := otlpID("trace", session.ID, 16)
		root := otlpID("session", session.ID, 8)
		start, _ := unixNano(session.StartedAt)
		end := start
		if t, ok := unixNano(session.EndedAt); ok {
			end = t
		}
		widen := func(t int64) {
			if t > end {
				end = t
			}
		}
		for after := int64(0); ; {
			actions, err := s.Actions(ctx, model.ActionQuery{SessionID: session.ID, After: after, Limit: 10000})
			if err != nil {
				return err
			}
			for _, act := range actions {
				spans = append(spans, actionSpan(trace, root, act, widen))
			}
			if len(actions) < 10000 {
				break
			}
			after = actions[len(actions)-1].Sequence
		}
		snapshot, err := s.CostSnapshot(ctx, cost.Selection{SessionIDs: []string{session.ID}})
		if err != nil {
			return err
		}
		for _, r := range snapshot.Records {
			spans = append(spans, chatSpan(trace, root, r, widen))
		}
		attrs := []otlpAttr{str("gen_ai.operation.name", "invoke_agent"), str("gen_ai.agent.name", session.Harness),
			str("mnemosyne.session.id", session.ID), integer("mnemosyne.event_count", session.EventCount)}
		if session.SourceSessionID != "" {
			attrs = append(attrs, str("gen_ai.conversation.id", session.SourceSessionID))
		}
		status := map[string]any{}
		if session.ExitCode != nil {
			attrs = append(attrs, integer("process.exit.code", int64(*session.ExitCode)))
			status = map[string]any{"code": otlpOK}
			if *session.ExitCode != 0 {
				status = map[string]any{"code": otlpError, "message": fmt.Sprintf("exit code %d", *session.ExitCode)}
			}
		}
		spans = append(spans, otlpSpan{TraceID: trace, SpanID: root, Name: "invoke_agent " + session.Harness, Kind: otlpInternal,
			Start: strconv.FormatInt(start, 10), End: strconv.FormatInt(end, 10), Attributes: attrs, Status: status})
	}
	if len(want) > 0 && found != len(want) {
		return fmt.Errorf("execution not found: %w", model.ErrNotFound)
	}
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].TraceID != spans[j].TraceID {
			return spans[i].TraceID < spans[j].TraceID
		}
		return spans[i].Start < spans[j].Start
	})
	doc := map[string]any{"resourceSpans": []any{map[string]any{
		"resource": map[string]any{"attributes": []otlpAttr{str("service.name", "mnemosyne"), str("service.version", version),
			str("mnemosyne.project.id", project.ID)}},
		"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "mnemosyne", "version": version}, "spans": spans}},
	}}}
	return json.NewEncoder(w).Encode(doc)
}

func actionSpan(trace, parent string, act model.Action, widen func(int64)) otlpSpan {
	first := act.FirstObserved
	if act.Started != nil {
		first = *act.Started
	}
	start, _ := unixNano(first.ReceivedAt)
	end := start
	if act.Result != nil {
		if t, ok := unixNano(act.Result.ReceivedAt); ok && t >= start {
			end = t
		}
	}
	widen(end)
	attrs := []otlpAttr{str("gen_ai.operation.name", "execute_tool"), str("gen_ai.tool.name", act.ToolName),
		str("mnemosyne.action.id", act.ID), str("mnemosyne.action.state", act.State)}
	if act.ToolCallID != "" {
		attrs = append(attrs, str("gen_ai.tool.call.id", act.ToolCallID))
	}
	if act.AgentID != "" {
		attrs = append(attrs, str("gen_ai.agent.id", act.AgentID))
	}
	if act.ReportedDurationMS != nil {
		attrs = append(attrs, otlpAttr{"mnemosyne.reported_duration_ms", otlpValue{"doubleValue": *act.ReportedDurationMS}})
	}
	status := map[string]any{}
	failed := act.ToolError != nil && *act.ToolError
	if act.ExitCode != nil {
		attrs = append(attrs, integer("process.exit.code", int64(*act.ExitCode)))
		failed = failed || *act.ExitCode != 0
	}
	if failed {
		attrs = append(attrs, str("error.type", "tool_error"))
		status = map[string]any{"code": otlpError}
	} else if act.Result != nil {
		status = map[string]any{"code": otlpOK}
	}
	return otlpSpan{TraceID: trace, SpanID: otlpID("action", act.ID, 8), ParentSpanID: parent, Name: "execute_tool " + act.ToolName,
		Kind: otlpInternal, Start: strconv.FormatInt(start, 10), End: strconv.FormatInt(end, 10), Attributes: attrs, Status: status}
}

func chatSpan(trace, parent string, r cost.Record, widen func(int64)) otlpSpan {
	end, _ := unixNano(r.ObservedAt)
	start := end
	for _, e := range r.Evidence {
		if t, ok := unixNano(e.ReceivedAt); ok && t < start {
			start = t
		}
	}
	widen(end)
	modelName := r.Model
	if modelName == "" {
		modelName = r.RequestedModel
	}
	attrs := []otlpAttr{str("gen_ai.operation.name", "chat"), str("mnemosyne.cost.scope", r.Scope), str("mnemosyne.cost.state", r.State)}
	for _, kv := range [][2]string{{"gen_ai.provider.name", r.Provider}, {"gen_ai.request.model", r.RequestedModel},
		{"gen_ai.response.model", r.Model}, {"gen_ai.response.id", r.ResponseID}, {"gen_ai.agent.id", r.AgentID}} {
		if kv[1] != "" {
			attrs = append(attrs, str(kv[0], kv[1]))
		}
	}
	if u := r.Usage; u != nil {
		for _, kv := range []struct {
			key string
			v   *int64
		}{{"gen_ai.usage.input_tokens", u.Input}, {"gen_ai.usage.output_tokens", u.Output},
			{"gen_ai.usage.cache_read.input_tokens", u.CacheRead}, {"gen_ai.usage.cache_creation.input_tokens", u.CacheWrite}} {
			if kv.v != nil {
				attrs = append(attrs, integer(kv.key, *kv.v))
			}
		}
	}
	return otlpSpan{TraceID: trace, SpanID: otlpID("response", r.ID, 8), ParentSpanID: parent, Name: "chat " + modelName,
		Kind: otlpClient, Start: strconv.FormatInt(start, 10), End: strconv.FormatInt(end, 10), Attributes: attrs}
}
