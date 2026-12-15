#!/usr/bin/env python3
"""Fail-closed checker and tightener for deterministic Go benchmark ratchets.

Tracks deterministic, hardware-independent metrics emitted by `go test -bench`
(`allocs/op`, `B/op`, `sql_stmts/op`, `sql_writes/op`) so PRs can enforce
performance ceilings on shared CI runners without wall-clock flakiness.

Exit status:
  0  all tracked series present and within ceiling (and none stale when
     --require-tighten is set)
  1  regression detected, stale ceiling under --require-tighten, or invalid/
     unrecorded ratchet edit
  2  incomplete input (missing benchmark/metric, unreadable file, bad usage)
"""

from __future__ import annotations

import argparse
import datetime as dt
import hashlib
import json
import math
import re
import statistics
import sys
from pathlib import Path
from typing import Any


BENCH_LINE_RE = re.compile(r"^(Benchmark\S+)\s+(\d+)\s+(.+)$")
GOMAXPROCS_RE = re.compile(r"-\d+$")
METRIC_PAIR_RE = re.compile(
    r"([+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?)\s+(\S+)"
)
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")

DEFAULT_POLICY: dict[str, dict[str, Any]] = {
    "allocs/op": {"slack_pct": 0.0, "tighten_pct": 2.0, "integer": True},
    "B/op": {"slack_pct": 1.0, "tighten_pct": 2.0, "integer": True},
    "sql_stmts/op": {"slack_pct": 0.0, "tighten_min_drop": 1.0, "integer": False},
    "sql_writes/op": {"slack_pct": 0.0, "tighten_min_drop": 1.0, "integer": False},
}


class RatchetError(Exception):
    def __init__(self, message: str, exit_code: int = 1) -> None:
        super().__init__(message)
        self.exit_code = exit_code


def values_sha256(doc: dict[str, Any]) -> str:
    # Hash the rules actually applied, including defaults and omitted overrides.
    metrics = {split_series_key(key)[1] for key in doc["ceilings"]}
    values = {
        "ceilings": doc["ceilings"],
        "metric_policy": {metric: metric_policy_for(doc, metric) for metric in metrics},
    }
    payload = json.dumps(values, sort_keys=True, separators=(",", ":")).encode("utf-8")
    return hashlib.sha256(payload).hexdigest()


def is_number(value: Any) -> bool:
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def split_series_key(key: str) -> tuple[str, str]:
    if "." not in key:
        raise RatchetError(f"invalid series key {key!r}: expected '<Benchmark>.<metric>'", 1)
    bench, metric = key.split(".", 1)
    if not bench or not metric:
        raise RatchetError(f"invalid series key {key!r}: expected '<Benchmark>.<metric>'", 1)
    return bench, metric


def load_ratchet(path: Path) -> dict[str, Any]:
    try:
        doc = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise RatchetError(f"failed to load ratchet {path}: {exc}", 2) from exc
    validate_ratchet(doc, str(path))
    return doc


