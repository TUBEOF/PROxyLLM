---
name: proxyllm-pull-requests
description: Use before writing a commit or opening or updating a pull request in PROxyLLM.
---

# PROxyLLM commits and pull requests

## Commits

- A commit title starts with the type of the change (`feat:`, `fix:`,
  `docs:`, `test:`, `chore:`, `refactor:`), says what was changed, stays
  within 72 characters and is imperative. English everywhere.
- The commit body says what the change does. A reference names an issue by
  its number. Comments, docs and commit bodies carry no references to
  internal planning and no history of earlier versions.

## Pull requests

- The description has the parts Problem, Change and Verification, and Limits
  when there are any. The template lives in
  `.github/PULL_REQUEST_TEMPLATE.md` — use it; this skill holds no second
  copy.
- Doc pages a change touches land in the same change.
- Workflow-file changes (`.github/workflows/*`) need a token with `workflow`
  scope.
- Open the pull request against the base branch the stack defines: `main`
  for the bottom layer, the head of the layer below for every later one.
  Update the pull request in place when the layer changes; a rewritten
  branch is pushed again only when the review asks for it.
- CI can flake on the Docker-Hub-dependent jobs (setup-buildx pull timeout):
  retry before treating it as red.
