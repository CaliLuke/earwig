earwig — Validation Contract
============================

This is the definition of done for every change. It exists because the defect
classes found in review were invisible to the original test suite by
construction: self-authored fixtures, no live-backend testing, no
process-lifecycle testing, and no invariant checks on user-owned state. These
validations close those classes, not just past instances.

Rules
-----

1. **Meta-rule:** when any new defect is found, first reproduce it as a
   failing check in one of these suites, then fix it. A fix without a
   permanent check does not count as fixed.
2. Hermetic and live behavioral checks are wired into two entry points:
   - `scripts/verify` — hermetic. No network, no real user directories, no
     Opik, no provider binaries required. Runs everywhere, always.
   - `scripts/verify-live` — integration against a configured Opik endpoint or
     an isolated, pinned Testcontainers stack when no endpoint is configured. It
     uses an isolated spool file and a dedicated Opik project. It never starts a
     model conversation or bills anything. An unavailable dependency fails the
     applicable test; Opik integration tests must not skip.
   Release dependency checks are wired into `scripts/verify-security`. This
   third entry point is network-dependent by design and runs before releases,
   not in the offline commit gate.
3. A skipped item is a blocker for claiming a stage complete unless the user
   explicitly waives it.
4. Completion reports paste the full output of both scripts, the measured
   idle RSS, every SKIP with its reason, and any `DESIGN.md` deltas made in
   the same pass.

V1 — Static gates (`scripts/verify`)
------------------------------------

- `gofmt -l .` output is empty.
- `actionlint` accepts every GitHub Actions workflow.
- `go vet ./...` is clean.
- `go test ./...` passes.
- `go test -race ./...` passes.
- Helper: `node --test` passes; `package.json` pins
  `@anthropic-ai/claude-agent-sdk` exactly (no `^`/`~`);
  `package-lock.json` agrees with the pin.

V2 — Versioned capture-contract fixtures (`scripts/verify`)
-----------------------------------------------------------

- Fixtures under `testdata/` are the versioned Earwig capture contract. A
  fixture change must accompany and explain the corresponding normalizer or
  identity change; it is never regenerated from a consuming application.
- Go normalizer output is compared to the contract output as **full
  canonical JSON** (byte-identical after key-sorted marshaling), not sampled
  fields.
- Trace-ID vector table: at least 10 `(timestamp, provider, session, turn)`
  tuples, including naive timestamps, negative timestamps, and unicode turn
  IDs. Go must match every checked-in vector.
- Codex IDs: native UUIDv7 turn IDs pass through unchanged; non-UUIDv7 IDs
  fall back to the deterministic scheme; both paths covered by vectors.

V3 — Hermetic end-to-end (`scripts/verify`)
-------------------------------------------

- A temporary Claude directory uses recorded real-session fixtures. The helper
  and a sweep use an isolated spool and JSON exporter. The assertions cover
  turn status, in-flight exclusion, redirect links, redaction, and compaction.
- OMP fixtures cover file discovery, active branches, tool results, changed
  files, and completed-turn capture.
- Gap predicate, end-to-end truth table: a compaction occurring after a
  prior successful sweep of that session produces exactly one warning; the
  first-ever sweep of an already-compacted session produces zero.
- Planner: provider listing is global. Workspace roots include nested sessions
  and exclude outside sessions. A second sweep with unchanged mtimes performs
  zero provider reads. A changed session produces one read.
- Codex reads request metadata without turns. Separate paginated requests
  rebuild turns and items in ascending order. No full-history response is used.
- Spool migrations: opening a spool seeded with legacy whole-transcript rows
  and legacy hashed-Codex rows converts both; opening it a second time is a
  no-op (idempotent).
- CLI inspection: Cobra renders grouped root help, command-specific help,
  required-flag errors, and typo suggestions. Session listing preserves full
  IDs in JSON/long output, orders by normalized provider activity, counts
  turns, generates globally unique short IDs, and applies provider, project,
  literal-search, gap, and limit filters without loading payloads. Exact and
  unique-prefix detail lookups succeed. Ambiguous prefixes fail explicitly.
  Warning acknowledgement clears selected or all markers without changing
  session and turn rows.

V4 — Live Opik integration (`scripts/verify-live`)
--------------------------------------------------

- Fresh export → `GET` the trace and assert `input.user_messages`,
  `output.assistant_messages`, `output.final_answer`, tags, `thread_id`, and
  project are all correct.
- Unchanged re-sweep → zero exporter writes, asserted via the `exports`
  table.
- Update path: force a content-hash change → `POST` returns 409 → `PATCH`
  succeeds. Before the re-export, add a sentinel tag (`promoted`) and a
  custom name to the trace via the API; assert both **survive** the PATCH.
- Poisoned-row isolation: seed one row whose trace ID already exists in a
  different Opik project. The drain must export every other row, mark the
  poisoned row failed with a project-mismatch message visible in `status`,
  and never abort the batch.
- Exporter down (`opik_url` pointing at a closed port): the sweep
  still captures to the spool and exits 0; `status` reports behind and exits
  1; after restoring the URL, one sweep drains the backlog with no
  duplicates.
