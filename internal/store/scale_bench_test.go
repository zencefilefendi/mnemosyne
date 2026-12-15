package store_test

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/report"
)

// Query cost as the event log grows. These numbers are the Faz 1 baseline:
// the action projection is recomputed per query, so latency scales with the
// whole log rather than with the result size.
func BenchmarkQueriesAtScale(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			ctx, _, s := project(b)
			for i := range size / 2 {
				call := fmt.Sprintf("call-%d", i)
				start := model.Input{SessionID: "bench", Harness: "pi", AdapterVersion: "1", Type: "tool_execution_start", ToolCallID: call, ToolName: "bash",
					Payload: []byte(fmt.Sprintf(`{"type":"tool_execution_start","toolCallId":%q,"toolName":"bash","args":{"command":"ls %d"}}`, call, i))}
				end := start
				end.Type = "tool_execution_end"
				end.Payload = []byte(fmt.Sprintf(`{"type":"tool_execution_end","toolCallId":%q,"toolName":"bash","result":{"content":[{"type":"text","text":"ok"}]},"isError":false}`, call))
				for _, in := range []model.Input{start, end} {
					if _, err := s.Record(ctx, in); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.Run("actions_search", func(b *testing.B) {
				for b.Loop() {
					if _, err := s.Actions(ctx, model.ActionQuery{Search: "ls 42", Limit: 5}); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("session_report", func(b *testing.B) {
				for b.Loop() {
					if _, err := s.SessionReport(ctx, report.Query{SessionID: "bench", IncludeUsage: true}); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

// Ingest cost must not grow with the size of the session it appends to.
func BenchmarkRecordIntoLargeSession(b *testing.B) {
	for _, size := range []int{100, 5000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			ctx, _, s := project(b)
			in := model.Input{SessionID: "bench", Harness: "pi", AdapterVersion: "1", Type: "tool_execution_start", ToolName: "bash",
				Payload: []byte(`{"type":"tool_execution_start","toolName":"bash","args":{"command":"ls"}}`)}
			for i := range size {
				in.ToolCallID = fmt.Sprint("seed-", i)
				if _, err := s.Record(ctx, in); err != nil {
					b.Fatal(err)
				}
			}
			n := 0
			for b.Loop() {
				n++
				in.ToolCallID = fmt.Sprint("loop-", n)
				if _, err := s.Record(ctx, in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkActionSearchLarge measures search on a large multi-session log.
// Seeding takes minutes, so it runs only with MNEMO_BENCH_EVENTS set, e.g.
// MNEMO_BENCH_EVENTS=100000 go test -run '^$' -bench ActionSearchLarge ./internal/store
func BenchmarkActionSearchLarge(b *testing.B) {
	total, _ := strconv.Atoi(os.Getenv("MNEMO_BENCH_EVENTS"))
	if total == 0 {
		b.Skip("set MNEMO_BENCH_EVENTS")
	}
	ctx, _, s := project(b)
	commands := []string{"ls -la", "go test ./...", "git status", "python3 -c 'print(1)'", "cat README.md", "rg TODO"}
	for i := range total / 2 {
		session := fmt.Sprint("session-", i/2000)
		call := fmt.Sprint("call-", i)
		command := fmt.Sprintf("%s #%d", commands[i%len(commands)], i)
		start := model.Input{SessionID: session, Harness: "claude", AdapterVersion: "1", Type: "PreToolUse", ToolCallID: call, ToolName: "Bash",
			Payload: []byte(fmt.Sprintf(`{"hook_event_name":"PreToolUse","tool_use_id":%q,"tool_name":"Bash","tool_input":{"command":%q}}`, call, command))}
		end := start
		end.Type = "PostToolUse"
		end.Payload = []byte(fmt.Sprintf(`{"hook_event_name":"PostToolUse","tool_use_id":%q,"tool_name":"Bash","tool_input":{"command":%q},"tool_response":{"stdout":"ok"}}`, call, command))
		batch := []model.Input{start, end}
		if i%2 == 1 { // one model response per two tool calls, as in real sessions
			id := fmt.Sprint("msg_", i)
			batch = append(batch, model.Input{SessionID: session, Harness: "claude", AdapterVersion: "1", Type: "assistant_usage", SourceEventID: id,
				Payload: []byte(fmt.Sprintf(`{"type":"assistant_usage","message_id":%q,"model":"claude-opus-5-5","usage":{"input_tokens":12,"output_tokens":340,"cache_read_input_tokens":40000,"cache_creation_input_tokens":0,"service_tier":"standard"}}`, id))})
		}
		for _, in := range batch {
			if _, err := s.Record(ctx, in); err != nil {
				b.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name string
		q    model.ActionQuery
	}{
		{"rare_search", model.ActionQuery{Search: "#4242", Limit: 5}},
		{"common_search", model.ActionQuery{Search: "python3 -c", Limit: 50}},
		{"first_page", model.ActionQuery{Limit: 50}},
		{"deep_page", model.ActionQuery{After: int64(total) - 200, Limit: 50}},
		{"tool_filter", model.ActionQuery{ToolName: "Bash", Limit: 50}},
		{"session_page", model.ActionQuery{SessionID: "session-7", Limit: 50}},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				if _, err := s.Actions(ctx, c.q); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("session_summary", func(b *testing.B) {
		for b.Loop() {
			if _, err := s.SessionReport(ctx, report.Query{SessionID: "session-7", IncludeUsage: true}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("project_cost", func(b *testing.B) {
		for b.Loop() {
			if _, err := s.CostSnapshot(ctx, cost.Selection{}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
