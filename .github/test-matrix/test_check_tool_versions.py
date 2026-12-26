#!/usr/bin/env python3
"""Tests for the daily tool version check (no network, no gh, no writes)."""

from __future__ import annotations

import contextlib
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import check_tool_versions as tool_check


def responses(versions: dict[str, str | list[str]]) -> dict[str, str]:
    """Invented upstream feed bodies, one per tool; a tool's value may be a
    list to feed several release lines at once."""
    node = versions["node"]
    node = [node] if isinstance(node, str) else node
    return {
        "go": json.dumps([{"version": "go" + versions["go"], "stable": True}]),
        "node": json.dumps([{"version": "v" + version, "lts": "Lithium"}
                            for version in node]),
        "alpine": f"- title: Mini root filesystem\n  version: {versions['alpine']}\n",
        "golangci-lint": json.dumps({"tag_name": "v" + versions["golangci-lint"]}),
    }


def next_patch(version: str) -> str:
    major, minor, patch = version.split(".")
    return f"{major}.{minor}.{int(patch) + 1}"


class LatestFeedTests(unittest.TestCase):
    def test_go_feed_skips_unstable_entries(self) -> None:
        body = json.dumps([
            {"version": "go1.28.0-rc.1", "stable": False},
            {"version": "go1.27.5", "stable": True},
            {"version": "go1.26.12", "stable": True},
        ])
        self.assertEqual(tool_check.parse_releases("go", body), ["1.27.5", "1.26.12"])

    def test_node_feed_skips_prereleases(self) -> None:
        body = json.dumps([
            {"version": "v27.0.0-alpha.0.1.0", "lts": False},
            {"version": "v26.15.0", "lts": "Lithium"},
        ])
        self.assertEqual(tool_check.parse_releases("node", body), ["26.15.0"])

    def test_alpine_feed_yields_the_release_version(self) -> None:
        body = "- title: Mini root filesystem\n  version: 3.25.1\n  arch: x86_64\n"
        self.assertEqual(tool_check.parse_releases("alpine", body), ["3.25.1"])

    def test_golangci_release_tag_loses_its_prefix(self) -> None:
        self.assertEqual(
            tool_check.parse_releases("golangci-lint", json.dumps({"tag_name": "v2.16.0"})),
            ["2.16.0"])

    def test_a_feed_without_a_release_is_an_error(self) -> None:
        with self.assertRaises(ValueError):
            tool_check.parse_releases("go", json.dumps([{"version": "go1.28.0-rc.1",
                                                        "stable": False}]))


class DecideTests(unittest.TestCase):
    tool = tool_check.TOOLS[0]  # go

    def pin(self, version: str, path: str = "go.mod") -> tool_check.Pin:
        return tool_check.Pin(path, version)

    def test_same_version_plans_nothing(self) -> None:
        self.assertIsNone(tool_check.tool_plan(self.tool, [self.pin("1.27.5")], ["1.27.5"]))

    def test_higher_version_plans_the_behind_pins_only(self) -> None:
        finding = tool_check.tool_plan(
            self.tool,
            [self.pin("1.27.3"), self.pin("1.27.5", "docker/Dockerfile")],
            ["1.27.5"])
        self.assertEqual(finding.latest, "1.27.5")
        self.assertEqual([pin.version for pin in finding.pins], ["1.27.3"])

    def test_lower_version_plans_nothing(self) -> None:
        self.assertIsNone(tool_check.tool_plan(self.tool, [self.pin("1.27.5")], ["1.27.4"]))

    def test_prerelease_plans_nothing(self) -> None:
        self.assertIsNone(tool_check.tool_plan(self.tool, [self.pin("1.27.5")], ["1.28.0-rc.1"]))