- Prune: rows tagged `kept`/`promoted` upstream are never deleted; with Opik
  unreachable, prune aborts and deletes nothing. Explicit session exports
  preserve curated turns without advancing automatic delivery checkpoints.

V5 — Daemon lifecycle (`scripts/verify-live`)
---------------------------------------------

- `kill -9` the daemon mid-sweep → an immediate restart succeeds; the next
  sweep converges the spool; no duplicate exports result.
- A second `watch` instance exits 2 and names the holder PID.
- Idle RSS is under 30 MB, measured 30 seconds after the startup sweep
  completes.
- Concurrency: while `watch` is actively sweeping, fire 5 parallel
  `earwig hook claude` invocations with valid stdin JSON. All exit 0, no
  output contains "database is locked", and all captures are present
  afterward.
- Hang resistance: with a stub helper that sleeps forever, the watch sweep
  times out, records the error in health, and the next trigger sweeps
  normally.
- Process ownership: the deterministic provider regression starts and reaps
  1,000 short-lived Codex children, and asserts that every `exec.Cmd` has a
  `ProcessState` after close. The watcher scheduler test drives 100 restart
  cycles with 25 concurrent events per cycle and asserts one active sweep.
- Signal shutdown: hermetic CLI subprocess tests send SIGINT and SIGTERM. The
  tests send each signal while a provider child runs. They make sure that the
  watcher joins the sweep. They make sure that the watcher releases its lock.
  They make sure that no child remains.
- macOS zombie stress: `scripts/verify-watch-processes` samples `ps` during
  foreground watcher runs. If a direct child becomes a zombie, the script
  fails. It limits the number of concurrent children. It repeats clean shutdown
  for SIGINT and SIGTERM. `EARWIG_STRESS_SECONDS` controls the duration of
  each signal phase.
- launchd simulation: `earwig sweep` run with `cwd=/` and environment
  reduced to `PATH=/usr/bin:/bin HOME=$HOME` still resolves the helper and
  config.
- `earwig stop` terminates the daemon; `status` then reports stopped.

V6 — User-state safety invariants (`scripts/verify`, fixture copies only)
-------------------------------------------------------------------------

- `hooks install` → `hooks remove` round-trip on a settings fixture that
  already contains foreign hooks **on the same events** → the result is
  byte-identical to the original.
- `hooks install` is idempotent: installing twice leaves exactly one managed
  entry per event.
- All three lifecycle hooks capture and export synchronously using the supplied
  session and workspace, without enumerating sessions. Workspace exclusions and
  legacy payloads without `cwd` remain supported.
- Settings that are invalid JSON, or where `hooks.<event>` has an unexpected
  type, are refused **without writing anything** — file unchanged, verified
  by hash.
- Tests never touch `~/.claude/settings.json`: a harness guard fails the
  suite if the settings path resolves outside the test temp directory.

Performance regression checks
-----------------------------

- `go test ./internal/spool -run '^$' -bench BenchmarkExportPlanning -benchmem`
  measures an empty export queue with 256 already-exported 64 KiB payloads.
- Pending-export tests verify filtering before the batch limit and complete
  payload retrieval. Migration tests verify existing turns survive index creation.
- Before releasing changes to capture performance, compare hook and status
  latency on an isolated database snapshot. Measure initial index construction
  separately from steady-state operation, including sessions with completed turns.
- Supported-surface tripwire: a check rejects direct reads of undocumented
  Claude and Codex session files. The OMP reader is exempt because OMP
  documents its JSONL entry model.
- Opik URL tripwire: exporter URL validation accepts loopback, Tailscale IP,
  and MagicDNS hosts, follows valid remote redirects, and rejects credentialed
  URLs, missing hosts, and unsupported schemes.

V7 — Reporting discipline
-------------------------

Every completion report includes:

- the full output of `scripts/verify` and `scripts/verify-live`;
- the measured idle RSS figure;
- each skipped item with its reason;
- any `DESIGN.md` changes made in the same pass.

V8 — Release dependency audit (`scripts/verify-security`)
---------------------------------------------------------

- Run `govulncheck` with the installed binary when available, otherwise with
  the pinned `golang.org/x/vuln/cmd/govulncheck@v1.6.0` fallback.
- Run `npm audit --omit=dev` against the pinned Claude helper lockfile.
- Both scans must report zero actionable vulnerabilities before release.

V9 — Distribution smoke test (`scripts/verify-distribution`)
------------------------------------------------------------

- Build the current native archive with release linker metadata and a
  Bun-compiled, standalone Claude reader.
- Verify the archive checksum, extract it into an isolated directory, and run
  the packaged `version`, helper `list`/`read`, and `doctor` commands without
  relying on repository-relative paths.
- Render the four-platform Homebrew formula from synthetic checksums and check
  its Ruby syntax.
- CI runs this check on Linux. Tagged releases verify the Mach-O architectures
  and ad hoc signatures of both Mac bundles. Run the downloaded Apple Silicon
  bundle on its target hardware with `scripts/verify-distribution VERSION DIR`.
  Publication requires hermetic verification, live tests and dependency audits.
