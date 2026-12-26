# PROxyLLM v2.0.0 — release notes (draft)

> Draft. Do not publish before the maintainer tags the release.

## Surfaces

PROxyLLM v2.0.0 serves three client protocol families through one endpoint:

- **OpenAI-compatible:** `POST /v1/chat/completions`, `POST /v1/responses`,
  `GET /v1/models`.
- **Anthropic-compatible:** `POST /v1/messages`,
  `POST /v1/messages/count_tokens`.
- **Native Ollama:** `POST /api/chat`, `GET /api/tags`.

The provider types are `anthropic`, `anthropic-oauth`, `codex-oauth`,
`custom-openai`, `ollama-cloud`, `ollama-native`, `firecrawl` and
`ollama-cloud-web`.

## Features

- **Anthropic OAuth (Teams/Enterprise)** — `anthropic-oauth` provider with a
  browser PKCE flow, loopback callback and pasted-callback fallback; a
  versioned risk notice gates the first sign-in; consumer subscriptions are
  documented as unsupported (blocked by Anthropic for third-party use).
- **Dynamic model discovery** — `display_name`/`description` on the
  Anthropic model list, and `GET /v1/model_catalog` (Codex-native shape) for
  Codex's `/model` picker.
- **Auto-installer** — `scripts/install.sh` configures Claude Code, Codex and
  OpenCode, with `--dry-run` and `--uninstall`.
- **Connect surfaces** — a lazy `/connect` page, a "Connect your CLI"
  disclosure in the key dialog, and a wizard step.
- **Test hardening** — golden-update guard (G1), header-preservation cell
  (G4), first-frame latency and disconnect leak cells (G5), contributor
  compose stack (G6), fake IdP (G7).

## Test matrix

- M1: 64 green pair cells plus the extras (web emulation, faults, Codex and
  Anthropic OAuth rotation, model-catalog schema, header/latency/disconnect).
- M2: Claude Code, Codex, OpenCode; every skip carries a manifest reason.
- Installer end-to-end, ShellCheck, docs links and the OpenAPI contract gate
  run in CI.

## Maintainer checklist (not part of the published notes)

1. Confirm CI is green on `main`.
2. Tag `v2.0.0`; push tags; let Release publish the image and archives.
3. After the image exists, pin `v2.0.0` in `docker/compose.yaml`, the
   `docker run` example in `docs/deployment.md`, and the README quickstart.
   Do **not** pin before the tag exists — the image would not resolve.
4. Set `SECURITY.md`'s supported line to 2.x only.
5. Smoke: `/healthz`, bootstrap, wizard, Connect a CLI, one request from an
   installed CLI.
6. Rename this file to the published release body (drop the draft/checklist
   sections).
