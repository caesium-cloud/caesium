#!/usr/bin/env bash
# Native macOS smoke test for the darwin CLI binary. Mirrors
# scripts/ci-cli-smoke.sh: verifies architecture, Apple-system-only linkage,
# core CLI subcommands, clean refusal of embedded-dqlite `caesium start`, and
# writes the sha256 + runner_arch `.smoke-ok` marker consumed by
# scripts/qualification-gate.py and the publish job.
#
# Usage: scripts/ci-cli-darwin-smoke.sh <binary> <arch>
set -euo pipefail

bin="${1:?binary path}"
arch="${2:?arch (amd64|arm64)}"

if [ "$(uname -s)" != "Darwin" ]; then
  echo "error: scripts/ci-cli-darwin-smoke.sh must run natively on macOS (got $(uname -s))" >&2
  exit 1
fi

if [ ! -x "$bin" ]; then
  echo "error: $bin is missing or not executable" >&2
  exit 1
fi

case "$arch" in
  arm64) expected_machine="arm64" ;;
  amd64) expected_machine="x86_64" ;;
  *)
    echo "error: unsupported arch '$arch' (expected amd64 or arm64)" >&2
    exit 1
    ;;
esac

host_machine="$(uname -m)"
if [ "$host_machine" != "$expected_machine" ]; then
  echo "error: refusing non-native smoke test (host=${host_machine}, expected=${expected_machine})" >&2
  exit 1
fi

if ! built_archs="$(lipo -archs "$bin")"; then
  echo "error: lipo -archs failed for $bin" >&2
  exit 1
fi
if [ "$built_archs" != "$expected_machine" ]; then
  echo "error: binary $bin arch is '${built_archs}', expected '${expected_machine}'" >&2
  exit 1
fi

# Capture and check `otool -L` before filtering so an `otool` failure can never
# be swallowed and treated as proof of Apple-system-only linkage.
if ! otool_out="$(otool -L "$bin")"; then
  echo "error: otool -L failed for $bin" >&2
  exit 1
fi
libs="$(printf '%s\n' "$otool_out" | tail -n +2 | awk '{print $1}')"
if [ -z "$libs" ]; then
  echo "error: otool -L reported no linked libraries for $bin" >&2
  exit 1
fi
bad_libs=""
grep_rc=0
bad_libs="$(printf '%s\n' "$libs" | grep -Ev '^(/usr/lib/|/System/Library/)')" || grep_rc=$?
if [ "$grep_rc" -gt 1 ]; then
  echo "error: failed to filter otool -L output for $bin (grep exit ${grep_rc})" >&2
  exit 1
fi
if [ -n "$bad_libs" ]; then
  echo "error: $bin links non-system libraries:" >&2
  echo "$bad_libs" >&2
  exit 1
fi

"$bin" --help >/dev/null
"$bin" job lint --path docs/examples/minimal.job.yaml
"$bin" job preview --path docs/examples/minimal.job.yaml >/dev/null
"$bin" job schema --doc >/dev/null

# Embedded dqlite is Linux-only; `caesium start` with the default backend must
# fail fast with a clear, actionable message pointing macOS users to Docker.
start_out=""
if start_out="$("$bin" start 2>&1)"; then
  echo "error: expected 'caesium start' with default embedded dqlite to fail on darwin" >&2
  exit 1
fi
if ! printf '%s\n' "$start_out" | grep -q "embedded dqlite is only supported on Linux"; then
  echo "error: 'caesium start' failed without the expected darwin guidance:" >&2
  printf '%s\n' "$start_out" >&2
  exit 1
fi

sha="$(shasum -a 256 "$bin" | awk '{print $1}')"
marker="${bin}.smoke-ok"
{
  echo "binary=$(basename "$bin")"
  echo "sha256=${sha}"
  echo "runner_arch=${host_machine}"
  echo "runner_os=${RUNNER_OS:-$(uname -s)}"
  echo "smoke=native macOS 'caesium --help' + 'caesium job lint' + 'caesium job preview' + 'caesium job schema' + 'caesium start' refusal (Apple system libs only; native, no emulation)"
} >"$marker"
cat "$marker"
