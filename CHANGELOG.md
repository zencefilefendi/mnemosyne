# Changelog

## Unreleased

- **Repeatable live Codex test** (`internal/livetest`). It runs the
  Codex CLI through `mnemo run` against a scripted local Responses
  server, over both the `mnemo-hook` path and the script path. It checks
  that Codex reports no hook failure, that capture is complete, and that
  both commands' exit codes and failures are right. It also checks that
  `errors` names the failing command and that `verify` passes.
  - It needs no account and no network model, and is skipped unless
    `MNEMO_LIVE_CODEX` names a Codex binary.
  - A weekly CI job installs the latest Codex from npm and runs it, so a
    change in Codex's hook API is caught within a week.
  - Reverting v0.10.0's zsh fix makes it fail.
  - Codex runs hooks with the user's detected login shell, not `$SHELL`,
    so the cross-shell unit test still covers the other shells.

## v0.10.0

The first live test of Codex hooks. Codex CLI 0.178 was pointed at a
scripted local model server: the model asked for one shell command that
succeeds and one that fails. No account or credentials were used, and
nothing left the machine. The test found two problems.

- **Live Codex captures now show failures and exit codes.** Codex's
  `PostToolUse` hook passes only a command's output text, so a failing
  command was recorded as if it had succeeded. `loops` and `errors` saw
  no Codex failures at all. The rollout file the hooks name does record
  every call's exit code and status. At each Stop, mnemo now reads them
  as `codex_tool_outcome` events, in the same pass that already collects
  token usage.
  - Each outcome becomes its call's exit code and failure, plus Codex's
    duration for MCP calls.
  - The event keeps the call's name, input and status, never its output.
  - Code-mode calls that no hook reported also appear, as in imports.
- **The hook script failed under zsh.** This affects installs without
  `mnemo-hook` beside `mnemo`; release archives, Homebrew and
  `go install ./cmd/...` all ship it.
  - Codex runs hook commands with the user's `$SHELL`, which is zsh by
    default on macOS. In zsh, `$status` is read-only, so the script
    stopped after recording each event.
  - As a result, Codex marked every hook "Failed", and `mnemo run`
    reported capture as incomplete.
  - The script now uses a variable name that is safe in every shell.
  - A new test runs the script under every shell available (sh, bash,
    zsh, dash, ksh). CI now installs zsh and ksh for it.
- Verified live through both the `mnemo-hook` path and the script path:
  Codex shows no hook failures, capture is complete, and both exit codes
  are correct. The failing command is listed by `errors`, and the Merkle
  log is intact.

## v0.9.0

Found by importing real Codex Desktop rollouts (codex 0.153) and checking
each result against Codex's own source.

- **Code mode's tool calls are imported.** When Codex runs in code mode,
  the model writes a script and the commands and MCP calls that script
  makes run as nested calls. Codex records those only as completed items,
  so `import codex` used to skip them: the shell commands were invisible
  to `loops`, `errors`, `patterns` and `targets`.
  - Each nested call is now an action of its own, with its command or
    arguments, output, exit code and failure.
  - Its start and end times are the ones Codex recorded.
  - The user's own shell commands and writes to a running process are
    still left out, since the agent did not make them.
- **Imported `exec_command` calls read like live ones.** Live Codex hooks
  report the shell tool as `Bash` with `{"command": …}`. Imports kept the
  raw `exec_command` with `{"cmd": …}`, so analysis saw an imported
  Codex command as an opaque "Bash" call with no program or arguments.
  - Imports now use the hook's name and field, keeping the other
    arguments.
  - Projects imported with earlier versions need nothing: analysis also
    reads `cmd` for shell tools.
  - MCP tool names are joined exactly as Codex hooks join them.
- **Codex's own duration for MCP calls** is kept as the action's
  source-reported duration. Shell commands get none: Codex's figure for
  them covers only the process launch.
- Re-importing a thread imported by v0.8 adds only the new calls. Tested
  on a real rollout: it added 4 events, created no duplicates, and the
  Merkle log stayed intact.
- Calls imported earlier are not rewritten, because the log is
  append-only. They keep their old tool name and get no duration. The
  `cmd` fallback still lets analysis read their commands.

## v0.8.0

