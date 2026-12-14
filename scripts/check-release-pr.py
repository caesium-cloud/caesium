#!/usr/bin/env python3
"""Check that release-please's release PR is ready to merge and tag.

Run from the repository root on the release PR's head. Fails when:
  - helm/caesium/Chart.yaml `version` is not the manifest version, or
    `appVersion` is not "v" + the manifest version (the tag's `publish` job
    rejects a tag whose chart disagrees, which is how v1.0.0 first broke);
  - CHANGELOG.md has no section for the manifest version;
  - docs/upgrade-notes.md still has `## Unreleased` headings (rename them to
    the release version in a `docs:` PR before merging the release PR).

See RELEASING.md.
"""
import json
import pathlib
import re
import sys


def chart_field(text, field):
    match = re.search(rf'^{field}:\s*"?([^"\s#]+)"?', text, re.MULTILINE)
    return match.group(1) if match else None


def problems(root):
    root = pathlib.Path(root)
    found = []
    version = json.loads((root / ".release-please-manifest.json").read_text())["."]
    chart = (root / "helm/caesium/Chart.yaml").read_text()
    if chart_field(chart, "version") != version:
        found.append(f"helm/caesium/Chart.yaml version is {chart_field(chart, 'version')!r}, want {version!r}")
    if chart_field(chart, "appVersion") != f"v{version}":
        found.append(f"helm/caesium/Chart.yaml appVersion is {chart_field(chart, 'appVersion')!r}, want 'v{version}'")
    changelog = (root / "CHANGELOG.md").read_text()
    if not re.search(rf"^## \[?{re.escape(version)}\]?", changelog, re.MULTILINE):
        found.append(f"CHANGELOG.md has no '## [{version}]' section")
    notes = (root / "docs/upgrade-notes.md").read_text()
    unreleased = re.findall(r"^## Unreleased\b.*$", notes, re.MULTILINE)
    for heading in unreleased:
        found.append(f"docs/upgrade-notes.md: rename {heading!r} to '## v{version}: ...'")
    return version, found


def main(argv):
    root = argv[1] if len(argv) > 1 else "."
    version, found = problems(root)
    if found:
        print(f"release PR for v{version} is not ready to tag:", file=sys.stderr)
        for problem in found:
            print(f"  - {problem}", file=sys.stderr)
        return 1
    print(f"release PR for v{version} is ready to tag")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
