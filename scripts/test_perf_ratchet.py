#!/usr/bin/env python3
"""Unit tests for scripts/check-perf-ratchet.py and scripts/perf-ratchet.json."""

from __future__ import annotations

import copy
import importlib.util
import json
import tempfile
import unittest
from pathlib import Path


REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPT_PATH = REPO_ROOT / "scripts" / "check-perf-ratchet.py"
RATCHET_PATH = REPO_ROOT / "scripts" / "perf-ratchet.json"

spec = importlib.util.spec_from_file_location("check_perf_ratchet", SCRIPT_PATH)
assert spec is not None and spec.loader is not None
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)


def make_ratchet(ceilings: dict, changes: list | None = None) -> dict:
    doc = {
        "schema_version": 1,
        "benchmarks": {
            "packages": ["./pkg/example"],
            "pattern": "^Benchmark",
            "benchtime": "100ms",
        },
        "metric_policy": {
            "allocs/op": {"slack_pct": 0, "tighten_pct": 2, "integer": True},
            "B/op": {"slack_pct": 1, "tighten_pct": 2, "integer": True},
            "sql_stmts/op": {"slack_pct": 0, "tighten_min_drop": 1, "integer": False},
            "sql_writes/op": {"slack_pct": 0, "tighten_min_drop": 1, "integer": False},
        },
        "ceilings": ceilings,
    }
    doc["changes"] = changes if changes is not None else [
        {
            "date": "2026-12-15",
            "rationale": "initial baseline",
            "values_sha256": mod.values_sha256(doc),
        }
    ]
    return doc


SAMPLE_BENCH = """\
goos: linux
goarch: arm64
BenchmarkFoo-8    \t 1000\t 500.0 ns/op\t 4.000 sql_stmts/op\t 1.000 sql_writes/op\t 1000 B/op\t 10 allocs/op
BenchmarkFoo-8    \t 1000\t 520.0 ns/op\t 4.000 sql_stmts/op\t 1.000 sql_writes/op\t 1005 B/op\t 10 allocs/op
BenchmarkFoo-8    \t 1000\t 490.0 ns/op\t 4.000 sql_stmts/op\t 1.000 sql_writes/op\t 1010 B/op\t 10 allocs/op
BenchmarkZero-12  \t 5000\t  10.0 ns/op\t 0 B/op\t 0 allocs/op
PASS
"""


