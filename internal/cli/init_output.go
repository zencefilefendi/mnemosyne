package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/grahamhelton/atel/internal/adapters"
	"github.com/grahamhelton/atel/internal/model"
	"github.com/mattn/go-isatty"
)

func terminalColor(out io.Writer) bool {
	f, ok := out.(*os.File)
	return ok && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && isatty.IsTerminal(f.Fd())
}

func renderInit(p model.Project, setup adapters.SetupResult, color bool) string {
	style := func(code, s string) string {
		if !color {
			return s
		}
		return "\x1b[" + code + "m" + s + "\x1b[0m"
	}
	command := func(s string) string { return style("36", s) }
	var b strings.Builder
	row := func(label, value string) {
		fmt.Fprintf(&b, "  %-12s%s\n", label, value)
	}
	root := p.Root
	if cwd, err := os.Getwd(); err == nil && cwd == root {
		root = filepath.Base(root)
	}
	fmt.Fprintf(&b, "\n%s %s  %s\n\n", style("32", "✓"), style("1", "atel initialized"), terminalText(root, false))
	row("Database", ".atel/events.sqlite")
	row("Git ignore", ".atel/")
	row("Agent skill", setup.Skill)
	if len(setup.Agents) == 0 {
		fmt.Fprintf(&b, "\n%s No supported agents found on PATH.\n  Install Pi, omp or Codex, then rerun %s.\n\n", style("33", "!"), command("atel init"))
		return b.String()
	}
	row("Configured", style("32", strings.Join(setup.Agents, ", ")))
	fmt.Fprintf(&b, "\n%s Recordings are not redacted and may contain secrets.\n", style("1;33", "Warning:"))
	fmt.Fprintf(&b, "\n%s\n  Start a new agent session in this project.\n", style("1", "Next steps"))
	if slices.Contains(setup.Agents, "codex") {
		fmt.Fprintf(&b, "  In Codex, use %s to review and trust the hooks.\n", command("/hooks"))
	}
	fmt.Fprintf(&b, "  Run %s to check that recording started.\n\n", command("atel sessions"))
	return b.String()
}
