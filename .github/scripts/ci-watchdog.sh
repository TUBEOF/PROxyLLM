#!/usr/bin/env bash
# Re-dispatch the CI trio (ci, matrix, visual-regression) for an open pull
# request head that produced no runs for that workflow — GitHub drops
# pull_request events sporadically, and a PR whose head never got a run sits
# in queued forever. Two guards keep the selection honest:
#   - only a run of that workflow on the current head (any provenance) clears
#     the debt, so a rescue never re-runs work already launched;
#   - the earlier-run proof counts ONLY runs born of a pull_request event:
#     a workflow a branch only ever ran by hand (workflow_dispatch, e.g. via
#     the paths filter or a manual test) is not evidence that a push should
#     run it, so those branches stay untouched.
# An API error is treated as "unknown", never as "no run": a rate limit must
# not trigger a dispatch.
set -euo pipefail

REPO="${GITHUB_REPOSITORY:-}"
: "${REPO:=TUBEOF/PROxyLLM}"

gh pr list --repo "$REPO" --state open --limit 50 --json number,headRefName \
  --jq '.[] | "\(.number) \(.headRefName)"' | while read -r num branch; do
  sha=$(gh pr view "$num" --repo "$REPO" --json headRefOid --jq .headRefOid)
  for wf in ci.yml matrix.yml visual-regression.yml; do
    # Does the current head already carry a run of this workflow? A failing
    # API call is unknown ground — leave the head alone rather than guess.
    if ! runs=$(gh api "repos/$REPO/actions/workflows/$wf/runs?head_sha=$sha&per_page=1" \
              --jq '.workflow_runs | length'); then
      echo "skipping $wf for $branch: run lookup failed" >&2
      continue
    fi
    [ "${runs:-0}" -gt 0 ] && continue

    # The dropped synchronize evidence: this workflow ran for a pull_request
    # event on an earlier head of the branch, but not for the current one.
    # Runs of other provenance (manual dispatch, first push that only ever
    # ran by hand) prove nothing and must not arm the rescue.
    if ! earlier=$(gh api "repos/$REPO/actions/workflows/$wf/runs?branch=$branch&event=pull_request&per_page=1" \
                 --jq '.workflow_runs[0].head_sha // empty'); then
      echo "skipping $wf for $branch: branch-run lookup failed" >&2
      continue
    fi
    [ -n "$earlier" ] || continue
    [ "$earlier" = "$sha" ] && continue
    # An older run of unknown provenance (head_sha null) proves nothing
    # about what this branch's pushes should run — never rescue on it.
    [ "$earlier" = "null" ] && continue

    echo "dispatching $wf for $branch (head $sha lost its run; earlier pull_request ran on $earlier)"
    case $wf in
      matrix.yml) gh workflow run "$wf" --repo "$REPO" --ref "$branch" -f cli_versions=pinned ;;
      *)          gh workflow run "$wf" --repo "$REPO" --ref "$branch" ;;
    esac
  done
done
