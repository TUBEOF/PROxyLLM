#!/usr/bin/env python3
"""Daily check for newer npm releases of the three pinned CLIs.

The adapters under .github/test-matrix/adapters pin the version the matrix
installs. When npm's `latest` tag carries a strictly higher release, this
script opens one issue per program (reused and updated on the next release)
and one pull request that bumps the adapter pin. The matrix workflow installs
the adapter pin, so the pull request's own matrix run exercises the new
version. Nothing is merged here.

Usage:
    python3 -I check_cli_versions.py [--dry-run] [--registry-json PATH]

`--registry-json` feeds recorded or invented registry responses — a JSON
object mapping each package to the body of
https://registry.npmjs.org/<package>/latest — and is the only mode that never
touches the network. `--dry-run` prints the planned writes without calling
git or gh.
"""

from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
import urllib.request
from pathlib import Path
from typing import NamedTuple

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
ADAPTERS = REPO / ".github/test-matrix/adapters"
MATRIX_WORKFLOW = REPO / ".github/workflows/matrix.yml"
LABEL = "cli-versions"


class Program(NamedTuple):
    client: str
    label: str
    package: str


PROGRAMS = (
    Program("claude-code", "Claude Code", "@anthropic-ai/claude-code"),
    Program("codex", "Codex CLI", "@openai/codex"),
    # The adapter pins the v1 package. OpenCode v2 ships as @opencode/cli and
    # is a migration, not a version bump.
    Program("opencode", "OpenCode", "opencode-ai"),
)

# A release version: MAJOR.MINOR.PATCH, optional build metadata. A prerelease
# (-beta.1, -rc.1) does not match and therefore never triggers a bump.
RELEASE = re.compile(r"\A(\d+)\.(\d+)\.(\d+)(?:\+[0-9A-Za-z.-]+)?\Z")


def parse_release(version: str) -> tuple[int, int, int] | None:
    match = RELEASE.match(version.strip())
    return tuple(int(part) for part in match.groups()) if match else None


def is_newer(pinned: str, latest: str) -> bool:
    """True only when latest is a strictly higher release than pinned."""
    old, new = parse_release(pinned), parse_release(latest)
    return old is not None and new is not None and new > old


def decide(pinned: str, latest: str) -> dict | None:
    """The bump decision: equal, lower and prerelease versions decide nothing."""
    return {"from": pinned, "to": latest} if is_newer(pinned, latest) else None


def bumped_adapter(adapter: dict, package: str, old: str, new: str) -> dict:
    updated = dict(adapter)
    updated["tested"] = new
    updated["install"] = adapter["install"].replace(f"{package}@{old}", f"{package}@{new}", 1)
    return updated


def incomplete_bump(adapter_text: str, workflow_text: str, package: str,
                    new: str) -> list[str]:
    """Problems that make a bump pull request incomplete.

    The adapter's tested and install fields must carry the new version, and
    the matrix workflow must not pin the package to another literal version —
    it installs the adapter pin, so a stale literal would test the old CLI.
    """
    try:
        adapter = json.loads(adapter_text)
    except json.JSONDecodeError as error:
        return [f"adapter manifest is not valid JSON: {error}"]
    problems: list[str] = []
    if adapter.get("tested") != new:
        problems.append(f"adapter tested = {adapter.get('tested')!r}, want {new!r}")
    install = adapter.get("install") or ""
    pins = re.findall(re.escape(package) + r"@(\d[^\s\"']*)", install)
    if not pins:
        problems.append(f"adapter install does not pin {package}@{new}")
    for pin in pins:
        if pin != new:
            problems.append(f"adapter install pins {pin}, want {new}")
    for pin in re.findall(re.escape(package) + r"@(\d[^\s\"']*)", workflow_text):
        if pin != new:
            problems.append(f"matrix workflow pins {package}@{pin}, want {new}")
    return problems


def fetch_latest(package: str) -> str:
    url = f"https://registry.npmjs.org/{package}/latest"
    with urllib.request.urlopen(url, timeout=30) as response:
        return json.load(response)["version"]


