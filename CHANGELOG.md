# Changelog

All notable changes to amem. A version is the release date, `YYYY.MM.DD`, tagged
`vYYYY.MM.DD`; a second release on the same day adds `.1`, `.2`. Any release may change
config keys or the database schema; migrations run when the database is opened.

## [Unreleased]

### Changed

- Automatic recall hides a memory after `recall.fatigue_after` shows unless it keeps
  `use_count * recall.shows_per_use >= inject_count` (default `12`: one use pays for 12 shows).
  Before, any memory shown that often without ever being used was hidden for good. Decisions and
  preferences stay exempt. `0` restores the old rule.
- A `todo` drops out of automatic recall 21 days after creation unless it was used since
  (`recall.todo_ttl_days`). It stays in the database and in `memory_search`.

### Added

- `memory_save` and `work_state` take an optional `project`: the name or key of an existing
  project. An ambiguous name is an error that lists the keys.
- `amem doctor` prints when the observer last succeeded and last failed, and fails with
  `observer is down` when the provider is failing and events have been waiting for more than
  30 minutes. Quiet hours are not an outage: a failing provider with nothing to write stays
  green. A daemon older than this change is checked as before.
- The session-start summary adds a red line under the same condition: "warning: new memories
  are not being saved since HH:MM - run amem doctor".
- `amem stats` has `observer_health` (last success, last failure, failures in a row, last
  error, pause) and `pending_since_ms`. Older fields are unchanged.
- `recall.error_min_score` is the relevance floor for the tool-failure trigger (default `0.55`).
  Before, the floor was `min_score + 0.2` (0.45 with the default `min_score`), which let memories
  with a faint text match in on every failed command. `0` restores the old floor.

### Fixed

- MCP calls honour the caller's working directory from `_meta` (`dumb-code/cwd`). dumb-code
  runs one `amem mcp` process for all sessions, so everything saved through it used to land in
  the project of the directory the process was started in.
- `work_state` without a list name returns at most about 20 KB, latest lists first; lists that
  do not fit are named only. Reading one list still returns it whole.
- An observer provider that is down (rate limits, 5xx, timeouts, a CLI that fails) is no longer
  retried at the pace of the scans. Each session's batch still backs off on its own, 1 to 30
  minutes, and after 3 retryable failures in a row across 2 or more sessions all calls pause:
  one probe call runs after 2, 4, 8 and at most 15 minutes. A successful probe ends the pause,
  and so does a probe whose answer blames the batch (the provider answered, so it is up). Once
  the pause is open no session keeps a wait of its own, so the queue drains as soon as the
  provider is back. Events stay queued for the whole outage, nothing is dropped or marked
  processed, and the pause survives a daemon restart.
- A probe cut short by the daemon stopping no longer counts as a failed probe. It used to
  lengthen the pause and, when its error was not retryable, to leave the probe slot taken, so
  the observer waited for a call that had already ended until the daemon restarted.
- A CLI provider's error names the cause. `claude -p --output-format json` prints the cause
  (`result`, `subtype`, `api_error_status`) after a long usage block, so cutting the output
  to its first 300 characters showed only the usage; and a warning on stderr (claude's
  connectors notice) replaced the real message on stdout. Both streams are now kept, bounded
  to one line each, with secrets masked.
- The daemon answers as soon as it starts instead of after replaying the whole spool, so a
  large spool no longer makes clients give up with "daemon did not answer".
- A directory that became a git repository no longer keeps two projects: the one keyed by its
  path is merged into the repository's project (memories, sessions, summaries, work state) the
  next time the repository is used.

### Changed

- Deleting old events uses an index: 20-32 ms instead of 0.8-0.9 s under the write lock on a
  database with 200k events. The index is built once, at the first start after the update.
- Search is about 8% faster at p50 and allocates half as many bytes; results are the same.

## [2026.11.14] - 2026-11-14

### Added

- `recall.imported_weight` scales the score of memories brought in by `amem import` during
  automatic injection (1 = like native memories, 0 = never injected). Explicit search is not
  affected. The default is 1.

### Fixed

- `imported_weight = 0` with `min_score = 0` no longer lets an imported memory into
  prompt and subagent injection, `nan` falls back to the default with a warning, and at
  session start imported durable memories no longer outrank native recent ones while the
  native tail stays reachable (edge cases from a two-model review).

