earwig — a bug that listens to your agents
==========================================

A local, always-on daemon that captures completed Codex, Claude Code, and OMP
turns as they happen. It stores them durably and exports them to evaluation
backends (Opik first). The initial use is personal. The release is a
brew-distributable binary that works with zero configuration.

The name: an earwig is literally a bug, and "earwigging" is slang for
eavesdropping. This is a small bug planted next to your agents, quietly
getting the conversations on tape.

Status: implemented.

Context and motivation
----------------------

Agent sessions are the best evaluation data their operators have, and they
evaporate. Claude Code's supported history surface returns only the
post-compaction conversation chain, and MCP-heavy workflows returning 20–50k
tokens per tool call can walk through a context window in a handful of turns —
a completed turn can become unrecoverable minutes after it finishes. Codex
retains full history but still requires remembering to export. Human
checkpoint discipline fails exactly when the work is most interesting.

Earwig owns its transcript shape and deterministic identity scheme. It keeps
capture out of human hands and separate from applications that consume its
exports: a standalone service with no consumer runtime or source dependency.
Evaluation systems can consume Earwig's Opik output without maintaining their
own provider readers or normalizers.

### Goals

- No completed or failed turn from a watched workspace is lost to compaction
  while the daemon runs.
- Zero operator attention during work; curation happens afterwards, in the
  eval backend.
- Capture never depends on any exporter being up.
- Everything is non-billable: no model calls and no network egress except to
  explicitly configured exporters.
- Idle daemon footprint suitable for "always on": resident set under ~30 MB.
- Distributable later: single `brew install`, `earwig install`, done.

### Non-goals

- Recovering turns that complete *and* compact entirely while the daemon is
  down. Impossible through supported surfaces; detected and reported instead.
- Parsing undocumented Claude or Codex session files. File events and mtimes
  are trigger signals for those providers. OMP publishes its JSONL entry model,
  so Earwig reads that documented format directly.
- Capturing in-flight or user-interrupted turns.
- Cloud sync, multi-user service, telemetry, or unconfigured network egress.
- Being an eval platform. Review, annotation, datasets, and experiments live
  in the backend (Opik); this tool captures and exports.

Language and process architecture
---------------------------------

The daemon is **Go** (single static binary, low idle memory, trivial launchd
lifecycle). One supported interface is unreachable from Go: Claude session
history is only readable without unstable-format parsing through the
TypeScript Agent SDK (`listSessions` / `getSessionInfo` / `getSessionMessages`
from `@anthropic-ai/claude-agent-sdk`; Anthropic documents these as the way to
build transcript tooling and explicitly warns the on-disk JSONL format changes
between releases).

Resolution — split resident from transient:

```text
earwig (Go, resident)                    helpers (transient, per sweep)
─────────────────────────────            ─────────────────────────────
fs watchers (fsnotify, paths only)
poll timers, debounce, serialization
spool (SQLite via modernc.org/sqlite, no CGo)
exporters (Opik HTTP(S), JSON dir)
health/state, gap detection            ──┬──▶ claude-reader: pinned Agent SDK
Codex app-server JSON-RPC client         └──▶ codex app-server subprocess
OMP documented JSONL reader
```

- The Go daemon idles with watchers and timers only. Helpers exist solely
  during a sweep, so background memory stays at the Go baseline.
- `claude-reader` is a small Node CLI with the pinned SDK (currently 0.3.217):
  paginated `list` across all projects and `read <session-id> --dir <d>`,
  emitting raw `SDKSessionInfo` / `SessionMessage[]` JSON. Normalization lives
  in Go so there is exactly one canonical-transcript implementation.
  Versioned raw and normalized contract fixtures in `testdata/` guard the
  helper and normalizer boundary. The helper-local npm policy omits SDK peer
  packages used only by optional MCP-construction APIs; Earwig's bundled
  session APIs are exercised through the hermetic end-to-end suite after every
  clean `npm ci`.
- Codex needs no helper: app-server speaks JSON-RPC over stdio
  (`initialize`, `thread/list`, `thread/read`, `thread/turns/list`, and
  `thread/items/list`), which Go handles natively.
- OMP needs no helper or subprocess. The Go reader scans valid session headers
  under `omp_sessions_path` and follows the active `parentId` branch.
