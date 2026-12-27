---
name: proxyllm-ops
description: Use before calling a PROxyLLM change done, when running the gates, the CI, the e2e checks or the live tests.
---

# PROxyLLM operations: gates, CI, live tests

`docs/development.md` explains each Makefile target; this is the checklist.

## Gates before "done"

```bash
make fmt vet lint && make test
make test-race                       # anything streaming-adjacent
make check-tests                     # refuses deleted/weakened/skipped tests
make webui-lint webui-typecheck      # when webui/src changed
```

`make test` needs a reachable PostgreSQL database (`DATABASE_URL`) and Redis
(`REDIS_URL`); setup and local defaults are in `docs/development.md#tests`.

Packages are always `./cmd/... ./internal/... ./webui` — never `./...`
(descends into `webui/node_modules`). `golangci-lint` is pinned in the
Makefile AND `ci.yml`; bump both together.

## Live tests

- Live smoke: `PROXYLLM_SMOKE=1 go test ./internal/smoke/...` — never in
  default CI.
- Playwright screenshot baselines: rendered in CI only; the assertion suite
  runs locally with `--project=desktop-chrome`.
- Real-CLI matrix: `.github/workflows/matrix.yml` runs M1 and the sharded M2
  plain-start cells; procedure and skip reasons in `docs/test-matrix.md`.
