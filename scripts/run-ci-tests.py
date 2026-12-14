#!/usr/bin/env python3
"""Parallel, fail-closed unittest discovery runner for CI validator suites.

Discovers every test file under --start-directory matching --pattern (default
test_*.py) and executes each module in its own isolated Python subprocess across
a bounded worker pool. Any missing tests, discovery error, zero-test module, or
failing test exits non-zero.
"""

from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor, as_completed
import fnmatch
import os
from pathlib import Path
import re
import subprocess
import sys
import time

RAN_RE = re.compile(r"^Ran (\d+) tests? in ", re.MULTILINE)


def discover_test_files(start_dir: Path, pattern: str) -> list[Path]:
    if not start_dir.is_dir():
        raise SystemExit(f"test start directory does not exist: {start_dir}")
    discovered: list[Path] = []
    for root, dirs, files in os.walk(start_dir):
        # Skip hidden directories and __pycache__.
        dirs[:] = sorted(d for d in dirs if not d.startswith(".") and d != "__pycache__")
        root_path = Path(root)
        for name in sorted(files):
            if fnmatch.fnmatch(name, pattern):
                discovered.append(root_path / name)
    # Schedule largest test modules first to minimize tail latency across workers.
    discovered.sort(key=lambda path: (-path.stat().st_size, str(path)))
    return discovered


def run_module(test_file: Path, verbose: bool) -> tuple[Path, int, str, str, int, float]:
    cmd = [
        sys.executable,
        "-m",
        "unittest",
        "discover",
        "-s",
        str(test_file.parent),
        "-p",
        test_file.name,
    ]
    if verbose:
        cmd.append("-v")
    started = time.monotonic()
    result = subprocess.run(cmd, capture_output=True, text=True)
    elapsed = time.monotonic() - started
    ran = 0
    for match in RAN_RE.finditer(result.stderr):
        ran += int(match.group(1))
    return test_file, result.returncode, result.stdout, result.stderr, ran, elapsed


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("-s", "--start-directory", default="scripts", help="Directory to discover tests in")
    parser.add_argument("-p", "--pattern", default="test_*.py", help="Filename glob pattern to match")
    parser.add_argument("-v", "--verbose", action="store_true", help="Verbose unittest output")
    parser.add_argument("-j", "--jobs", type=int, default=0, help="Parallel worker count (0 = cpu_count)")
    args = parser.parse_args(argv)

    start_dir = Path(args.start_directory)
    files = discover_test_files(start_dir, args.pattern)
    if not files:
        print(f"ERROR: no test files matched {args.pattern!r} under {start_dir}", file=sys.stderr)
        return 1

    workers = args.jobs if args.jobs > 0 else max(1, os.cpu_count() or 1)
    workers = min(workers, len(files))

    overall_started = time.monotonic()
    total_tests = 0
    failures: list[tuple[Path, str]] = []

    with ThreadPoolExecutor(max_workers=workers) as pool:
        futures = {pool.submit(run_module, path, args.verbose): path for path in files}
        for future in as_completed(futures):
            path, rc, stdout, stderr, ran, elapsed = future.result()
            if stdout:
                sys.stdout.write(stdout)
                sys.stdout.flush()
            if stderr:
                sys.stderr.write(stderr)
                sys.stderr.flush()
            total_tests += ran
            if rc != 0:
                failures.append((path, f"exit code {rc} ({elapsed:.1f}s)"))
            elif ran == 0:
                failures.append((path, f"ran 0 tests ({elapsed:.1f}s)"))

    total_elapsed = time.monotonic() - overall_started
    unit = "test" if total_tests == 1 else "tests"
    print(f"----------------------------------------------------------------------", file=sys.stderr)
    print(f"Ran {total_tests} {unit} in {total_elapsed:.3f}s ({len(files)} modules, {workers} workers)", file=sys.stderr)
    if failures:
        print("\nFAILED modules:", file=sys.stderr)
        for path, reason in sorted(failures):
            print(f"  {path}: {reason}", file=sys.stderr)
        return 1
    print("\nOK", file=sys.stderr)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
