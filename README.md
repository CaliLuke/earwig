# Earwig

Earwig is a standalone, local daemon that captures completed turns from Codex,
Claude Code, and OMP. It stores turns in SQLite and exports them to JSON files
or [Opik](https://www.comet.com/docs/opik/).

Capture is independent of exporter availability: if Opik is unreachable,
Earwig keeps the turns in its local spool and retries them on a later sweep.

## Install

Release bundles contain both Earwig and its compiled Claude reader, so Node.js
is not required at runtime. On macOS or Linux, install with Homebrew:

```sh
brew install caliluke/tap/earwig
earwig doctor
brew services start earwig
```

Using the fully qualified formula name trusts only Earwig, as required for
non-official taps by Homebrew 6.0 and newer.

Alternatively, download the archive for your OS and architecture from the
[GitHub releases page](https://github.com/CaliLuke/earwig/releases), verify it
against the adjacent `.sha256` file, and put both `earwig` and
`claude-reader` in the same directory. Then run `earwig doctor` followed by
`earwig install`; the latter previews and confirms a launchd user agent on
macOS or a systemd user service on Linux.

Earwig intentionally captures full conversation and tool-use content by
default. Its default workspace root is your home directory and its default
JSON and SQLite outputs are under `~/.local/share/earwig`. Narrow
`workspace_roots`, disable an exporter, or change the output paths in
`~/.config/earwig/config.toml` before starting the service if desired.

An explicit `EARWIG_CONFIG` must point to an existing file. Earwig rejects
unknown keys so a typo cannot silently widen the capture scope. Relative
paths in the file resolve from its directory.

Earwig reads OMP sessions from `~/.omp/agent/sessions` by default. Set
`omp_sessions_path` when OMP stores the active profile in a different path.
To refresh a previously captured session with missing prompt text, run
`earwig sweep --provider omp --session <full-id>`. A targeted sweep bypasses
the modification-time check and can restore previously pruned turns that
are still present in the source.

## Build and run

Building from source requires Go 1.26.12 or newer and Node.js 18 or newer.

```sh
npm ci --prefix helpers/claude-reader
go build -o earwig ./cmd/earwig
./earwig sweep
./earwig status
```

Run the hermetic quality gates with `./scripts/verify`. Before a release, run
the network-dependent dependency checks with `./scripts/verify-security` and
the local integration suite with `./scripts/verify-live`. The suite starts
a disposable Opik 2.2.52 stack through Docker unless `EARWIG_OPIK_URL`
selects an existing test server. Run `./scripts/verify-distribution` to
check the native bundle.

Run `./earwig watch` for a foreground daemon. On macOS and Linux,
`./earwig install` can install it as a user service after showing the generated
configuration and asking for confirmation.

Earwig reads configuration from `~/.config/earwig/config.toml`. A missing
configuration file is valid and uses local defaults.

## Opik over Tailscale

`opik_url` accepts local or remote HTTP(S) endpoints, including Tailscale IP
addresses and MagicDNS names. For example:

```toml
workspace_roots = ["/Users/you/Documents/code"]
claude = true
codex = true
omp = true
omp_sessions_path = "/Users/you/.omp/agent/sessions"

opik_url = "http://100.64.0.10:5173"
opik_project = "earwig"
```

Or, when Opik is exposed through a MagicDNS name or `tailscale serve`:

```toml
opik_url = "https://opik.your-tailnet.ts.net"
opik_project = "earwig"
```

The machine running Earwig must be able to resolve and connect to the chosen
endpoint. On the homelab machine, Opik must either listen on an address
reachable through Tailscale or be published from its loopback port with a
Tailscale/reverse-proxy configuration.

Earwig follows valid HTTP(S) redirects. URLs containing embedded credentials,
URLs without a host, and non-HTTP(S) schemes are rejected. HTTPS endpoints
must present a certificate trusted by the machine running Earwig.

After changing the endpoint, run a sweep and inspect exporter health:

```sh
./earwig sweep
./earwig status
```

Earwig exports conversation and tool-use content, so only configure an Opik
endpoint you trust. The tailnet transport protects traffic in transit, but
access control and retention on the Opik host remain the operator's
responsibility.

To export only specific sessions without configuring the automatic Opik
exporter, pass each captured session ID (or unique prefix) directly:

```sh
earwig export opik \
  --url https://opik.your-tailnet.ts.net \
  --project earwig \
  --session 019fb35e \
  --session 029fb35e
```

This explicit export reads the selected turns from the existing local spool.
It does not recapture provider data, drain unrelated pending turns, or require
a configuration file.

## Commands

- `earwig sweep [--session <id>] [--provider codex|claude|omp]` captures once.
  A capture failure exits 1. Export outages leave turns queued for retry.
- `earwig watch` runs the foreground daemon.
- `earwig sessions` lists recent sessions by project and title. `--search`
  matches metadata and indexed captured content. Filter with `--project`,
  `--provider`, `--min-turns`, or `--warnings`. Use `--long` for full
  paths and IDs, or use `--json` for scripts.
- `earwig sessions show <id-prefix>` shows complete metadata for one session.
- `earwig turns <id-prefix>` lists captured turns and shows the configured JSON
  directory. Add `--turn <id>` to print one normalized turn. Add `--json` for
  machine-readable output.
- `earwig sessions acknowledge <id-prefix>` clears one reviewed gap warning.
  Use `--all` to clear all reviewed warnings. Captured turns remain unchanged.
- `earwig status` reports daemon, capture, and exporter health in a readable
  summary. Add `--json` for machine-readable output.
- `earwig stop` stops the running daemon.
- `earwig hooks install|remove` manages Claude PreCompact, Stop and SessionEnd hooks.
  If you use `EARWIG_CONFIG`, reinstall existing hooks with the variable set
  so Claude keeps using the same absolute config path across workspaces.
- `earwig prune --older-than <duration>` removes old, unprotected turns.
  Prune checks the configured Opik server for `kept` and `promoted` tags.
  It keeps turns exported to other servers and aborts on failed lookups.
- `earwig export --dir <path>` captures once, then writes every captured turn
  to the directory. It reports the turn count and returns an error if capture or
  writing fails. Add `--stored-only` to skip capture and copy the existing spool.
- `earwig export opik --url <url> --session <id>...` exports only selected
  captured sessions directly to Opik.
- `earwig install|uninstall` manages the macOS launchd or Linux systemd user
  service.
- `earwig doctor` checks configuration, paths, provider dependencies, and the latest capture result.
- `earwig version` prints release build metadata.
- `earwig completion bash|zsh|fish|powershell` generates shell completion.

Run `earwig help` to see the grouped command list or
`earwig help <command>` for flags and examples.

See [DESIGN.md](DESIGN.md) for architecture and behavior,
[VALIDATION.md](VALIDATION.md) for the test contract, and
[RELEASING.md](RELEASING.md) for maintainer release steps.

## License

Earwig is available under the [MIT License](LICENSE).
