#!/usr/bin/env python3
"""Fail unless a PR title is a Conventional Commit subject.

PRs squash-merge, so the title becomes the commit subject that release-please
reads to choose the next version and write CHANGELOG.md. See RELEASING.md.

Usage: check-pr-title.py "<title>"
"""
import re
import sys

# Keep in step with release-please-config.json `changelog-sections` and the
# table in RELEASING.md.
TYPES = (
    "feat", "fix", "perf", "deps", "revert",
    "docs", "refactor", "test", "build", "ci", "chore", "style",
)
MAX_LENGTH = 72
PATTERN = re.compile(
    r"^(?P<type>[a-z]+)"
    r"(?:\((?P<scope>[a-z0-9][a-z0-9._/-]*)\))?"
    r"(?P<breaking>!)?"
    r": (?P<description>\S.*)$"
)


def problems(title):
    """Return a list of reasons `title` is not acceptable (empty if it is)."""
    match = PATTERN.match(title)
    if not match:
        return [
            "title must look like '<type>[(scope)][!]: <description>', "
            "e.g. 'fix(helm): pin appVersion to the release tag'"
        ]
    found = []
    if match["type"] not in TYPES:
        found.append(f"unknown type '{match['type']}'; use one of: {', '.join(TYPES)}")
    if match["description"].rstrip() != match["description"]:
        found.append("description has trailing whitespace")
    if match["description"].endswith("."):
        found.append("description must not end with a period")
    if len(title) > MAX_LENGTH:
        found.append(f"title is {len(title)} characters; keep it to {MAX_LENGTH} or fewer")
    return found


def main(argv):
    if len(argv) != 2:
        print(__doc__.strip(), file=sys.stderr)
        return 2
    title = argv[1]
    found = problems(title)
    if found:
        print(f"PR title {title!r} is not a Conventional Commit:", file=sys.stderr)
        for problem in found:
            print(f"  - {problem}", file=sys.stderr)
        print("See RELEASING.md, 'Commit and PR titles'.", file=sys.stderr)
        return 1
    print(f"PR title ok: {title}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
