---
name: proxyllm-foreign-behavior
description: Use when changing anything that depends on foreign behaviour in PROxyLLM — wire shapes and protocol mappings between OpenAI, Anthropic and Ollama, codecs under internal/translate, SSE stream events, upstream providers, account auth, model sync, capability flags, quota and rate limits, or any API, SDK, framework or dependency version — and whenever a claim about how another program behaves precedes a change.
---

# Verifying foreign behaviour

Everything this repository states about another program, provider, interface
or library is a claim about foreign behaviour. A wrong claim ships as a broken
codec, a wrong retry, or a quota that never resets, so every claim is verified
in full against the official description before it is implemented — in the
edition that belongs to the pinned version, never from memory, a secondary
article, or this repository's own output.

## The rule

Verify in full, not up to the first plausible answer:

- **Error statuses and their meanings.** One status can have several causes;
  read each cause and its documented handling before branching on the status.
- **Headers, especially wait times and limits.** Retry-after style delays,
  rate-limit windows and remaining counters, request ids — spelled and cased
  as documented.
- **Streaming events, including keep-alive messages.** Event names, the
  terminal event, their order, and the liveness signals between them.
- **Limits, their windows and the quota-exhausted messages.** Window length,
  whether the window is rolling or fixed, and the exact text or code the
  provider sends when a quota is spent.
- **Versions** of the interface, framework and dependency the change touches.
  The official description is valid only for the version that is pinned.

What cannot be substantiated is recorded as unverified and is not assumed.
Partially substantiated behaviour is not inferred from the documented part.
The check and its source travel with the change: address, checked version,
date.

## Checklist before changing an interface

- [ ] Which version is pinned — interface, framework, dependency?
- [ ] Which official document describes the shape in that version?
- [ ] Which status codes, stream events and headers apply, and what does each
      cause?
- [ ] Which limits and windows apply, and what message marks an exhausted
      quota?
- [ ] Which parts could not be substantiated, and where are they recorded as
      unverified?
- [ ] Which tests or golden fixtures prove the statement?
- [ ] Which source — address, version, date — is recorded with the change?

## Where it applies

| Change | Verify against | Record in |
|---|---|---|
| Wire shapes, codecs, SSE | the provider's official API reference for the pinned version | `testdata/golden/*.meta.json`, `docs/reference/translation-matrix.md` |
| Upstream providers, auth, model sync, quota probes | the vendor's official API and OAuth documentation | `docs/api/admin.md`, provider tests against a mock upstream |
| API, SDK, framework, dependency versions | official release notes and changelog | the dependency pin and the doc the change touches |

A test that only reproduces current behaviour is a defect; a fixture encoding
a shape the reference does not describe is a bug, not a snapshot.

## Verify

```bash
go test ./internal/translate/... ./internal/provider/... ./internal/modelsync/...
go test ./internal/routing/...          # streaming-adjacent changes
make vet lint test
make test-race
```
