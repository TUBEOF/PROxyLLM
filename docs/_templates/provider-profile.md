# Provider profile template

A provider profile documents one provider type as the proxy sees it: the
wire it speaks, how an account signs in, and what the proxy does with each
answer. Every profile carries the same seven sections. A section the
provider does not have says so in one line instead of disappearing. Delete
this header and the guidance; keep the headings.

A statement about the provider is verified against the official description
at the pinned revision named under Sources. A statement that cannot be
verified is marked **Not verified** in place, and a partly verified statement
is not extended beyond the part the source states. Proxy behaviour cites the
repository file that implements it. Dates live in the Sources table, not in
the prose.

## Base address

The upstream root, every path the proxy calls, and which part is operator
configuration. State whether an empty setting selects a default. If the
provider type is a web-tool backend rather than a chat endpoint, say so here.

## Sign-in

How an account authenticates (API key, OAuth, or none), where the credential
is stored, and which config keys are not secret. For OAuth: the flow, the
endpoints, the token lifetime and refresh rule, and what the console asks the
operator to do.

## Status table

| Status | Meaning | Proxy reaction |
|---|---|---|
| … | … | retry same / fail over / set aside / terminal |

The reaction is the shared classification in
`internal/routing/errorclass.go` unless the row names a provider-specific
reading. Every row cites the source that states the status or the wording.
A web-tool backend that never enters the chat chain uses its own account
walk instead; say that before the table.

## Limits and headers

The provider's rate-limit headers, announced waits and window lengths, and
which of them the proxy reads. Write **not stated** where the reference does
not document a value; do not infer one. Name the proxy's own timeout when it
bounds the call.

## Error response shape

The JSON envelope(s) of a non-2xx answer and the envelope the proxy decodes.
State what happens to a body the decoder does not recognise.

## Streaming events

The provider's own framing and event names: SSE with `event:` lines,
data-only SSE, or NDJSON. Name the terminal marker and the mid-stream error
form. Link to the shared retry rules instead of restating them.

## Sources

| ID | Source | Revision | Read |
|---|---|---|---|
| S1 | … | … | YYYY-MM-DD |
