# CLI setup and the installer

The installer configures an already-installed CLI against the proxy. It does
**not** install the CLI itself.

```bash
curl -fsSL https://raw.githubusercontent.com/TUBEOF/PROxyLLM/main/scripts/install.sh | bash
# or download and review it first:
curl -fsSL -o install.sh https://raw.githubusercontent.com/TUBEOF/PROxyLLM/main/scripts/install.sh
bash install.sh
```

## The pass

One pass, keyboard-driven (arrow keys move, Enter picks, Space toggles a
multi-select, Escape steps back); the non-interactive path answers from the
environment:

1. **Connect** — the proxy URL (default `http://localhost:8080`, the last
   run's answer preselected) and the client key (hidden input). The installer
   probes `GET /v1/models`; on failure it stops before writing anything.
2. **CLIs** — a multi-select menu of the detected ones (`claude`, `codex`,
   `opencode`); missing ones are named with their official install link.
3. **Per CLI** — model, then (where the CLI has one) the small-helper model
   and the reasoning effort. Every menu starts on the last run's choice.
4. **Configure?** — one confirmation before anything is written.
5. **Write** — see the merge rules below.
6. **Verify** — one real one-token completion through the proxy with the
   chosen model; a failed start surfaces here, not in the CLI's first
   session.
7. **Closing page** — the start command per CLI: `claude`, `codex` (which
   reads the key from `~/.codex/auth.json`), `opencode`.

## What it writes

| CLI | File | What is written |
|---|---|---|
| Claude Code | `~/.claude/settings.json` | `env`: `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_MODEL`, `ANTHROPIC_DEFAULT_HAIKU_MODEL`, `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` |
| Codex | `~/.codex/config.toml`, `~/.codex/auth.json` | config: `model`, `model_provider = "proxyllm"`, `model_reasoning_effort`, `[model_providers.proxyllm]` (`name = "PROxyLLM"`, `base_url`, `wire_api = "responses"`, `requires_openai_auth = true`, `model_catalog_url`), `[features] api_key_model_discovery = true`; auth: `OPENAI_API_KEY` and `auth_mode = "apikey"` |
| OpenCode | `~/.config/opencode/opencode.json` | `provider.proxyllm` (`npm: "@ai-sdk/openai-compatible"`, `name: "PROxyLLM"`, `options.baseURL`, `options.apiKey`, `models`, max 20) and the default `model` |

The client key is written to Claude Code's settings, to Codex's
`~/.codex/auth.json` and to the OpenCode provider block — all three files are
`chmod 600` and carry the credential by design. Codex reads the key from its
credential store (`requires_openai_auth`), so no shell export is needed.

Choices (URL, models, effort, the selected CLIs — never the key) persist in
`~/.config/proxyllm/installer.json` and come back preselected.

## Flags and environment

```
--dry-run     print a unified diff, write nothing
--uninstall   remove only the blocks the installer wrote (backups are kept)
--yes         accept defaults; answers come from the environment
```

| Variable | Meaning |
|---|---|
| `PROXYLLM_URL` | proxy base URL |
| `PROXYLLM_API_KEY` | the `pk_…` client key |
| `PROXYLLM_CLIS` | comma list, e.g. `claude,codex` (skips detection and menus) |

Non-interactive example:

```bash
PROXYLLM_URL=http://proxy:8080 PROXYLLM_API_KEY=pk_... \
PROXYLLM_CLIS=claude,codex bash install.sh --yes
```

## Merge rules

- **Claude Code**: `settings.json` is parsed as JSON and only the `env` keys
  above are updated; every other setting survives.
- **Codex**: the top-level `model`, `model_provider` and
  `model_reasoning_effort` lines are replaced, the `[model_providers.proxyllm]`
  table is replaced, and `api_key_model_discovery` is set under `[features]`.
  All other tables and keys survive. The managed block is marked
  `# managed by PROxyLLM: begin/end`. `~/.codex/auth.json` is parsed as JSON
  and only `OPENAI_API_KEY` and `auth_mode` are written; every other key
  survives.
- **OpenCode**: the `provider.proxyllm` object and the default `model` are
  replaced (`provider` / `npm` / `options`, the shape OpenCode 1.19.5 reads
  and `scripts/install.sh` writes); other providers and settings survive.
- Every write starts with `file.bak.<epoch>`, and files carrying the key are
  `chmod 600`.
- A second run is byte-identical (idempotent).
- `--uninstall` removes the two Codex `auth.json` fields and leaves the file
  and its other keys in place.

## Limits

- No CLI installation, no package managers.
- No Windows support; use WSL.
- JSON editing needs `python3`; the model list can also be read with `jq`.
  Without either, the script stops with a clear message.

## After installing

Start each CLI and check its first request in the console's **Logs** page.
Claude Code's `/model` picker shows gateway models only for ids containing
`claude` or `anthropic`; that filter is the client's. The proxy answers
Claude Code's discovery view with a generated `claude-<model>` alias for
every routable model without a Claude-compatible explicit alias, and an
explicit exact alias still wins (see
[dynamic model discovery](adr/ADR-023-dynamic-model-discovery.md)).
