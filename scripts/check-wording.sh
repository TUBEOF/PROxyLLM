#!/usr/bin/env bash
# Wording gate: the matrix harness must not name programs outside the
# supported client list. The unsupported names are derived, never listed: a
# register key in cli_plain.py that is missing from cli_matrix.json's clients
# is a finding, as is a program profile under docs/programs whose name is not
# a supported client.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

exec python3 -I - "$repo_root" "$@" <<'PY'
import argparse
import ast
import json
import sys
from pathlib import Path

REGISTERS = {"STREAMING", "FALLBACK_STREAMING", "READY_MARKERS"}
# Program profiles only; docs/providers documents provider types, not clients.
DOC_DIRS = ("docs/programs",)
SKIP_NAMES = {"readme", "index"}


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
        description="reject unsupported program names")
    parser.add_argument("--root", default=sys.argv[1])
    args = parser.parse_args(sys.argv[2:])
    root = Path(args.root).resolve()
    findings: list[str] = []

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