- Distribution: the brew formula ships the Go binary plus the helper as a
  `bun compile` single-file binary (no Node runtime dependency for users).
  During development the helper runs via `node`. The default helper path is
  resolved absolutely from the Earwig executable (including Homebrew
  `libexec` layouts), so daemon behavior never depends on its launch cwd.
- Rejected alternative: parsing Claude JSONL directly in Go. It would remove
  the helper but re-adopt the unstable-format dependency this design exists
  to avoid. Revisit only if Anthropic documents the transcript format.

Canonical transcript contract
-----------------------------

Earwig owns one versioned provider-independent contract:

- **Normalized transcript** `{schema_version: 1, source, capture, session,
  turns[]}` with turns
  `{id, status, started_at, completed_at, duration_ms, user_messages[],
  assistant_messages[] (kind: text|thinking), final_answer, trajectory[],
  following_user_messages[], error}`.
- **Turn status:** `completed`, `failed`, `interrupted`, or `in_flight`.
  Only completed and failed turns enter the spool. Provider stop reasons map to
  these shared values.
- **Trace IDs:** Claude and OMP use deterministic UUIDv7 values. The inputs are
  the turn-start time, provider, session ID, and turn ID. Codex uses the native
  turn UUIDv7. Synthetic Codex IDs use the deterministic scheme.
  This deliberate split preserves identity continuity with previously captured
  traces. Opening an older spool migrates hashed Codex rows to native IDs and
  requeues them once under the compatible identity.
- **Capture policy:** full fidelity (thinking, tool arguments/results,
  file contents) with secret-pattern redaction inside command text and binary
  payloads replaced by placeholders; policy is stamped into every transcript
  as `capture` metadata. Configurable; the public-release default flips to
  conservative (see Staging).
- **Compaction markers:** Claude summary messages and OMP `compaction` entries
  become session metadata, not turns. Synthetic Claude inputs are flagged and
  excluded from redirect evidence.

Contract fixtures: a JSON fixture set (raw provider payload → expected
normalized transcript, including trace UUIDs) is checked into this repository.
Tests require byte-identical canonical output. Changes to those fixtures are
explicit capture-contract changes and must be reviewed with the normalizer;
they are never regenerated from a consuming application.

High-level behavior
-------------------

A **sweep** is the only unit of work; every trigger funnels into it:

1. List sessions globally and exhaust provider pagination, then keep those
   whose recorded cwd is equal to or nested beneath a watched workspace root
   and whose `last_modified` exceeds the spool's record. Provider-side cwd
   filters are deliberately not used because both providers define them as
   exact-project filters rather than recursive workspace-root filters.
2. Read changed sessions through the supported interfaces (helper /
   app-server), normalize, and upsert completed/failed turns into the spool
   keyed by trace UUID. Content hash decides whether an existing row is
   rewritten.
3. Record compaction markers; evaluate the gap predicate.
4. Drain unexported/stale-hash rows to enabled exporters.
5. Update checkpoint state and health.

The daemon serializes its sweeps. Hooks and manual sweeps can run in other
processes. Each session checkpoint, gap warning and its turns commit together.
A late read may add missing turns but cannot overwrite a newer checkpoint.
The spool may contain the only surviving copy of pre-compaction turns.

### Triggers, tightest guarantee first

| Trigger | Latency | Role |
| --- | --- | --- |
| Claude `PreCompact` hook (opt-in) | before compaction | closes the compaction race deterministically |
| Claude `Stop`/`SessionEnd` hooks (opt-in) | seconds | prompt per-turn capture |
| fsnotify on `~/.claude/projects/` and `$CODEX_HOME/sessions` (paths/mtime only, 2 s debounce) | seconds | default event source |
| active poll: 15 s while any watched session changed in the last 10 min | ≤15 s | net for dropped/coalesced fs events |
| idle poll: 5 min | ≤5 min | staleness bound |
| startup catch-up sweep | at start/wake | downtime recovery |

Codex has no compaction-loss window. Earwig reads thread metadata, then pages
through turns and items in ascending order. This returns the full history
without one unbounded JSON-RPC response. The trigger stack exists for Claude.

### Hooks are opt-in, tool-managed

