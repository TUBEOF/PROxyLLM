#!/usr/bin/env bash
# Wording gate: the tree must not carry tool-origin attributions ("Generated
# with Claude Code", "AI-generated", ...), and the matrix harness must not
# name programs outside the supported client list. The unsupported names are
# derived, never listed: a register key in cli_plain.py that is missing from
# cli_matrix.json's clients is a finding, as is a program profile under
# docs/programs whose name is not a supported client.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

exec python3 -I - "$repo_root" "$@" <<'PY'
import argparse
import ast
import json
import os
import re
import sys
from pathlib import Path

# The gate's own source and its negative self-test are the only files allowed
# to spell the markers out; everywhere else an occurrence is a finding.
SELF_EXEMPT = {"scripts/check-wording.sh", ".github/test-matrix/test_gates.py"}
# Tool-origin attributions. Each phrase is matched whole, so ordinary prose
# such as "the file is generated with mode 0600" stays clean.
MARKERS = [
    re.compile(r"Generated with Claude Code", re.IGNORECASE),
    re.compile(r"Generated with \[[^\]]*Claude", re.IGNORECASE),
    re.compile(r"Co-Authored-By: Claude", re.IGNORECASE),
    re.compile(r"\bAI agent\b", re.IGNORECASE),
    re.compile(r"\bAI-generated\b", re.IGNORECASE),
]
REGISTERS = {"STREAMING", "FALLBACK_STREAMING", "READY_MARKERS"}
# Program profiles only; docs/providers documents provider types, not clients.
DOC_DIRS = ("docs/programs",)
SKIP_NAMES = {"readme", "index"}


def excluded(rel: Path) -> bool:
    parts = rel.parts
    if any(part in (".git", "node_modules") for part in parts):
        return True
    # Agent worktrees are transient copies of the tree, never project files.
    if any(parts[i:i + 2] == (".claude", "worktrees") for i in range(len(parts) - 1)):
        return True
    return len(parts) >= 2 and parts[0] == "webui" and parts[1] == "dist"


def is_binary(path: Path) -> bool:
    try:
        with path.open("rb") as fh:
            return b"\0" in fh.read(4096)
    except OSError:
        return True


def register_keys(path: Path) -> list[tuple[str, int]]:
    """String keys of the program registers, with their defining line."""
    tree = ast.parse(path.read_text(encoding="utf-8", errors="replace"))
    keys: list[tuple[str, int]] = []
    for node in tree.body:
        if not isinstance(node, ast.Assign) or not isinstance(node.value, ast.Dict):
            continue
        if not any(isinstance(t, ast.Name) and t.id in REGISTERS for t in node.targets):
            continue
        keys.extend(
            (key.value, key.lineno) for key in node.value.keys
            if isinstance(key, ast.Constant) and isinstance(key.value, str)
        )
    return keys


def main() -> int:
    parser = argparse.ArgumentParser(
        description="reject tool-origin attributions and unsupported program names")
    parser.add_argument("--root", default=sys.argv[1])
    args = parser.parse_args(sys.argv[2:])
    root = Path(args.root).resolve()
    findings: list[str] = []

    for dirpath, dirnames, filenames in os.walk(root):
        base = Path(dirpath)
        rel_base = base.relative_to(root)
        dirnames[:] = sorted(d for d in dirnames if not excluded(rel_base / d))
        for name in sorted(filenames):
            path = base / name
            rel = rel_base / name
            if rel.as_posix() in SELF_EXEMPT or excluded(rel):
                continue
            if is_binary(path):
                continue
            text = path.read_text(encoding="utf-8", errors="replace")
            for lineno, line in enumerate(text.splitlines(), 1):
                for marker in MARKERS:
                    if marker.search(line):
                        findings.append(f"{rel.as_posix()}:{lineno}: /{marker.pattern}/")

    matrix = root / ".github" / "test-matrix" / "cli_matrix.json"
    plain = root / ".github" / "test-matrix" / "cli_plain.py"
    if matrix.is_file():
        clients = set(json.loads(matrix.read_text(encoding="utf-8")).get("clients") or ())
        if plain.is_file():
            for name, lineno in register_keys(plain):
                if name not in clients:
                    findings.append(
                        f"{plain.relative_to(root).as_posix()}:{lineno}: unsupported program {name!r}")
        for doc_dir in DOC_DIRS:
            directory = root / doc_dir
            if not directory.is_dir():
                continue
            for entry in sorted(directory.iterdir()):
                if not entry.is_file() or entry.name.startswith((".", "_")):
                    continue
                if entry.stem.lower() in SKIP_NAMES or entry.stem in clients:
                    continue
                findings.append(
                    f"{entry.relative_to(root).as_posix()}:1: unsupported program {entry.stem!r}")

    if findings:
        print("wording gate: disallowed statements:")
        for finding in findings:
            print(f"  - {finding}")
        return 1
    print("wording check: clean")
    return 0


sys.exit(main())
PY
