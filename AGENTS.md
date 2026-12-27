# AGENTS.md

PROxyLLM is a single-binary, multi-protocol LLM proxy in Go, in **early,
pre-production development**. It is not a Claude-Code-only adapter: one
process serves OpenAI-compatible (`/v1/chat/completions`, `/v1/responses`,
`/v1/models`), Anthropic-compatible (`/v1/messages`,
`/v1/messages/count_tokens`) and native Ollama (`/api/chat`, `/api/tags`),
with a canonical IR between the protocol families (ADR-021 defines the
supported provider and surface set).
Any supported client protocol can reach any
supported upstream protocol; Claude Code is one supported client, not the
product's scope.

Early state means wire shapes, provider types and console pages can still
move. The golden fixtures and `docs/` are the reference — not this file.

Depth lives in `docs/`, indexed by `docs/README.md`. Read the page a change
touches; do not restate it here.

## Commands

Go packages are always scoped to `./cmd/... ./internal/... ./webui` — **never
`./...`**, which descends into `webui/node_modules` and breaks vet, test and
lint. The `Makefile` is the source of truth; `docs/development.md` explains
each target.

    make build          # go build -trimpath -o proxyllm ./cmd/proxyllm
    make test           # go test $(GO_PKGS); needs PostgreSQL + Redis (docs/development.md)
    make test-race      # the gate for anything streaming-adjacent
    make vet
    make fmt
    make lint           # golangci-lint (see the pin below)
    make check-tests    # refuses deleted, weakened or newly skipped tests
    make run

    go test ./internal/translate/...                     # one package
    go test ./internal/routing -run TestResolveChain -v  # one test

`golangci-lint` is pinned in the `Makefile` **and** in `ci.yml`; bump both
together. If the local binary is older than the pin it will refuse to load
the module — `make lint-tool` installs the pinned release.

WebUI (React + Vite + TypeScript, embedded into the binary):

    make webui-install webui-build   # npm ci && npm run build, then `make build` to embed
    make webui-lint
    make webui-typecheck
    make webui-test

The Playwright visual baselines are rendered in CI, never locally. The
assertion suite has no baselines and runs anywhere. Rebuild the fixture
**binary**, not just the SPA, before running it — it embeds `webui/dist`:

    go build -o webui/e2e/fixturesrv-bin ./webui/e2e/fixturesrv
    cd webui && npx playwright test -c playwright.config.ts \
      e2e/design-rules.spec.ts e2e/log-childops.spec.ts e2e/provider-type-form.spec.ts

Live smoke tests (`PROXYLLM_SMOKE=1 go test ./internal/smoke/...`) never run in
default CI. The real-CLI matrix runs as the `cli-plain` job in
`.github/workflows/matrix.yml`; procedure in `docs/test-matrix.md`.

## Layout

- `internal/translate/ir` — the canonical intermediate representation. Every
  protocol is a codec pair plus one streaming state machine per direction
  against this hub; there are no pairwise converters, so adding a protocol
  means one codec pair.
- `internal/translate/{anthropic,openai,ollama}` — those codecs.
  `sse` is the shared event-stream reader and writer.
- `internal/routing` — resolves each request through an ordered rule chain and
  records every transition in `route_trace`, which the console renders and
  whose schema is therefore versioned.
- `internal/storage` — PostgreSQL (`github.com/jackc/pgx/v5`), with migrations
  as an append-only list.
- `internal/provider`, `internal/tools` — upstream providers (OpenAI Chat,
  Responses, Anthropic Messages, native Ollama, Codex OAuth) and the web-tool
  backends.
- `internal/cache` — the optional Redis-backed tool-result cache (client key +
  tool-call scoped, 24 h TTL, 256 KiB per entry).
- `internal/server`, `internal/server/httpapi`, `internal/server/webui` —
  wiring, the API surfaces, the admin API and the embedded SPA.
- `testdata/golden/` — wire fixtures. Each `.meta.json` carries the URL it was
  read from and the date.
- `design/` — the UI's design system: `DESIGN.md` for the rules,
  `brand.json` for the machine-readable profile, `colors_and_type.css` for
  the token values. The skill under `.agents/skills/proxyllm-design` loads on
  its own when a task touches `webui/`; read `design/DESIGN.md` before
  inventing a colour, spacing or component.
- `docs/reference/translation-matrix.md` — the per-field mapping between
  protocols.

## Skills

Agent Skills live in `.agents/skills/` in the open `SKILL.md` format
(`agentskills.io`); each skill holds the procedure for one kind of work, and
this list names each skill with its work. Codex, Gemini CLI, Cursor,
Antigravity, Copilot, Zed and others read that path directly;
`.claude/skills/` holds only symlinks to the same directories so Claude Code
discovers them too. Skills are the map — `docs/` stays the truth.

- `proxyllm-core` — the entry map for starting any task: locating code,
  choosing commands, deciding where a change belongs.
- `proxyllm-foreign-behavior` — anything that depends on foreign behaviour:
  wire shapes and protocol mappings between OpenAI, Anthropic and Ollama,
  codecs under `internal/translate`, SSE stream events, upstream providers,
  account auth, model sync, capability flags, quota and rate limits, and
  dependency versions.
- `proxyllm-routing` — the request path: routing rules, fallback chains,
  health tracking, emulated server tools, the `route_trace` schema.
- `proxyllm-webui` — the console SPA beyond visual styling: React routes,
  data fetching, admin API calls, the embedded build.