`earwig hooks install` prints the exact settings JSON, asks for
confirmation, then writes `PreCompact`, `Stop`, and `SessionEnd` entries to
the user's Claude Code settings; `hooks remove` deletes exactly those
entries. Hook commands invoke the managed `earwig hook claude` entrypoint,
which reads the documented hook JSON from stdin, validates `session_id` and
the optional absolute `cwd`, and runs a targeted sweep in-process. Hooks with
`cwd` read that session directly through the SDK instead of enumerating every
session. Workspace-root filtering still applies; older payloads without `cwd`
retain the global lookup. The hook commits capture synchronously and attempts export before
returning. When another process owns the export lock, pending turns wait for
the next sweep. Session IDs and paths are never shell-expanded or
interpolated into commands, and the hook entrypoint always exits 0 so a broken
capture path can never block the user's session.
The default (no hooks) still works through fs events and polling.

Export planning uses a covering metadata index and materializes eligible row
IDs before loading payloads. Already-exported or quarantined transcripts are
not read just to determine that there is no work. A separate session metadata
index covers session counts, capture timestamps, and status queries. Existing
spools build these indexes once on upgrade; transcript payloads and export
checkpoints are preserved.

Spool
-----

SQLite (`modernc.org/sqlite`, pure Go) at
`~/.local/share/earwig/spool.sqlite`, mode `0600`:

```sql
sessions(provider, session_id, cwd, summary, last_modified_ms,
         last_swept_ms, compaction_count, gap_warned,
         PRIMARY KEY (provider, session_id));
turns(trace_uuid PRIMARY KEY, provider, session_id, turn_id, turn_status,
      started_at_ms, completed_at_ms, payload_json, content_hash,
      captured_at_ms);
exports(trace_uuid, exporter, exported_at_ms, content_hash,
        PRIMARY KEY (trace_uuid, exporter));
export_failures(trace_uuid, exporter, target_key, failed_at_ms,
                content_hash, error, permanent,
                PRIMARY KEY (trace_uuid, exporter));
opik_receipts(trace_uuid, endpoint, pending, PRIMARY KEY (trace_uuid, endpoint));
health(key PRIMARY KEY, value_json);
```

Each `payload_json` is a per-turn envelope (`schema_version`, `source`,
`capture`, a stable slim session header, and one `turn`), never a copy of the
whole transcript. Opening an older spool migrates legacy whole-transcript rows
in bounded batches.

An initialization lock serializes WAL setup and migrations. Each SQLite
connection sets a five-second busy timeout before its first query. Write
transactions use `BEGIN IMMEDIATE` to reserve the writer before reading
state that another hook could invalidate.

Automatic delivery checkpoints track the last successful hash per turn and
exporter. Manual snapshots leave those checkpoints alone. An advisory lock
serializes publication and pruning across processes without holding a SQLite
transaction over network I/O.

Both explicit and automatic Opik exports record intent before sending.
An interrupted or uncertain first delivery keeps the turn protected until
a successful retry. Before deleting old
turns, prune checks the configured server for `kept` and `promoted` tags. It
retains turns delivered elsewhere without contacting historical endpoints.
Legacy automatic checkpoints lack an endpoint and require the configured
server. Failed verification or a changed receipt snapshot aborts deletion.

Exporters
---------

Each exporter names its destination and implements `Publish(ctx, spool, row)`.
A drain processes up to 500 rows in pages of 25. It checkpoints successful
writes even if a later row fails. Permanent errors quarantine the specific
payload and destination. Transient errors stop that drain until the next sweep.

- **opik** — accepts local or remote HTTP(S) endpoints, including Tailscale IP
  and MagicDNS names, while rejecting embedded URL credentials and unsupported
  schemes. For example, `opik_url = "http://opik.my-tailnet.ts.net:5173"`.
  It creates traces by stable ID and, on the
  pinned Opik 2.2.52 duplicate-ID conflict, updates them through
  `PATCH /traces/{id}`. User messages map to Opik `input`; assistant messages
  and final answer map to `output`; trajectory, redirect evidence, capture
  policy, and source identity stay in `metadata`. Project name is configurable
  (`opik_project`, default `OPIK_PROJECT_NAME` or `earwig`); threads use the
  session ID and tags include `auto-checkpoint`, `inbox`, provider, and status.
  PATCH deliberately omits `name` and `tags`: once a trace exists, those are
  upstream-owned curation state and Earwig must not erase `promoted`, `kept`,
  or another importer's review labels. It never adds anything to annotation
  queues — curation (promote/discard) belongs to the consuming workflow or the
  Opik UI.
