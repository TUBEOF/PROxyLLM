# Codex model catalog wire shape

Read on 2026-11-26 for ADR-023. Codex reads a catalog from
`model_providers.<id>.model_catalog_url` when `[features]
api_key_model_discovery = true` is set, appending `client_version=<its
version>` to the request. The answer is a document with a **top-level
`models` array** — a gateway that answers the OpenAI `{"data":…}` list shape
leaves the picker on Codex's bundled models.

## Fields

| Field | Type | Source |
|---|---|---|
| `slug` | string, required | `codex-rs/protocol/src/openai_models.rs` (`openai_models::Model`); the model id Codex sends |
| `display_name` | string | same |
| `description` | string | same |
| `supported_in_api` | bool | same |
| `visibility` | string (`"list"` shows the model in the picker) | same |
| `priority` | integer (higher = preferred default in the official picker) | same |
| `context_window` / `max_context_window` | integer | same |
| `supported_reasoning_levels` | array of `{effort, description}` | same; **must be present** — codex 0.153 rejects the whole document when an entry omits it (empty array is valid) |
| `shell_type` / `support_verbosity` / `truncation_policy` / `experimental_supported_tools` | string / bool / `{mode, limit}` / array | same; **must be present** — `ModelInfo` declares no serde default for them (codex 0.177) |
| `model_messages.instructions_template` | string (empty allowed) | same; **required** — `deserialize_model_infos_with_legacy_base` rejects the whole document for an entry with neither it nor the deprecated top-level `base_instructions` (codex 0.166 and 0.177). The proxy never serves the empty spelling: the client renders an empty template as empty instructions and adds no default, so the template carries the instructions the client itself falls back to without a catalog (`codex-rs/models-manager/prompt.md`, included by `model_info.rs`'s `BASE_INSTRUCTIONS`) |
| `default_reasoning_level` | optional string | same |
| `input_modalities` | array of `"text"` / `"image"` | same |
| `use_responses_lite` | bool | same |

Sources: `github.com/openai/codex` (`codex-rs/protocol/src/openai_models.rs`
at `rust-v0.166.0` and `rust-v0.177.1`, re-read 2026-12-15),
`docs.litellm.ai/docs/proxy/client_setup/codex_cli` (top-level `models` key,
`model_catalog_url`, `api_key_model_discovery`), and the public Codex catalog
implementations (`claurst` `CodexCatalogModel`, `sub2api`
`codexCatalogConfig.ts`).

## What PROxyLLM emits

Only the fields the proxy can state truthfully: `slug`, `display_name`,
`description`, `supported_in_api: true`, `visibility: "list"`, `priority`
(row order), `shell_type: "unified_exec"`, `support_verbosity: false`,
`truncation_policy: {"mode":"tokens","limit":10000}`,
`experimental_supported_tools: []`, `model_messages.instructions_template:
""`, `supported_reasoning_levels: []`, `input_modalities` (text, plus image
when the row's capability blob says vision), and `context_window` /
`max_context_window` when `compat.context_window` is set. `use_responses_lite`
is always false — the proxy does not speak the lite shape. Reasoning levels
are not invented: the proxy does not know a model's effort presets. The
instruction template is the base instructions the client itself renders for
a model it has no catalog metadata for: it renders an empty template as
empty instructions and adds nothing, so an empty template would leave the
client without instructions.
