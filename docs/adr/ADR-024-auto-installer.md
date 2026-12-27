# ADR-024: Auto-installer `scripts/install.sh`

- **Status**: Accepted
- **Date**: 2026-11-26

## Context

Configuring a supported CLI against the proxy means editing a different format
for each one (`~/.claude/settings.json`, `~/.codex/config.toml` plus
`~/.codex/auth.json`, `opencode.json`) and knowing which model ids the proxy
exposes. This is the step where a new operator gives up. One script detects the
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

### Files and the managed surface

The script detects Claude Code, Codex and OpenCode and configures the selected
ones. It owns only the entries below; everything else in a file is preserved.

| CLI | File | Managed entries |
|---|---|---|
| Claude Code | `~/.claude/settings.json` | `env`: `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_MODEL`, `ANTHROPIC_DEFAULT_HAIKU_MODEL`, `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY = "1"` |
| Codex | `~/.codex/config.toml` | top-level `model`, `model_provider = "proxyllm"`, `model_reasoning_effort`; `[model_providers.proxyllm]` (`name`, `base_url = <url>/v1`, `wire_api = "responses"`, `requires_openai_auth = true`, `model_catalog_url = <url>/v1/model_catalog`); `[features] api_key_model_discovery = true` |
| Codex | `~/.codex/auth.json` | `OPENAI_API_KEY`, `auth_mode = "apikey"` |
| OpenCode | `~/.config/opencode/opencode.json` | `provider.proxyllm` (`npm: "@ai-sdk/openai-compatible"`, `options.baseURL`, `options.apiKey`, up to 20 model entries) and the default `model = "proxyllm/<model>"` |

### Write discipline

- Every write happens through `propose`: a temp copy is transformed; a real run
  backs the previous file up as `<file>.bak.<epoch>` and replaces it with mode
  0600. `--dry-run` prints a unified `diff` of every file and writes nothing.
- `--uninstall` removes only the keys, blocks and tables above (the whole `env`
  object is removed when it empties) and the installer state file; it never
  removes the CLI's own settings and never touches files it did not manage.
  Backups are kept for the configuration files; `uninstall_codex` removes
  `auth.json` backups because they contain the client key. `--dry-run`
  prints `would remove …` lines per file.
- The key never lands in argv or a URL: the probe builds its bearer header via
  `curl --config -`, and the state file
  `~/.config/proxyllm/installer.json` records choices only, never the key.

## Consequences

- The single-pass flow (arrow-key menus, remembered choices, inline verify) is
  [ADR-030](ADR-030-installer-single-pass-flow.md); this ADR owns the script's
  identity, file surface and reversibility contract.
- `scripts/test-install.sh` drives the menus with keyed input from a file and
  asserts the written files; `shellcheck` stays clean.
- The CLI-plain matrix carries an installer cell per CLI, so the written files
  are exercised by the real CLIs.

### Known limits

- The script installs no CLI and uses no package manager.
- The JSON merges need `python3`; without it the affected CLI is skipped with a
  warning. The TOML merge is awk-based.
