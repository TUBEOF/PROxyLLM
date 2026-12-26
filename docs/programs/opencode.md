# OpenCode program profile

OpenCode is a supported client of PROxyLLM [OC1]. This page records what the
pinned release sends to a gateway and what it expects back; the proxy-side
setup is in [OpenCode against PROxyLLM](../cli-opencode.md).

## 1. Verified version

The profile is pinned to **1.19.5** by
`.github/test-matrix/adapters/opencode.json`, which installs
`opencode-ai@1.19.5` [OC1]. The sources read for this profile are the
`v1.19.5` source tag of `sst/opencode` [OC2]–[OC6].

## 2. Language and path

OpenCode configures a custom provider under the V1 `provider` object. The
entry names a runtime package in `npm`, endpoint and credential in
`options`, environment variable names in `env`, and the model list in
`models` [OC2]. The V2 `providers` object is omitted as unsupported by the
pinned source [OC2].

| Request | Path | Notes |
|---|---|---|
| Inference | `POST {baseURL}/chat/completions` | The OpenAI Chat protocol implemented by `@ai-sdk/openai-compatible`, OpenCode's default runtime package [OC2] |

The test matrix sets the runtime package to `@ai-sdk/openai-compatible`,
`baseURL` to `<proxy>/v1`, and the model to `proxy-chat`, so the request path
is `/v1/chat/completions` [OC1] [OC2]. The OpenAI-compatible runtime sends
the API key as `Authorization: Bearer <key>` [OC7].

## 3. Sign-in

| Credential source | Result | Notes |
|---|---|---|
| `provider.<id>.options.apiKey` | `Authorization: Bearer <key>` through the runtime package | The direct configuration form [OC2] [OC7] |
| `provider.<id>.env` | First non-empty variable in the list becomes the key | Ordered environment variable names [OC2] |
| `provider.<id>.headers` | Added to the request | String-valued custom headers [OC2] |
| `opencode auth login` | Writes an `api` credential to the data directory's `auth.json` (`$XDG_DATA_HOME/opencode`, `~/.local/share/opencode` by default), mode 0600 | The login prompts for the provider and an API key; a provider id outside the catalog is entered through "Other" [OC3] |
| `OPENCODE_AUTH_CONTENT` | JSON credential store, replacing the file for that process | [OC3] |

Config text also accepts `{env:VAR}` and `{file:path}` substitution [OC3].
The test matrix passes the key directly in `OPENCODE_CONFIG_CONTENT` [OC1].

## 4. Search and page-fetch tools

OpenCode implements both tools in the CLI and asks for permission before
each call [OC4].

- **`webfetch`** retrieves one HTTP or HTTPS URL as `markdown`, `text`, or
  `html`. The default timeout is 30 seconds, the caller can request up to
  120 seconds, and responses above 5 MB are rejected. Non-HTTP schemes are
  refused [OC4].
- **`websearch`** sends the query to a search provider. The pinned source
  selects Exa or Parallel: `OPENCODE_WEBSEARCH_PROVIDER` overrides the
  choice, otherwise runtime flags or a checksum of the session id pick one.
  Parallel reads `PARALLEL_API_KEY`; both calls have a 25-second timeout
  [OC4].

PROxyLLM can claim these client tools by mapping their names in
`client_web_tools`, after which the proxy's web-tool accounts serve the
calls; the shipped default claims only Claude Code's `WebFetch` and
`WebSearch` [OC8]. With no mapping, OpenCode runs its own tools as above.

## 5. Streaming events

The chat wire is server-sent events. Each event is a `data:` line carrying a
`chat.completion.chunk` JSON object; the stream ends with `data: [DONE]`
[OC2]. Recorded fixtures in the pinned source show the shape: `choices[]`
entries carry `delta.content`, `delta.reasoning_content`, and
`delta.tool_calls`, with `finish_reason` on the final chunk and usage when
the provider includes it [OC2].

The parser turns content deltas into text events, reasoning deltas into
reasoning events, and accumulates streamed tool-call arguments until
`finish_reason` finalizes them [OC2].

The provider option `chunkTimeout` is the maximum gap between SSE chunks and
defaults to 300000 ms; when no chunk arrives in that window, the request is
aborted [OC2].

## 6. Error statuses and meanings

