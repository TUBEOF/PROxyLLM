---
name: proxyllm-ops
description: Use before calling a PROxyLLM change done, when running the gates, CI, e2e or smoke tests, cutting a release or tagging a version, or preparing a pull request.
---

# PROxyLLM operations: gates, CI, release

`docs/development.md` explains each Makefile target; this is the checklist.

## Gates before "done"

```bash
make fmt vet lint && make test
make test-race                       # anything streaming-adjacent
make check-tests                     # refuses deleted/weakened/skipped tests
make webui-lint webui-typecheck      # when webui/src changed
```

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

## Pull requests

- Conventional commits, subject ≤ 72 chars, imperative, English.
- Doc pages a change touches land in the same change.
- Workflow-file changes (`.github/workflows/*`) need a token with `workflow`
  scope.
- CI can flake on the Docker-Hub-dependent jobs (setup-buildx pull timeout):
  retry before treating it as red.

## Stacked pull requests

A change of more than one layer is one GitHub stack: the bottom branch
targets `main`, each later branch targets the head of the layer below it, and
each pull request shows only its own diff. One concern per layer; start a new
layer when the work changes concern or the diff is too large to review.

```bash
gh extension install github/gh-stack   # once; needs gh >= 2.90, git >= 2.36
gh stack init <branch>                 # bottom layer, trunk = main
gh stack add <branch>                  # new layer on top of HEAD
gh stack submit                        # push layers, open/update PRs, link the stack
gh stack view --short                  # layers, PRs, position
```

- Use the extension, never a hand-made base chain. `gh stack submit` sets and
  keeps the bases. Existing pull requests are adopted bottom-up with
  `gh stack link --base main <pr>...`; a stack only grows at the top, so fix
  a wrong bottom with `gh stack unstack <n>` and relink.
- `submit` creates new pull requests as drafts; `--open` marks them ready for
  review.
- Rebase only through the stack: `gh stack sync` fetches, rebases, pushes
  with `--force-with-lease` and retargets the pull requests. Resolve a
  conflict with `gh stack rebase --continue`, undo it with `--abort`. Never
  hand-rebase or cherry-pick a layer into shape.
- Agents work in their own worktrees; `gh stack checkout --print-path <pr>`
  prints the worktree that holds a layer without switching this checkout.
- Merge bottom-up. `gh stack merge <pr>` merges that layer and every layer
  below it and leaves the layers above open and retargeted; merging the top
  pulls the whole stack. Never merge a layer before the one below it.
- GitHub applies `main`'s branch protection and CI to every layer, so one red
  layer blocks the merge. Merging through the API uses the asynchronous merge
  endpoint.
- Never delete a base branch while its children are open. When GitHub
  retargets a stack after a base merge, replay it with
  `gh stack sync --accept-base-change`.

## Release

1. Everything merged to `main`, gates green locally.
2. Tag `vX.Y.Z` and push it; watch the release workflow (Docker Hub flake:
   retry until green before announcing).
3. Once the image is pullable, land the version-pin commit exactly as
   `docs/development.md#release` prescribes — every reference it lists,
   including `docker/compose.yaml` and `SECURITY.md`. Never pin a tag the
   registry cannot serve yet.
4. A `route_trace` or wire change without its pinning tests is not releasable.