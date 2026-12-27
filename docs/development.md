# Development

How to build, test and release PROxyLLM. Process expectations (what a pull
request must contain, commit style) live in
[CONTRIBUTING.md](../CONTRIBUTING.md); this page is the mechanics.

## Toolchain

| Tool | Version | Where it is pinned |
|---|---|---|
| Go | see `go.mod` | `go.mod`, `docker/Dockerfile`, workflows (`go-version-file: go.mod`) |
| Node | 26 | `webui/package.json` (`engines`), `docker/Dockerfile`, workflows |
| golangci-lint | see `GOLANGCI_VERSION` in the `Makefile` | `Makefile` **and** `ci.yml` — bump both together or not at all |

A locally installed linter older than the pin does not merely report
different findings: it refuses to load a module that requires a newer Go.
`make lint-tool` installs the pinned release into `$(go env GOPATH)/bin`.

Every pinned toolchain version is watched: `.github/workflows/cli-versions.yml`
reads the Go, Node.js, Alpine and golangci-lint pins from those files daily
and compares each with the newest release of its own major line in the
official release feed, so a pin held on an older release line is not reported
behind a newer line's release. A strictly higher release on the pin's own
line opens one `tool-versions` issue per tool — renewed on the next release —
and never a pull request, because a tool bump touches several places at once.
Equal, lower and prerelease versions do not trigger; a major-only
`node-version: 26` floats within its major and is not compared, while the
fully pinned Dockerfile and `matrix.yml` values are.

The frontend toolchain is deliberately held back in two places — ESLint by
its React plugin's peer range and TypeScript by the typescript-eslint range
— so an upgrade waits for the plugin, not the other way round. Bumping them
alone breaks the lint run; bump the plugin first.

## Build and run

```bash
make build        # go build -trimpath -o proxyllm ./cmd/proxyllm
make run          # build and run with the repo's data/ directory
make docker       # build the image from source and run the compose file
```

WebUI (React + Vite + TypeScript, embedded into the binary):

```bash
make webui-install webui-build   # npm ci && npm run build
make build                       # then rebuild the binary to embed dist/
```

## Packages and the `./...` rule

Go commands are **always scoped** to the module's own packages:

```
./cmd/... ./internal/... ./webui
```

Never `./...`: some npm packages ship Go sources, so `./...` descends into
`webui/node_modules` and breaks vet, test and lint. The `Makefile` exports
the list as `GO_PKGS` and CI uses the same value.

## Tests

```bash
make test                     # the suite
make test-race                # required for anything streaming-adjacent
make test-backup              # backup/restore round trip (needs DATABASE_URL)
make vet                      # go vet on the scoped packages
make fmt                      # go fmt on the scoped packages
make lint                     # golangci-lint (see the pin above)
make check-tests              # guards the suite against erosion
go test ./internal/routing -run TestResolveChain -v   # one package, one test
```

Storage tests run against PostgreSQL: each test creates its own schema in
the database `DATABASE_URL` names and drops it afterwards, so parallel
packages never share tables. Without the variable the tests fall back to
the local development instance
(`postgres://proxyllm:proxyllm@127.0.0.1:5432/proxyllm?sslmode=disable`)
and fail — never skip — when no database answers. `make run` needs the
same variable.

The cache tests (`internal/cache`, plus the history restoration test in
`internal/routing`) run against Redis the same way: `REDIS_URL`, or the
local default `redis://127.0.0.1:6379/0`, and they fail — never skip — when
no Redis answers. The tests remove only the keys under their own client-key
prefixes.

`make test-e2e-container` needs Docker: it brings up the disposable
PostgreSQL 18 and Redis 8 from the `test` profile in `docker/compose.yaml`
(host ports 55432 and 56379, tmpfs data), points `DATABASE_URL` and
`REDIS_URL` at them, starts MockServer through testcontainers
(`MOCKSERVER_CONTAINER=1`) and runs the matrix; without Docker the suite
keeps its documented skip (ADR-027d).

A contributor stack with no Go toolchain:
`PROXYLLM_DEV_KEY=pk_... docker compose -f docker/dev-compose.yaml up --build`
starts the proxy from source plus a MockServer; `--profile cli` adds a Claude
Code container (it installs the CLI at start). The data directory is ephemeral
by design, so re-bootstrap after a recreate (ADR-025 G6).

Two more gates run in the lint job: `scripts/check-docs.sh` (every relative
Markdown link resolves; unreachable docs pages warn; the wording and profile
gates run afterwards, and the profile gate requires each template section and
a dated source on every statement) and
`scripts/check-openapi-contract.sh origin/main` (a removed path, operation or
schema fails unless listed with a reason in `docs/api/openapi-removals.txt`;
schema changes are reported). Both run locally with the same commands.

The `installer` CI job runs `scripts/test-install.sh` against a freshly built
proxy and a temporary `HOME` (ADR-024), and `scripts/test-backup.sh` (via
`make test-backup`) against its PostgreSQL service: a temporary database is
dumped with `scripts/backup.sh`, restored into a fresh one and read back.
The job installs the PostgreSQL 18 client because the runner's preinstalled
v16 `pg_dump` refuses a newer server. The lint job runs ShellCheck over
`scripts/*.sh` with a pinned release. Run the same tests locally with
`bash scripts/test-install.sh` and `make test-backup`.

