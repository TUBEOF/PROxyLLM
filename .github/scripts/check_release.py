#!/usr/bin/env python3
"""Guards the release workflow runs before it publishes anything.

`registry` decides from the HTTP status of the GHCR manifest request the
workflow makes for the release tag: 404 means the label is free. 200 means
the image is already published and the release stops instead of overwriting
it. Any other status stops as well — an unreachable or unauthorized registry
is never treated as free.

`compose` reads the default image tag out of docker/compose.yaml. The
workflow tags the image the compose default already names, so a default that
does not carry the release tag stops the run; the operator bumps the pin
before setting the tag.

Usage:
    python3 -I check_release.py registry --tag v0.1.0 --status 404
    python3 -I check_release.py compose --tag v0.1.0 --file docker/compose.yaml
"""

from __future__ import annotations

import argparse
import re
import sys
from pathlib import Path

IMAGE = "ghcr.io/tubeof/proxyllm"
IMAGE_LINE = re.compile(r"^\s*image:\s*(.+)$", re.MULTILINE)
DEFAULT_TAG = re.compile(r"ghcr\.io/tubeof/proxyllm:\$\{PROXYLLM_TAG:-([^}]*)\}")


def registry_problem(tag: str, status: str) -> str | None:
    """The reason the release must stop, or None when the label is free."""
    if status == "404":
        return None
    if status == "200":
        return f"{IMAGE}:{tag} is already published; a published version is never overwritten"
    return f"cannot tell whether {IMAGE}:{tag} exists (HTTP {status})"


def compose_default(text: str) -> str | None:
    """The version tag the compose default image names, or None."""
    for line in IMAGE_LINE.finditer(text):
        match = DEFAULT_TAG.search(line.group(1))
        if match:
            return match.group(1)
    return None


def compose_problem(tag: str, text: str) -> str | None:
    pinned = compose_default(text)
    if pinned is None:
        return f"docker/compose.yaml has no default {IMAGE}:${{PROXYLLM_TAG:-...}} image"
    if pinned != tag:
        return f"docker/compose.yaml defaults to {pinned}, not the release tag {tag}"
    return None


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="release tag guards")
    commands = parser.add_subparsers(dest="command", required=True)

    registry = commands.add_parser("registry", help="stop when the image label exists")
    registry.add_argument("--tag", required=True)
    registry.add_argument("--status", required=True,
                          help="HTTP status of the registry manifest request")

    compose = commands.add_parser("compose", help="stop when compose names another version")
    compose.add_argument("--tag", required=True)
    compose.add_argument("--file", required=True)

    args = parser.parse_args(argv)
    if args.command == "registry":
        problem = registry_problem(args.tag, args.status)
    else:
        problem = compose_problem(args.tag, Path(args.file).read_text(encoding="utf-8"))

    if problem:
        print(problem, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
