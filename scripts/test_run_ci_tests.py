#!/usr/bin/env python3
"""Unit tests for the parallel fail-closed CI validator runner."""

from __future__ import annotations

from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
RUNNER = ROOT / "scripts/run-ci-tests.py"


class RunCITestsRunnerTests(unittest.TestCase):
    def run_runner(self, *args: str) -> subprocess.CompletedProcess[str]:
        return subprocess.run(
            [sys.executable, str(RUNNER), *args],
            capture_output=True,
            text=True,
            timeout=30,
        )

    def test_discovers_and_runs_multiple_modules_in_parallel(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for idx in range(3):
                (root / f"test_mod_{idx}.py").write_text(
                    "import unittest\n"
                    f"class Case{idx}(unittest.TestCase):\n"
                    "    def test_ok(self):\n"
                    "        self.assertTrue(True)\n"
                )
            res = self.run_runner("-s", tmp, "-p", "test_*.py", "-j", "2", "-v")
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            self.assertIn("Ran 3 tests in ", res.stderr)
            self.assertIn("3 modules, 2 workers", res.stderr)
            self.assertIn("\nOK\n", res.stderr)

    def test_fails_closed_on_test_failure_or_empty_module_or_no_matches(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            # Empty directory: no matching files -> exit 1
            res = self.run_runner("-s", tmp, "-p", "test_*.py")
            self.assertEqual(res.returncode, 1, res.stdout + res.stderr)

            # Module with zero tests -> fail closed
            (root / "test_empty.py").write_text("import unittest\n")
            res = self.run_runner("-s", tmp, "-p", "test_*.py")
            self.assertEqual(res.returncode, 1, res.stdout + res.stderr)
            self.assertIn("Ran 0 tests", res.stderr)
            self.assertIn("FAILED modules:", res.stderr)

            # Failing test module alongside a passing module -> exit 1
            (root / "test_empty.py").unlink()
            (root / "test_pass.py").write_text(
                "import unittest\nclass Ok(unittest.TestCase):\n    def test_ok(self): pass\n"
            )
            (root / "test_fail.py").write_text(
                "import unittest\nclass Bad(unittest.TestCase):\n    def test_bad(self): self.fail('boom')\n"
            )
            res = self.run_runner("-s", tmp, "-p", "test_*.py", "-j", "2")
            self.assertEqual(res.returncode, 1, res.stdout + res.stderr)
            self.assertIn("boom", res.stderr)
            self.assertIn("FAILED modules:", res.stderr)


if __name__ == "__main__":
    unittest.main()
