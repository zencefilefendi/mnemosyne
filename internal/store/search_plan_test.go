package store

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

// Both search plans must return the same pages: the common-needle walk is an
// optimization of the rare-needle materialization, never a different answer.
func TestSearchPlansAgree(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := Init(ctx, root); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, root, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	commands := []string{"python3 -c 'x'", "ls -la", "go test ./...", "PYTHON3 -C upper", "echo python3"}
	for i := 0; i < 120; i++ {
		session := fmt.Sprint("s", i%3)
		call := fmt.Sprint("c", i)
		cmd := commands[i%len(commands)]
		for _, typ := range []string{"tool_execution_start", "tool_execution_end"} {
			payload := fmt.Sprintf(`{"type":%q,"toolCallId":%q,"toolName":"bash","args":{"command":%q},"result":"r%d","isError":%v}`, typ, call, cmd, i, i%7 == 0)
			if _, err := s.Record(ctx, model.Input{SessionID: session, Harness: "pi", AdapterVersion: "1", Type: typ, ToolCallID: call, ToolName: "bash", Payload: []byte(payload)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	queries := []model.ActionQuery{
		{Search: "python3", Limit: 7}, {Search: "python3", Limit: 7, After: 40}, {Search: "PYTHON3 -c", Limit: 50},
		{Search: "python3", SessionID: "s1", Limit: 5}, {Search: "go test", ThroughSequence: 100, Limit: 50},
		{Command: "ls -la", Limit: 10}, {Search: "nothing-matches", Limit: 5},
	}
	defer func(v int) { rareSearchMatches = v }(rareSearchMatches)
	run := func(threshold int) [][]model.Action {
		rareSearchMatches = threshold
		var out [][]model.Action
		for _, q := range queries {
			got, err := s.Actions(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, got)
		}
		return out
	}
	materialized, walked := run(1<<30), run(1)
	for i := range queries {
		if len(materialized[i]) == 0 && queries[i].Search != "nothing-matches" {
			t.Fatalf("query %d found nothing", i)
		}
		if !reflect.DeepEqual(materialized[i], walked[i]) {
			t.Fatalf("query %+v: plans differ\n%v\n%v", queries[i], materialized[i], walked[i])
		}
	}
}
