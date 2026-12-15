#!/usr/bin/env python3
"""Tests for the release guards, with invented registry answers and no network."""

from __future__ import annotations

import contextlib
import io
import sys
import unittest
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))

import check_release

REPO = Path(__file__).resolve().parents[2]


def exit_code(args: list[str]) -> tuple[int, str]:
    stderr = io.StringIO()
    with contextlib.redirect_stderr(stderr), contextlib.redirect_stdout(io.StringIO()):
        code = check_release.main(args)
    return code, stderr.getvalue()


class RegistryGuardTests(unittest.TestCase):
    def test_existing_label_stops_the_release(self) -> None:
        problem = check_release.registry_problem("v0.1.0", "200")
        self.assertIsNotNone(problem)
        self.assertIn("v0.1.0", problem)

    def test_free_label_continues(self) -> None:
        self.assertIsNone(check_release.registry_problem("v0.1.0", "404"))

    def test_unverifiable_registry_stops_the_release(self) -> None:
        # A failed request or an auth error must never read as "free".
        for status in ("000", "401", "403", "500", "503"):
            self.assertIsNotNone(
                check_release.registry_problem("v0.1.0", status),
                f"HTTP {status} must stop the release",
            )

    def test_exit_status(self) -> None:
        code, stderr = exit_code(["registry", "--tag", "v0.1.0", "--status", "200"])
        self.assertEqual(code, 1)
        self.assertIn("v0.1.0", stderr)

        code, _ = exit_code(["registry", "--tag", "v0.1.0", "--status", "404"])
        self.assertEqual(code, 0)


class ComposePinTests(unittest.TestCase):
    TEXT = "    image: ${IMAGE:-ghcr.io/tubeof/proxyllm:${PROXYLLM_TAG:-v0.1.0}}\n"

    def test_matching_default_continues(self) -> None:
        self.assertIsNone(check_release.compose_problem("v0.1.0", self.TEXT))

    def test_stale_default_stops_the_release(self) -> None:
        problem = check_release.compose_problem("v0.2.0", self.TEXT)
        self.assertIsNotNone(problem)
        self.assertIn("v0.1.0", problem)
        self.assertIn("v0.2.0", problem)

    def test_missing_default_stops_the_release(self) -> None:
        text = "services:\n  proxyllm:\n    image: ghcr.io/tubeof/proxyllm:latest\n"
        self.assertIsNotNone(check_release.compose_problem("v0.1.0", text))

    def test_repository_compose_file_is_parsed(self) -> None:
        text = (REPO / "docker/compose.yaml").read_text(encoding="utf-8")
        pinned = check_release.compose_default(text)
        self.assertIsNotNone(pinned)
        self.assertRegex(pinned, r"\Av\d+\.\d+\.\d+\Z")
        self.assertIsNone(check_release.compose_problem(pinned, text))


if __name__ == "__main__":
    unittest.main()