def registry_versions(packages: list[str], registry_json: str | None) -> dict[str, str]:
    if registry_json:
        recorded = json.loads(Path(registry_json).read_text(encoding="utf-8"))
        return {package: recorded[package]["version"] for package in packages}
    return {package: fetch_latest(package) for package in packages}


def find_by_title(items: list[dict], title: str) -> dict | None:
    return next((item for item in items if item.get("title") == title), None)


def issue_title(program: Program) -> str:
    return f"cli-matrix: {program.label} version update available"


def pr_title(program: Program, version: str) -> str:
    return f"chore(cli-matrix): update {program.label} to {version}"


def branch_name(program: Program) -> str:
    return f"cli-matrix/version-{program.client}"


def issue_body(program: Program, plan: dict) -> str:
    return (
        f"npm publishes `{program.package}` {plan['to']}, newer than the version "
        f"pinned in `.github/test-matrix/adapters/{program.client}.json` "
        f"({plan['from']}).\n\n"
        "A pull request that bumps the pin is opened by the daily version "
        "check; its matrix run installs the pin, so the new version is "
        "exercised before merge. This issue is updated on the next newer "
        "release.\n"
    )


def pr_body(program: Program, plan: dict, issue: dict | None) -> str:
    refs = f"\nRefs #{issue['number']}\n" if issue and issue.get("number") else ""
    return (
        f"The daily CLI version check found `{program.package}` {plan['to']} on "
        f"npm, newer than the pinned {plan['from']}.\n\n"
        f"- adapter: `.github/test-matrix/adapters/{program.client}.json`\n"
        f"- the matrix workflow installs the adapter pin, so the `matrix` run "
        f"on this pull request exercises {plan['to']}\n"
        f"{refs}\n"
        "Review and merge once the checks pass; the version check never merges.\n"
    )


def gh(*args: str) -> str:
    result = subprocess.run(["gh", *args], cwd=REPO, capture_output=True, text=True)
    if result.returncode != 0:
        raise SystemExit(f"gh {' '.join(args)} failed: {result.stderr.strip()}")
    return result.stdout.strip()


def git(*args: str) -> None:
    result = subprocess.run(["git", *args], cwd=REPO, capture_output=True, text=True)
    if result.returncode != 0:
        raise SystemExit(f"git {' '.join(args)} failed: {result.stderr.strip()}")


def configure_git() -> None:
    git("config", "user.name", "github-actions[bot]")
    git("config", "user.email", "41898282+github-actions[bot]@users.noreply.github.com")


def ensure_label() -> None:
    gh("label", "create", LABEL, "--force",
       "--description", "Daily check for newer CLI releases",
       "--color", "1D76DB")


def open_issues() -> list[dict]:
    return json.loads(gh("issue", "list", "--state", "open", "--label", LABEL,
                         "--json", "number,title,body", "--limit", "100"))


def upsert_issue(issues: list[dict], program: Program, plan: dict) -> dict:
    title, body = issue_title(program), issue_body(program, plan)
    existing = find_by_title(issues, title)
    if existing:
        if existing.get("body") != body:
            gh("issue", "edit", str(existing["number"]), "--body", body)
        return existing
    url = gh("issue", "create", "--title", title, "--body", body, "--label", LABEL)
    return {"number": int(url.rsplit("/", 1)[-1]), "title": title, "body": body}


def fetch_branch(branch: str) -> bool:
    result = subprocess.run(
        ["git", "fetch", "--no-tags", "origin",
         f"+refs/heads/{branch}:refs/remotes/origin/{branch}"],
        cwd=REPO, capture_output=True, text=True)
    return result.returncode == 0


