package store_test

import (
	"fmt"
	"testing"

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