Golden expectations: `GOLDEN_UPDATE=1 go test ./internal/translate/...`
rewrites **derived** `.expected.json` files locally only; with `CI` set the
helper refuses, and a source fixture (anything that is not `.expected.json`)
is never written (ADR-028). The resulting diff is the review artifact.

`make check-tests` compares against the base branch (`-base origin/main` by
default) and fails on a deleted test, a weakened one, a new skip or a
tautology. It reports — without failing — assertions that merely re-encode
a production condition.

A deliberate removal — a provider type deleted by an ADR, together with its
tests — is declared in `cmd/checktests/allow.txt`, one `path | reason` per
line. A declared path is printed on every run as `allowed removal`, never
silently skipped; an entry without a reason is rejected, and new skips and
tautologies are still findings. The file is the audit trail for ADR-021.

### The doctrine behind them

Tests derive from **specifications**, never from this implementation's
output: annotated golden fixtures under `testdata/golden/`, each carrying
the URL it was read from and the date, with contract tests written against
them. A test that only reproduces current behaviour is a defect, and a
snapshot of the proxy's own output proves nothing.

To add a wire shape: read the reference, write the fixture plus its
`.meta.json`, write the failing test, then the codec. When a reference
changes, the fixture and its date change **first**.

Streaming changes get a race run, and the streaming harness drives scripted
SSE — fragmented deltas, interleaved tool calls, pings, mid-stream errors,
unknown event types — through the real HTTP path rather than a mock of it.

### Streaming upstream simulator

`internal/testutil/streamsim` is a test-only, time-aware upstream simulator
for long real streams. It serves `POST /v1/messages` (Anthropic Messages SSE),
`POST /v1/chat/completions` (OpenAI Chat SSE), `POST /v1/responses` (OpenAI
Responses SSE) and `POST /api/chat` (Ollama NDJSON) over real HTTP, flushes
every wire frame, and records per-request events with relative timestamps and
exact wire bytes (`GET /__sim/requests`, `POST /__sim/reset`, `GET /healthz`).
It is never linked into the product binary.

The model string selects the scenario — an exact name or the last segment of
`<prefix>/<scenario>`; unknown names fall back to `short`:

`short`, `long_ttft`, `long_ttft_keepalive`, `silent_ttft`, `slow_text`,
`slow_thinking`, `long_output` (at least 1,000 tokens), `tool_call`,
`max_tokens`, `rate_limit_429`, `overloaded_529`, `midstream_error`,
`truncated`, `malformed`, `fragmented`.

`long_ttft` and `long_ttft_keepalive` flush the opening event immediately and
delay the first content token by `TTFT` (keepalives arrive in between);
`silent_ttft` withholds HTTP headers and the opening frame until `TTFT`, so it
models an upstream that sends zero bytes until the first token.

Run it against a local proxy or by hand:

```bash
go run ./internal/testutil/streamsim/cmd/streamsim \
  -addr 127.0.0.1:18080 -ttft 35s -inter-token 2ms -keepalive-interval 5s
curl -N http://127.0.0.1:18080/v1/messages \
  -H 'Content-Type: application/json' \
  -d '{"model":"claude-sonnet-5/long_ttft_keepalive","stream":true,"messages":[{"role":"user","content":"hi"}]}'
curl http://127.0.0.1:18080/__sim/requests
```

Timing, keepalive cadence, `Retry-After` and recording bounds are `Config`
fields (`streamsim.DefaultConfig()` for realistic values, small overrides in
tests); `go test -race ./internal/testutil/streamsim/...` covers the four wire
surfaces, the fault profiles and timing.

### Re-running checks

A failed run is restarted from its page in the Actions UI with **Re-run
failed jobs** or **Re-run all jobs**, or with `gh run rerun <run-id>` when
the run exists. If a head has no run at all — GitHub did not deliver its
`pull_request` event — close and reopen the pull request, or push the head
again.

## WebUI development

```bash
cd webui && npm run dev        # dev server against a running proxy
make webui-lint webui-typecheck webui-test
```

The design system is not optional: `design/DESIGN.md` states the rules,
`design/colors_and_type.css` is the token source (copied verbatim to
`webui/src/styles/colors_and_type.css` — a Go test keeps the copies
identical), and page code references tokens, never colour literals. The
design-rule assertions enforce it: dark-only, tokens-only, no emoji.

Two rules have broken releases before, so they are checked on every
Playwright run locally:

- **Never put variable-length text in a flex-wrap line above other
  content.** Font-metric drift between machines moves the wrap point and
  shifts everything below it by a line — use block layout.
- **`useMutation().error` read right after `run()` returns is the
  *previous* mutation's error.** Branch on the thrown error or on `run()`'s
  null return.

### The suites