def validate_ratchet(doc: Any, label: str = "ratchet") -> None:
    if not isinstance(doc, dict):
        raise RatchetError(f"{label}: root must be a JSON object", 1)
    if doc.get("schema_version") != 1:
        raise RatchetError(f"{label}: schema_version must be 1", 1)
    ceilings = doc.get("ceilings")
    if not isinstance(ceilings, dict) or not ceilings:
        raise RatchetError(f"{label}: ceilings must be a non-empty object", 1)
    for key, val in ceilings.items():
        if not isinstance(key, str):
            raise RatchetError(f"{label}: ceiling keys must be strings", 1)
        split_series_key(key)
        if not is_number(val) or val < 0:
            raise RatchetError(f"{label}: ceiling for {key!r} must be a non-negative number", 1)
    policy = doc.get("metric_policy", {})
    if not isinstance(policy, dict):
        raise RatchetError(f"{label}: metric_policy must be an object", 1)
    for metric, rules in policy.items():
        if not isinstance(rules, dict):
            raise RatchetError(f"{label}: metric_policy.{metric} must be an object")
        for key, value in rules.items():
            if key == "integer" and isinstance(value, bool):
                continue
            if key in ("slack_pct", "tighten_pct", "tighten_min_drop") and is_number(value) and value >= 0:
                continue
            raise RatchetError(f"{label}: invalid metric_policy.{metric}.{key}: {value!r}")
    changes = doc.get("changes")
    if not isinstance(changes, list) or not changes:
        raise RatchetError(f"{label}: changes must be a non-empty list", 1)
    for idx, entry in enumerate(changes):
        if not isinstance(entry, dict):
            raise RatchetError(f"{label}: changes[{idx}] must be an object", 1)
        if not isinstance(entry.get("rationale"), str) or not entry["rationale"].strip():
            raise RatchetError(f"{label}: changes[{idx}].rationale must be non-empty", 1)
        sha = entry.get("values_sha256")
        if not isinstance(sha, str) or not SHA256_RE.match(sha):
            raise RatchetError(f"{label}: changes[{idx}].values_sha256 must be a 64-char hex sha256", 1)
    expected_sha = values_sha256(doc)
    actual_sha = changes[-1]["values_sha256"]
    if actual_sha != expected_sha:
        raise RatchetError(
            f"{label}: ceilings or policy digest mismatch: changes[-1].values_sha256={actual_sha} "
            f"!= actual {expected_sha} (record every ceiling or policy edit in changes[])",
            1,
        )


def check_base_ratchet(base: dict[str, Any], current: dict[str, Any]) -> None:
    history = base["changes"]
    if current["changes"][:len(history)] != history:
        raise RatchetError("ratchet history was rewritten; append a new changes[] entry")
    if values_sha256(base) != values_sha256(current) and len(current["changes"]) == len(history):
        raise RatchetError("ceilings or effective policy changed without a new changes[] entry")


def parse_bench_output(text: str) -> dict[str, dict[str, list[float]]]:
    samples: dict[str, dict[str, list[float]]] = {}
    for line in text.splitlines():
        line = line.strip()
        match = BENCH_LINE_RE.match(line)
        if not match:
            continue
        raw_name, _iters, rest = match.groups()
        bench = GOMAXPROCS_RE.sub("", raw_name)
        for val_str, unit in METRIC_PAIR_RE.findall(rest):
            try:
                val = float(val_str)
            except ValueError:
                continue
            if not math.isfinite(val):
                continue
            samples.setdefault(bench, {}).setdefault(unit, []).append(val)
    return samples


def metric_policy_for(doc: dict[str, Any], metric: str) -> dict[str, Any]:
    merged = dict(DEFAULT_POLICY.get(metric, {"slack_pct": 0.0, "tighten_pct": 2.0, "integer": False}))
    override = (doc.get("metric_policy") or {}).get(metric)
    if isinstance(override, dict):
        merged.update(override)
    return merged


def normalize_ceiling(value: float, integer: bool) -> int | float:
    if integer:
        return int(math.ceil(value))
    rounded = round(value, 4)
    if rounded.is_integer():
        return int(rounded)
    return rounded


