#!/usr/bin/env python3
"""Daily check for newer upstream releases of the pinned toolchain.

The Go, Node.js, Alpine and golangci-lint versions are pinned in several
places (the module, the workflows, the Dockerfiles and the Makefile). When an
official upstream feed carries a strictly higher release on a pin's own major
line than the pin, this script opens one issue per tool (reused and updated
on the next release). It
never opens a pull request: a tool bump touches several places at once and is
one reviewed change.

Usage:
    python3 -I check_tool_versions.py [--dry-run] [--latest-json PATH]

`--latest-json` feeds recorded or invented upstream responses — a JSON object
mapping each tool key to the body of its release feed — and is the only mode
that never touches the network. `--dry-run` prints the planned issues without
calling gh.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
import urllib.request
from pathlib import Path
from typing import NamedTuple

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]

sys.path.insert(0, str(HERE))
from check_cli_versions import find_by_title, gh, is_newer, parse_release  # noqa: E402

LABEL = "tool-versions"


class Tool(NamedTuple):
    key: str
    label: str
    source: str


TOOLS = (
    Tool("go", "Go", "https://go.dev/dl/?mode=json"),
    Tool("node", "Node.js", "https://nodejs.org/dist/index.json"),
    Tool("alpine", "Alpine",
         "https://dl-cdn.alpinelinux.org/alpine/latest-stable/releases/x86_64/latest-releases.yaml"),
    Tool("golangci-lint", "golangci-lint",
         "https://api.github.com/repos/golangci/golangci-lint/releases/latest"),
)


class Pin(NamedTuple):
    path: str
    version: str


class Finding(NamedTuple):
    tool: Tool
    latest: str
    pins: list[Pin]


# Every place a pinned tool version lives. A glob may cover several files: the
# Dockerfile glob catches both Dockerfile and Dockerfile.release, and the
# workflow glob catches any workflow that pins a full node-version or
# go-version literal. ci.yml's only `version:` literal is the golangci-lint
# action pin.
PIN_SOURCES: dict[str, tuple[tuple[str, re.Pattern[str]], ...]] = {
    "go": (
        ("go.mod", re.compile(r"(?m)^go (\d+\.\d+\.\d+)$")),
        ("docker/Dockerfile", re.compile(r"(?m)^FROM golang:(\d+\.\d+\.\d+)-alpine")),
        (".github/workflows/*.yml",
         re.compile(r"(?m)^\s*go-version:\s*[\"']?(\d+\.\d+\.\d+)[\"']?\s*$")),
    ),
    "node": (
        ("docker/Dockerfile", re.compile(r"(?m)^FROM node:(\d+\.\d+\.\d+)-alpine")),
        (".github/workflows/*.yml",
         re.compile(r"(?m)^\s*node-version:\s*[\"']?(\d+\.\d+\.\d+)[\"']?\s*$")),
    ),
    "alpine": (
        ("docker/Dockerfile*", re.compile(r"(?m)^FROM alpine:(\d+\.\d+\.\d+)")),
    ),
    "golangci-lint": (
        ("Makefile", re.compile(r"(?m)^GOLANGCI_VERSION := (v\d+\.\d+\.\d+)$")),
        (".github/workflows/ci.yml", re.compile(r"(?m)^\s*version:\s*(v\d+\.\d+\.\d+)\s*$")),
    ),
}


def release(version: str) -> str:
    """Strip the upstream tag prefix: v2.16.0 and go1.27.5 become bare releases."""
    return version.removeprefix("v").removeprefix("go")


def collect_pins(root: Path) -> dict[str, list[Pin]]:
    """Every pinned version per tool, in source order, as bare releases."""
    pins: dict[str, list[Pin]] = {}
    for tool, sources in PIN_SOURCES.items():
        found: list[Pin] = []
        for pattern, regex in sources:
            for path in sorted(root.glob(pattern)):
                if not path.is_file():
                    continue
                relative = path.relative_to(root).as_posix()
                found.extend(
                    Pin(relative, release(match))
                    for match in regex.findall(path.read_text(encoding="utf-8"))
                )
        pins[tool] = found
    return pins


def parse_releases(tool: str, body: str) -> list[str]:
    """Every stable release an upstream feed body carries, as bare releases."""
    if tool == "go":
        entries = json.loads(body)
        releases = [release(entry.get("version", "")) for entry in entries
                    if entry.get("stable")
                    and parse_release(release(entry.get("version", "")))]
    elif tool == "node":
        # The index starts with prereleases; keep the bare releases.
        entries = json.loads(body)
        releases = [version for version in
                    (release(entry.get("version", "")) for entry in entries)
                    if parse_release(version)]
    elif tool == "alpine":
        match = re.search(r"(?m)^\s*version:\s*(\d+\.\d+\.\d+)\s*$", body)
        releases = [match.group(1)] if match else []
    elif tool == "golangci-lint":
        version = release(json.loads(body).get("tag_name", ""))
        releases = [version] if parse_release(version) else []
    else:
        raise ValueError(f"{tool}: unknown tool key")
    if not releases:
        raise ValueError(f"{tool}: no stable release in the upstream response")
    return releases


def fetch_body(tool: Tool) -> str:
    request = urllib.request.Request(
        tool.source, headers={"User-Agent": "proxyllm-tool-versions"})
    token = os.environ.get("GH_TOKEN")
    if token and tool.key == "golangci-lint":
        request.add_header("Authorization", f"Bearer {token}")
    with urllib.request.urlopen(request, timeout=30) as response:
        return response.read().decode("utf-8")


def latest_versions(recorded: str | None) -> dict[str, list[str]]:
    """Every stable release per tool, from a recording or the live feeds."""
    if recorded:
        bodies = json.loads(Path(recorded).read_text(encoding="utf-8"))
    else:
        bodies = {tool.key: fetch_body(tool) for tool in TOOLS}
    return {tool.key: parse_releases(tool.key, bodies[tool.key]) for tool in TOOLS}


def newest_of_line(releases: list[str], pinned: str) -> str | None:
    """The newest release of the pinned version's major line in the feed;
    None when the feed carries no release of that line."""
    line = [r for r in releases if r.split(".", 1)[0] == pinned.split(".", 1)[0]]
    return max(line, key=parse_release) if line else None


def tool_plan(tool: Tool, pins: list[Pin], releases: list[str]) -> Finding | None:
    """The finding for a tool: each pin is compared with the newest release of
    its own major line, so a newer release of another pinned line never
    reports a pin behind."""
    latest = max(releases, key=parse_release)
    behind = [pin for pin in pins
              if (newest := newest_of_line(releases, pin.version))
              and is_newer(pin.version, newest)]
    return Finding(tool, latest, behind) if behind else None


def plan_tools(pins: dict[str, list[Pin]],
               feeds: dict[str, list[str]]) -> list[Finding]:
    findings: list[Finding] = []
    for tool in TOOLS:
        pinned = pins.get(tool.key) or []
        if not pinned:
            # A silent pass would hide that the monitoring no longer reads the
            # pin; refuse instead.
            raise SystemExit(f"{tool.key}: no pinned version found")
        current = ", ".join(sorted({pin.version for pin in pinned},
                                   key=parse_release))
        latest = max(feeds[tool.key], key=parse_release)
        finding = tool_plan(tool, pinned, feeds[tool.key])
        if finding is None:
            print(f"{tool.key}: pinned {current}, latest {latest} — no update")
            continue
        print(f"{tool.key}: pinned {current}, latest {latest} — update available")
        findings.append(finding)
    return findings


def issue_title(tool: Tool) -> str:
    return f"tool-versions: {tool.label} version update available"


def issue_body(finding: Finding) -> str:
    locations = "\n".join(f"- `{pin.path}`: {pin.version}" for pin in finding.pins)
    return (
        f"{finding.tool.label} publishes {finding.latest}, newer than the "
        f"version pinned here:\n\n{locations}\n\n"
        "A tool bump touches several places, so this check opens an issue "
        "only and never a pull request. Update every pin together; this "
        "issue is updated on the next newer release.\n"
    )


def incomplete_finding(finding: Finding, body: str) -> list[str]:
    """Problems that make a finding unusable: it must name the upstream
    release and every pinned location with its version, or nobody can act."""
    problems: list[str] = []
    if not parse_release(finding.latest):
        problems.append(f"latest {finding.latest!r} is not a release")
    elif finding.latest not in body:
        problems.append(f"issue does not name the release {finding.latest}")
    if not finding.pins:
        problems.append("finding names no pinned location")
    for pin in finding.pins:
        if not pin.path:
            problems.append("finding names a pin without a path")
        elif pin.path not in body:
            problems.append(f"issue does not name {pin.path}")
        if not parse_release(pin.version):
            problems.append(f"{pin.path or '<no path>'}: pinned {pin.version!r} is not a release")
        elif pin.version not in body:
            problems.append(f"issue does not name the pinned {pin.version} at {pin.path}")
    return problems


def ensure_label() -> None:
    gh("label", "create", LABEL, "--force",
       "--description", "Daily check for newer pinned tool releases",
       "--color", "1D76DB")


def open_issues() -> list[dict]:
    return json.loads(gh("issue", "list", "--state", "open", "--label", LABEL,
                         "--json", "number,title,body", "--limit", "100"))


def upsert_issue(issues: list[dict], tool: Tool, body: str) -> dict:
    title = issue_title(tool)
    existing = find_by_title(issues, title)
    if existing:
        if existing.get("body") != body:
            gh("issue", "edit", str(existing["number"]), "--body", body)
        return existing
    url = gh("issue", "create", "--title", title, "--body", body, "--label", LABEL)
    return {"number": int(url.rsplit("/", 1)[-1]), "title": title, "body": body}


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="check upstream releases for the pinned toolchain")
    parser.add_argument("--dry-run", action="store_true",
                        help="print the planned issues without writing")
    parser.add_argument("--latest-json",
                        help="recorded upstream responses (tool -> feed body); no network")
    args = parser.parse_args(argv)

    findings = plan_tools(collect_pins(REPO), latest_versions(args.latest_json))
    if not findings:
        print("no newer tool releases")
        return 0

    bodies: list[str] = []
    for finding in findings:
        body = issue_body(finding)
        problems = incomplete_finding(finding, body)
        if problems:
            raise SystemExit(f"{finding.tool.key}: incomplete finding: "
                             + "; ".join(problems))
        bodies.append(body)

    if args.dry_run:
        for finding in findings:
            print(f"[dry-run] issue: {issue_title(finding.tool)}")
        return 0

    ensure_label()
    issues = open_issues()
    for finding, body in zip(findings, bodies):
        issue = upsert_issue(issues, finding.tool, body)
        print(f"{finding.tool.key}: issue #{issue['number']} "
              f"({issue_title(finding.tool)})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
