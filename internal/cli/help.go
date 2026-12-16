package cli

import (
	_ "embed"
	"io"
)

const helpText = `mnemo — project-local agent evidence in SQLite

Usage: mnemo [--project DIR] [--json] COMMAND [OPTIONS]

Commands:
  init [--storage-only]        Set up project recording and the agent guide
  attach pi|omp|codex|claude|gemini|opencode   Configure project-local capture adapters
  attach --global pi           Enable ordinary Pi launches in initialized projects
  run -- pi [ARGS...]          Launch Pi with prompts, tool data and model usage (MNEMO_PI_TOOLS=0: metadata only)
  run -- omp [ARGS...]         Launch an instrumented interactive/batch session
  run -- codex [ARGS...]       Launch Codex with native hooks (trust required)
  run -- claude [ARGS...]      Launch Claude Code with hooks in .claude/settings.local.json
  run -- codex exec --json ... Capture the native JSONL stream without adding hooks
  import claude [OPTIONS]      Backfill past Claude Code conversations from ~/.claude/projects transcripts
  import gemini [OPTIONS]      Backfill past Gemini CLI conversations from ~/.gemini/tmp chat recordings
  ingest [OPTIONS]             Commit one original JSON event from stdin or a file
  hook codex|claude            Internal hook receiver; stdout is always silent
  sessions [OPTIONS]           List execution sessions, newest first
  show SESSION_ID              Inspect one execution session
  events [OPTIONS]             List original events in ingestion order
  actions [OPTIONS]            Search correlated tool action inputs (bounded)
  action [OPTIONS] ACTION_ID   Inspect action timing, evidence, and unknowns
  loops [OPTIONS]              Where agents failed one family repeatedly, and what finally worked
  patterns [OPTIONS]           Closed, gapped workflows recurring across sessions (PrefixSpan)
  errors [OPTIONS]             Failures clustered by root cause (MinHash LSH over error templates)
  anomalies [OPTIONS]          Unusual executions by robust z-score, and hosts never contacted before
  targets [--scope FILE]       Hosts/IPs/URLs agents addressed, checked against rules of engagement
  diff SESSION_A SESSION_B     Align two executions step by step: added, removed, fixed, broke
  mcp                          Model Context Protocol server on stdio: read-only tools for agents
  ui [--addr 127.0.0.1:0]      Local read-only web UI (loopback only, per-run access token)
  cost [OPTIONS]               Estimate model cost with evidence coverage and pricing provenance
  report [OPTIONS]             Report project cost and cost per accepted outcome
  scope create|list|show        Save and inspect immutable analysis boundaries
  summary [OPTIONS] SESSION_ID Summarize observed execution, actions, agents, and usage
  timeline [OPTIONS]           Page metadata-only event stages at a stable watermark
  doctor                       Check DB integrity, adapter configuration and spool backlog
  backup NEW_FILE              Create a consistent, private SQLite snapshot
  drain [--wait]               Commit spooled hook observations (normally started by mnemo-hook)
  verify                       Recompute the Merkle log and check every signed tree head
  checkpoint                   Sign the current tree head (Ed25519 key outside the project)
  prove EVENT_ID | --consistency FILE  Inclusion or append-only proof, verifiable without the database
  verify-proof FILE [--payload FILE]   Check a proof offline
  export [--format jsonl|otlp] Whole verifiable log (JSONL) or OpenTelemetry GenAI traces (OTLP/JSON)
  verify-export FILE           Check a JSONL export offline: digests, leaves, root, signed head
  prune --older-than AGE | --session ID  Erase payloads; the log and its proofs stay verifiable
  migrate                      Upgrade the database schema (backup in .mnemo/backups first)
  session end ID [EXIT_CODE]   Record an explicitly observed execution end
  version                      Print build version without opening state
  skill [analyst]              Print operator reference or explicitly invoked analyst skill

Global flags precede COMMAND; command flags precede positional arguments.
Use COMMAND --help for command options. Reads support global --json.

Examples:
  mnemo init
  mnemo run -- omp
  mnemo run -- codex exec --json "Inspect the repository"
  mnemo --json sessions
  mnemo --json events --session SESSION_ID --after 0 --limit 100
  mnemo actions --search fastfetch
  mnemo actions --command fastfetch
  mnemo action --output --output-limit 4096 ACTION_ID
  mnemo cost --session SESSION_ID --group-by model
  mnemo report
  mnemo report --outcomes results.json --items /findings --accepted-status confirmed --unit finding
  mnemo scope create --through SEQUENCE assessment-name
  mnemo report --scope assessment-name
  mnemo skill analyst
  mnemo backup /safe/location/evidence.sqlite

Scope: --project > MNEMO_PROJECT > nearest initialized ancestor of cwd.
init initializes the selected directory itself. run does not change child cwd.
Database: PROJECT/.mnemo/events.sqlite (local filesystem only).
Captured payloads can contain secrets. Keep .mnemo out of version control.

Exit codes: 0 success; 1 runtime/capture failure; 2 invalid input;
4 not found; 5 conflict/precondition. run otherwise forwards the child exit code.
No prompts, pager, terminal escapes, or background services.
`