class TwoLineTests(unittest.TestCase):
    """A pin is compared with the newest release of its own major line, never
    with the feed's overall newest: the repository pins two Node release
    lines, and the whole-feed comparison reported line 24 behind on every
    run although nothing of its own line was missing."""

    tool = tool_check.TOOLS[1]  # node

    def test_a_pin_at_its_lines_newest_is_never_judged_by_another_line(self) -> None:
        pins = [tool_check.Pin("docker/Dockerfile", "26.14.0"),
                tool_check.Pin(".github/workflows/matrix.yml", "24.13.0")]
        self.assertIsNone(
            tool_check.tool_plan(self.tool, pins, ["27.0.0", "26.14.0", "24.13.0"]))

    def test_pins_behind_their_own_lines_are_reported_per_line(self) -> None:
        pins = [tool_check.Pin("docker/Dockerfile", "26.14.0"),
                tool_check.Pin(".github/workflows/matrix.yml", "24.13.0")]
        finding = tool_check.tool_plan(self.tool, pins,
                                       ["27.0.0", "26.15.0", "24.14.0"])
        self.assertTrue(finding, "expected one finding for both behind pins")
        self.assertEqual(
            sorted((pin.path, pin.version) for pin in finding.pins),
            [(".github/workflows/matrix.yml", "24.13.0"),
             ("docker/Dockerfile", "26.14.0")])


