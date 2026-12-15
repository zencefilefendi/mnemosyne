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

Supported harnesses: Claude Code, Pi, omp, Codex.

## Install

**From a release** (macOS and Linux, amd64 and arm64): download the archive for
your platform from [Releases](https://github.com/zencefilefendi/mnemosyne/releases),
verify it, and put `mnemo` and `mnemo-hook` together on your `PATH`:

```sh
cosign verify-blob --certificate checksums.txt.pem --signature checksums.txt.sig \
  --certificate-identity-regexp 'https://github.com/zencefilefendi/mnemosyne/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com checksums.txt
sha256sum -c checksums.txt --ignore-missing
tar -xzf mnemosyne_*_$(uname -s | tr A-Z a-z)_*.tar.gz mnemo mnemo-hook && mv mnemo mnemo-hook ~/.local/bin/
```

Release builds are reproducible: building the tagged commit with the release
settings yields byte-identical binaries.

**From source** (Go 1.25.8+; Node 22.18+ only for the adapter tests):

```sh
go install github.com/zencefilefendi/mnemosyne/cmd/...@latest   # mnemo and mnemo-hook
mnemo version
```

`mnemo-hook` is the fast, SQLite-free hook receiver. When it is installed next
to `mnemo`, hooks spool each event durably (fsync + atomic rename) to
`.mnemo/spool/` and return; a background `mnemo drain` commits them exactly
once, in receipt order. Hooks never wait for the database, and an event a
hook acknowledged survives a recorder crash, a locked database, or power loss.
Without `mnemo-hook`, hooks fall back to writing SQLite directly.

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

## Web UI

```sh
mnemo ui     # prints http://127.0.0.1:PORT/?token=...
```

A read-only local interface: sessions, overview with API-equivalent cost,
timeline, action search with full input and output, struggles, recurring
workflows, network targets (classified by `.mnemo/scope.json` when present)
and the integrity chain status. It binds to loopback only, requires the
per-run token in the printed URL, rejects non-loopback Host headers (DNS
rebinding), and serves a nonce-based Content-Security-Policy; recorded text is
only ever inserted as text, never as HTML.

![Mnemosyne UI: the timeline of a recorded Claude Code session](docs/ui-timeline.png)

## Compare two runs

```sh
mnemo diff SESSION_A SESSION_B   # steps added (+), removed (-), and shared steps that got fixed or broke
```

## Import past conversations

Claude Code keeps every conversation as a transcript under `~/.claude/projects`.
`mnemo import claude` reconstructs the ones that ran in this project (or under
`--cwd DIR`) as the same events hooks record, so every analysis works on your
history from day one:

```sh
mnemo import claude --dry-run    # what would be imported
mnemo import claude              # prompts, tool calls and results, subagents, token usage
```

System prompts, thinking and assistant text are not imported, the same
boundary live capture keeps; credentials are redacted and events chained as
usual. Conversations already captured live are skipped, re-running adds only
new events, and a transcript modified in the last few minutes is treated as
still running and skipped unless `--include-active`.

## Analyze

```sh
mnemo loops                      # where an agent failed one kind of action repeatedly, and what finally worked
mnemo patterns                   # workflows recurring across sessions: deterministic-tool candidates
mnemo targets --scope roe.json   # hosts/IPs/URLs touched, checked against rules of engagement
mnemo targets --scope roe.json --fail-on-violation   # exit 5 on any out-of-scope or denied target
```

A rules-of-engagement file lists `allow` and `deny` rules (host, `*.domain`
for subdomains, IP, CIDR); deny wins and anything not allowed is out of scope.
Targets come from network programs (curl, ssh, nmap, nc, dig, git, sqlmap,
ffuf, ...), URLs in any tool input, and url/host fields of other tools. A
script's own connections are not observed.

## Claude Code

`mnemo init` (or `mnemo attach claude`) merges hooks into
`.claude/settings.local.json`, Claude Code's per-machine settings file, and adds
that file to `.gitignore`. Existing settings and hooks are preserved. Start a new
Claude Code session afterwards: hooks load at startup.

What is recorded: session start/end, prompts, every tool call with its input
and result (`PostToolUseFailure` is recorded as a tool error), subagents, and
per-response token usage read from the transcript, without message content. Costs are
priced from the embedded Anthropic catalog, including separate 5-minute and
1-hour cache writes; fast mode, US-only inference, web searches and priority
tier are disclosed as unpriced instead of being guessed.

A recorder failure never exits with status 2, which Claude Code would treat as
"block this tool call": capture can fail, but it cannot steer the agent.

## Security and integrity

**Redaction (on by default).** Before anything is stored or indexed, string
values are scanned for known credential formats (Anthropic, OpenAI, GitHub,
GitLab, AWS, Google, Slack, Stripe, npm, Hugging Face keys; private key
blocks; JWTs; bearer tokens; passwords in URLs; `password=`/`token=`-style
assignments whose value looks machine-generated). Each one is replaced by
`[REDACTED:<detector>:<fingerprint>]`, an HMAC under a per-project key in
`.mnemo/redaction.key`: equal secrets share a fingerprint, so reuse across
sessions stays visible, and the value cannot be recovered. Only the affected
JSON string is rewritten; every other payload byte is kept. Which detector
fired is recorded in `event_redactions`. Events captured before redaction
existed are not rewritten. Detectors favour precision, so redaction reduces
risk but does not make a recording safe to publish.

To store raw payloads, or to switch off one detector, write `.mnemo/policy.json`:

```json
{"redaction": {"enabled": true, "disabled_detectors": ["credential_assignment"]}}
```

**Tamper evidence.** Every event is linked into a SHA-256 chain bound to the
project. `mnemo verify` recomputes it and reports the first modified, deleted
or inserted event. A chain alone cannot reveal truncation or a chain rebuilt by
someone with write access, so `mnemo checkpoint` signs the current head with an
Ed25519 key kept outside the project (your config directory); `verify` then
checks every checkpoint. Copy checkpoint files somewhere the project owner
cannot rewrite.

Never commit `.mnemo/`.

## Development

```sh
scripts/check.sh                 # full gate: gofmt, vet, race tests, node adapters, staticcheck, govulncheck, fuzz
FUZZTIME=60s scripts/check.sh    # longer fuzzing
go test -run ^$ -bench QueriesAtScale ./internal/store
```

CI runs the same gate on GitHub; run `scripts/check.sh` before pushing.

## License

MIT. See [LICENSE](LICENSE). Original work © Graham Helton.
