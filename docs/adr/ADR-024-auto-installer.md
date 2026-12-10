# ADR-024: Auto-installer `scripts/install.sh`

- **Status**: Accepted
- **Date**: 2026-11-26

## Context

Configuring a CLI against the proxy means editing a different format for each
one (`~/.claude/settings.json`, `~/.codex/config.toml`, `opencode.json`) and
knowing which model ids the proxy exposes. This is the step where a new
operator gives up. The v2.0.0 work order asks for one script that detects the
installed CLIs, writes their configuration and can undo it.

The script runs on the operator's machine, often with no Go toolchain and no
Node package installed by it. It must never install a CLI, never log a key and
never destroy an existing configuration.

## Criteria

- P0: no secret in output, logs or process arguments beyond what the user
  typed.
- P0: idempotent — a second run produces the same files; existing settings are
  preserved.
- P0: a failed probe aborts before writing anything.
- P1: one file, no runtime beyond bash and `curl`; `python3` or `jq` used when
  present for JSON.
- P1: reversible — `--uninstall` removes only what the script wrote.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Documentation only | No code | The gap stays |
| A Go/Python installer | Robust parsing | A second runtime to install; contradicts "download and run" |
| A bash script with optional `python3`/`jq` (this ADR) | Runs anywhere bash runs; reviewable | JSON handling needs a fallback; three config formats to merge |

## Decision

`scripts/install.sh`, a single bash script with `set -euo pipefail`, invoked as
`curl -fsSL …/scripts/install.sh | bash` or downloaded and reviewed first.

## The installed script's behavior

Inventory of the shipped script (reads top to bottom; the prompts and outputs
are quoted verbatim so the UI copy a redesign would move is pinned here).
Three runs are described: a fresh machine, a second run, and the uninstall.

### Run order on a fresh machine

1. Argument parse: `--dry-run`, `--uninstall`, `--yes`, `--help`. Unknown
   arguments exit with `error: unknown argument: …`.
2. `curl` is required (`error: curl is required`); `python3` or `jq` is
   required only to read the model list
   (`error: python3 or jq is required to read the proxy model list`).
3. `ask_url` — prompt `Proxy URL [http://localhost:8080]:`, a plain terminal
   read; the default applies when the operator answers empty. Pre-set
   `PROXYLLM_URL` skips the prompt; `--yes` substitutes the default.
4. `ask_key` — prompt `Client API key (pk_...):`, hidden read (`read -rs`);
   an empty answer aborts with `error: an API key is required`.
   `PROXYLLM_API_KEY` skips the prompt.
5. `probe` — `GET {url}/v1/models` with the bearer header built via
   `curl --config -` (the key never lands in argv or a URL). Failures abort
   with `error: cannot reach … v1/models — check the URL, the key and that
   the proxy is running`; an empty model list aborts with
   `error: the proxy answered no models — create a model row in the console
   first`.
6. `select_clis` — prompt `Detected CLIs:` numbered, then
   `Select one or more (e.g. "1 3", "all", "none"):`. Numbers pick; `all`
   picks everything; `none`/empty exits with `Nothing selected.`
   `PROXYLLM_CLIS` replaces the prompt.
7. Confirmation — `About to configure: …` and `Continue? [Y/n]` (skipped
   under `--yes`, non-interactive env runs, and `--dry-run`).
8. Per selected CLI, in the fixed order claude → codex → opencode (the
   details below).
9. Final output — `Done. Start each CLI and check its first request in the
   PROxyLLM Logs page.` plus one start line per CLI:

   - `Claude Code: claude`
   - `Codex:       export PROXYLLM_API_KEY=<pk key>; codex`
   - `OpenCode:    opencode`

### Per-CLI prompts and files

| CLI | Prompt | File | Written keys |
|---|---|---|---|
| claude | model: `Default model [<claude-ish id>]:` (numbered list `Available models:`; the auto-picked default is the first claude/anthropic-named model, else the first model) | `~/.claude/settings.json` | `env.ANTHROPIC_BASE_URL`, `env.ANTHROPIC_AUTH_TOKEN`, `env.ANTHROPIC_MODEL`, `env.ANTHROPIC_DEFAULT_HAIKU_MODEL` (first haiku/flash/mini/small-named model ≠ main), `env.CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY = "1"` |
| codex | model as above, then `Codex reasoning effort [low/medium/high/xhigh] (medium): ` | `~/.codex/config.toml` | managed block `model`, `model_provider = "proxyllm"`, `model_reasoning_effort`; provider table `[model_providers.proxyllm]` with `name`, `base_url = <url>/v1`, `wire_api = "responses"`, `env_key = "PROXYLLM_API_KEY"`, `model_catalog_url = <url>/v1/model_catalog`; `[features]` `api_key_model_discovery = true` |
| opencode | model as above (default: first model) | `~/.config/opencode/opencode.json` | `provider.proxyllm` = `{npm, name, options.baseURL}` with up to 20 model entries; `data.model = "proxyllm/<model>"` |

Every write happens through `propose`: a temp copy is transformed, a real run
backs the previous file up as `<file>.bak.<epoch>` and replaces it
(permissions set to 0600); `--dry-run` prints a unified `diff` of every file
and writes nothing.

### What the user does afterwards

The script does not install a CLI and does not export environment variables:

- Claude Code needs nothing more (its config carries the token).
- Codex needs `PROXYLLM_API_KEY` exported in the operator's shell — one extra
  manual step before the first `codex` start.
- OpenCode needs the key for its proxyllm provider: the script suggests
  `export PROXYLLM_API_KEY=<your pk key>` or
  `opencode auth login proxyllm`.

### A second run

The prompts repeat in full (nothing is remembered — the URL default is the
only preselection). The per-CLI merges replace their managed keys/tables and
leave the operator's other settings untouched, so a rerun is the same shape as
a fresh run; new timestamped `.bak` copies appear next to the files.

### Uninstall

`--uninstall` walks the three files in order and removes ONLY the keys, blocks
and tables listed above (the whole `env` object is removed when it empties;
claude's five keys, codex's managed block + provider table + the
`[features]` line, opencode's proxyllm provider + the `proxyllm/` model key).
Backups as above; `--dry-run` prints `would remove …` lines per file. It
never removes the CLI's own settings and never touches files it did not
manage.

### Known gaps this ADR accepts

- Numbered selection and typed model input only — no arrow-key menus.
- No state is remembered between runs.
- Codex's `PROXYLLM_API_KEY` stays a manual export; OpenCode's key is left to
  `auth login` or a manual export.
- The matrix's CLI-plain driver never invokes the script, so the written
  files are never exercised by a real CLI in CI.