OpenCode retries a failed request at most five times. The first delay is 2
seconds, each retry doubles it, up to 25 percent is added as jitter, and the
delay is capped at 30 seconds when the response has no retry headers [OC5].
A `retry-after-ms` header is used as-is; `retry-after` is parsed as seconds
or an HTTP date [OC5].

| Response | What OpenCode does |
|---|---|
| `5xx` | Always retryable, even when the provider SDK does not mark the error [OC5] |
| `429`, rate-limit and overload messages | Retryable; the wait uses `retry-after` when present [OC5] |
| Network errors, timeouts, dropped streams | Retryable [OC5] |
| Context overflow, `413`, `context_length_exceeded` | Never retried; reported as a context-overflow error [OC5] |
| `401` / `403` with an HTML body | Reported as a gateway or proxy rejection that names the authentication or permission problem [OC5] |

Stream error bodies with `insufficient_quota`, `usage_not_included`, or
`invalid_prompt` are terminal; `server_is_overloaded` and `server_error` are
retryable [OC5]. A provider error that is not retryable is shown with its
body message, and an HTML gateway page is reduced to a readable message
rather than the raw markup [OC5]. Redirect handling for provider requests is
**unverified**: the pinned sources read for this profile do not state it.

## 7. Behavior behind a gateway

- **Base URL and credential.** `provider.<id>.options.baseURL` and
  `options.apiKey`; `headers` adds gateway headers, and `env` names
  credential variables [OC2].
- **Timeouts.** `options.headerTimeout` defaults to 300000 ms for response
  headers, `options.chunkTimeout` defaults to 300000 ms between SSE chunks,
  and `options.timeout` bounds the full request. Each accepts `false` to
  disable the limit [OC2].
- **Retries and continuation.** The retry budget is in section 6. On
  recovery the request is re-issued; the chat request carries the
  conversation in its `messages` array, and the request schema has no
  server-side continuation identifier [OC2].
- **Session continuation.** The pinned CLI's `--continue` resumes the last
  local session and `--session` names one, so a follow-up turn is a new chat
  request built from the stored session [OC6].
- **Models.** A custom provider's model list comes from its `models` block;
  the test matrix writes the model there and selects `proxyllm/proxy-chat`
  [OC1] [OC2].
- **Web-tool accounts.** Claiming `webfetch` / `websearch` through
  `client_web_tools` moves their execution to the proxy's web-tool accounts
  and logs each call; the default mapping does not claim them [OC8].

## 8. Sources

| Tag | Address | Version | Checked |
|---|---|---|---|
| OC1 | `.github/test-matrix/adapters/opencode.json` | tested 1.19.5 | 2026-12-15 |
| OC2 | `https://github.com/sst/opencode/blob/v1.19.5/packages/opencode/src/provider/provider.ts`, `.../packages/core/src/v1/config/provider.ts`, `.../packages/llm/src/protocols/openai-chat.ts`, `.../packages/opencode/src/config/v2-compat.ts` | v1.19.5 | 2026-12-15 |
| OC3 | `https://github.com/sst/opencode/blob/v1.19.5/packages/opencode/src/auth/index.ts`, `.../packages/opencode/src/cli/cmd/providers.ts`, `.../packages/opencode/src/config/variable.ts`, `.../packages/core/src/global.ts` | v1.19.5 | 2026-12-15 |
| OC4 | `https://github.com/sst/opencode/blob/v1.19.5/packages/opencode/src/tool/websearch.ts` and `.../packages/opencode/src/tool/webfetch.ts` | v1.19.5 | 2026-12-15 |
| OC5 | `https://github.com/sst/opencode/blob/v1.19.5/packages/opencode/src/session/retry.ts` and `.../packages/opencode/src/provider/error.ts` | v1.19.5 | 2026-12-15 |
| OC6 | `https://github.com/sst/opencode/blob/v1.19.5/packages/opencode/src/cli/cmd/run.ts` and `.../packages/opencode/package.json` (`@ai-sdk/openai-compatible` 2.0.41) | v1.19.5 | 2026-12-15 |
| OC7 | `https://ai-sdk.dev/providers/openai-compatible-providers` | OpenAI-compatible provider documentation, runtime 2.0.41 | 2026-12-15 |
| OC8 | `docs/reference/model-compat.md` and `docs/configuration.md` in this repository | repository state at the pin | 2026-12-15 |
