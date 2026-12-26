# ADR-014: Image-to-text vision fallback

- **Status**: Accepted
- **Date**: 2026-10-10

## Context

When every attempt of a routed chain rejects an image with a
`capability_gap` (a 400 naming the input modality), the request cannot be
served by that chain. The rescue must work for a long agentic session that
grows an image part mid-conversation — a screenshot to analyse — where the
history can exceed every configured vision model's context window.

Re-sending the history to a fallback model makes that model's window a
precondition of the rescue; trimming the history makes the rescue lossy and
silent. Describing the image localises the vision call to the image, so
history length stops mattering.

## Criteria

- **P0 — never silently degrade**: every substitution, skip, and classification
  is recorded in `route_trace` and visible in the log.
- **P0 — the rescue must not invent**: the answering model may only be told what
  a vision model actually saw. A description produced without the image is worse
  than no description, because downstream it is indistinguishable from a real one.
- **P1 — the rescue must work at any conversation size**: history length must not
  be able to disqualify it.
- **P1 — the operator's routing must survive**: the model that answers stays the
  routed one; the rescue restores that routing rather than replacing it.
- **P2 — reuse what exists**: the image part, the protocol codecs, the provider
  registry and the trace machinery are all already there.

## Decision

**Describe the images; do not re-send them.**

When a chain exhausts on `capability_gap` rejections and the request holds image
parts, the executor:

1. **Extracts** every image part — descending into tool-result content, which can
   carry images too (`ir.Request.ImageRefs`).
2. **Describes** each one with the configured vision fallback models, in order,
   until one answers. Each model receives **only the image and the instruction**
   — no conversation, no history, no tools (`ir.Request` fragment). Its context
   window therefore never enters the question.
3. **Substitutes** each description for its image, leaving the client's own text
   untouched (`ir.Request.ReplaceImages`).
4. **Re-dispatches the same chain** with the substituted request. The model that
   answers is the one the operator routed to. One pass only: the re-dispatch runs
   with the fallback disabled, so a model that rejects the transcript too ends the
   request instead of starting a second round.

The instruction is task-aware by default: the client's most recent text turn is
appended so the description targets the question that came with the image
(a generic description of a screenshot reports the window chrome and misses the
error line), and visible-text transcription is called out, because a screenshot
is usually attached for the text in it.

### Boundaries

- **A per-image failure keeps that image in place.** No placeholder, no dropped
  input. The request is then unchanged and still valid for a vision-capable
  attempt, and the worst case is an unanswered request, never a silently
  impoverished one.
- **A refused image is refused loudly.** A remote image is downloaded and inlined
  before the describer sees it — wire encoders differ, and at least one drops a
  URL-sourced image outright, which would leave the vision model describing
  something it never received. The fetch goes through the guarded HTTP client
  (private ranges and redirects refused), is size-capped at 10 MiB, and a failed
  fetch is traced.
- **The caption spend is billed.** Token usage of the caption calls is folded
  into the request's usage, so the client's accounting does not under-report.
- **`ClassContextWindow` (`context_window_exceeded`) stays.** It is right on its
  own terms (ADR-013): a 400 saying the input exceeded the model's window is a
  valid request against too small a model, and it fails over rather than
  terminating.

### The learned vision gate

Resolution drops a candidate when its model row *knows* it cannot see images and
the request carries one. Two properties keep it a preference rather than a
filter:

- A row with no opinion is **permissive**. Provider-level capabilities cannot
  know which model accepts images; a model row can know because it learned it.
- It **never empties a chain**, and it only runs when there is a choice to make.
  Every candidate being known-blind is precisely the case this ADR's
  description walk exists for; that request must still be dispatched and
  rejected for the rescue to fire. So the gate is applied last, among survivors.

The learning writes `vision:false` on every `capability_gap`, transactionally,
honoring `pinned`. `pinned` is written by the Models editor, not by the server:
the editor sends the map itself (`pinned[flag] = on`), so checking a capability
pins it and unchecking it removes the pin — "uncheck it and the learning
resumes". The stored blob carries the `pinned` **object** beside its boolean
flags; readers parse it in two steps and treat only a real boolean as a flag.

### The description cache

A client re-sends its own transcript on every turn, image parts included.
Descriptions are cached, so the same image and question are described once:

- **The key** is a digest of the image's decoded bytes plus a digest of the
  task hint (the client text the describer was asked to focus on, truncated
  exactly as sent), the client key, and the describer configuration (base
  prompt and configured list — not the model that happened to answer, so a
  failover inside the list does not fragment the cache).
- **The value** is the finished replacement text, not the bare description, so
  the substituted position stays byte-identical turn over turn. An upstream
  prompt cache matches on an exact byte prefix; a history position whose text
  changes between turns invalidates everything after it.
- **A changed question re-describes the image**, with the new question in the
  instruction. The substituted text then changes between turns, which
  invalidates an upstream prompt cache from the image's position onwards — the
  price of answering the current question.
- **A failure is never cached**, and a failed description still leaves the
  original image in place.
- **The rescue runs before the dispatch when it can.** If every candidate's
  model row has learned it cannot see images and every image already has a
  description, the images are replaced before the chain is walked: the
  rejection that would have triggered the rescue is a known outcome rather than
  a discovery. The reactive path stays for the first turn, which is what
  teaches the model row in the first place.
- **A cache hit writes no log row** — a description that was already known is
  the absence of a sub-operation. The substitution is still recorded as a trace
  event in the request's detail view.

## Consequences

- A long session that grows a screenshot is rescued by any configured vision
  model, whatever its context window.
- `ChainEntry.MaxContext` and the fallback window gate do not exist:
  `storage.ContextWindowFromCompat` remains — the window is still a detected
  fact about a model row, read by the model sync; it does not decide rescues.
- Two trace surfaces, both required by P0: an `image_caption` event (the
  describer and the description's length) and, for a substitute failure, a
  `capability_fallback` event naming the reason. `image_caption` is also a child
  op, so the log gets a row per description.
- The OpenAI surface decodes a `data:` URI into `ImagePart.Data`; without that
  decode the encoder rebuilds `data:;base64,` and every OpenAI-surface image
  loses its bytes. The Anthropic surface carries base64 natively. Without the
  decode the describer would be handed an empty payload.
- A conversation whose whole chain is known-blind pays one description per
  image (per distinct question on the reactive path) per client and describer
  configuration; an identical re-send hits the cache.
