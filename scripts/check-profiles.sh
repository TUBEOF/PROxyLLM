#!/usr/bin/env bash
# Profile completeness gate: every page under docs/programs and docs/providers
# carries the level-2 sections of its template, in template order, and every
# paragraph or list item outside the sources section names a source from the
# page's sources table or is marked unverified. Every source row states an
# address, a revision and the date it was read. The templates are exempt.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

exec python3 -I - "$repo_root" "$@" <<'PY'
import argparse
import datetime
import re
import sys
from pathlib import Path

# Each profile directory is checked against the template that governs it.
PROFILE_DIRS = (
    ("docs/programs", "docs/_templates/program-profile.md"),
    ("docs/providers", "docs/_templates/provider-profile.md"),
)
HEADING = re.compile(r"^(#{1,6})\s+(.*?)\s*#*\s*$")
TAG = r"[A-Z]{1,5}\d{1,3}"
CITE = re.compile(rf"\[{TAG}(?:\s*[,–—-]\s*{TAG})*\]")
CITE_ONLY = re.compile(rf"^(?:\s*{CITE.pattern}\s*[.,;:]?\s*)+$")
UNVERIFIED = re.compile(
    r"\*\*[^*\n]*(?:unverified|not verified|not stated)[^*\n]*\*\*", re.IGNORECASE)
ITEM = re.compile(r"^\s*(?:[-*+]|\d+\.)\s+")
FENCE = re.compile(r"^\s*```")


def level2_headings(text: str) -> list[str]:
    headings = []
    for line in text.splitlines():
        match = HEADING.match(line)
        if match and len(match.group(1)) == 2:
            headings.append(match.group(2).strip())
    return headings


def split_sections(lines):
    """Split lines into (level, heading, body) runs; the preamble has no heading."""
    sections = []
    current = (None, None, [])
    for lineno, line in lines:
        match = HEADING.match(line)
        if match:
            sections.append(current)
            current = (len(match.group(1)), match.group(2).strip(), [])
        else:
            current[2].append((lineno, line))
    sections.append(current)
    return sections


def starts_block(line: str) -> bool:
    return bool(FENCE.match(line) or line.lstrip().startswith("|") or ITEM.match(line))


def blocks(body):
    """Paragraphs, list items, tables and fenced code as separate blocks."""
    result = []
    i = 0
    while i < len(body):
        lineno, line = body[i]
        if not line.strip():
            i += 1
            continue
        if FENCE.match(line):
            chunk = [line]
            i += 1
            while i < len(body) and not FENCE.match(body[i][1]):
                chunk.append(body[i][1])
                i += 1
            if i < len(body):
                chunk.append(body[i][1])
                i += 1
            result.append(("fence", "\n".join(chunk), lineno))
            continue
        if line.lstrip().startswith("|"):
            chunk = []
            while i < len(body) and body[i][1].lstrip().startswith("|"):
                chunk.append(body[i][1])
                i += 1
            result.append(("table", "\n".join(chunk), lineno))
            continue
        kind = "item" if ITEM.match(line) else "para"
        chunk = [line]
        i += 1
        while i < len(body) and body[i][1].strip() and not starts_block(body[i][1]):
            chunk.append(body[i][1])
            i += 1
        result.append((kind, "\n".join(chunk), lineno))
    return result


def statements(body):
    """Statements are paragraphs and list items. A paragraph and the code
    block it introduces, plus a citation-only paragraph after that block,
    form one statement: the source for a quoted wire shape follows it."""
    result = []
    parsed = blocks(body)
    i = 0
    while i < len(parsed):
        kind, text, lineno = parsed[i]
        if kind not in ("para", "item"):
            i += 1
            continue
        parts = [text]
        i += 1
        if kind == "para":
            while i < len(parsed) and parsed[i][0] == "fence":
                parts.append(parsed[i][1])
                i += 1
                if (i < len(parsed) and parsed[i][0] == "para"
                        and CITE_ONLY.match(parsed[i][1])):
                    parts.append(parsed[i][1])
                    i += 1
            if (i < len(parsed) and parsed[i][0] == "para"
                    and CITE_ONLY.match(parsed[i][1])):
                parts.append(parsed[i][1])
                i += 1
        result.append((lineno, "\n".join(parts)))
    return result