class PerfRatchetTests(unittest.TestCase):
    def test_repo_ratchet_file_valid(self) -> None:
        if not RATCHET_PATH.is_file():
            self.fail(f"missing {RATCHET_PATH}")
        doc = mod.load_ratchet(RATCHET_PATH)
        self.assertGreater(len(doc["ceilings"]), 0)

    def test_pass_within_slack_and_median_aggregation(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ratchet = t / "ratchet.json"
            bench = t / "bench.txt"
            report = t / "report.json"
            md = t / "summary.md"
            ratchet.write_text(
                json.dumps(
                    make_ratchet(
                        {
                            "BenchmarkFoo.allocs/op": 10,
                            "BenchmarkFoo.B/op": 1000,
                            "BenchmarkFoo.sql_stmts/op": 4,
                            "BenchmarkFoo.sql_writes/op": 1,
                            "BenchmarkZero.allocs/op": 0,
                        }
                    )
                )
            )
            bench.write_text(SAMPLE_BENCH)
            rc = mod.main(
                [
                    "--ratchet",
                    str(ratchet),
                    "--input",
                    str(bench),
                    "--json-output",
                    str(report),
                    "--markdown-output",
                    str(md),
                ]
            )
            self.assertEqual(rc, 0)
            data = json.loads(report.read_text())
            self.assertTrue(data["ok"])
            self.assertIn("Performance Ratchet", md.read_text())

    def test_fail_on_regression(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ratchet = t / "ratchet.json"
            bench = t / "bench.txt"
            ratchet.write_text(
                json.dumps(
                    make_ratchet(
                        {
                            "BenchmarkFoo.allocs/op": 9,
                            "BenchmarkFoo.sql_stmts/op": 4,
                        }
                    )
                )
            )
            bench.write_text(SAMPLE_BENCH)
            self.assertEqual(mod.main(["--ratchet", str(ratchet), "--input", str(bench)]), 1)

    def test_fail_on_zero_ceiling_regression(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ratchet = t / "ratchet.json"
            bench = t / "bench.txt"
            ratchet.write_text(json.dumps(make_ratchet({"BenchmarkZero.allocs/op": 0})))
            bench.write_text("BenchmarkZero-8\t1000\t12 ns/op\t8 B/op\t1 allocs/op\n")
            self.assertEqual(mod.main(["--ratchet", str(ratchet), "--input", str(bench)]), 1)

    def test_fail_closed_on_missing_series(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ratchet = t / "ratchet.json"
            bench = t / "bench.txt"
            ratchet.write_text(
                json.dumps(
                    make_ratchet(
                        {
                            "BenchmarkFoo.allocs/op": 10,
                            "BenchmarkMissing.allocs/op": 1,
                        }
                    )
                )
            )
            bench.write_text(SAMPLE_BENCH)
            self.assertEqual(mod.main(["--ratchet", str(ratchet), "--input", str(bench)]), 2)

    def test_require_tighten_and_tighten_update(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            ratchet = t / "ratchet.json"
            bench = t / "bench.txt"
            ratchet.write_text(
                json.dumps(
                    make_ratchet(
                        {
                            "BenchmarkFoo.allocs/op": 20,
                            "BenchmarkFoo.B/op": 1010,
                            "BenchmarkFoo.sql_stmts/op": 5,
                            "BenchmarkFoo.sql_writes/op": 1,
                        }
                    )
                )
            )
            bench.write_text(SAMPLE_BENCH)
            # Without --require-tighten: passes.
            self.assertEqual(mod.main(["--ratchet", str(ratchet), "--input", str(bench)]), 0)
            # With --require-tighten: fails because allocs and sql_stmts improved.
            self.assertEqual(
                mod.main(["--ratchet", str(ratchet), "--input", str(bench), "--require-tighten"]),
                1,
            )
            # Tighten without --reason fails closed.
            self.assertEqual(
                mod.main(["--ratchet", str(ratchet), "--input", str(bench), "--tighten"]),
                2,
            )
            # Tighten with --reason updates only improved keys and appends a change.
            rc = mod.main(
                [
                    "--ratchet",
                    str(ratchet),
                    "--input",
                    str(bench),
                    "--tighten",
                    "--reason",
                    "batch query",
                ]
            )
            self.assertEqual(rc, 0)
            updated = mod.load_ratchet(ratchet)
            self.assertEqual(updated["ceilings"]["BenchmarkFoo.allocs/op"], 10)
            self.assertEqual(updated["ceilings"]["BenchmarkFoo.B/op"], 1010)  # <2% drop
            self.assertEqual(updated["ceilings"]["BenchmarkFoo.sql_stmts/op"], 4)
            self.assertEqual(updated["ceilings"]["BenchmarkFoo.sql_writes/op"], 1)
            self.assertEqual(len(updated["changes"]), 2)
            self.assertEqual(updated["changes"][-1]["rationale"], "batch query")

    def test_digest_mismatch_rejected(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            ratchet = Path(tmp) / "ratchet.json"
            doc = make_ratchet({"BenchmarkFoo.allocs/op": 10})
            doc["ceilings"]["BenchmarkFoo.allocs/op"] = 12  # tampered without updating sha
            ratchet.write_text(json.dumps(doc))
            self.assertEqual(mod.main(["--ratchet", str(ratchet), "--validate-only"]), 1)

    def test_policy_edits_require_new_history_and_reason(self) -> None:
        base = make_ratchet({"BenchmarkFoo.allocs/op": 10})
        for field, value in (("slack_pct", 100), ("tighten_pct", 80), ("integer", False)):
            with self.subTest(field=field):
                curr = copy.deepcopy(base)
                curr["metric_policy"]["allocs/op"][field] = value
                with self.assertRaisesRegex(mod.RatchetError, "digest mismatch"):
                    mod.validate_ratchet(curr)
                entry = {"values_sha256": mod.values_sha256(curr), "rationale": "approved policy change"}
                curr["changes"] = [entry]
                mod.validate_ratchet(curr)
                with self.assertRaisesRegex(mod.RatchetError, "rewritten"):
                    mod.check_base_ratchet(base, curr)
                curr["changes"] = [*base["changes"], entry]
                mod.validate_ratchet(curr)
                mod.check_base_ratchet(base, curr)
                entry["rationale"] = "  "
                with self.assertRaisesRegex(mod.RatchetError, "rationale"):
                    mod.validate_ratchet(curr)

    def test_invalid_slack_fails_closed(self) -> None:
        for value in ("NaN", float("inf"), True, -1):
            doc = make_ratchet({"BenchmarkFoo.allocs/op": 10})
            doc["metric_policy"]["allocs/op"]["slack_pct"] = value
            with self.assertRaisesRegex(mod.RatchetError, "invalid metric_policy"):
                mod.validate_ratchet(doc)

    def test_base_ratchet_blocks_unrecorded_relaxation(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            t = Path(tmp)
            base = t / "base.json"
            curr = t / "curr.json"
            base.write_text(json.dumps(make_ratchet({"BenchmarkFoo.allocs/op": 10})))
            # Rewrote the existing change entry instead of appending a new one.
            curr.write_text(json.dumps(make_ratchet({"BenchmarkFoo.allocs/op": 12})))
            self.assertEqual(
                mod.main(["--ratchet", str(curr), "--base-ratchet", str(base), "--validate-only"]),
                1,
            )
            # Appending a new change entry with valid sha and rationale is accepted.
            base_doc = json.loads(base.read_text())
            new_ceilings = {"BenchmarkFoo.allocs/op": 12}
            base_doc["ceilings"] = new_ceilings
            base_doc["changes"].append(
                {
                    "date": "2026-12-16",
                    "rationale": "added tracing field",
                    "values_sha256": mod.values_sha256(base_doc),
                }
            )
            curr.write_text(json.dumps(base_doc))
            self.assertEqual(
                mod.main(["--ratchet", str(curr), "--base-ratchet", str(base), "--validate-only"]),
                0,
            )


if __name__ == "__main__":
    unittest.main()
