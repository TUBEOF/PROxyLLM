# PROxyLLM v2.2.0 — release notes (draft)

> Draft. Do not publish before the maintainer tags the release.

## Features

- **Emulated web tools stream.** A streaming request whose tools the proxy
  serves (`web_search`, `web_fetch`, the claimed `WebSearch`/`WebFetch`, or
  the injected `analyze_image`) now opens its stream immediately and delivers
  during the emulation loop: a round's text and thinking arrive as the model
  produces them, and its `server_tool_use` + result blocks follow when the
  round is final. Before, the client received every event at once, after the
  whole loop had finished. There is no setting: the previous buffered
  behaviour is gone.
- **Failed WebSocket turns end.** A Responses turn that fails after partial
  output now terminates with `response.failed`; previously the socket stayed
  open with no terminal event and Codex waited for its own timeout.

The event order and shapes are unchanged (`docs/routing-and-fallbacks.md`);
the failover rule from ADR-005 still applies — no provider switch after a
block has been sent, and the stream ends with a protocol-conform error event.