def update_branch(path: Path, text: str, branch: str, message: str) -> bool:
    """Create or refresh the bump branch; True when a commit was pushed."""
    git("fetch", "--no-tags", "origin", "+refs/heads/main:refs/remotes/origin/main")
    exists = fetch_branch(branch)
    git("checkout", "-B", branch, f"origin/{branch}" if exists else "origin/main")
    path.write_text(text, encoding="utf-8")
    relative = path.relative_to(REPO).as_posix()
    if subprocess.run(["git", "diff", "--quiet", "--", relative],
                      cwd=REPO, capture_output=True).returncode == 0:
        return False
    git("add", relative)
    git("commit", "-m", message)
    git("push", "origin", f"HEAD:{branch}")
    return True


def open_pr(branch: str) -> dict | None:
    prs = json.loads(gh("pr", "list", "--head", branch, "--state", "open",
                        "--json", "number,title,body", "--limit", "1"))
    return prs[0] if prs else None


def upsert_pr(program: Program, plan: dict, issue: dict | None) -> tuple[dict, bool]:
    branch = branch_name(program)
    title, body = pr_title(program, plan["to"]), pr_body(program, plan, issue)
    existing = open_pr(branch)
    if existing:
        if existing.get("title") != title or existing.get("body") != body:
            gh("pr", "edit", str(existing["number"]), "--title", title, "--body", body)
        return existing, False
    url = gh("pr", "create", "--base", "main", "--head", branch,
             "--title", title, "--body", body)
    return {"number": int(url.rsplit("/", 1)[-1]), "title": title}, True


def plan_bumps(registry_json: str | None) -> list[tuple[Program, dict, dict]]:
    latest = registry_versions([program.package for program in PROGRAMS], registry_json)
    plans: list[tuple[Program, dict, dict]] = []
    for program in PROGRAMS:
        adapter = json.loads((ADAPTERS / f"{program.client}.json").read_text(encoding="utf-8"))
        plan = decide(adapter.get("tested", ""), latest[program.package])
        if plan is None:
            print(f"{program.client}: pinned {adapter.get('tested')}, "
                  f"npm latest {latest[program.package]} — no update")
            continue
        print(f"{program.client}: pinned {plan['from']}, npm latest {plan['to']} — update available")
        plans.append((program, plan, adapter))
    return plans


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="check npm for newer pinned CLIs")
    parser.add_argument("--dry-run", action="store_true",
                        help="print the planned issues and pull requests without writing")
    parser.add_argument("--registry-json",
                        help="recorded registry responses (package -> /latest body); no network")
    args = parser.parse_args(argv)

    plans = plan_bumps(args.registry_json)
    if not plans:
        print("no newer releases")
        return 0

    workflow_text = MATRIX_WORKFLOW.read_text(encoding="utf-8")
    texts: list[str] = []
    for program, plan, adapter in plans:
        text = json.dumps(
            bumped_adapter(adapter, program.package, plan["from"], plan["to"]),
            indent=2) + "\n"
        problems = incomplete_bump(text, workflow_text, program.package, plan["to"])
        if problems:
            raise SystemExit(f"{program.client}: incomplete bump: " + "; ".join(problems))
        texts.append(text)

    if args.dry_run:
        for program, plan, _ in plans:
            print(f"[dry-run] issue: {issue_title(program)}")
            print(f"[dry-run] pull request: {pr_title(program, plan['to'])} "
                  f"(branch {branch_name(program)})")
        return 0

    configure_git()
    ensure_label()
    issues = open_issues()
    for (program, plan, _), text in zip(plans, texts):
        issue = upsert_issue(issues, program, plan)
        pushed = update_branch(ADAPTERS / f"{program.client}.json", text,
                               branch_name(program),
                               f"chore(cli-matrix): bump {program.label} to {plan['to']}")
        pr, created = upsert_pr(program, plan, issue)
        if created:
            print(f"{program.client}: pull request #{pr['number']} opened "
                  f"from {branch_name(program)}")
        elif pushed:
            print(f"{program.client}: pull request #{pr['number']} updated")
        else:
            print(f"{program.client}: pull request #{pr['number']} is current")
    return 0


if __name__ == "__main__":
    sys.exit(main())
