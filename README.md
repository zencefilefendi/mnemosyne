# Mnemosyne

**Project-local, forensic-grade telemetry for coding agents, stored in SQLite.**

> Mnemosyne (Μνημοσύνη) is the Titaness of memory, mother of the Muses.
> Agents forget; their projects should not.

Mnemosyne records what coding agents actually did in a project (prompts, tool
calls with their arguments and results, model usage) and keeps it next to the
code in `.mnemo/events.sqlite`. Any later agent or human can query it to find
failed tool usage, repeated manual workflows worth turning into deterministic
tools, and the exact evidence trail of a security engagement.

The CLI is `mnemo`.

## Status

Mnemosyne is a fork of [grahamhelton/atel](https://github.com/grahamhelton/atel)
(MIT). The upstream README and images are kept in [`docs/upstream/`](docs/upstream/README.md).
Development direction is in [ROADMAP.md](ROADMAP.md).

Supported harnesses today: Pi, omp, Codex. Claude Code support is next.

## Install

Requires Go 1.25.8+ (and Node 22.18+ to run the adapter tests).

```sh
go install ./cmd/mnemo
mnemo version
```

## Use

```sh
mnemo init                         # create .mnemo/, add it to .gitignore, attach adapters on PATH
mnemo run -- pi                    # or start pi / omp / codex normally after init
mnemo sessions                     # list recorded executions
mnemo summary SESSION_ID
mnemo timeline --session SESSION_ID
mnemo actions --search "python3 -c"
mnemo action --input --output ACTION_ID
mnemo cost --session SESSION_ID --group-by model
mnemo scope create assessment-1    # freeze a review boundary
mnemo doctor
mnemo skill                        # guide for agents
```

## Warning

Recordings contain prompts, source code, and possibly credentials. Never commit
`.mnemo/`. Secret redaction, tamper-evident hash chains and retention policies
are on the roadmap but **not implemented yet**.

## Development

```sh
scripts/check.sh                 # full gate: gofmt, vet, race tests, node adapters, staticcheck, govulncheck, fuzz
FUZZTIME=60s scripts/check.sh    # longer fuzzing
go test -run ^$ -bench QueriesAtScale ./internal/store
```

The GitHub workflow is manual-only for now; `scripts/check.sh` is the gate before every push.

## License

MIT. See [LICENSE](LICENSE). Original work © Graham Helton.