- **`mnemo cost` without `--session` covers the whole project**, and
  `--group-by execution` gives one row per execution. Over MCP, `cost`
  with no arguments now returns the project total in one call.
  - Found by asking a real Claude Code session (Haiku, synthetic demo
    project) four questions through the MCP server. It got all four
    right, but had to call `cost` once per execution and add the results
    up by hand.
  - With this change the same questions take 4 tool calls instead of 15
    and 6 turns instead of 18, at 0.0025 instead of 0.0085 USD of model
    time, and the total is the tool's exact figure.
  - `cost` with no arguments used to be a usage error; `--session ""` still
    is.

## v0.7.1

- **Hooks start 22% faster: 13.9 ms → 10.9 ms per tool call** on a
  64,000-event project. That time is added to every tool call an agent
  makes. Process start dominated it, not the database (an empty database
  takes 13.6 ms, a 64k one 14.3 ms). Of the 3.8 ms of package
  initialization, 3.5 ms went to a package inside the SQLite driver's C
  runtime that parsed `/etc/protocols` and `/etc/services` at every start.
  Newer releases load those lazily, so initialization is now about 1 ms.
- **SQLite driver upgraded** from modernc.org/sqlite v1.49.1 to v1.64.0:
  - The SQLite engine goes from 3.53.0 to 3.54.1, and libc from v1.72.0
    to v1.80.1.
  - Building from source now needs Go 1.26, the driver's minimum. Release
    binaries are unaffected.
  - Checked on a whole machine's history (64,311 events) imported with
    both versions: identical event identities, action observations
    (43,287) and cost observations (20,054). The only payload
    differences are secrets redacted with each project's own key.

## v0.7.0

**Recording and import are 3.6× faster on real history.** A whole
machine's Claude Code, Codex and Gemini CLI history (64,311 events) now
imports in 46 s instead of 167 s; a synthetic 9,000-event conversation
takes 2.5 s instead of 18.8 s. Profiling found two independent problems on
the path every recorded event takes:

- **The duplicate check scanned the whole execution.** It looked events up
  by source identity, but the unique index on that identity is partial
  (`WHERE source_event_id != ''`). SQLite cannot infer that predicate from
  `source_event_id = ?`, so it fell back to the execution index and read
  every event already recorded. Each insert got slower as the execution
  grew: quadratic import. The query now repeats the predicate.
- **Most write-path statements were re-prepared on every execution.**
  Two partial indexes (`WHERE harness = 'gemini'`, `WHERE type =
  'turn.started'`) sit on columns the write path compares to parameters.
  Whether such an index applies depends on the bound value, so SQLite
  recompiled each of those statements whenever it ran: two thirds of
  import time, and why the statement cache did not help.
  - **Schema 8** replaces them with full indexes led by selective columns.
  - A first attempt that led them with `harness` and `type` made the
    planner OR whole-harness ranges together. It was slower, so it was
    measured and dropped.
  - The migration takes the usual backup and rebuilds the two indexes.

Verified on that history:

- An old-version import and a new one, compared event by event, have the
  same identity for all 64,311 events.
- The only payload differences are the 405 events whose secrets are
  redacted with each project's own key.
- The dashboard analyses are identical apart from random execution IDs.
- A schema 7 database migrated in place reports the same.

New tests pin the write-path query plans and forbid parameter-sensitive
partial indexes on `events`. Each was checked to fail when its fix is
reverted.

## v0.6.3

Found by importing a whole machine's history (64,311 events from Claude
Code, Codex and Gemini CLI) into a scratch project and running the
multi-harness dashboard on it.

- **Dashboard 2.5× faster** (9.0 s → 3.6 s for 64k events; a harness
  filter 6.6 s → 1.7 s), with byte-identical results. Profiling showed two
  thirds of the time went to *parsing* SQL, not running it: the analysis
  pass re-prepared the action projection for every execution and the
  error-text query for every failure. Each is now prepared once per pass.
- **Claude Code's `<synthetic>` messages are no longer counted as
  responses.** Claude Code writes them itself, with zero usage, for
  interruptions and local errors. They showed up as an unpriced "model"
  and lowered the priced share (20,006 of 20,054 → 20,006 of 20,006 on the
  history above; the total is unchanged). One that carries any token is
  still a record, so real usage is never dropped.

## v0.6.2

- `mnemo dashboard --output FILE [--days N] [--harness NAME]`: the
  dashboard as one self-contained HTML file, to share or archive.
  - Computed by the same code as the live page.
  - The data is embedded as a JSON block (`<` and `>` escaped), never as
    markup.
  - Its Content-Security-Policy forbids every network request
    (`connect-src 'none'`), and its script runs only under a fresh nonce.
  - The file is created 0600 and never overwritten.
  - It opens from disk with no server: the sidebar is hidden, and a strip
    says what range and harness it covers and when it was made.