- **jsondir** — atomically replaces one JSON file per turn under the output root; the
  zero-infrastructure default for new users.

Compaction gap detection
------------------------

One predicate, per Claude session per sweep: a compaction marker with
timestamp later than the session's `last_swept_ms` ⇒ turns may have completed
and been compacted inside a blind window. Set `gap_warned`, emit one
conspicuous warning (session, compaction time, window) in the log and
`status`. A session with no prior Earwig checkpoint is adoption history, not a
known daemon blind window, and is exempt. No fuzzier heuristics.

A warning remains active until the operator reviews and acknowledges it.
Acknowledgement clears only the warning marker. It does not change captured
sessions or turns. A later compaction gap activates the warning again.

Commands and process model
--------------------------

- `earwig sweep [--session <id>] [--provider codex|claude|omp]` — one
  sweep. Provider failures exit 1. Export outages leave captured turns queued.
- `earwig watch` — foreground daemon; single instance via exclusive
  OS advisory lock next to the spool (second invocation exits 2 with holder
  PID; lock ownership is released automatically if the process dies).
- `earwig install` / `uninstall` — launchd agent (`KeepAlive`,
  `RunAtLoad`) or Linux systemd user service after printing the definition and
  confirming. Both carry an absolute program path, working directory, and
  install-time `PATH` so the helper, `node` (development), and `codex` resolve
  in the service environment.
- `earwig doctor` — preflight the platform, config, roots, helper, provider
  commands, and output paths. Read existing spool diagnostics in read-only mode.
- `earwig version` — report version, source commit, and build timestamp from
  release-time linker metadata.
- `earwig status` — running state, last poll, last successful sweep,
  sessions tracked, turns captured (total / 24 h), exporter lag, compactions
  observed, gap warnings. Exit 1 for capture errors, watcher errors, lag or gaps. `--json` provides a
  stable machine-readable representation.
- `earwig sessions` — recent captured-session metadata ordered by provider
  activity time. The default human view prioritizes project, title, turn count,
  and a globally unique short ID; `--long` exposes full paths, IDs, timestamps,
  and gap state. Provider, project, literal search, limit, warning-only, and
  JSON filters never load turn payloads.
- `earwig sessions show <id-prefix>` — resolve an exact ID or globally unique
  prefix and show the session's complete metadata without loading its turns.
- `earwig sessions acknowledge <id-prefix>|--all` — clear reviewed gap
  warnings without changing captured content.
  Codex numeric activity timestamps are normalized from Unix seconds into the
  spool's millisecond convention.
- `earwig stop` signals the lock holder. `earwig prune` applies retention checks.
- `earwig export --dir …` captures first unless given `--stored-only`, then
  streams a complete snapshot. `earwig export opik` resolves every session
  selector before sending any turns.
- The public command tree uses Cobra for grouped help, nested commands, POSIX
  flags, required-flag validation, typo suggestions, and shell completion.
