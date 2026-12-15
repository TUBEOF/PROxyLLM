# PROxyLLM v2.2.0 — release notes (draft)

> Draft. Do not publish before the maintainer tags the release.

## Features

- **Emulated web tools stream.** A streaming request whose tools the proxy
  serves (`web_search`, `web_fetch`, the claimed `WebSearch`/`WebFetch`, or
  the injected `analyze_image`) opens its stream as soon as the request is
  accepted and delivers during the emulation loop: each round is dispatched as
  an upstream stream, so its text and thinking arrive as the model produces
  them, and its `server_tool_use` + result blocks follow before the next
  dispatch.
- **Emulated turns stay live.** While the proxy works with no upstream
  connection open — an emulated tool call, an announced wait between rounds —
  the open stream carries a keepalive every 10 seconds: an Anthropic `ping`
  event, an SSE comment line on the HTTP wires, a WebSocket Ping frame on the
  Responses WebSocket transport. An upstream `ping` or comment inside a round
  is relayed instead of being dropped.
- **Failed turns end.** A Responses turn that fails after partial output
  terminates with `response.failed` on the WebSocket transport — the socket
  stays open for the next `response.create` — and with the flat `error` event
  followed by EOF on SSE.

The failover rule is round by round (ADR-005): once a round's first block has
been sent, that round is never re-dispatched and the request does not switch
providers within it; a failure after that point ends the stream with a
protocol-conform error event, and the blocks already sent stay with the client.
A dispatch that fails before its round's first event may repeat the same
provider or fail over to the next chain entry, and a later round may do so
again. One exception follows from holding tool calls back: text that arrives
after a tool call in the same round is delivered before that round's tool
blocks, whereas the non-streaming response keeps the tool call's position
(`docs/routing-and-fallbacks.md`).
