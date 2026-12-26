# ADR-030: Installer single-pass flow with remembered choices

- **Status**: Accepted
- **Date**: 2026-12-10

## Context

An installer run should ask only the connection facts, let the operator pick
CLIs and models, write the chosen configuration and end with a start command.
Arrow-key menus and remembered choices keep a repeat run short without turning
the installer into a second runtime.

## Criteria

- P0: only the required facts are asked; everything else has a suggestion the
  Enter key accepts.
- P0: the key never appears in output, state or arguments; files carrying it
  are 0600.
- P1: keyboard-only operation: arrows/Enter/Space/Escape.
- P1: the second run reuses the first run's choices as defaults, never the
  key.
- P1: the write discipline and reversibility contract stay ADR-024's.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Numbered prompts, no remembered choices | Simple bash | More typing every run; a failed start is discovered on the first real session |
| Arrow-key menus + state + inline verify (this ADR) | One pass, keyboard-native, a failed start surfaces immediately | Menu and state code in bash; a TTY-less run still needs the env path |
| A TUI binary (Go) | Richer UI | A second runtime to install — contradicts ADR-024 |

## Decision

The flow, in order:

1. **Connect** — URL, then key. The URL defaults to the remembered value or
   `http://localhost:8080`; the key has no default and is read hidden. The probe
   follows: `GET {url}/v1/models` with the bearer header built via
   `curl --config -`; a failure or an empty model list aborts before any write.
2. **CLIs** — a multi-select menu of the DETECTED CLIs, with the remembered
   selection preselected. A CLI absent from the machine is not an option; an
   empty detection ends with install-the-CLI links.
3. **Per CLI** — the choices below, each with the remembered value preselected:

   | Choice | CLI | Suggested from |
   |---|---|---|
   | Main model | all | the first claude/anthropic-named model for Claude Code, otherwise the proxy's first model (the proxy answers `/v1/models`) |
   | Small model | Claude Code | the first haiku/flash/mini/small-named model different from the main one — the env key `ANTHROPIC_DEFAULT_HAIKU_MODEL` is what Claude Code reads |
   | Reasoning effort | Codex | `medium`, or the remembered value; the operator can pick low/medium/high/xhigh |

4. **Confirm** — `About to configure: …` and one `Configure them` / `Abort`
   menu; `--dry-run` prints a unified diff of every file and writes nothing.
5. **Write** — through ADR-024's `propose`: backup, 0600, merge-managed
   entries only.
6. **Verify** — one real request through the proxy with the chosen model
   (`max_tokens` = 1): a failed probe is reported before the CLIs are started,
   not discovered on the first real session.
7. **Closing page** — the start command per CLI, plus what to check in the
   Logs page.

Key handling per CLI follows the file surface in
[ADR-024](ADR-024-auto-installer.md). The key lives in each CLI's own
configuration file; the installer writes no shell rc files:

- **Claude Code:** `~/.claude/settings.json` (`env.ANTHROPIC_AUTH_TOKEN`).
- **Codex:** `~/.codex/auth.json` (`OPENAI_API_KEY`, `auth_mode = "apikey"`),
  and the provider block sets `requires_openai_auth = true` so the key stays
  in `auth.json`.
- **OpenCode:** `opencode.json`, `provider.proxyllm.options.apiKey`.
  OpenCode 1.19.5 — the matrix-pinned release — silently drops the documented
  `providers`/`package`/`settings` schema (observed in the matrix harness), so
  the installer writes the `provider`/`npm`/`options` shape the adapter drives.

State: `~/.config/proxyllm/installer.json` remembers the last URL, main/small
models, effort and the selected CLIs — never the key. Every preselection is a
default the operator overrides, and a rerun re-answers everything.

## Consequences

- `scripts/install.sh` carries the menu, state and verify implementations;
  prompts and outputs follow the flow above.
- `scripts/test-install.sh` drives the menus with keyed input from a file and
  asserts the written files; `shellcheck` stays clean.
- The CLI-plain matrix carries an installer cell per CLI, so the written files
  are exercised by the real CLIs.

### Known limits

- A TTY-less run needs `PROXYLLM_URL`, `PROXYLLM_API_KEY` and `PROXYLLM_CLIS`
  plus `--yes`.
- The JSON merges need `python3`; without it the affected CLI is skipped with a
  warning.