## v0.6.1

- Dashboard filters, in one row above everything they scope:
  - **Date range:** last 7 / 30 / 90 days, or all time.
  - **Harness.**
  
  Every figure, chart and table re-renders on the same slice. The evidence
  log stays whole-log and says so. The choice lives in the URL
  (`#d=30&h=claude`), and a refetch fades the previous render instead of
  blanking it.
- Cost by harness: which agent the spend came from.

## v0.6.0

- **Project dashboard.** `mnemo ui` opens on a project overview:
  - Headline figures: executions by harness, tool actions, failure rate,
    API-equivalent cost with its priced share, and the evidence log with
    signed and witnessed heads.
  - Daily activity (succeeded / unknown / failed), cost by model, most used
    tools with their failed share, root causes of failures, and unusual
    executions.
  - Served by one `/api/dashboard` aggregate, computed by the CLI's own
    analyses and cost accounting.
  - Charts are SVG built through the DOM (no markup strings; textContent
    only), with hover read-outs, keyboard focus and a data table each.
- **Pastel latte and light khaki-green theme** for the whole UI. Series
  colours are validated for colour-blind separation, normal-vision
  separation and 3:1 contrast on the cream surface.

## v0.5.3

- `checkpoint --witness` verified against the public Rekor log: entry
  4431621656 was accepted as a hashedrekord (Ed25519ph over the statement's
  SHA-512), and `verify --rekor-key` checked the log's signed entry
  timestamp. This used a throwaway key and project.

- Fix: `mnemo init --storage-only` in a git work tree left `.mnemo/`
  (prompts, tool output) untracked, one `git add` away from a commit. It
  now adds `.mnemo/` to `.gitignore` there; outside git it still creates
  nothing but `.mnemo/`. Found while setting up a real project.

## v0.5.2

- Ingest is faster: an event that cannot yield a cost row no longer
  evaluates the cost projection. The prefilter is an exact superset of
  the projection's filter: unprojectable payloads (invalid, or with
  duplicate keys found by a Go detector fuzzed against SQLite's
  json_tree) still go to SQL. Importing a real 25k-event history: 61 s →
  47 s, same 7,895 cost rows. A test holds prefiltered materialization
  equal to a full rebuild. Documents nested deeper than SQLite's JSON
  parser allows (Go accepts them) are always judged by SQLite.

## v0.5.1

- Fix: Claude Code and Codex send `PermissionRequest` without
  `tool_use_id`, so every permission prompt became an action of its own,
  and the call it gated showed no prompt. Prompts now join the latest
  start of the same tool and input (same execution and agent) that has
  no result yet. Found by a live Claude Code session in which a gated
  call appeared as two actions. Recorded history is not rewritten: the
  call ID is part of the Merkle leaf.

- `mnemo doctor` counts the conversations each importer would find for
  the project (Claude transcripts, Gemini recordings, Codex rollouts) and
  points at `mnemo import <harness>`. It reads only directories and first
  lines; missing or unreadable history counts zero.

## v0.5.0

- `mnemo import codex` backfills Codex threads from `~/.codex/sessions`
  (and `archived_sessions`) rollouts whose thread ran in the project. It
  imports user messages (the UserMessage items, not the context Codex
  injects as user-role messages), tool calls with their call IDs and
  outputs, failure and exit code from the matching completed item, and
  per-response usage. Assistant text, reasoning, developer and base
  instructions are never imported. Same path as the other importers:
  re-imports add nothing, and threads captured live are left alone.
  Checked against real Codex Desktop 0.153 rollouts: 2 threads, 43 events,
  13 actions paired and 15 of 15 responses priced.
- Codex usage records from 0.15x name no model. The model Codex selected
  for the turn (`turn_context`) is used and marked
  `model_source: turn_context`; the live harvest keeps it with the cursor
  across harvests. Without this, real Codex usage stayed unpriced.
- Fix: `import --cwd /` matched nothing (the root became a `//` prefix).
  Both the Claude and the newer importers now compare paths with
  `filepath.Rel`.

## v0.4.2

- Fix: the SQL views were created only when a writer opened the database,
  so a freshly initialized project had none until its first recorded
  event. `sqlite3 … "SELECT … FROM v_actions"` failed right after
  `mnemo init`. Views are now created with the project. Found by checking
  the v0.4.1 release binary with the system sqlite3; a test reads every
  view read-only right after init.

## v0.4.1: review fixes

Fixes from a review of everything added since v0.1.0, each with a test.

