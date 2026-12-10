# Claude Code 2.1.337 request fixtures

Recorded request bodies that Claude Code 2.1.337 sends to an Anthropic Messages
endpoint. They are the reference for how the gateway is addressed: which
top-level fields arrive, which tools it declares, and how the web tools are
loaded in steps.

## Files

| File | What it records |
|---|---|
| `01-known-model-first-request.json` | First request with a model name Claude Code knows (`claude-sonnet-4-5`). No `WebFetch` or `WebSearch` in `tools`; both are named in a deferred-tools reminder. |
| `02-known-model-web-tools-loaded.json` | After the model called `ToolSearch`: `WebFetch` and `WebSearch` are now in `tools`. |
| `03-known-model-after-client-webfetch.json` | After the model called `WebFetch` under that name. Claude Code ran the tool itself and answered with its own `tool_result`. |
| `04-alias-model-first-request.json` | First request with a model name Claude Code does not know (`mdl-gpt5`, a gateway alias). It carries `thinking` of type `adaptive` with `display: "omitted"`, `output_config` with an effort, `context_management`, and a `role: "system"` message. |

Requests 1 to 3 are one conversation; request 4 is a separate run.

## How they were recorded

- Client: `@anthropic-ai/claude-code` 2.1.337 from npm, started in print mode against a local recording stub, with an isolated configuration directory and a dummy API key.
- Endpoint: `POST /v1/messages?beta=true`. Only the request bodies were recorded.
- Date: 2026-12-10.

## What is verbatim and what was replaced

Verbatim:

- every top-level field and its value, in the original order;
- every tool name, input schema and the `defer_loading` flag;
- every message role and content block type;
- every `tool_use` and `tool_result` block, including the `tool_reference` blocks in the `ToolSearch` result;
- the deferred-tools reminder, short reminder texts and the prompt typed in the test.

Replaced by a placeholder that states the length:

- the system prompt blocks;
- tool descriptions;
- longer reminder texts, including the environment text in the `role: "system"` message;
- the device id and session id in `metadata.user_id`.

Not recorded: request headers, so the `anthropic-beta` values Claude Code sent are not known from these files.

The URL in the `WebFetch` call and the error in its `tool_result` come from the recording setup: Claude Code ran the tool itself and did not reach the loopback address. The cause of that error was not investigated.
