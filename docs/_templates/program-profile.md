# Program profile template

A page under `docs/programs/` describes one client program at a pinned
version: what it sends, what it expects back, and what it does with a
failure. The eight sections below are mandatory and stay in this order. Every
statement about the program carries a source tag from section 8, or is
marked **unverified** instead of being inferred from a neighbouring fact.
Sources state the address, the version (tag, package release or commit) and
the date the source was read. Index the page from `docs/README.md` in the
same change.

## 1. Verified version

The version this profile is pinned to, and the adapter manifest that pins it
(`.github/test-matrix/adapters/<program>.json`). State how the version was
confirmed: the program's own `--version`, the package release, or the source
tag.

## 2. Language and path

The protocol family the program speaks to the proxy, the endpoint paths it
posts to, the optional endpoints it may call, and the request headers it
sends. Use a table when several paths share one row's shape.

## 3. Sign-in

Every credential source the program accepts: API key variable, auth token
variable, configuration file or credential store, helper command. State the
header each one produces, and what the test matrix uses.

## 4. Search and page-fetch tools

Which search and page-fetch tools the program offers, where each executes
(in the program, on the provider's backend, or through a separate service),
and which names the proxy can claim through `client_web_tools`. Name what
the pinned version does not have.

## 5. Streaming events

The event sequence the program expects on its wire, in order, including
keep-alive events and the terminal event. State what the program does when
the stream ends early, and which event types it ignores.

## 6. Error statuses and meanings

What the program does for each status family it distinguishes: 4xx, 401,
403, 404, 413, 429, 5xx, 529, network errors. Include retry counts, backoff
and what the program displays. Mark a status whose meaning the pinned
sources do not define as **unverified**.

## 7. Behavior behind a gateway

Base URL, redirects, headers that must be forwarded, timeouts, retries, and
how an interrupted answer is continued. State the retry budget and the
conditions that stop it.

## 8. Sources

One row per source. `Version` is the tag, npm release or commit; `Checked`
is the date the source was read. A source that is not published per release
says so in `Version`.

| Tag | Address | Version | Checked |
|---|---|---|---|
| S1 | | | |