class PinCollectionTests(unittest.TestCase):
    def write(self, root: Path, relative: str, text: str) -> None:
        path = root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text, encoding="utf-8")

    def test_collects_every_source_and_skips_major_only_pins(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.write(root, "go.mod", "module x\n\ngo 1.27.3\n")
            self.write(root, "docker/Dockerfile",
                       "FROM node:26.14.0-alpine AS webui\n"
                       "FROM golang:1.27.4-alpine AS build\n")
            self.write(root, "docker/Dockerfile.release", "FROM alpine:3.25.0 AS prep\n")
            self.write(root, "Makefile", "GOLANGCI_VERSION := v2.15.0\n")
            self.write(root, ".github/workflows/matrix.yml",
                       "          node-version: 24.13.0\n"
                       "          go-version: 1.27.3\n")
            self.write(root, ".github/workflows/ci.yml",
                       "          node-version: 26\n          version: v2.15.0\n")
            pins = tool_check.collect_pins(root)
        self.assertEqual(
            [(pin.path, pin.version) for pin in pins["go"]],
            [("go.mod", "1.27.3"), ("docker/Dockerfile", "1.27.4"),
             (".github/workflows/matrix.yml", "1.27.3")])
        self.assertEqual(
            sorted((pin.path, pin.version) for pin in pins["node"]),
            [(".github/workflows/matrix.yml", "24.13.0"),
             ("docker/Dockerfile", "26.14.0")])
        self.assertEqual(
            [(pin.path, pin.version) for pin in pins["alpine"]],
            [("docker/Dockerfile.release", "3.25.0")])
        self.assertEqual(
            sorted((pin.path, pin.version) for pin in pins["golangci-lint"]),
            [(".github/workflows/ci.yml", "2.15.0"), ("Makefile", "2.15.0")])

    def test_the_repo_pins_every_tool(self) -> None:
        pins = tool_check.collect_pins(tool_check.REPO)
        for tool in tool_check.TOOLS:
            self.assertTrue(pins[tool.key], f"{tool.key} has no pinned version")
            for pin in pins[tool.key]:
                self.assertIsNotNone(tool_check.parse_release(pin.version), pin)


class FindingCompletenessTests(unittest.TestCase):
    def finding(self, pins: list[tool_check.Pin] | None = None) -> tool_check.Finding:
        return tool_check.Finding(
            tool_check.TOOLS[0], "1.28.0",
            [tool_check.Pin("go.mod", "1.27.3")] if pins is None else pins)

    def test_complete_finding_passes(self) -> None:
        finding = self.finding()
        self.assertEqual(
            tool_check.incomplete_finding(finding, tool_check.issue_body(finding)), [])

    def test_finding_without_the_release_is_rejected(self) -> None:
        finding = self.finding()
        body = tool_check.issue_body(finding).replace("1.28.0", "")
        self.assertTrue(tool_check.incomplete_finding(finding, body))

    def test_finding_without_a_location_is_rejected(self) -> None:
        finding = self.finding()
        body = tool_check.issue_body(finding).replace("go.mod", "")
        self.assertTrue(tool_check.incomplete_finding(finding, body))

    def test_finding_without_any_pin_is_rejected(self) -> None:
        finding = self.finding(pins=[])
        self.assertTrue(tool_check.incomplete_finding(finding, tool_check.issue_body(finding)))


class IssueRenewalTests(unittest.TestCase):
    def test_an_open_issue_is_edited_in_place(self) -> None:
        calls: list[tuple[str, ...]] = []
        original = tool_check.gh
        tool_check.gh = lambda *args: calls.append(args) or ""
        try:
            issue = tool_check.upsert_issue(
                [{"number": 7, "title": tool_check.issue_title(tool_check.TOOLS[0]),
                  "body": "older release"}],
                tool_check.TOOLS[0], "newer release")
        finally:
            tool_check.gh = original
        self.assertEqual(issue["number"], 7)
        self.assertEqual(calls[0][:2], ("issue", "edit"))


class DryRunTests(unittest.TestCase):
    """The dry run reads invented upstream responses: no network, no writes."""

    def run_dry(self, versions: dict[str, str]) -> str:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "latest.json"
            path.write_text(json.dumps(responses(versions)), encoding="utf-8")
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                code = tool_check.main(["--dry-run", "--latest-json", str(path)])
        self.assertEqual(code, 0)
        return out.getvalue()

    def lowest_pinned(self) -> dict[str, str]:
        pins = tool_check.collect_pins(tool_check.REPO)
        return {tool.key: min((pin.version for pin in pins[tool.key]),
                              key=tool_check.parse_release)
                for tool in tool_check.TOOLS}

    def node_line_pins(self) -> dict[str, str]:
        """The repo's newest pinned Node.js version per major line."""
        lines: dict[str, str] = {}
        for pin in tool_check.collect_pins(tool_check.REPO)["node"]:
            major = pin.version.split(".", 1)[0]
            if (major not in lines
                    or tool_check.parse_release(pin.version)
                    > tool_check.parse_release(lines[major])):
                lines[major] = pin.version
        return lines

    def test_no_issue_when_every_pinned_line_is_at_its_newest(self) -> None:
        versions = self.lowest_pinned()
        # The dist index lists releases newest first, as upstream does.
        versions["node"] = sorted(self.node_line_pins().values(), reverse=True)
        output = self.run_dry(versions)
        self.assertIn("no newer tool releases", output)
        self.assertNotIn("[dry-run]", output)

    def test_a_newer_release_of_one_line_is_reported_for_that_line(self) -> None:
        lines = self.node_line_pins()
        oldest = min(lines, key=lambda major: tool_check.parse_release(lines[major]))
        lines[oldest] = next_patch(lines[oldest])
        versions = self.lowest_pinned()
        versions["node"] = sorted(lines.values(), reverse=True)
        output = self.run_dry(versions)
        self.assertEqual(output.count("[dry-run] issue:"), 1)
        self.assertIn("[dry-run] issue: tool-versions: Node.js version update available",
                      output)

    def test_equal_versions_plan_nothing(self) -> None:
        output = self.run_dry(self.lowest_pinned())
        self.assertNotIn("[dry-run]", output)
        self.assertIn("no newer tool releases", output)
        self.assertNotIn("pull request", output)

    def test_higher_version_plans_an_issue_and_no_pull_request(self) -> None:
        versions = self.lowest_pinned()
        versions["go"] = next_patch(max(
            (pin.version for pin in tool_check.collect_pins(tool_check.REPO)["go"]),
            key=tool_check.parse_release))
        output = self.run_dry(versions)
        self.assertIn("[dry-run] issue: tool-versions: Go version update available", output)
        self.assertEqual(output.count("[dry-run] issue:"), 1)
        self.assertNotIn("pull request", output)

    def test_a_newer_release_for_every_tool_plans_one_issue_each(self) -> None:
        pins = tool_check.collect_pins(tool_check.REPO)
        versions = {tool.key: next_patch(max(
                        (pin.version for pin in pins[tool.key]),
                        key=tool_check.parse_release))
                    for tool in tool_check.TOOLS}
        output = self.run_dry(versions)
        self.assertEqual(output.count("[dry-run] issue:"), len(tool_check.TOOLS))
        self.assertNotIn("pull request", output)


if __name__ == "__main__":
    unittest.main()
