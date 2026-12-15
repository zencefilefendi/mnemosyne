package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zencefilefendi/mnemosyne/internal/model"
)

func TestEventsThroughCLIPaginationAndReadOnly(t *testing.T) {
	root, proposal, start, result := actionFixture(t)
	database := filepath.Join(root, ".mnemo", "events.sqlite")
	before, err := os.ReadFile(database)
	if err != nil {
		t.Fatal(err)
	}
	through := strconv.FormatInt(result.Sequence, 10)
	var after int64
	var ids []string
	for {
		out := mustInvoke(t, root, "", "--json", "events", "--session", "execution", "--through", through, "--after", strconv.FormatInt(after, 10), "--limit", "1")
		var page []model.Event
		if err := json.Unmarshal([]byte(out), &page); err != nil {
			t.Fatal(err)
		}
		if page == nil {
			t.Fatalf("events must return an array: %q", out)
		}
		if len(page) == 0 {
			break
		}
		if len(page) != 1 || page[0].Sequence <= after || page[0].Sequence > result.Sequence {
			t.Fatalf("page crossed cursor or boundary: %+v", page)
		}
		ids = append(ids, page[0].ID)
		after = page[0].Sequence
	}
	if len(ids) != 3 || ids[0] != proposal.ID || ids[1] != start.ID || ids[2] != result.ID {
		t.Fatalf("bounded event pages: %+v", ids)
	}
	if out := mustInvoke(t, root, "", "--json", "events", "--through", through, "--after", strconv.FormatInt(result.Sequence+100, 10)); out != "[]\n" {
		t.Fatalf("after beyond boundary: %q", out)
	}
	var current, beyond []model.Event
	for _, test := range []struct {
		args []string
		rows *[]model.Event
	}{
		{[]string{"--json", "events"}, &current},
		{[]string{"--json", "events", "--through", "9223372036854775807"}, &beyond},
	} {
		if err := json.Unmarshal([]byte(mustInvoke(t, root, "", test.args...)), test.rows); err != nil {
			t.Fatal(err)
		}
	}
	if len(current) != 5 || len(beyond) != len(current) {
		t.Fatalf("future boundary changed current events: current=%+v beyond=%+v", current, beyond)
	}
	mustInvoke(t, root, "", "events", "--help")
	afterBytes, err := os.ReadFile(database)
	if err != nil || string(afterBytes) != string(before) {
		t.Fatalf("event reads/help changed database metadata: %v", err)
	}
}

func TestEventsThroughCLIRejectsInvalidBoundsWithoutState(t *testing.T) {
	root := t.TempDir()
	for _, through := range []string{"0", "-1", "bad", "9223372036854775808"} {
		code, out, stderr := invoke(t, root, "", "--json", "events", "--through", through)
		if code != 2 || out != "" || stderr == "" {
			t.Fatalf("invalid bound %q: code=%d out=%q err=%q", through, code, out, stderr)
		}
	}
	mustInvoke(t, root, "", "events", "--help")
	code, out, _ := invoke(t, root, "", "--json", "events", "--through", "1")
	if code != 4 || out != "" {
		t.Fatalf("valid bound on missing project: code=%d out=%q", code, out)
	}
	if _, err := os.Stat(filepath.Join(root, ".mnemo")); !os.IsNotExist(err) {
		t.Fatalf("bounded reads/help created state: %v", err)
	}
}
