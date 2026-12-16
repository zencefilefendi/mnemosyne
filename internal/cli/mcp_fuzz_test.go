package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

// Whatever a model sends, a tool's arguments become its own command, flags
// only as --known-name=value, and positionals that can never be read as
// flags: an MCP client cannot reach another command or option.
func FuzzMCPArgs(f *testing.F) {
	for _, seed := range []string{`{}`, `{"limit":5}`, `{"session":["a","--json"]}`, `{"session_id":"-x"}`,
		`{"search":"--project=/etc"}`, `{"threshold":1e308}`, `null`, `[]`, `{"unknown":1}`, `{"limit":"5"}`} {
		for i := range mcpTools {
			f.Add(i, seed)
		}
	}
	f.Fuzz(func(t *testing.T, index int, raw string) {
		if index < 0 || index >= len(mcpTools) {
			return
		}
		tool := mcpTools[index]
		args, err := tool.args(json.RawMessage(raw))
		if err != nil {
			return
		}
		if len(args) < len(tool.command) || strings.Join(args[:len(tool.command)], " ") != strings.Join(tool.command, " ") {
			t.Fatalf("%s: command changed: %q", tool.name, args)
		}
		flags := map[string]bool{}
		positionals := 0
		for _, p := range tool.params {
			if p.positional {
				positionals++
			} else {
				flags[p.flag] = true
			}
		}
		rest := args[len(tool.command):]
		for i, a := range rest {
			if i >= len(rest)-positionals {
				if a == "" || strings.HasPrefix(a, "-") {
					t.Fatalf("%s: positional %q can be read as a flag", tool.name, a)
				}
				continue
			}
			name, _, ok := strings.Cut(strings.TrimPrefix(a, "--"), "=")
			if !strings.HasPrefix(a, "--") || !ok || !flags[name] {
				t.Fatalf("%s: unexpected argument %q in %q", tool.name, a, args)
			}
		}
	})
}
