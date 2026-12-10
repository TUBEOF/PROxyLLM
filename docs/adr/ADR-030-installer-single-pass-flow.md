# ADR-030: Installer single-pass flow with remembered choices

- **Status**: Accepted
- **Date**: 2026-12-10
- **Supersedes**: the flow section of ADR-024 (the script keeps its identity,
  CLI set and reversibility contract)

## Context

The shipped flow (ADR-024) asks the operator the same questions in a different
place than they need answering, leaves a manual export behind for Codex and
OpenCode, and remembers nothing between runs. The redesign targets one
pass: type the connection answers, pick CLIs and models, see everything before
it is written, and end with a start command. Arrow-key menus replace the
numbered list, and the last choices stay preselected for the next run.

## Criteria

- P0: only the required facts are asked; everything else has a suggestion the
   Enter key accepts.
- P0: the key never appears in output, state or arguments; files carrying it
  are 0600.
- P0: nothing is written without a full preview (the ADR-024 contract).
- P1: keyboard-only operation: arrows/Enter/Space/Escape; Escape steps back.
- P1: the second run reuses the first run's choices as defaults, never the
  key.

## Decision

The flow, in order:

1. **Connect** — URL, then key. Both required; URL defaults to
   `http://localhost:8080`, the key has no default. The probe request
   follows (P0 in ADR-024).
2. **CLIs** — a multi-select menu of the DETECTED CLIs (all of them, several
   selectable). Not asked twice: a CLI absent from the machine is not an
   option, an empty detection ends with install-the-CLI links.
3. **Per CLI** — three choices, each with the last-run model preselected:

   | Choice | Needed? | Suggested from | Source |
   |---|---|---|---|
   | Main model | required | the first claude/anthropic-named model for claude, otherwise the proxy's first model (the proxy answers `/v1/models`) | operator config, not a vendor fact |
   | Small model | optional (claude only) | first haiku/flash/mini/small-named model — the env key `ANTHROPIC_DEFAULT_HAIKU_MODEL` is what Claude Code reads | code.claude.com/docs/en/settings, llm-gateway-connect |
   | Think budget | optional (claude/codex) | none; the CLI's own default applies (claude), `medium` effort (codex) | claude `thinking` parameter; developers.openai.com/codex/config-reference `model_reasoning_effort` |

4. **Preview** — every file with its before/after (the `--dry-run` render),
   then one confirm.
5. **Write** — 0600 files, backups as in ADR-024.
6. **Verify** — one real request through the proxy with the chosen model
   (`max_tokens` = 1): a failed start is reported with the CLI it affects,
   not discovered on the first real session.
7. **Closing page** — the start command per CLI, plus what to check in the
   Logs page.

Key handling per CLI (all verified against the vendor docs named above):

- Claude Code: the key rides `~/.claude/settings.json`
  (`env.ANTHROPIC_AUTH_TOKEN`) — nothing else to do. (llm-gateway-connect)
- OpenCode: the key rides `opencode.json` for the provider as
  `"apiKey": "{env:PROXYLLM_API_KEY}"` under `settings`, so the file alone is
  not enough and the documented env interpolation is used: the installer
  offers to append the export to the operator's shell rc (asked, never
  silently written). (opencode.ai/docs/providers, read 2026-12-10 — today's
  spelling is `providers`, `package:
  "@opencode/ai/providers/openai-compatible"`, `settings`; the previously
  written `provider`/`npm`/`options` shape is corrected in this flow.)
- Codex: `env_key = "PROXYLLM_API_KEY"` makes the environment the single
  credential surface (config-reference) — the same append-to-rc offer covers
  it, so the "export it yourself" step becomes a yes/no question the
  installer answers.

State: `~/.config/proxyllm/installer.json` remembers last URL, main/small
models, effort and the selected CLIs — never the key. Every preselection is a
default the operator overrides; Escape walks back through the menus, and a
rerun re-answers everything.

## Options considered

| Option | Strengths | Weaknesses |
|---|---|---|
| Keep ADR-024's flow | Shipped | Manual exports, no memory, numbered lists |
| Arrow-key menus + state + inline verify (this ADR) | One pass, keyboard-native, a failed start surfaces immediately | Needs the key handling above; a TTY-less run still needs the env path |
| A TUI binary (Go) | Richer UI | A second runtime to install — contradicts ADR-024 |

## Consequences

- `scripts/install.sh` grows the menu/state/verify implementations; prompts
  and outputs move into the flow above.
- `scripts/test-install.sh` drives the menus with keyed input from a file and
  asserts the written files; `shellcheck` stays clean.
- The CLI-plain matrix gains an installer cell per CLI so the written files
  are exercised by the real CLIs (ADR-024's accepted gap closes).
