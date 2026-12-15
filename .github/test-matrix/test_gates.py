#!/usr/bin/env python3
"""Negative self-tests for the matrix gates.

The gate itself runs in CI; these controls prove it rejects the mistakes it
exists for: a missing test, a pending cell without a reason, a second claim on
an already-claimed test, an extra claiming a runner, a tool-origin
attribution, a program name outside the supported client list, and a profile
that drops a template section or states a fact without a source.
"""

from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import check_manifest
import check_cli_manifest
import check_cli_versions
import check_tool_versions
import cli_plain


class CheckCellTests(unittest.TestCase):
    def test_duplicate_extra_claim_is_rejected(self) -> None:
        claimed: set[str] = set()
        tests = {"TestA"}
        first = {"id": "first", "status": "green", "test": "TestA"}
        second = {"id": "second", "status": "green", "test": "TestA"}
        self.assertEqual(check_manifest.check_cell(first, tests, claimed), [])
        self.assertIn("TestA", claimed)
        self.assertTrue(
            check_manifest.check_cell(second, tests, claimed),
            "a second claim on the same test must fail",
        )

    def test_missing_test_is_rejected(self) -> None:
        problems = check_manifest.check_cell(
            {"id": "x", "status": "green", "test": "TestMissing"}, set(), set()
        )
        self.assertTrue(problems)

    def test_pending_requires_reason(self) -> None:
        problems = check_manifest.check_cell({"id": "x", "status": "pending"}, set(), set())
        self.assertTrue(problems)

    def test_runner_name_cannot_be_claimed(self) -> None:
        problems = check_manifest.check_cell(
            {"id": "x", "status": "green", "test": "TestMatrix_TextPairs"},
            {"TestMatrix_TextPairs"},
            {"TestMatrix_TextPairs"},
        )
        self.assertTrue(problems)


class CheckCLIManifestTests(unittest.TestCase):
    def manifest(self) -> dict:
        return {
            "schema": 1,
            "clients": ["codex"],
            "scenarios": ["answer"],
            "shards": {"basic": ["answer"]},
            "cells": [{"client": "codex", "scenario": "answer", "status": "green"}],
        }

    def test_valid_manifest_passes(self) -> None:
        problems = check_cli_manifest.validate(self.manifest(), {"answer"}, "shard: basic")
        self.assertEqual(problems, [])

    def test_missing_pair_is_rejected(self) -> None:
        manifest = self.manifest()
        manifest["cells"] = []
        self.assertTrue(check_cli_manifest.validate(manifest, {"answer"}, "shard: basic"))

    def test_skipped_without_reason_is_rejected(self) -> None:
        manifest = self.manifest()
        manifest["cells"][0] = {"client": "codex", "scenario": "answer", "status": "skipped"}
        self.assertTrue(check_cli_manifest.validate(manifest, {"answer"}, "shard: basic"))

    def test_green_scenario_without_function_is_rejected(self) -> None:
        self.assertTrue(check_cli_manifest.validate(self.manifest(), set(), "shard: basic"))

    def test_green_scenario_without_shard_is_rejected(self) -> None:
        manifest = self.manifest()
        manifest["shards"] = {}
        self.assertTrue(check_cli_manifest.validate(manifest, {"answer"}, "shard: basic"))

    def test_shard_missing_from_workflow_is_rejected(self) -> None:
        self.assertTrue(check_cli_manifest.validate(self.manifest(), {"answer"}, ""))


class VersionBumpGateTests(unittest.TestCase):
    """The daily version check refuses an incomplete bump pull request: the
    adapter pin and the matrix install cell must both carry the new version.
    A matrix that still installs the old CLI would test the wrong binary."""

    workflow = 'run: npm install -g "@openai/codex@${CODEX_VERSION}"'

    def adapter(self, tested: str) -> str:
        return json.dumps({"tested": tested,
                           "install": f"npm install -g @openai/codex@{tested}"})

    def test_pr_without_the_version_change_is_rejected(self) -> None:
        problems = check_cli_versions.incomplete_bump(
            self.adapter("0.166.0"), self.workflow, "@openai/codex", "0.167.0")
        self.assertTrue(problems)

    def test_matrix_cell_on_the_old_version_is_rejected(self) -> None:
        problems = check_cli_versions.incomplete_bump(
            self.adapter("0.167.0"), 'run: npm install -g "@openai/codex@0.166.0"',
            "@openai/codex", "0.167.0")
        self.assertTrue(problems)

    def test_complete_bump_passes(self) -> None:
        problems = check_cli_versions.incomplete_bump(
            self.adapter("0.167.0"), self.workflow, "@openai/codex", "0.167.0")
        self.assertEqual(problems, [])


