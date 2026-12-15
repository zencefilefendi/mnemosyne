package main

import (
	"os"
	"runtime/debug"

	"github.com/zencefilefendi/mnemosyne/internal/cli"
)

// Set by release builds: -ldflags "-X main.version=... -X main.commit=... -X main.date=...".
var version, commit, date = "", "", ""

// buildVersion falls back to what the Go toolchain embeds, so
// `go install github.com/zencefilefendi/mnemosyne/cmd/mnemo@v0.1.0` and
// source builds still report something verifiable.
func buildVersion() string {
	v, c, d := version, commit, date
	if info, ok := debug.ReadBuildInfo(); ok {
		if v == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			v = info.Main.Version
		}
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				if c == "" {
					c = s.Value
				}
			case "vcs.time":
				if d == "" {
					d = s.Value
				}
			}
		}
	}
	if v == "" {
		v = "dev"
	}
	if len(c) > 12 && commit == "" {
		c = c[:12]
	}
	if c != "" {
		v += " (" + c
		if d != "" {
			v += ", " + d
		}
		v += ")"
	}
	return v
}

func main() { os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, buildVersion())) }