def evaluate(
    doc: dict[str, Any], samples: dict[str, dict[str, list[float]]]
) -> tuple[list[dict[str, Any]], list[str], list[dict[str, Any]], list[dict[str, Any]]]:
    rows: list[dict[str, Any]] = []
    missing: list[str] = []
    regressions: list[dict[str, Any]] = []
    improvements: list[dict[str, Any]] = []

    for key, ceiling in sorted(doc["ceilings"].items()):
        bench, metric = split_series_key(key)
        vals = samples.get(bench, {}).get(metric)
        if not vals:
            missing.append(key)
            continue
        observed = float(statistics.median(vals))
        policy = metric_policy_for(doc, metric)
        slack_pct = float(policy.get("slack_pct", 0.0))
        integer = bool(policy.get("integer", False))
        limit = float(ceiling) * (1.0 + slack_pct / 100.0)
        # Guard against binary floating-point rounding on exact slack boundaries.
        regressed = observed > limit + 1e-12

        delta = observed - float(ceiling)
        delta_pct = (delta / float(ceiling) * 100.0) if ceiling > 0 else (0.0 if observed == 0 else math.inf)

        improved = False
        candidate_ceiling: int | float | None = None
        if not regressed and ceiling > 0 and observed < ceiling:
            proposed = normalize_ceiling(observed, integer)
            if proposed < ceiling:
                drop = float(ceiling) - observed
                if "tighten_min_drop" in policy and policy["tighten_min_drop"] is not None:
                    improved = drop + 1e-12 >= float(policy["tighten_min_drop"])
                else:
                    tighten_pct = float(policy.get("tighten_pct", 2.0))
                    improved = (drop / float(ceiling) * 100.0) + 1e-12 >= tighten_pct
                if improved:
                    candidate_ceiling = proposed

        status = "regressed" if regressed else ("improved" if improved else "ok")
        row: dict[str, Any] = {
            "key": key,
            "benchmark": bench,
            "metric": metric,
            "samples": len(vals),
            "ceiling": ceiling,
            "limit": round(limit, 4),
            "observed": round(observed, 4),
            "delta": round(delta, 4),
            "delta_pct": None if math.isinf(delta_pct) else round(delta_pct, 2),
            "status": status,
        }
        if candidate_ceiling is not None:
            row["proposed_ceiling"] = candidate_ceiling
        rows.append(row)
        if regressed:
            regressions.append(row)
        elif improved:
            improvements.append(row)

    return rows, missing, regressions, improvements