class ToolFindingGateTests(unittest.TestCase):
    """The tool version check refuses an issue nobody could act on: it must
    name the upstream release and every pinned location with its version."""

    def finding(self, pins: list[check_tool_versions.Pin] | None = None) -> check_tool_versions.Finding:
        return check_tool_versions.Finding(
            check_tool_versions.TOOLS[0], "1.28.0",
            [check_tool_versions.Pin("go.mod", "1.27.3"),
             check_tool_versions.Pin("docker/Dockerfile", "1.27.4")]
            if pins is None else pins)

    def test_complete_finding_passes(self) -> None:
        finding = self.finding()
        body = check_tool_versions.issue_body(finding)
        self.assertEqual(check_tool_versions.incomplete_finding(finding, body), [])

    def test_finding_without_a_pinned_version_is_rejected(self) -> None:
        finding = self.finding()
        body = check_tool_versions.issue_body(finding).replace("1.27.3", "")
        self.assertTrue(check_tool_versions.incomplete_finding(finding, body))

    def test_finding_without_a_location_is_rejected(self) -> None:
        finding = self.finding()
        body = check_tool_versions.issue_body(finding).replace("docker/Dockerfile", "")
        self.assertTrue(check_tool_versions.incomplete_finding(finding, body))

    def test_finding_without_any_pin_is_rejected(self) -> None:
        finding = self.finding(pins=[])
        body = check_tool_versions.issue_body(finding)
        self.assertTrue(check_tool_versions.incomplete_finding(finding, body))


class Fault529GateTests(unittest.TestCase):
    def test_foreign_error_text_on_a_200_row_is_rejected(self) -> None:
        # The 200 shape is a stream that opened before the model call; its
        # error text must name the injected fault, never another failure such
        # as a routing error.
        rows = [(1, 200, "model: (unknown)")]
        self.assertFalse(cli_plain.fault_529_logged(rows))

    def test_injected_529_error_text_on_a_200_row_is_accepted(self) -> None:
        rows = [(1, 200, "injected chaos error")]
        self.assertTrue(cli_plain.fault_529_logged(rows))

    def test_bare_529_row_is_accepted(self) -> None:
        rows = [(1, 529, "")]
        self.assertTrue(cli_plain.fault_529_logged(rows))


class PrepareTests(unittest.TestCase):
    def test_prepare_mkdirs_only_path_keys(self) -> None:
        old = os.getcwd()
        with tempfile.TemporaryDirectory() as tmp:
            os.chdir(tmp)
            try:
                Path("manifest.json").write_text("{}")
                cli_plain.prepare(Path("manifest.json"), Path("run"),
                                  "http://127.0.0.1:18080", "pk_abc_def", "sim-model")
                top = set(os.listdir("."))
            finally:
                os.chdir(old)
        # BASE_URL, CLIENT_KEY and MODEL are render values, not paths: they
        # must not materialise as directories beside the run dir.
        self.assertEqual(top, {"manifest.json", "run"})


class PostgresEvidenceTests(unittest.TestCase):
    """The request-log helpers read PostgreSQL through psql: the CSV parse
    yields the row shape the cells assert on (int id/status, text error), and
    a database failure is loud, never an empty row list that a cell could
    read as "nothing to see"."""

    def test_csv_rows_keep_int_and_text_columns(self) -> None:
        out = '1,200,\n2,500,"upstream, error"\n3,200,"line one\nline two"\n'
        self.assertEqual(cli_plain.parse_rows(out, 2), [
            (1, 200, ""),
            (2, 500, "upstream, error"),
            (3, 200, "line one\nline two"),
        ])

    @unittest.skipUnless(shutil.which("psql"), "psql client not installed")
    def test_unreachable_database_is_a_hard_error(self) -> None:
        with self.assertRaises(SystemExit) as caught:
            cli_plain.psql(
                "postgres://proxyllm:proxyllm@127.0.0.1:1/proxyllm?sslmode=disable&connect_timeout=2",
                "SELECT 1")
        self.assertIn("psql failed", str(caught.exception))

    @unittest.skipUnless(os.environ.get("DATABASE_URL") and shutil.which("psql"),
                         "needs DATABASE_URL and psql")
    def test_run_schema_is_created_and_dropped(self) -> None:
        cli_plain.open_database()
        schema = cli_plain.DATABASE_SCHEMA
        try:
            self.assertIn("search_path=" + schema, cli_plain.DATABASE_URL)
            cli_plain.db_query("CREATE TABLE probe (id bigint)")
        finally:
            cli_plain.close_database()
        with self.assertRaises(SystemExit):
            cli_plain.db_query("SELECT count(*) FROM probe")