| Suite | Runs where | What it covers |
|---|---|---|
| `e2e/design-rules.spec.ts`, `e2e/log-childops.spec.ts`, `e2e/provider-type-form.spec.ts`, `e2e/models-page.spec.ts`, `e2e/quota-page.spec.ts`, `e2e/setup.spec.ts`, `e2e/polish.spec.ts`, `e2e/keys-page.spec.ts` | anywhere | Design rules, log rendering, provider forms, models/quota pages, first-run wizard, focus/keyboard/confirmation polish, key lifecycle — no image baselines |
| `e2e/routes.spec.ts` and the screenshot suites | CI | Multi-viewport screenshots against committed baselines |

Screenshot baselines are rendered **in CI only**; a local render differs by
font rasterization. Refresh them with the `update-visual-baselines`
workflow, never by hand. The suite needs the fixture *binary* rebuilt, not
just the SPA, because the fixture server embeds `webui/dist`:

```bash
go build -o webui/e2e/fixturesrv-bin ./webui/e2e/fixturesrv
cd webui && npx playwright test -c playwright.config.ts \
  e2e/design-rules.spec.ts e2e/log-childops.spec.ts e2e/provider-type-form.spec.ts
```

The initial bundle has a **200 KB gzip budget**, enforced in CI. The Logs
view is code-split, so it does not count against the initial load.

## Smoke tests

Live against real upstreams, gated by an environment variable, and never in
CI:

```bash
PROXYLLM_SMOKE=1 go test ./internal/smoke/...
```

They read their targets from the environment:
`PROXYLLM_SMOKE_OLLAMA_{URL,MODEL,KEY}` for a local Ollama,
`PROXYLLM_SMOKE_OLLAMA_CLOUD_{URL,MODEL,KEY}` for the hosted one, and
`PROXYLLM_SMOKE_CODEX_{REFRESH_TOKEN,ISSUER,BACKEND}` for a Codex account.
They never assert on token values and never echo an upstream body.

### Conformance and CLI matrices

The protocol conformance matrix (M1) and the plain-start CLI matrix (M2) run
as `.github/workflows/matrix.yml`, keyless against MockServer. M2 starts every
supported CLI the way a user starts it and runs the manifest's cells per
shard. The cells, skip reasons, shards and evidence rules are in
[Protocol conformance matrix](test-matrix.md); the driver is
`.github/test-matrix/cli_plain.py`.

### Mutation report

`mutation-report` (`.github/workflows/mutation.yml`) is a manual
`workflow_dispatch` job that runs gremlins against one package directory
(the `package` input, e.g. `./internal/routing`). It is report-only: the job
always exits green, and the uploaded artifact lists the surviving mutants as
file:line so you can close what matters after you changed routing,
translation or another package. It never runs on a schedule and is never a
merge gate.

## Performance

The end-to-end budgets — proxy-added p99 latency, streaming first-byte
overhead, memory at 100 concurrent streams — live in
`internal/e2e/benchmarks_test.go` and are asserted against on a quiet
runner. `PROXYLLM_PERF_BUDGETS=report` logs the numbers instead of failing,
which is what the non-blocking CI benchmark job uses on `main`. The release
workflow runs the same test as a **hard gate**, so a regression blocks a
release rather than every pull request.

## Debugging

- `PROXYLLM_LOG_LEVEL=debug` adds the per-step detail (including the
  compat-policy decisions and emulation attempts); `PROXYLLM_LOG_FORMAT=text`
  is easier to read by eye.
- A request's `route_trace` explains what the router and executor did —
  event catalogue in [route trace](reference/route-trace.md). The console's
  Logs page renders the same data.
- Redaction is not optional: every log call goes through
  `internal/observability/redact`. If you add a log site that could emit a
  credential, it is a review rejection — not a follow-up.

## Release

A release is a tag. The workflow runs the perf-budget gate on the tagged
commit, checks both release guards, builds the SPA, runs GoReleaser (per-OS
archives plus a multi-arch container image), and publishes the GitHub release
as a prerelease. The operator steps — checks, live check, release notes, the
version references, the tag and the verification — are the
[release checklist](release-checklist.md).

The tag goes on the commit whose `docker/compose.yaml` default image already
names that version: the workflow compares the two and stops when they differ,
so the tagged tree pulls the image it published. The workflow also asks GHCR
for the version's label and stops when it already exists — a published
version and its image are never overwritten. A failed publish is repaired by
deleting the partial image versions and re-running, never by moving the tag.

The real-CLI matrix runs through `matrix.yml` on every push to `main` and on
pull requests that touch `internal/**`, `cmd/**`, `go.mod`, `go.sum` or the
matrix harness — not on the tag, so a tagged commit that touched none of
those paths has no matrix run of its own.

Never commit a built `webui/dist/index.html`: it is a placeholder that lets
a fresh clone compile without Node. `make webui-build` overwrites the
working copy only — restore it with `git checkout webui/dist/index.html`
before committing anything else.

## Verifying the docs

This documentation is part of the change, not a follow-up: a behaviour
change updates the page that describes it in the same commit. When you
touch a page, check that its commands still exist (`make …` targets), its
links resolve, and any number it quotes still matches the code — the
version in [route trace](reference/route-trace.md), the environment
variables in [configuration](configuration.md), and the route list in the
[API reference](api/README.md).