var commandUsage = map[string]string{
	"init":          "mnemo [--project DIR] [--json] init [--storage-only]\nCreate local storage, add .mnemo/ to .gitignore, install the project skill and configure Pi, omp, Codex and Claude Code found on PATH. Safe to repeat. Recordings can contain secrets. Review Codex hooks with /hooks; restart running Claude Code sessions to load hooks.\n--storage-only creates the database without changing other files or disabling existing capture.\n",
	"attach":        "mnemo [--project DIR] [--json] attach pi|omp|codex|claude|gemini|opencode\nmnemo [--json] attach --global pi\nWith --global pi, install per-user auto-discovery; no project required. Otherwise merge project-local integration files, preserving unrelated hooks. Codex hooks need /hooks trust. Gemini CLI hooks go to .gemini/settings.json and run only in trusted folders (init does not add them: that file is usually committed). opencode gets a plugin in .opencode/plugins/mnemo.ts.\n" + piCaptureNotice,
	"run":           "mnemo [--project DIR] run -- pi|omp|codex|claude [ARGS...]\nForward terminal streams and record an execution. Arguments after run --, including --help/-h, belong to the child. Codex exec --json uses native JSONL ingestion; other modes attach native hooks. A stream parse/write/stdout error does not disable subsequent recording; incomplete capture exits 1 after finalization. Child cwd is unchanged. Global --json is not supported here.\n" + piCaptureNotice,
	"ingest":        "mnemo [--project DIR] [--json] ingest --harness NAME --session ID [--file PATH|-] [--source-session ID] [--cwd DIR] [--agent ID] [--parent-agent ID] [--source-event ID] [--type TYPE]\nCommit one JSON object. --file defaults to stdin. Session defaults to MNEMO_SESSION_ID. Unknown harnesses use the object's type or explicit --type. Receipt means committed.\n",
	"drain":         "mnemo [--project DIR] [--json] drain [--wait]\nCommit files that mnemo-hook spooled in .mnemo/spool, in receipt order, exactly once. Without --wait it exits at once if another drainer runs, and otherwise lingers for new files (MNEMO_DRAIN_IDLE_MS, default 30000). With --wait it waits for a running drainer, drains until empty, and exits. Files that cannot be interpreted move to .mnemo/spool/failed with the reason.\n",
	"verify":        "mnemo [--project DIR] [--json] verify\nRead-only. Recompute every payload digest (unless pruned), every RFC 6962 Merkle leaf (bound to the project) and the tree root, and check them against the stored leaves and frontier; then check every signed tree head in .mnemo/checkpoints: signature, project, and that the log's prefix of that size has that root. Reports the first modified, inserted or deleted event, truncation, or rewritten history; any problem exits 5.\n",
	"checkpoint":    "mnemo [--project DIR] [--json] checkpoint\nVerify the log, then sign its tree head (size, root) with an Ed25519 key kept outside every project ($MNEMO_CONFIG_DIR or the user config dir, created 0600 on first use) into .mnemo/checkpoints. Refuses to sign a log that does not verify. Later logs remain valid as long as they extend it; verify and prove --consistency show that they do. Copy tree heads somewhere the project owner cannot rewrite.\n",
	"prove":         "mnemo [--project DIR] prove EVENT_ID [--checkpoint FILE] | prove --consistency FILE\nVerify the log, then print a self-contained JSON proof: that an event is a leaf of a signed tree head (a new one, or --checkpoint FILE), carrying the event's committed fields and payload digest but not its payload; or that the current log extends the signed tree head in FILE (RFC 9162 consistency proof). Anyone can check it with verify-proof, without the database.\n",
	"verify-proof":  "mnemo [--json] verify-proof [--payload FILE] PROOF\nCheck a proof from mnemo prove: tree head signatures (against your key if you have one), the event's leaf and audit path, or the consistency path. --payload also checks a file is the event's exact payload. Needs no database. Any mismatch exits 5.\n",
	"prune":         "mnemo [--project DIR] [--json] prune [--older-than AGE] [--session ID] [--dry-run] [--delete-backups]\nErase payloads of events received longer ago than AGE (90d, 36h) and/or of one execution, with the action inputs, search text and full-text rows derived from them. Payload digests, Merkle leaves, cost rows and the redaction ledger are kept, so verify, tree heads and proofs stay valid. Freed content is overwritten (secure_delete) and the WAL truncated. Backups in .mnemo/backups still hold old payloads: remove them with --delete-backups.\n",
	"import":        "mnemo [--project DIR] [--json] import claude [--cwd DIR] [--projects-dir DIR] [--dry-run] [--include-active] [--active-window 5m]\nmnemo [--project DIR] [--json] import gemini [--cwd DIR] [--gemini-dir DIR] [--dry-run] [--include-active] [--active-window 5m]\nGemini: chat recordings under <gemini-dir>/tmp/<project>/chats (projects.json maps project paths), with real tool call IDs, failures and token usage; model replies and thoughts are not imported.\nReconstruct past Claude Code conversations from transcripts (default ~/.claude/projects, or $CLAUDE_CONFIG_DIR/projects) whose original working directory is --cwd (default the project root) or below it. Prompts, tool calls with inputs and results, subagent work and per-response token usage become the same events hooks record, marked imported with adapter_version import-1 and the transcript's timestamps; system prompts, thinking and assistant text are not imported. Credentials are redacted and events chained as for live capture. Conversations captured live are skipped, re-imports add only new events, and transcripts modified within --active-window are skipped unless --include-active. --dry-run writes nothing.\n",
	"ui":            "mnemo [--project DIR] ui [--addr 127.0.0.1:0]\nServe a read-only web interface: sessions, overview with cost, timeline, action search and detail, struggles, patterns, targets (classified by .mnemo/scope.json when present) and chain status. Binds to loopback only; every request needs the random token printed in the URL; Host headers must be loopback (DNS rebinding); a nonce-based CSP blocks any script but the page's own. Stop with Ctrl-C.\n",
	"diff":          "mnemo [--project DIR] [--json] diff [--through SEQ] [--by family|signature] SESSION_A SESSION_B\nRead-only. Align two executions' action steps (consecutive repeats collapsed to their last attempt) with a longest common subsequence, and list shared steps, steps only in A (-) or B (+), and shared steps whose outcome changed (fixed or broke in B). Very long executions are compared by family sets only.\n",
	"loops":         "mnemo [--project DIR] [--json] loops [--session ID ...] [--through SEQ] [--min-failures 2] [--gap 6] [--limit 20]\nRead-only. Per execution and agent, find families of actions (Bash:go test, Edit, ...) that failed explicitly at least --min-failures times, each within --gap actions of the last, and the first later success of that family (what finally worked) or unresolved. Unknown outcomes are neither failure nor success.\n",
	"patterns":      "mnemo [--project DIR] [--json] patterns [--session ID ...] [--through SEQ] [--by family|signature] [--gap 3] [--exclude TOOL ...] [--include-primitives] [--min-sessions 2] [--min-length 2] [--max-length 5] [--limit 15]\nRead-only. Mine closed sequential patterns with PrefixSpan: steps of a pattern occur in order with at most --gap other steps between them (0: contiguous), support is the number of sessions (anti-monotone, so the search prunes), and a pattern is dropped when a longer one has the same support. Steps are families (Bash:go test; default) or signatures (arguments abstracted to <path>, <n>, <url>, <hex>, <text>). Immediate retries collapse and periodic patterns (ABAB) are dropped; --exclude tools (default ToolSearch, TodoWrite, TodoRead, mcp__ccd_turn__update_plan) and, unless --include-primitives, inspection commands (cat, sed, grep, ls, ...) are ignored. Evidence lists the first embedding per session.\n",
	"export":        "mnemo [--project DIR] export [--format jsonl|otlp] [--session ID ...] [--output NEW_FILE]\nRead-only; writes stdout or a new 0600 file (never overwritten). jsonl: the whole log from one snapshot, first a tree_head line (project, size, root), then one line per event with its leaf index, committed fields, payload SHA-256 and exact payload bytes (base64; pruned events carry the placeholder). Anyone can check it with verify-export, without the database. otlp: one OTLP/JSON ExportTraceServiceRequest with OpenTelemetry GenAI conventions: each execution is a trace with an invoke_agent root span, execute_tool spans (gen_ai.tool.name, gen_ai.tool.call.id, error status) and chat spans (gen_ai.provider.name, request/response model, response id, gen_ai.usage.* tokens). IDs derive from Mnemosyne IDs, so exports are reproducible. Exports contain captured payloads: treat them like the database.\n",
	"verify-export": "mnemo verify-export FILE [--checkpoint FILE]\nOffline: recompute every payload digest (not pruned ones), every leaf and the root of a JSONL export and compare them with its tree head; with --checkpoint, also check that the signed tree head is a prefix of the exported log. Opens no database. A pruned event must carry exactly the pruned placeholder: erasure can hide content but never alter it (and is indistinguishable from legitimate pruning, which is why prune is an operator action).\n",
	"mcp":           "mnemo [--project DIR] mcp\nServe the Model Context Protocol (JSON-RPC 2.0, newline-delimited, stdio) so agents can query their own recorded history. Tools are read-only (annotated readOnlyHint) and run the matching CLI command with --json in process: sessions, summary, search_actions, action, events, loops, patterns, errors, anomalies, targets, diff, cost, verify. Arguments are typed and strictly checked; results carry text and structuredContent and are bounded to 512 KiB. Protocol versions 2024-11-05, 2025-03-26 and 2025-06-18.\nClaude Code: claude mcp add mnemosyne -- mnemo --project /abs/project mcp\n",
	"errors":        "mnemo [--project DIR] [--json] errors [--session ID ...] [--through SEQ] [--limit 20]\nRead-only. Cluster failures by root cause: each failure's captured error (up to 2 KiB) becomes a template (ids, times, URLs, user@host, IPs, quoted values, paths, hashes and numbers replaced), identical templates merge, and similar ones become candidates through MinHash LSH (128 permutations, 32 bands of 4) and merge by union-find when their exact 1-3-gram Jaccard similarity is at least 0.6. The same cause reported by different tools is one cluster.\n",
	"anomalies":     "mnemo [--project DIR] [--json] anomalies [--through SEQ] [--threshold 3.5]\nRead-only. Score each execution against the others on actions, failure rate, distinct and never-before-seen action families and network targets, and duration, with the Iglewicz-Hoaglin robust z-score 0.6745·(x−median)/MAD (mean absolute deviation when MAD is 0); |z| >= threshold is flagged. Needs 5+ executions for statistics. Hosts never contacted in any earlier execution are always listed.\n",
	"targets":       "mnemo [--project DIR] [--json] targets [--session ID ...] [--through SEQ] [--scope FILE] [--fail-on-violation]\nRead-only. Inventory hosts, IPs and URLs addressed through network programs (curl, ssh, nmap, nc, dig, git, sqlmap, ffuf, ...), URLs in any input, and url/host fields of other tools. Bare names count only as arguments of network programs, so files like main.go are not hosts. --scope reads {\"allow\":[...],\"deny\":[...]} with host, *.domain (subdomains), IP and CIDR rules; deny wins; anything else is out_of_scope. --fail-on-violation exits 5 on any violation. Coverage is recorded tool input only.\n",
	"migrate":       "mnemo [--project DIR] [--json] migrate\nUpgrade an older database schema in place. A standalone backup is written to .mnemo/backups first. Any writing command (ingest, hooks, run) performs the same upgrade; read-only commands refuse an old schema instead of changing it. Safe to repeat.\n",
	"hook":          "mnemo [--project DIR] hook codex|claude\nInternal receiver: original native hook JSON on stdin. Claude Stop, SubagentStop, PreCompact and SessionEnd also store per-message token usage read from the transcript (no message content). Recorder failures never exit 2, which Claude Code would treat as a block. No stdout, including with global --json. Failures are stderr + nonzero.\n",
	"sessions":      "mnemo [--project DIR] [--json] sessions [--limit N] [--before SESSION_ID]\nRead-only; descending start time and ID. Default 50, maximum 10000. Continue with the last returned ID as exclusive --before. An unknown cursor returns exit 4.\n",
	"show":          "mnemo [--project DIR] [--json] show SESSION_ID\nRead-only execution metadata, including observed exit code or unknown. An absent end means unknown, not success or failure.\n",
	"events":        "mnemo [--project DIR] [--json] events [--session ID] [--through SEQUENCE] [--after SEQUENCE] [--limit N]\nRead-only original events in ascending ingestion sequence. --through is positive and inclusive when supplied; omit for current state. Default100/max10000; --after is nonnegative/exclusive, continue with last sequence while preserving scope/bound. JSON includes original payload and may contain secrets; request narrowly. Ingestion order is not proof of causal order.\n",
	"actions":       "mnemo [--project DIR] [--json] actions [--search TEXT] [--command EXACT_SHELL_COMMAND] [--session ID] [--agent ID] [--tool NAME] [--through SEQUENCE] [--after SEQUENCE] [--limit N]\nRead-only correlated native tool actions, ascending first-observed sequence. Default50/max10000; --after nonnegative/exclusive. Positive inclusive --through bounds source observations before correlation, effective-input/status selection, and pagination; omit for live state. Preserve bound and filters across pages. Search is literal case-insensitive selected effective input, not messages/context/output; command matches the full shell command exactly. Other filters exact/AND. Proposals/denials are not execution and result observed is not success. Receipt timestamps include capture overhead, source duration separate. No full payloads by default, but previews can contain sensitive input. Not a change feed: refresh bounded action detail or read events for later evidence.\n",
	"action":        "mnemo [--project DIR] [--json] action [--through SEQUENCE] [--input] [--output] [--output-limit BYTES] ACTION_ID\nRead-only correlated tool evidence; ID is earliest contributing event ID. Positive inclusive --through excludes later starts/results/rewrites/output before correlation; omit for live state. --input adds effective/differing proposed input and source IDs. --output adds captured output; default8192/max1048576 bytes, output-limit requires output and must be positive. Unknown output differs from empty; partial/truncation explicit. Full inputs/outputs can contain secrets. Receipt intervals include capture overhead, source-reported runtime separate. Human output escapes terminal controls; JSON retains escaped source strings. Flags precede ACTION_ID.\n",
	"cost":          "mnemo [--project DIR] [--json] cost --session ID [--group-by session|agent|model] [--basis standard|observed] [--pricing FILE] [--pricing-at RFC3339] [--through SEQUENCE] [--details]\nRead-only snapshot of one execution. Standard API-equivalent reference valuation is the default, not a verified bill: it intentionally selects default tier, maps openai-codex usage to OpenAI API pricing, and uses the catalog known-as-of timestamp unless --pricing-at is supplied. --basis observed instead selects exact captured provider/tier and recorder-receipt date; --pricing-at is then invalid. Context tiers are selected per response from uncached+cached+cache-write input, never project totals. Unknown rates, context, usage, cache-write TTLs, or conflicts stay explicit. --pricing authoritatively replaces the catalog. --through is positive and inclusive. --details includes usage and evidence references but never prompts/credentials. Exact money strings remain separated by currency. Producer-reported cost is not a bill or pricing authority.\n",
	"report":        "mnemo [--project DIR] [--json] report [--scope NAME | --session ID ...] [--through SEQUENCE] [--pricing FILE] [--pricing-at RFC3339] [--outcomes FILE] [--items JSON_POINTER] [--id-field NAME] [--status-field NAME] [--accepted-status VALUE] [--unit NOUN] [--details]\nRead-only passive project report. --scope uses immutable execution selection, watermark, exact catalog/reference time, and frozen outcome metadata; selection/pricing/outcome overrides are rejected (unit display override allowed). Otherwise defaults to all project executions, or repeat --session for subset; --through positive/inclusive. Standard API-equivalent valuation is not actual subscription spend. Assumptions are separate from missing usage/charge gaps; requested-model reference valuation does not itself make known usage partial. Default text shows top5 execution costs per currency; --details adds full diagnostics/provenance/evidence and JSON retains exact totals/all groups. Optional --outcomes reads existing JSON root array or --items RFC6901 pointer; configurable id/status fields, accepted-status defaults accepted. Count distinct IDs, collapse identical rows, reject conflicts; no artifact means unknown, zero accepted means no average. --unit is display-only. Optional session_id/agent_id links share overlapping work once; out-of-scope links fail. Average includes failed/shared research, not individual causal cost. Exact numerator/denominator retained, quotient display rounded8 decimals. No model calls, writes, inference, network, or raw finding bodies. See README.\n",
	"summary":       "mnemo [--project DIR] [--json] summary [--through SEQUENCE] [--pricing FILE] [--previews] SESSION_ID\nRead-only full execution snapshot with observed receipt range, actual process evidence or explicit unknowns, action/agent counts, diagnostic observations, and reconciled Standard API-equivalent usage. Positive inclusive --through fixes evidence before correlation; no event-list truncation. Projection version2 exposes observations, not findings: diagnostics never count as accepted outcomes. Missing evidence is not success/running; manual session-end metadata is only in show, not historical process proof. Each observation has up to5 evidence references plus drill-down selectors. No message bodies/inputs/outputs/previews by default; previews explicitly add bounded stage-local action inputs and can expose secrets. JSON omits internal full timeline/usage records. Source strings escaped in human text. --pricing replaces catalog. Flags precede SESSION_ID; retain bound/reference metadata for analyst reads.\n",
	"timeline":      "mnemo [--project DIR] [--json] timeline --session ID [--through SEQUENCE] [--after SEQUENCE] [--limit N] [--agent ID] [--previews]\nRead-only event-stage metadata in ascending recorder sequence, not proof of causal order. --through is positive and inclusive; --after is nonnegative and exclusive. Default limit 50, maximum 10000. Exact --agent filtering is applied before pagination. JSON includes projection_version, session_id, through_sequence, entries, has_more, and next_after. Continue with next_after as --after and retain through_sequence as --through plus all filters for a stable snapshot. Each stage links evidence and action identity; later results are not attached to earlier proposals or starts. No prompts, inputs, outputs, or previews by default; --previews adds bounded stage-local action previews only. Missing evidence remains unknown and result observed does not imply success. Human output escapes source fields. All flags precede positional arguments; none are accepted.\n",
	"doctor":        "mnemo [--project DIR] [--json] doctor\nRead-only integrity/schema check and adapter configuration. Reports observed event counts, not capture completeness or hook trust.\n",
	"backup":        "mnemo [--project DIR] [--json] backup NEW_FILE\nConsistent private SQLite snapshot, including committed WAL data; refuses existing destinations.\n",
	"session":       "mnemo [--project DIR] [--json] session end SESSION_ID [EXIT_CODE]\nWrite an observed execution end. Without EXIT_CODE the process outcome remains unspecified.\n",
	"version":       "mnemo [--json] version\nNo database, credentials, network, or migrations.\n",
	"skill":         "mnemo skill [analyst]\nPrint the operator reference, or the separate explicitly invoked mnemo-analyst skill. No state, network, capture, auto-installation, or agent launch. The analyst uses frozen scope/report/summary/timeline evidence; capture never depends on it.\n",
	"scope":         "mnemo [--project DIR] [--json] scope create [--session ID ...] [--through SEQUENCE] [--pricing FILE] [--pricing-at RFC3339] [--outcomes FILE] [--items JSON_POINTER] [--id-field NAME] [--status-field NAME] [--accepted-status VALUE] [--unit NOUN] NAME\nmnemo [--project DIR] [--json] scope list [--after NAME] [--limit N]\nmnemo [--project DIR] [--json] scope show NAME\ncreate explicitly writes a new private immutable manifest in .mnemo/scopes; it never overwrites names, edits raw capture, or instructs the research model. Freeze execution IDs, inclusive watermark, accounting version, exact pricing document/hash/reference time, and an optional normalized outcome inventory/source hash. Create before analyst work to exclude its subsequent events and cost. No arguments after NAME; flags precede it. list/show are read-only and never initialize. list defaults50/max10000 with exclusive lexical --after. report --scope NAME uses the manifest unchanged even after new events/artifact/rate-file changes; selection/pricing/outcome overrides are rejected. Empty scopes remain empty. Names are1..128 ASCII alphanumeric/dot/underscore/hyphen beginning alphanumeric. Other-project/accounting-version mismatches and existing names return5; missing scope/project returns4; invalid input returns2. This is reproducible selection, not tamperproof evidence.\n",
}

func (a *App) commandHelp(command string) error {
	text, ok := commandUsage[command]
	if !ok {
		return usage("unknown command %q", command)
	}
	_, err := io.WriteString(a.out, text)
	return err
}

//go:embed SKILL.md
var skillText string

//go:embed skills/mnemo-analyst/SKILL.md
var analystSkillText string