- **Gemini call pairing (correctness).** A call that never reported a
  result (cancelled, crashed) shifted every later identical call onto its
  predecessor's result. A result now finishes the latest open start of
  its (tool, input); a result with no open start is its own action.
- **SQL views (compatibility).** SQLite parses every view when it opens a
  database, so the MATERIALIZED hint (3.35+) in `v_actions` made the whole
  database unreadable to older `sqlite3` or DB browsers. Views now use
  portable SQL, and a test keeps newer syntax out (no measured slowdown).
- **MCP (security).** The `targets` tool no longer accepts a file path
  from the model, which could make the recorder read any JSON file and
  echo parts of it in errors. The project's `.mnemo/scope.json` applies.
- **Codex pricing.** Codex's default model, gpt-5.5, and the rest of the
  GPT-5 family had no rates, so Codex usage stayed unpriced. Added the
  OpenAI standard rates, with their 272K short/long tiers, from the
  official pricing page.
- **Codex subagents.** Their own rollouts (`SubagentStop`
  `agent_transcript_path`) are harvested under the subagent's id.
- **Supply chain.** `scripts/update-tap.sh` refuses to publish unless the
  release signature verifies (`ALLOW_UNVERIFIED=1` to override, loudly).
- **Smaller fixes.** The opencode plugin's dedup set is bounded for
  long-lived servers. Codex harvests read a rollout's large first line
  once, not at every hook.

## v0.4.0

- Codex usage from hooks. At Stop, SessionEnd, PreCompact and Interrupt
  the recorder reads the rollout the hook names. `token_usage_record`
  lines give one record per response, deduplicated by response ID; the
  provider comes from `session_meta`. The token semantics are Codex's own:
  input includes cached tokens, output includes reasoning. The rollout
  does not record the service tier, so standard valuation prices the
  default tier and states it (`service_tier_revalued`). Usage-less Codex
  hook events are no longer cost rows (schema 7 removes old ones; a hook
  that does carry usage is still flagged).
- Public witness: `mnemo checkpoint --witness` publishes a signed tree
  head to a Rekor transparency log as a hashedrekord. Ed25519ph over the
  statement's SHA-512 digest is the form Rekor accepts for Ed25519. Only
  the digest, the key and the signature are sent. Receipts are checked
  by `mnemo verify`, which with `--rekor-key` also verifies the log's
  signed entry timestamp. Tested against a stand-in that validates entries
  as Rekor does.
- Release signatures verified: the cosign keyless signatures of v0.1.0
  through v0.3.0 verify against the release workflow's identity, and
  `scripts/update-tap.sh` checks every new release before publishing the
  formula.

## v0.3.0

- `mnemo import gemini` backfills Gemini CLI chat recordings
  (`~/.gemini/tmp/<project>/chats`, mapped by `projects.json`, older
  path-hash directories too). Tool calls keep their real IDs; failures,
  prompts and usage are imported, and usage is priced. Model replies and
  thoughts are not imported. Re-imports add only new events, and
  conversations captured live are left alone. Checked against a real
  Gemini CLI 0.66 recording.
- Stable SQL views: `v_actions` (held equal to `mnemo actions` by a test
  across all harnesses and stages), `v_events`, `v_usage` and `v_sessions`.
  Writers keep the definitions current.
- New fuzz targets: Gemini recordings (any input imports as accepted
  events, each call started and finished at most once) and MCP arguments
  (no input reaches another command or option). They found that a call ID
  listed in two messages would have made an import fail; it now counts
  once.

## v0.2.1

- Fix: the opencode plugin threw when it could not record, and opencode
  awaits plugin hooks, so a recorder failure could fail the agent's tool
  call. Capture failures are now reported on stderr and never reach the
  agent (pending receipts still mark incomplete capture).

- Gemini API standard text rates in the embedded catalog (Gemini 4, 3.x
  Flash/Flash-Lite/Pro with its 200k prompt tier, 2.5 Flash-Lite), copied
  from the official pricing page with source and retrieval time; the
  announced 2027-01-01 Flash price change is scheduled. Gemini CLI usage
  is now priced instead of reported as unpriced.

## v0.2.0

### Capture
- Gemini CLI adapter (`mnemo attach gemini`). Tool hooks carry no call ID,
  so calls are paired by the ordinal of identical calls. Usage is
  harvested from the chat recording, with a cursor that survives atomic
  rewrites. Model replies are not stored.
