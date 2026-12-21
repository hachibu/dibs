#!/usr/bin/env python3
"""Plans a release from the PRs merged since the last tag.

Reads the PRs as JSON lines on stdin (number, title, body, labels), oldest first.
Prints the bump (patch, minor or major: the largest any PR's release:minor or
release:major label asks for) and writes the release notes to the file named
by the first argument. With one PR the notes are its description; with several,
their sections are merged ("## Fixed" from each PR under one "## Fixed"), each
bullet tagged with its PR number. The Claude Code footer is dropped.
Usage: release-plan.py <notes file> < prs.jsonl
"""

import json
import sys

RANKS = {"patch": 0, "minor": 1, "major": 2}


def bump_for(pr):
    labels = {label["name"] for label in pr.get("labels", [])}
    if "release:major" in labels:
        return "major"
    if "release:minor" in labels:
        return "minor"
    return "patch"


def lines_of(pr):
    body = (pr.get("body") or "").replace("\r\n", "\n")
    return [line for line in body.split("\n") if "Generated with [Claude Code]" not in line]


def merged_notes(prs):
    sections = {}  # heading -> lines, in order of first appearance
    for pr in prs:
        heading = "## Changed"
        for line in lines_of(pr):
            if line.startswith("## "):
                heading = line.strip()
                continue
            if line.startswith("- "):
                line = f"{line} (#{pr['number']})"
            if line.strip() or sections.get(heading):
                sections.setdefault(heading, []).append(line)
    out = []
    for heading, body in sections.items():
        while body and not body[-1].strip():
            body.pop()
        if body:
            out += [heading] + body + [""]
    return "\n".join(out).strip() + "\n"


def main():
    prs = [json.loads(line) for line in sys.stdin if line.strip()]
    bump = max((bump_for(pr) for pr in prs), key=RANKS.get, default="patch")
    if len(prs) == 1:
        notes = "\n".join(lines_of(prs[0])).strip() + "\n"
    else:
        notes = merged_notes(prs) if prs else ""
    with open(sys.argv[1], "w", encoding="utf-8") as f:
        f.write(notes if notes.strip() else "")
    print(bump)


if __name__ == "__main__":
    main()
