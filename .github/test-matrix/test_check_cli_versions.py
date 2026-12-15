#!/usr/bin/env python3
"""Tests for the daily CLI version check (no network, no gh, no git writes)."""

from __future__ import annotations

import contextlib
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import check_cli_versions as version_check


def adapter_version(client: str) -> str:
    path = version_check.ADAPTERS / f"{client}.json"
    return json.loads(path.read_text(encoding="utf-8"))["tested"]


def next_patch(version: str) -> str:
    major, minor, patch = version.split(".")
    return f"{major}.{minor}.{int(patch) + 1}"


class VersionComparisonTests(unittest.TestCase):
    def test_same_version_does_not_trigger(self) -> None:
        self.assertFalse(version_check.is_newer("2.1.316", "2.1.316"))
        self.assertIsNone(version_check.decide("2.1.316", "2.1.316"))

    def test_higher_version_triggers(self) -> None:
        self.assertTrue(version_check.is_newer("0.166.0", "0.177.4"))
        self.assertEqual(
            version_check.decide("0.166.0", "0.177.4"),
            {"from": "0.166.0", "to": "0.177.4"},
        )

    def test_lower_version_does_not_trigger(self) -> None:
        self.assertFalse(version_check.is_newer("2.1.316", "2.1.315"))
        self.assertIsNone(version_check.decide("2.1.316", "2.1.315"))

    def test_prerelease_does_not_trigger(self) -> None:
        # npm's latest tag is normally a release; a prerelease must still not
        # bump the pin the matrix installs.
        self.assertFalse(version_check.is_newer("2.1.316", "2.2.0-beta.1"))
        self.assertFalse(version_check.is_newer("2.1.316", "2.2.0-rc.1"))
        self.assertIsNone(version_check.decide("2.1.316", "2.2.0-beta.1"))

    def test_major_beats_minor(self) -> None:
        self.assertTrue(version_check.is_newer("1.19.5", "2.0.0"))
        self.assertFalse(version_check.is_newer("2.0.0", "1.19.6"))

    def test_build_metadata_is_still_a_release(self) -> None:
        self.assertTrue(version_check.is_newer("1.2.3", "1.2.4+linux"))


class AdapterBumpTests(unittest.TestCase):
    adapter = {
        "tested": "0.166.0",
        "install": "npm install -g @openai/codex@0.166.0",
    }

    def test_bump_updates_tested_and_install(self) -> None:
        updated = version_check.bumped_adapter(
            self.adapter, "@openai/codex", "0.166.0", "0.167.0")
        self.assertEqual(updated["tested"], "0.167.0")
        self.assertEqual(updated["install"], "npm install -g @openai/codex@0.167.0")
        self.assertEqual(self.adapter["tested"], "0.166.0", "input must stay untouched")

    def test_reapplying_the_bump_is_a_no_op(self) -> None:
        once = version_check.bumped_adapter(
            self.adapter, "@openai/codex", "0.166.0", "0.167.0")
        twice = version_check.bumped_adapter(
            once, "@openai/codex", "0.167.0", "0.167.0")
        self.assertEqual(once, twice)


class IssueReuseTests(unittest.TestCase):
    def test_open_issue_is_found_by_its_stable_title(self) -> None:
        title = "cli-matrix: Codex CLI version update available"
        issues = [{"number": 4, "title": "unrelated"}, {"number": 7, "title": title}]
        self.assertEqual(version_check.find_by_title(issues, title)["number"], 7)

    def test_no_matching_issue_is_none(self) -> None:
        self.assertIsNone(version_check.find_by_title(
            [{"number": 4, "title": "unrelated"}], "cli-matrix: Codex CLI version update available"))


class DryRunTests(unittest.TestCase):
    """The dry run reads invented registry responses: no network, no writes."""

    def run_dry(self, versions: dict[str, str]) -> str:
        responses = {
            program.package: {"version": versions[program.client]}
            for program in version_check.PROGRAMS
        }
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "registry.json"
            path.write_text(json.dumps(responses), encoding="utf-8")
            out = io.StringIO()
            with contextlib.redirect_stdout(out):
                code = version_check.main(["--dry-run", "--registry-json", str(path)])
        self.assertEqual(code, 0)
        return out.getvalue()

    def pinned(self) -> dict[str, str]:
        return {program.client: adapter_version(program.client)
                for program in version_check.PROGRAMS}

    def test_equal_versions_plan_nothing(self) -> None:
        output = self.run_dry(self.pinned())
        self.assertNotIn("[dry-run]", output)
        self.assertEqual(output.count("no update"), len(version_check.PROGRAMS))
        self.assertIn("no newer releases", output)

    def test_higher_version_plans_issue_and_pull_request(self) -> None:
        versions = self.pinned()
        versions["codex"] = next_patch(versions["codex"])
        output = self.run_dry(versions)
        self.assertIn("[dry-run] issue: cli-matrix: Codex CLI version update available", output)
        self.assertIn(
            f"[dry-run] pull request: chore(cli-matrix): update Codex CLI to "
            f"{versions['codex']}", output)
        self.assertEqual(output.count("[dry-run] issue:"), 1)
        self.assertEqual(output.count("[dry-run] pull request:"), 1)

    def test_prerelease_plans_nothing_for_that_program(self) -> None:
        versions = self.pinned()
        versions["opencode"] = next_patch(versions["opencode"]) + "-rc.1"
        output = self.run_dry(versions)
        self.assertNotIn("[dry-run]", output)
        self.assertEqual(output.count("no update"), len(version_check.PROGRAMS))


class IncompleteBumpTests(unittest.TestCase):
    workflow = 'run: npm install -g "@openai/codex@${CODEX_VERSION}"'

    def adapter(self, tested: str) -> str:
        return json.dumps({"tested": tested,
                           "install": f"npm install -g @openai/codex@{tested}"})

    def test_complete_bump_passes(self) -> None:
        self.assertEqual(
            version_check.incomplete_bump(
                self.adapter("0.167.0"), self.workflow, "@openai/codex", "0.167.0"),
            [])

    def test_unchanged_adapter_is_rejected(self) -> None:
        self.assertTrue(version_check.incomplete_bump(
            self.adapter("0.166.0"), self.workflow, "@openai/codex", "0.167.0"))


if __name__ == "__main__":
    unittest.main()
