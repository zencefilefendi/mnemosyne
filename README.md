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

Supported harnesses: Claude Code, Gemini CLI, opencode, Pi, omp, Codex.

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

**With Homebrew** (macOS and Linux):

```sh
brew install zencefilefendi/tap/mnemosyne
```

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
Without `mnemo-hook`, hooks fall back to writing SQLite directly. The Pi and
omp extensions write the same spool files themselves and start a detached
drainer, so they never wait for the database either.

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
mnemo cost --group-by execution      # the whole project, one row per execution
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
workflows, error root causes, unusual executions, network targets (classified by `.mnemo/scope.json` when present)
and the evidence log status (size, Merkle root, signed tree heads). It binds to loopback only, requires the
per-run token in the printed URL, rejects non-loopback Host headers (DNS
rebinding), and serves a nonce-based Content-Security-Policy; recorded text is
only ever inserted as text, never as HTML.

It opens on a **project overview**:

- headline figures (executions, tool actions, failure rate, API-equivalent
  cost, and the evidence log's state with its signed and witnessed heads),
- daily activity split into succeeded, unknown and failed actions,
- cost by model,
- the most used tools with their failed share,
- root causes of failures,
- unusual executions.

Every chart has a hover read-out and a data table, and the colours are
checked for colour-blind separation and contrast.

![Mnemosyne dashboard: project overview on synthetic demo data](docs/dashboard.png)

To share or archive it, `mnemo dashboard --output report.html --days 30`
writes the same overview as one HTML file:

- It opens from disk and may not make any network request.
- The data is embedded as JSON, never as markup.
- The file is created readable only by you.

It contains recorded project data (error texts, hosts, costs), so share it
as you would the database.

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
mnemo import gemini              # Gemini CLI chat recordings (~/.gemini/tmp/<project>/chats)
mnemo import codex               # Codex threads (~/.codex/sessions rollouts)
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
mnemo errors                     # failures clustered by root cause
mnemo anomalies                  # unusual executions, and hosts never contacted before
mnemo targets --scope roe.json   # hosts/IPs/URLs touched, checked against rules of engagement
mnemo targets --scope roe.json --fail-on-violation   # exit 5 on any out-of-scope or denied target
```

The analyses are exact algorithms with property tests, not heuristics over a sample:

- **patterns** mines closed sequential patterns with PrefixSpan. Steps may
  have up to `--gap` other steps between them (default 3), because real
  workflows are interleaved with reads. Support is the number of sessions,
  and a pattern is reported only if no longer pattern has the same support.
  It is checked against brute-force enumeration.
- **errors** reduces each failure's output to a template: ids, paths,
  numbers, hosts and quoted values become placeholders. Similar templates
  are found with MinHash LSH (128 permutations, 32 bands of 4) and merged
  when their exact Jaccard similarity is at least 0.6. The same root cause
  reported by different tools lands in one cluster.
- **anomalies** scores each execution on actions, failure rate, new action
  kinds, new network targets and duration. It uses the robust modified
  z-score `0.6745·(x−median)/MAD`, so one extreme run cannot hide another.
  A host no earlier execution contacted is always listed.
- **diff** aligns two executions with Hirschberg's linear-memory LCS.

A rules-of-engagement file lists `allow` and `deny` rules (host, `*.domain`
for subdomains, IP, CIDR); deny wins and anything not allowed is out of scope.
Targets come from network programs (curl, ssh, nmap, nc, dig, git, sqlmap,
ffuf, ...), URLs in any tool input, and url/host fields of other tools. A
script's own connections are not observed.

## Query with SQL

The database has stable, read-only views for `sqlite3`, notebooks and BI
tools:

```sh
sqlite3 -readonly .mnemo/events.sqlite \
  "SELECT tool_name, count(*), sum(tool_error) FROM v_actions GROUP BY 1 ORDER BY 2 DESC"
```

- **`v_actions`:** correlated tool actions with state, tool error, exit
  code, reported duration, timestamps and input. These are the same
  correlation and rules as `mnemo actions`, enforced by a test.
- **`v_events`:** event metadata, without payloads.
- **`v_usage`:** allowlisted usage metadata per observation. Merging,
  deduplication and pricing are done by `mnemo --json cost`.
- **`v_sessions`:** executions.

Columns may be added but are never removed or renamed. Each writer brings
the view definitions up to its own build.

## Agents query their own history (MCP)

```sh
claude mcp add mnemosyne -- mnemo --project "$PWD" mcp
```

`mnemo mcp` is a Model Context Protocol server on stdio. It exposes 13
read-only tools: sessions, summary, search_actions, action, events, loops,
patterns, errors, anomalies, targets, diff, cost and verify. Each tool runs
the matching CLI command with `--json`, so limits, snapshots and redaction
are the CLI's own.

## Export

```sh
mnemo export --output log.jsonl            # the whole log, verifiable offline
mnemo verify-export --checkpoint .mnemo/checkpoints/X.json log.jsonl
mnemo export --format otlp --output traces.json   # OpenTelemetry GenAI traces
```

The JSONL export carries every event with its leaf index, payload digest and
exact payload bytes. Anyone can recompute the Merkle root from it without
the database. The OTLP export follows the OpenTelemetry GenAI conventions:
`invoke_agent`, `execute_tool` and `chat` spans with `gen_ai.*` attributes.
Its IDs are derived from Mnemosyne IDs, so re-exporting is reproducible.

## Gemini CLI and opencode

```sh
mnemo attach gemini     # hooks in .gemini/settings.json (trusted folders only)
mnemo attach opencode   # plugin in .opencode/plugins/mnemo.ts (init adds it when opencode is on PATH)
```

Both record prompts, tool calls with arguments and results (failures
included), and token usage; model replies are not stored.

- **Gemini CLI.** Its tool hooks carry no call ID, so the k-th call of one
  tool and input pairs with its k-th result. Usage is read from the chat
  recording, not from the per-chunk model hooks, and priced from the Gemini
  API's standard text rates (sourced and dated in the catalog); models the
  catalog does not list stay unpriced, never guessed.
- **opencode.** Failed tools are recorded from the tool part's error
  state, because opencode skips its after-hook when a tool throws. Usage is
  read from completed messages, and opencode's own cost estimate is kept as
  the reported cost.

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

**Tamper evidence.** Events form an append-only Merkle log, the same
construction as Certificate Transparency (RFC 6962/9162).

- Each leaf commits to the project, the event's fields and the SHA-256 of
  its payload.
- `mnemo verify` recomputes every digest, leaf and the root, and reports the
  first modified, deleted or inserted event.
- `mnemo checkpoint` signs the current tree head with an Ed25519 key kept
  outside the project, in your config directory. `verify` checks that every
  signed head is still a prefix of the log, which catches truncation and
  rewritten history.
- Copy checkpoint files somewhere the project owner cannot rewrite.

Proofs are small and verifiable without the database:

```sh
mnemo prove EVENT_ID > proof.json                  # this event is in the log
mnemo prove --consistency old-head.json > c.json   # the log only grew since that head
mnemo verify-proof proof.json --payload payload.json
```

**Public witness (opt-in).** `mnemo checkpoint --witness` publishes a
signed tree head to Sigstore's public Rekor transparency log. After that,
rewriting history would also mean rewriting a log you do not control.

- Only the SHA-512 digest of the signed statement, your public key and an
  Ed25519ph signature are sent. The project, tree size and root stay local.
- The publication is permanent, and the key links your entries to each
  other.
- `mnemo verify` checks every receipt against its checkpoint.
- `mnemo verify --rekor-key rekor.pub` also verifies the log's own signed
  timestamp.

**Retention.** `mnemo prune --older-than 90d` (or `--session ID`) erases
payloads, along with their search text and full-text index rows. SQLite's
secure delete is used and the WAL is truncated. Digests and leaves are kept,
so the log, the signed heads and every proof stay valid. An erased event
can still be proven to have existed, but its content cannot be recovered.

Never commit `.mnemo/`.

## Development

```sh
scripts/check.sh                 # full gate: gofmt, vet, race tests, node adapters, staticcheck, govulncheck, fuzz
FUZZTIME=60s scripts/check.sh    # longer fuzzing
go test -run ^$ -bench QueriesAtScale ./internal/store
```

CI runs the same gate on GitHub; run `scripts/check.sh` before pushing.

Live harness test: real Codex hooks, run through `mnemo run` against a
scripted local model server. Nothing leaves the machine and no account is
needed. It is skipped unless you name a Codex binary; CI runs it weekly
against the latest release:

```sh
npm install --prefix /tmp/codex @openai/codex
MNEMO_LIVE_CODEX=/tmp/codex/node_modules/.bin/codex go test -v ./internal/livetest
```

## License

MIT. See [LICENSE](LICENSE). Original work © Graham Helton.