- Config: `~/.config/earwig/config.toml` — workspace roots (default:
  the user's home-scoped provider dirs, i.e. all projects), enabled
  providers/exporters, cadences, capture policy, `spool_path`, `opik_project`,
  and helper path. Relative configured paths resolve from the config file;
  `$CODEX_HOME` controls the watched Codex sessions directory. An absent
  default file selects built-in defaults. An explicit `EARWIG_CONFIG` must
  exist. Unknown keys, empty root paths and invalid poll durations fail loading.

Child-process ownership invariant
---------------------------------

The watcher has one sweep worker and a one-slot queue. Events arriving during
a sweep request one follow-up. Cancellation stops new work and joins the
worker before releasing the lock and closing SQLite.

Every started provider process has a single owner responsible for calling
`Wait`. Cancellation kills the helper process group. Claude drains stdout
before waiting. Codex bounds request time and closes a failed transport.
The next eligible thread gets one reconnect attempt per sweep. Provider IDs
are validated before use and passed as arguments or JSON values.

Error handling
--------------

- **Exporter down:** capture continues; row stays unexported; `status` says
  `behind`; next healthy sweep drains. The daemon never starts Docker/Colima
  or any backend.
- **Permanent exporter row failure:** record the trace, payload hash, exporter
  target, and error; continue exporting later rows; keep the exporter visibly
  behind. The quarantined row retries automatically when its content changes
  or exporter URL/project changes. Opik cross-project conflicts direct users
  to configure the project that already owns the trace.
- **Provider read failure:** skip that session, join the error into the sweep
  result, and surface it in health/status immediately. Its mtime checkpoint is
  not advanced, so the next trigger retries without a hot inner loop.
- **Contract drift** (helper/SDK or app-server schema surprise): fail loud,
  stop sweeping that provider, report in `status`. Never fall back to raw
  session-file parsing.
- **Spool corruption:** opening the spool fails. Preserve the database and WAL
  for recovery. Replaying provider data may omit previously compacted turns.
- **Missing helper:** the Claude error appears in health while the other
  providers continue.

Distribution
------------

Tagged releases build native macOS and Linux archives for `amd64` and
`arm64` with the compiled Claude helper, checksums, provenance attestations
and a Homebrew formula. The release workflow requires tap write access.
See [RELEASING.md](./RELEASING.md) for the release checks.

Consumer integration: downstream evaluation systems read Earwig's Opik output,
filter new traces through the `inbox` tag, and own their review queues,
promotion, datasets, and experiments. Earwig remains responsible only for
capture, durable spooling, normalization, and export.

Testing approach
----------------

The binding definition of done is [`VALIDATION.md`](./VALIDATION.md): every
change must pass `scripts/verify` (hermetic) and `scripts/verify-live`
(local integration), and completion reports must include their output. The
notes below describe the intent behind those suites.

- **Go unit:** byte-identical canonical normalization against versioned contract
  fixtures and UUID vectors (including both Codex identity paths), sweep
  planning, spool migrations/upsert/rehash, the gap
  predicate, hook state safety, lock contention, and exporter row isolation.
- **Helper unit (Node):** list/read JSON contract plus a hermetic end-to-end
  sweep through the pinned SDK over a redacted recorded JSONL session in an
  isolated `CLAUDE_CONFIG_DIR`.
- **Integration (local, non-billable):** dedicated-project Opik create/update,
  curation preservation, poisoned-row isolation, stopped-backend recovery,
  and fail-closed prune; daemon SIGKILL convergence, concurrent-hook database
  contention, timeout recovery, launchd environment simulation, stop/status,
  and idle RSS. Every live artifact uses an isolated spool and is cleaned up.
- **Manual:** one MCP-heavy Claude session driven to compaction with the
  daemon running (zero lost completed turns) and one across a stopped window
  (exactly one gap warning naming the session).

Acceptance criteria
-------------------

Stage A:

- Given the shared fixtures, Go normalization output is byte-identical to
  the reference output, including trace UUIDs.
- `sweep` twice back-to-back: second run performs zero exporter writes;
  exactly one Opik trace exists per completed turn.
- With Opik stopped, `sweep` captures to the spool, exits 0, reports
  `behind`; a later sweep drains without duplicates.
- A session whose cwd is outside every configured workspace root is never
  read.

Stage B:

- Daemon running, active Claude session, no hooks: a completed turn is in
  the spool within 30 s of `end_turn`.
- Delete spool + state, restart: everything still provider-visible is
  re-captured; Opik trace count is unchanged.
- Compaction during downtime ⇒ exactly one gap warning on next start;
  compaction after a successful sweep of that session ⇒ none.
- Second `watch` exits 2 without sweeping. Idle daemon RSS < 30 MB.

Stage C:

- With hooks installed, `PreCompact` triggers a sweep that completes before
  compaction proceeds; a session compacted immediately after a completed
  turn loses nothing.
- `hooks remove` restores settings byte-for-byte apart from the removed
  entries.

Open questions
--------------

1. Whether Codex `notify` provides a usable turn-completion trigger worth
   wiring, or fs events + polling suffice (default assumption).
2. Empirical confirmation that Codex `thread/read` retains pre-compaction
   turns (stage A spot-check; update this doc with the result). **2026-07-17:
   the app-server protocol was exercised against the local earwig workspace,
   but its list contained no completed thread to read, so retention across
   compaction remains unconfirmed rather than assumed.**
3. Whether `getSessionMessages` pagination (`limit`/`offset`) is needed for
   very large sessions or whole-session reads stay fast enough (measure in
   stage A). **2026-07-17: a 367-message real Claude session read in 130 ms
   through SDK 0.3.212 without pagination. This is encouraging only; retain
   the open question for very large/MCP-heavy sessions.**