## [2026.11.13] - 2026-11-13

### Fixed

- Adopt resumed imported sessions off their `legacy:` project into the live repository:
  the early return that kept sessions on their original project also kept them pinned to
  imported ones forever. A failed adoption (rival project, store error) is now retried on
  the next event, concurrent adoptions are serialized, and a session whose pinned project
  was deleted (an import racing a running daemon) falls back to the live working directory
  instead of failing every event.
- Import old claude-mem databases in full: `observations` and `session_summaries` steps
  read `merged_into_project` (and late observation columns) only when the source has them,
  so pre-merge databases no longer fail the whole import with "no such column".
- Anthropic-compatible gateways that answer 200 and silently ignore `output_config` now
  have a regression test pinning the prompt-side schema copy.

### Added

- `memory_search`, `memory_get` and `memory_timeline` MCP tools are annotated read-only,
  so plan-mode clients can let them through.

## [2026.11.11] - 2026-11-11

### Fixed

- Keep sessions on their original project when later events report another working directory,
  and adopt matching legacy projects for non-git directories too.
- Preserve event timestamps during observer backfill for memories and summaries.
- Put the JSON schema in the system prompt for Anthropic-compatible gateways that ignore
  `output_config`.
- Reuse a stable working directory for exec-based observer providers.
- Support legacy claude-mem import schemas and print the import report only after success.

## [2026.11.09] - 2026-11-09

### Changed

- Versions are release dates instead of semver. The code is the same as 0.1.0.
- Install from source with `go install github.com/tazhate/agent-mem/cmd/amem@master`:
  Go modules only understand semver tags, so `@latest` would stay on v0.1.0.

## [0.1.0] - 2026-11-09

First release.

### Added

- Single static Go binary `amem`: hooks, the `amemd` daemon, MCP server and CLI. No cgo,
  no Python, no vector database.
- Capture from Claude Code, Codex, Gemini CLI, Cursor, OpenCode (plugin shim) and Kimi Code
  hooks, plus `amem watch` for Claude and Codex transcripts. Hooks always exit 0; when the
  daemon is down, events go to a spool and are replayed in order.
- One SQLite database (WAL) with FTS5 and Russian/English snowball stems.
- Active recall at session start, on prompts, before file reads and edits, after failed
  commands, after compaction and for subagents. Scoring by term rarity, memory type,
  recency and usage, with a per-session budget, dedupe and fatigue for memories that are
  shown but never used. `recall.mode = "shadow"` logs what would be injected.
- Session-start summary for the user (project counts, last session, open work, recent
  memories), colored in Claude Code.
- Observer that turns each turn into memories and each session into a summary, through the
  Anthropic API, any OpenAI-compatible API, or a subscription CLI (`claude -p`, `codex exec`,
  `gemini -p`), with fallback chains and retries that keep batches queued during outages.
- Optional vector search: built-in static model2vec embeddings
  (`potion-multilingual-128M`) or any OpenAI-compatible embeddings endpoint, with sign-bit
  prefilter and int8 rescoring in memory.
- MCP tools `memory_search`, `memory_get`, `memory_timeline`, `memory_save`, `work_state`.
- `amem import claude-mem`: idempotent migration of observations, summaries, prompts and
  work state from a claude-mem database, read from a snapshot.
- `amem install` / `--uninstall` for every runtime (backups, symlink-safe, leaves foreign
  hooks alone), `amem init`, `doctor`, `search`, `show`, `save`, `stats`, `scrub`,
  `shadow-report`, `embed pull`, `bench`.
- Redaction of secrets (cloud keys, tokens, PEM keys, URL passwords, keyed values) and
  `<private>` blocks before anything is stored; private prompts keep their whole turn out
  of the database.

[2026.11.14]: https://github.com/tazhate/agent-mem/releases/tag/v2026.11.14
[2026.11.13]: https://github.com/tazhate/agent-mem/releases/tag/v2026.11.13
[2026.11.11]: https://github.com/tazhate/agent-mem/releases/tag/v2026.11.11
[2026.11.09]: https://github.com/tazhate/agent-mem/releases/tag/v2026.11.09
[0.1.0]: https://github.com/tazhate/agent-mem/releases/tag/v0.1.0
