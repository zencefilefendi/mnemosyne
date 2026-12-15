# Changelog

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
- Pi, omp and Codex adapters from atel.

### Analysis
- `mnemo loops`: where an agent failed one kind of action repeatedly, and what
  finally worked.
- `mnemo patterns`: workflows recurring across sessions, as candidates for
  deterministic tools.
- `mnemo targets`: hosts, IPs and URLs touched, checked against a
  rules-of-engagement scope (`--fail-on-violation`).
- `mnemo diff`: two executions aligned step by step.
- `mnemo ui`: a local read-only web interface.
- Cost estimates from an embedded OpenAI and Anthropic price catalog, with
  separate 5-minute and 1-hour cache writes.

### Security and integrity
- Credentials are redacted before storage by default and replaced by a
  per-project HMAC fingerprint.
- Tamper-evident SHA-256 event chain (`mnemo verify`) and Ed25519-signed
  checkpoints (`mnemo checkpoint`) that detect truncation and rebuilt chains.

### Scale
- Action observations are derived at ingest, with a trigram full-text index.
  At 100k events a rare search takes about 1 ms (6.4 s in atel).
- Schema migrations run 1 → 4 with a backup taken first.

### Release engineering
- Reproducible, CGO-free builds for macOS and Linux (amd64, arm64), with
  SBOMs and a checksum file signed by cosign.