def render_markdown(
    rows: list[dict[str, Any]],
    missing: list[str],
    regressions: list[dict[str, Any]],
    improvements: list[dict[str, Any]],
) -> str:
    lines = [
        "### Performance Ratchet",
        "",
        f"- Tracked: **{len(rows) + len(missing)}** | Regressions: **{len(regressions)}** | Improvements: **{len(improvements)}** | Missing: **{len(missing)}**",
        "",
        "| Series | Samples | Ceiling | Observed | Delta | Status |",
        "| --- | ---: | ---: | ---: | ---: | --- |",
    ]
    for row in rows:
        pct = "n/a" if row["delta_pct"] is None else f"{row['delta_pct']:+.1f}%"
        delta_str = f"{row['delta']:+g} ({pct})"
        status = row["status"]
        if status == "improved":
            status = f"improved (-> {row['proposed_ceiling']})"
        lines.append(
            f"| `{row['key']}` | {row['samples']} | {row['ceiling']} | {row['observed']:g} | {delta_str} | {status} |"
        )
    for key in missing:
        lines.append(f"| `{key}` | 0 | - | - | - | missing |")
    lines.append("")
    return "\n".join(lines)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ratchet", type=Path, required=True, help="Path to perf-ratchet.json")
    parser.add_argument("--input", type=Path, help="Path to `go test -bench` output file (omit with --validate-only)")
    parser.add_argument("--base-ratchet", type=Path, help="Optional base-branch ratchet JSON to guard against unrecorded relaxations")
    parser.add_argument("--validate-only", action="store_true", help="Only validate ratchet integrity (and optional --base-ratchet)")
    parser.add_argument("--require-tighten", action="store_true", help="Exit 1 when any series improved enough to tighten its ceiling")
    parser.add_argument("--tighten", action="store_true", help="Lower improved ceilings and write the updated ratchet JSON")
    parser.add_argument("--reason", type=str, default="", help="Rationale recorded in changes[] when using --tighten")
    parser.add_argument("--output", type=Path, help="Destination path for --tighten (defaults to --ratchet)")
    parser.add_argument("--json-output", type=Path, help="Optional path to write JSON evaluation report")
    parser.add_argument("--markdown-output", type=Path, help="Optional path to write Markdown summary")
    args = parser.parse_args(argv)

    try:
        doc = load_ratchet(args.ratchet)
        if args.base_ratchet is not None:
            base = load_ratchet(args.base_ratchet)
            check_base_ratchet(base, doc)
    except RatchetError as exc:
        print(f"perf-ratchet: {exc}", file=sys.stderr)
        return exc.exit_code

    if args.validate_only:
        print(f"perf-ratchet: {args.ratchet} valid ({len(doc['ceilings'])} series)")
        return 0

    if args.input is None:
        print("perf-ratchet: --input is required unless --validate-only is set", file=sys.stderr)
        return 2
    if args.tighten and not args.reason.strip():
        print("perf-ratchet: --reason is required with --tighten", file=sys.stderr)
        return 2

    try:
        bench_text = args.input.read_text(encoding="utf-8")
    except OSError as exc:
        print(f"perf-ratchet: failed to read {args.input}: {exc}", file=sys.stderr)
        return 2

    samples = parse_bench_output(bench_text)
    rows, missing, regressions, improvements = evaluate(doc, samples)

    report = {
        "schema_version": 1,
        "ratchet": str(args.ratchet),
        "values_sha256": values_sha256(doc),
        "tracked": len(rows) + len(missing),
        "missing": missing,
        "regressions": regressions,
        "improvements": improvements,
        "rows": rows,
        "ok": not missing and not regressions and (not args.require_tighten or not improvements),
    }
    if args.json_output is not None:
        args.json_output.parent.mkdir(parents=True, exist_ok=True)
        args.json_output.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    if args.markdown_output is not None:
        args.markdown_output.parent.mkdir(parents=True, exist_ok=True)
        args.markdown_output.write_text(render_markdown(rows, missing, regressions, improvements), encoding="utf-8")

    if missing:
        print(
            f"perf-ratchet: FAIL (incomplete) — missing {len(missing)} series: {', '.join(missing)}",
            file=sys.stderr,
        )
        return 2
    if regressions:
        for row in regressions:
            print(
                f"perf-ratchet: REGRESSION {row['key']}: observed {row['observed']:g} > "
                f"limit {row['limit']:g} (ceiling {row['ceiling']})",
                file=sys.stderr,
            )
        return 1

    if args.tighten:
        if not improvements:
            print("perf-ratchet: ok (no ceilings eligible for tightening)")
            return 0
        updated = json.loads(json.dumps(doc))
        updates: dict[str, dict[str, Any]] = {}
        for row in improvements:
            key = row["key"]
            new_val = row["proposed_ceiling"]
            old_val = updated["ceilings"][key]
            if new_val < old_val:
                updated["ceilings"][key] = new_val
                updates[key] = {"from": old_val, "to": new_val}
        updated["changes"].append(
            {
                "date": dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%d"),
                "rationale": args.reason.strip(),
                "values_sha256": values_sha256(updated),
                "updates": updates,
            }
        )
        dest = args.output or args.ratchet
        dest.write_text(json.dumps(updated, indent=2) + "\n", encoding="utf-8")
        print(f"perf-ratchet: tightened {len(updates)} ceiling(s) in {dest}")
        for key, change in sorted(updates.items()):
            print(f"  {key}: {change['from']} -> {change['to']}")
        return 0

    for row in improvements:
        print(
            f"perf-ratchet: IMPROVED {row['key']}: {row['ceiling']} -> {row['observed']:g} "
            f"(suggested ceiling {row['proposed_ceiling']})"
        )
    if args.require_tighten and improvements:
        print(
            f"perf-ratchet: {len(improvements)} ceiling(s) improved; rerun with --tighten to lock in gains",
            file=sys.stderr,
        )
        return 1

    print(f"perf-ratchet: OK ({len(rows)} series checked, {len(improvements)} improved)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
