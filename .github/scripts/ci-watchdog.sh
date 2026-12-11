#!/usr/bin/env bash
# Re-dispatch the CI trio (ci, matrix, visual-regression) for an open pull
# request head that produced no runs for that workflow — GitHub drops
# pull_request events sporadically, and a PR whose head never got a run sits
# in queued forever. A head with a run of the workflow is left alone, so the
# watchdog fires at most once per missing run and never re-runs green work.
set -euo pipefail

REPO="${GITHUB_REPOSITORY:-}"
: "${REPO:=TUBEOF/PROxyLLM}"

gh pr list --repo "$REPO" --state open --limit 50 --json number,headRefName \
  --jq '.[] | "\(.number) \(.headRefName)"' | while read -r num branch; do
  sha=$(gh pr view "$num" --repo "$REPO" --json headRefOid --jq .headRefOid)
  for wf in ci.yml matrix.yml visual-regression.yml; do
    # Only a DROPPED synchronize event rescues: the workflow ran for an
    # earlier head of this branch but not for the current one. A workflow a
    # branch never ran (a paths filter, a first push whose event is gone)
    # stays untouched — that silence is not a defect this job can judge.
    if [ -z "$(gh api "repos/$REPO/actions/workflows/$wf/runs?head_sha=$sha&per_page=1" --jq '.workflow_runs[0].id' 2>/dev/null)" ] &&
       old=$(gh api "repos/$REPO/actions/workflows/$wf/runs?branch=$branch&per_page=1" --jq '.workflow_runs[0] | "\(.id) \(.head_sha)"' 2>/dev/null) &&
       [ -n "$old" ] && [ "$(echo "$old" | awk '{print $2}')" != "$sha" ] &&
       # An older run of unknown provenance (head_sha null) proves nothing
       # about what this branch's pushes should run — never rescue on it.
       [ "$(echo "$old" | awk '{print $2}')" != "null" ]; then
      echo "dispatching $wf for $branch (head $sha last ran on $(echo "$old" | awk '{print $2}'))"
      case $wf in
        matrix.yml) gh workflow run "$wf" --repo "$REPO" --ref "$branch" -f cli_versions=pinned ;;
        *) gh workflow run "$wf" --repo "$REPO" --ref "$branch" ;;
      esac
    fi
  done
done