- opencode adapter (`mnemo attach opencode`, and `init` when opencode is on
  PATH). Failed tools are captured from the tool part's error state, and
  completed messages provide usage in opencode's accounting. opencode's
  cost estimate is kept as the reported cost.

### Analysis and UI
- Errors and Anomalies tabs in `mnemo ui`; the UI's patterns use the
  CLI's defaults.
- Anomaly scores respect each feature's scale. Sub-minute duration noise
  no longer looks extreme, and a single new host is listed as novelty
  instead of being reported as a statistical outlier.

### Performance
- Schema 6: cost rows carry their event identity. The project cost report
  went from 179 MB and 170–330 ms to 67 MB and 91–94 ms per call
  (100k tool events, 25k priced responses), with buffer reuse, in-place
  parsing and pre-sized results.
- Search picks its plan by selectivity. At 1M events a common needle took
  595 ms; it now stops once a page is full: 13 ms at 1M events.
  A test keeps both plans' pages identical.
- Scale-tested at ~1M events. Rare search takes 1.7 ms, pages 2–3 ms and
  a session summary 118 ms. The project-wide cost report grows linearly
  with priced responses (~4 µs each).

## v0.1.0 — first release

Mnemosyne records what coding agents do in a project and keeps it next to the
code, in `.mnemo/`. It began as a fork of
[grahamhelton/atel](https://github.com/grahamhelton/atel) (MIT).

### Capture
- Claude Code adapter: 11 hook events in `.claude/settings.local.json`; a
  recorder failure never blocks the agent (never exit 2, silent stdout).
- Per-response token usage harvested from transcripts, deduplicated by
  Anthropic message ID across resumed executions.
- Durable hand-off: `mnemo-hook` spools each event with fsync and returns;
  `mnemo drain` commits exactly once in receipt order. Hooks never wait for the
  database; tested against a locked database and SIGKILLed drainers.
- `mnemo import claude` backfills past conversations from transcripts.
- Pi and omp extensions write the spool themselves and start a detached
  drainer instead of running a recorder process per event (16 ms → 7 ms on
  macOS, where each fsync is a drive-cache flush; sub-millisecond elsewhere).
- Codex adapter from atel.
- `mnemo mcp`: Model Context Protocol server with 13 read-only tools, so
  agents can query their own history.
- `mnemo export`: the whole log as JSONL (`verify-export` checks it offline)
  or OpenTelemetry GenAI traces (OTLP/JSON).

### Analysis
- `mnemo loops`: where an agent failed one kind of action repeatedly, and what
  finally worked.
- `mnemo patterns`: closed, gap-constrained sequential patterns (PrefixSpan)
  recurring across sessions, as candidates for deterministic tools.
- `mnemo errors`: failures clustered by root cause (error templates, MinHash
  LSH, exact Jaccard, union-find).
- `mnemo anomalies`: unusual executions by robust z-score, and hosts never
  contacted before.
- `mnemo targets`: hosts, IPs and URLs touched, checked against a
  rules-of-engagement scope (`--fail-on-violation`).
- `mnemo diff`: two executions aligned step by step (Hirschberg, linear
  memory).
- `mnemo ui`: a local read-only web interface.
- Cost estimates from an embedded OpenAI and Anthropic price catalog, with
  separate 5-minute and 1-hour cache writes.

### Security and integrity
- Credentials are redacted before storage by default and replaced by a
  per-project HMAC fingerprint. One Aho–Corasick pass finds every detector's
  trigger (233 MB/s on clean payloads).
- An append-only Merkle log (RFC 6962/9162) with Ed25519-signed tree heads
  (`mnemo verify`, `mnemo checkpoint`) that detects modification, deletion,
  insertion, truncation and rewritten history.
- `mnemo prove` / `verify-proof`: inclusion and consistency proofs that can
  be checked without the database.
- `mnemo prune`: erase payloads by age or execution; the log and its proofs
  stay valid.
- Scope manifests freeze the tree head; a scoped report refuses evidence
  rewritten after the scope was created.

### Scale
- Action and cost observations are derived at ingest, with a trigram
  full-text index. At 100k events a rare search takes about 1 ms (6.4 s in
  atel). A project cost report over 100k tool events and 25k priced
  responses takes 111 ms (443 ms before cost observations; 1.7 s in atel).
- Schema migrations run 1 → 5 with a backup taken first. The v4 → v5
  migration verifies the old chain and refuses to carry tampered history
  into the new log.

### Release engineering
- Reproducible, CGO-free builds for macOS and Linux (amd64, arm64), with
  SBOMs and a checksum file signed by cosign.