def cited_tags(text: str):
    for match in CITE.finditer(text):
        for tag in re.split(r"[,–—-]", match.group(0)[1:-1]):
            tag = tag.strip()
            if tag:
                yield tag


def check_profile(path: Path, template: list[str], sources_heading: str, rel: str) -> list[str]:
    findings = []
    lines = list(enumerate(
        path.read_text(encoding="utf-8", errors="replace").splitlines(), 1))
    sections = split_sections(lines)

    present = [heading for level, heading, _ in sections if level == 2]
    position = 0
    for required in template:
        try:
            position = present.index(required, position) + 1
        except ValueError:
            if required in present:
                findings.append(f'{rel}: section "## {required}" is out of template order')
            else:
                findings.append(f'{rel}: missing section "## {required}"')

    source_sections = [s for s in sections if s[0] == 2 and s[1] == sources_heading]
    defined = set()
    if source_sections:
        for lineno, line in source_sections[0][2]:
            if not line.lstrip().startswith("|"):
                continue
            cells = [cell.strip() for cell in line.strip().strip("|").split("|")]
            if not cells or not re.fullmatch(TAG, cells[0]):
                continue
            tag = cells[0]
            defined.add(tag)
            values = {
                "address": cells[1] if len(cells) > 1 else "",
                "revision": cells[2] if len(cells) > 2 else "",
                "date": cells[3] if len(cells) > 3 else "",
            }
            missing = [name for name, value in values.items() if not value]
            if missing:
                findings.append(f"{rel}: sources row {tag} lacks {' and '.join(missing)}")
                continue
            try:
                if not re.fullmatch(r"\d{4}-\d{2}-\d{2}", values["date"]):
                    raise ValueError
                datetime.date.fromisoformat(values["date"])
            except ValueError:
                findings.append(
                    f"{rel}: sources row {tag} has date {values['date']!r}, "
                    "expected YYYY-MM-DD")

    for level, heading, body in sections:
        if level == 2 and heading == sources_heading:
            continue
        for lineno, line in body:
            for tag in cited_tags(line):
                if tag not in defined:
                    findings.append(
                        f"{rel}:{lineno}: citation [{tag}] has no row in the sources table")

    for level, heading, body in sections:
        if level == 2 and heading == sources_heading:
            continue
        for lineno, statement in statements(body):
            if CITE.search(statement) or UNVERIFIED.search(statement):
                continue
            where = f'section "{"#" * level} {heading}", ' if heading else ""
            excerpt = " ".join(statement.split())[:80]
            findings.append(
                f'{rel}:{lineno}: {where}statement has no source and is not marked '
                f'unverified: "{excerpt}"')
    return findings


def main() -> int:
    parser = argparse.ArgumentParser(
        description="check profile sections and per-statement sources")
    parser.add_argument("--root", default=sys.argv[1])
    args = parser.parse_args(sys.argv[2:])
    root = Path(args.root).resolve()
    findings = []
    checked = 0
    for directory, template in PROFILE_DIRS:
        profile_dir = root / directory
        template_path = root / template
        if not profile_dir.is_dir():
            continue
        if not template_path.is_file():
            findings.append(f"{template}: template is missing")
            continue
        template_headings = level2_headings(
            template_path.read_text(encoding="utf-8", errors="replace"))
        if not template_headings:
            findings.append(f"{template}: template has no level-2 sections")
            continue
        for path in sorted(profile_dir.glob("*.md")):
            if not path.is_file() or path.name.startswith((".", "_")):
                continue
            checked += 1
            findings.extend(check_profile(
                path, template_headings, template_headings[-1],
                path.relative_to(root).as_posix()))
    if findings:
        print("profile check: findings:")
        for finding in findings:
            print("  -", finding)
        return 1
    print(f"profile check: {checked} profiles clean")
    return 0


sys.exit(main())
PY
