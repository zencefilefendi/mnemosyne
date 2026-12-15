package store_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/cost"
	"github.com/zencefilefendi/mnemosyne/internal/model"
	"github.com/zencefilefendi/mnemosyne/internal/report"
)

func TestUnrepresentableNumbersRemainUnknown(t *testing.T) {
	ctx, _, s := project(t)
	in := model.Input{SessionID: "numbers", Harness: "omp", AdapterVersion: "1", Type: "tool_execution_end"}
	for _, raw := range []string{
		`{"exitCode":9223372036854775808,"details":{"wallTimeMs":1e400}}`,
		`{"exitCode":-9223372036854775809,"details":{"wallTimeMs":-1}}`,
	} {
		in.Payload = []byte(raw)
		if _, err := s.Record(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	in.Type, in.Payload = "capture.ended", []byte(`{"exit_code":9223372036854775808}`)
	if _, err := s.Record(ctx, in); err != nil {
		t.Fatal(err)
	}
	actions, err := s.Actions(ctx, model.ActionQuery{Limit: 10})
	if err != nil || len(actions) != 2 {
		t.Fatalf("actions: %+v %v", actions, err)
	}
	for _, a := range actions {
		if a.ExitCode != nil || a.ReportedDurationMS != nil {
			t.Fatalf("invented numeric metadata: %+v", a)
		}
	}
	r, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: in.SessionID})
	if err != nil || r.Execution.ExitCode != nil {
		t.Fatalf("exit: %+v %v", r.Execution, err)
	}
}

// A committed producer object must not prevent unrelated evidence from being
// read. Go and SQLite have different JSON depth and numeric representations.
func FuzzEvidenceProjections(f *testing.F) {
	for _, seed := range []string{
		`{"args":{"command":"hello"}}`, `{"args":1,"args":2}`,
		`{"exitCode":9223372036854775808}`, `{"details":{"wallTimeMs":1e400}}`,
		`{"message":{"role":"assistant","usage":{"input":1e99}}}`,
		`{"event":{"type":"message_end","message":{"usage":null}}}`,
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 65536 || !json.Valid([]byte(raw)) {
			t.Skip()
		}
		ctx, _, s := project(t)
		for _, typ := range []string{"tool_execution_end", "message_end"} {
			in := model.Input{SessionID: "fuzz", Harness: "omp", AdapterVersion: "1", Type: typ, Payload: []byte(raw)}
			if _, err := s.Record(ctx, in); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := s.Actions(ctx, model.ActionQuery{Limit: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.SessionReport(ctx, report.Query{IncludeEntries: true, SessionID: "fuzz", IncludeUsage: true}); err != nil {
			t.Fatal(err)
		}
	})
}

func BenchmarkRecord(b *testing.B) {
	ctx, _, s := project(b)
	in := input("bench")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := s.Record(ctx, in); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkProjection(b *testing.B) {
	for _, size := range []int{100, 1000, 5000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			ctx, _, s := project(b)
			in := model.Input{SessionID: "bench", Harness: "omp", AdapterVersion: "1", Type: "tool_execution_start", ToolName: "shell", Payload: []byte(`{"type":"tool_execution_start","args":{"command":"pwd"}}`)}
			for i := range size {
				in.ToolCallID = fmt.Sprint(i)
				if _, err := s.Record(ctx, in); err != nil {
					b.Fatal(err)
				}
			}
			b.Run("first_action", func(b *testing.B) {
				for b.Loop() {
					if _, err := s.Actions(ctx, model.ActionQuery{Limit: 1}); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("cost", func(b *testing.B) {
				for b.Loop() {
					if _, err := s.CostSnapshot(ctx, cost.Selection{}); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
