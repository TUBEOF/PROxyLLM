---
name: proxyllm-maintainers
description: Use before publishing a release, setting a version tag, changing the settings of the repository or working with a stack of pull requests.
---

# PROxyLLM maintainers

These steps need write access to the repository. A contributor without write access ends with the opened pull request and does not run them.

## Stacked pull requests

A change of more than one layer is one GitHub stack: the bottom branch
targets `main`, each later branch targets the head of the layer below it, and
each pull request shows only its own diff. One concern per layer; start a new
layer when the work changes concern or the diff is too large to review.

```bash
gh extension install github/gh-stack   # once; needs gh v2.0+, git 2.36+
gh stack init <branch>                 # bottom layer, trunk = main
gh stack add <branch>                  # new layer on top of HEAD
gh stack submit                        # push layers, create/update PRs, link the stack
gh stack view --short                  # layers, PRs, position
```

- Use the extension, never a hand-made base chain. `gh stack submit` pushes
  every branch atomically, creates or updates the pull requests and links the
  stack on GitHub. Existing pull requests are adopted bottom-up with
  `gh stack link --base main <pr>...`. To restack an existing stack anyway,
  dissolve it with `gh stack unstack <stack-number>` — the number is the
  identifier of the stack that the GitHub stack view shows, not the number of
  a pull request — and recreate it with `gh stack init`; existing branches
  are adopted automatically.
- In the interactive editor of `submit` a new pull request opens ready for
  review and is turned into a draft with its ready-to-draft toggle. With
  `--auto` new pull requests are created as drafts unless `--open` marks them
  ready.
- Rebase only through the stack: `gh stack rebase` fetches and rebases the
  stack; resolve a conflict with `gh stack rebase --continue`, undo it with
  `--abort`. Never hand-rebase or cherry-pick a layer into shape.
  `gh stack sync` adds fetch, push and PR updates to that.
- Agents work in their own worktrees; `gh stack checkout --print-path <pr>`
  prints the worktree that holds a layer without switching this checkout.
- Merge bottom-up. `gh stack merge` merges every member of the stack up to
  and including the chosen pull request in one all-or-nothing operation.
  GitHub applies the branch protection of the base branch each pull request
  targets when the merge runs and reports a failure back. Never merge a layer
  before the one below it.
- After layers land, `gh stack sync` mirrors the GitHub stack locally;
  `--prune` deletes the local branches of merged pull requests.
- Never delete a base branch while its children are open.

## Release

The [release checklist](../../../docs/release-checklist.md) is the procedure.

1. Everything merged to `main`, gates green locally.
2. Land the version references and the compose default as
   `docs(release): point the pinned image default at vX.Y.Z`, and merge that
   commit to `main`.
3. Tag `vX.Y.Z` on that commit and push it; watch the release workflow
   (Docker Hub flake: retry until green before announcing). Never move a tag.
4. Verify the prerelease, archives, checksum and image. A `route_trace` or
   wire change without its pinning tests is not releasable.

## Sources

- GitHub docs, "Stacked pull requests CLI commands",
  https://docs.github.com/en/pull-requests/reference/stacked-prs-cli-commands
  (read 2026-12-26): `gh stack unstack` takes the stack number shown in the
  stack UI on GitHub, not a pull request number.
- README of `github/gh-stack` at
  https://github.com/github/gh-stack (read 2026-12-26): in the interactive
  editor of `gh stack submit` new pull requests open ready for review; with
  `--auto` they are created as drafts unless `--open` marks them ready.
  `gh stack merge` is all-or-nothing up to the chosen pull request and GitHub
  evaluates branch protection when the merge runs.