class WordingGateTests(unittest.TestCase):
    """The wording gate rejects tool-origin attributions and program names
    outside the supported client list, and stays quiet on ordinary prose."""

    script = Path(__file__).resolve().parents[2] / "scripts" / "check-wording.sh"

    def gate(self, root: Path) -> subprocess.CompletedProcess:
        return subprocess.run(
            ["bash", str(self.script), "--root", str(root)],
            capture_output=True, text=True, timeout=60,
        )

    def test_origin_attribution_is_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "NOTES.md").write_text("Generated with Claude Code\n", encoding="utf-8")
            proc = self.gate(Path(tmp))
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("NOTES.md", proc.stdout + proc.stderr)

    def test_clean_tree_passes(self) -> None:
        # "generated with mode 0600" describes file permissions; the marker
        # match must not read it as a tool origin.
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "permissions.md").write_text(
                "The key file is generated with mode 0600.\n", encoding="utf-8")
            proc = self.gate(Path(tmp))
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)

    def test_register_key_outside_supported_clients_is_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            matrix = Path(tmp, ".github", "test-matrix")
            matrix.mkdir(parents=True)
            (matrix / "cli_matrix.json").write_text(
                json.dumps({"clients": ["codex"]}), encoding="utf-8")
            (matrix / "cli_plain.py").write_text(
                'STREAMING = {"codex": True}\n'
                'FALLBACK_STREAMING = {"codex": False}\n'
                'READY_MARKERS = {"codex": "codex", "crush": "crush"}\n',
                encoding="utf-8")
            proc = self.gate(Path(tmp))
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("crush", proc.stdout + proc.stderr)

    def test_program_profile_outside_supported_clients_is_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            matrix = Path(tmp, ".github", "test-matrix")
            matrix.mkdir(parents=True)
            (matrix / "cli_matrix.json").write_text(
                json.dumps({"clients": ["codex"]}), encoding="utf-8")
            profiles = Path(tmp, "docs", "programs")
            profiles.mkdir(parents=True)
            (profiles / "codex.md").write_text("# Codex\n", encoding="utf-8")
            (profiles / "crush.md").write_text("# Crush\n", encoding="utf-8")
            proc = self.gate(Path(tmp))
        output = proc.stdout + proc.stderr
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("crush.md", output)
        self.assertNotIn("codex.md", output)

    def test_agent_worktrees_are_skipped(self) -> None:
        # Agent worktrees are transient copies: their stale file states must
        # neither fail the gate nor appear as findings.
        with tempfile.TemporaryDirectory() as tmp:
            tree = Path(tmp, ".claude", "worktrees", "agent-x")
            tree.mkdir(parents=True)
            (tree / "NOTES.md").write_text("Generated with Claude Code\n", encoding="utf-8")
            Path(tmp, "clean.md").write_text("No attribution here.\n", encoding="utf-8")
            proc = self.gate(Path(tmp))
        output = proc.stdout + proc.stderr
        self.assertEqual(proc.returncode, 0, output)
        self.assertNotIn("NOTES.md", output)


class ProfileGateTests(unittest.TestCase):
    """The profile gate rejects a page that drops a template section or makes
    a statement without a source, and accepts a page that carries both."""

    script = Path(__file__).resolve().parents[2] / "scripts" / "check-profiles.sh"

    def profile_tree(self, tmp: Path, profile: str) -> Path:
        template = tmp / "docs" / "_templates" / "program-profile.md"
        template.parent.mkdir(parents=True)
        template.write_text(
            "# Program profile template\n\n"
            "## 1. Verified version\n\n## 2. Sources\n", encoding="utf-8")
        directory = tmp / "docs" / "programs"
        directory.mkdir(parents=True)
        (directory / "sample.md").write_text(profile, encoding="utf-8")
        return tmp

    def gate(self, root: Path) -> subprocess.CompletedProcess:
        return subprocess.run(
            ["bash", str(self.script), "--root", str(root)],
            capture_output=True, text=True, timeout=60,
        )

    def test_statement_without_source_is_rejected(self) -> None:
        profile = (
            "# Sample\n\n## 1. Verified version\n\n"
            "The widget reports version 1.0.\n\n"
            "## 2. Sources\n\n"
            "| Tag | Address | Version | Checked |\n|---|---|---|---|\n"
            "| S1 | https://example.test/spec | 1.0 | 2026-12-15 |\n")
        with tempfile.TemporaryDirectory() as tmp:
            proc = self.gate(self.profile_tree(Path(tmp), profile))
        output = proc.stdout + proc.stderr
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("sample.md", output)
        self.assertIn("1. Verified version", output)

    def test_missing_section_is_rejected(self) -> None:
        profile = (
            "# Sample\n\n## 1. Verified version\n\n"
            "The widget reports version 1.0 [S1].\n")
        with tempfile.TemporaryDirectory() as tmp:
            proc = self.gate(self.profile_tree(Path(tmp), profile))
        output = proc.stdout + proc.stderr
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("2. Sources", output)

    def test_complete_profile_passes(self) -> None:
        profile = (
            "# Sample\n\n## 1. Verified version\n\n"
            "The widget reports version 1.0 [S1].\n\n"
            "## 2. Sources\n\n"
            "| Tag | Address | Version | Checked |\n|---|---|---|---|\n"
            "| S1 | https://example.test/spec | 1.0 | 2026-12-15 |\n")
        with tempfile.TemporaryDirectory() as tmp:
            proc = self.gate(self.profile_tree(Path(tmp), profile))
        self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)


if __name__ == "__main__":
    unittest.main()