- `proxyllm-design` — anything under `webui/` that the design system
  touches: colours, sizes, components and the design-rule suite.
- `proxyllm-ops` — calling a change done: the gates, the CI, the e2e and
  live tests.
- `proxyllm-pull-requests` — writing a commit and opening or updating a
  pull request.
- `proxyllm-maintainers` — steps that need write access to the repository:
  publishing a release, setting a version tag, changing repository settings,
  and working with a stack of pull requests.

`.github/test-matrix/` holds the M2 plain-start harness: dependency-free
`python3 -I`, manifest-gated, secret-safe and runnable from a fresh checkout.
`matrix.yml` owns the shards. Keep that contract.

## Working rules

- The repository describes the current state and names its reasons. Code comments, ADRs and documentation say what the software does now and why a decision or a piece of code is as it is. They carry no history of earlier versions and no references to internal planning.
- A commit title starts with the type of the change and says what was changed. The text below says what the change does. A reference names an issue by its number.
- A pull request description has the parts Problem, Change and Verification, and Limits when there are any.
- Steps that need write access to the repository stand in the maintainers skill only.
- Each skill holds the procedure for one kind of work. The list of skills names each skill with its work.

## Conventions that differ from the default

- Every statement about the behaviour of another program, provider, interface
  or library is verified in full against the official description for the
  pinned version before it is implemented: error statuses and their several
  causes, headers carrying wait times and limits, stream events including
  keep-alives, limits with their windows and quota-exhausted messages, and the
  versions of interfaces, frameworks and dependencies. What cannot be
  substantiated is recorded as unverified, never assumed; partially
  substantiated behaviour is not inferred from the known part. The check and
  its source — address, version, date — are recorded with the change.
- The repository reads as a first version that was never published: ADRs and
  documentation describe the current state and name their reasons, with no
  dated addenda, no account of earlier behaviour, no version history and no
  references to internal planning. Completed commits stay as they are.
- Tests derive from the golden fixtures and from the specifications, never
  from this implementation's own output. A test that only reproduces current
  behaviour is a defect.
- Changing anything wire-shaped starts by re-reading the current official
  documentation and updating that fixture's source and date. A fixture
  encoding a shape the reference does not describe is a bug, not a snapshot.
- Every log call goes through `internal/observability/redact`. Bearer tokens,
  `sk-`/`fc-`/`pk_` keys, JWTs and oversized base64 are masked there. A log
  site that could emit a secret around it is a review rejection.
- Vendor-specific wire facts (capability strings, error codes) live in
  configuration, not in constants — vendors rotate them.
- `route_trace` schema changes are additive and land together with the two
  tests that pin the version.
- Conventional commits (`feat:`, `fix:`, `docs:`, `test:`, `chore:`,
  `refactor:`), subject ≤ 72 characters, imperative, English everywhere.
- Comments, docs and commit bodies speak as the code does — never reference
  planning artifacts (task letters/numbers, plan files). A comment explains
  the behavior it guards, not which work item produced it.

## WebUI rules that have broken releases before

- Never put variable-length text in a flex-wrap line above other content.
  Font-metric drift between runner images moves the wrap point and shifts
  everything below it by a line. Use block layout.
- Reading `useMutation().error` right after `run()` returns the *previous*
  mutation's error. Branch on the thrown error or on `run()`'s null return.
- Changing rendered UI changes the visual baselines. Refresh them with the
  `update-visual-baselines` workflow rather than by hand.
- The bundle budget is 200 KB gzip for the initial load, enforced in CI. The
  Logs view is lazily loaded, so it does not count against it.

## Gates before calling a change done

- `make fmt && make vet && make lint`, then `make test` — plus `make test-race`
  when anything streaming changed.
- Touched `webui/src`: `make webui-lint webui-typecheck webui-test`.
- Touched a wire shape: update `docs/reference/translation-matrix.md` in the
  same change.
- Changed behaviour that `docs/` describes: update the doc in the same change.

## Do not

- Do not run `go test ./...` or `golangci-lint run ./...`.
- Do not commit a built `webui/dist/index.html`. It is a committed placeholder
  that lets a fresh clone build without a Node toolchain, and `make webui-build`
  overwrites it with the real bundle — so run `git checkout webui/dist/index.html`
  before committing, and check `git diff origin/main -- webui/dist/index.html`
  is empty.
- Do not commit secrets, tokens or `.env` contents. The master key never
  appears in a config blob.
- Do not reformat or rename files outside the change's scope.
- Do not move guidance out of `docs/` into this file to make it easier to find.

## Where the depth lives

| Question | Read |
|---|---|
| Why is it built this way? | `docs/adr/` — one file per decision, with a stable `ADR-NNN` identifier the source comments cite |
| How does field X of protocol A map to B? | `docs/reference/translation-matrix.md` |
| What does a compatibility setting do? | `docs/reference/model-compat.md` |
| What is in a `route_trace`? | `docs/reference/route-trace.md` |
| Endpoints, request/response shapes, errors | `docs/api/` (start at `README.md`) |
| Configuration keys and layers | `docs/configuration.md` |
| The console's pages | `docs/operating.md` |
| Routing, fallbacks, health | `docs/routing-and-fallbacks.md` |
| Building, testing, releasing | `docs/development.md` |
| Running Claude Code (one supported client) | `docs/cli-claude-code.md` |
| Security posture and threat model | `docs/security.md`, `SECURITY.md` |
| Deployment, container, sizing | `docs/deployment.md` |
