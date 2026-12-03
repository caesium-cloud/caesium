#!/usr/bin/env bash
# Build a portable native macOS `caesium` CLI binary.
#
# Canonical's embedded libdqlite is Linux-only, so darwin builds compile without
# the embedded dqlite engine (see pkg/dqlite/native_other.go) while linking
# mattn/go-sqlite3 against Apple Clang so every client and local-dev command
# (`job`, `dev`, `test`, `reproduce`, `why`, `blame`, `receipt`, etc.) runs
# natively on macOS with zero third-party dylib dependencies.
#
# Usage: scripts/build-darwin-cli.sh <output-path> [arm64|amd64]
set -euo pipefail

out="${1:?output binary path}"
arch="${2:-}"

if [ "$(uname -s)" != "Darwin" ]; then
  echo "error: scripts/build-darwin-cli.sh must run on macOS (got $(uname -s))" >&2
  exit 1
fi

if [ -z "$arch" ]; then
  case "$(uname -m)" in
    arm64|aarch64) arch="arm64" ;;
    x86_64|amd64) arch="amd64" ;;
    *)
      echo "error: unsupported macOS architecture '$(uname -m)'" >&2
      exit 1
      ;;
  esac
fi

case "$arch" in
  arm64) clang_arch="arm64" ;;
  amd64) clang_arch="x86_64" ;;
  *)
    echo "error: unsupported target arch '$arch' (expected arm64 or amd64)" >&2
    exit 1
    ;;
esac

if [ ! -f ui/dist/index.html ]; then
  mkdir -p ui/dist
  touch ui/dist/index.html
fi

mkdir -p "$(dirname "$out")"

deployment_target="${MACOSX_DEPLOYMENT_TARGET:-13.0}"

# Build tags:
#   containers_image_openpgp  Use containers/image's pure-Go OpenPGP backend
#                             instead of libgpgme (mirrors build/Dockerfile's
#                             cli-static stage so no Homebrew gpgme is linked).
CGO_ENABLED=1 \
GOOS=darwin \
GOARCH="$arch" \
MACOSX_DEPLOYMENT_TARGET="$deployment_target" \
CC="clang -arch ${clang_arch}" \
go build -tags "containers_image_openpgp" -trimpath -ldflags="-s -w" -o "$out" .

chmod +x "$out"

if ! built_archs="$(lipo -archs "$out")"; then
  echo "error: lipo -archs failed for $out" >&2
  exit 1
fi
if [ "$built_archs" != "$clang_arch" ]; then
  echo "error: expected Mach-O arch '${clang_arch}', got '${built_archs}'" >&2
  exit 1
fi

# Verify no third-party (e.g. Homebrew or /usr/local) dylibs were linked:
# every entry must be an Apple system library under /usr/lib/ or /System/Library/.
# Capture and check `otool -L` before filtering so an `otool` failure can never
# be mistaken for an empty non-system library list.
if ! otool_out="$(otool -L "$out")"; then
  echo "error: otool -L failed for $out" >&2
  exit 1
fi
libs="$(printf '%s\n' "$otool_out" | tail -n +2 | awk '{print $1}')"
if [ -z "$libs" ]; then
  echo "error: otool -L reported no linked libraries for $out" >&2
  exit 1
fi
bad_libs=""
grep_rc=0
bad_libs="$(printf '%s\n' "$libs" | grep -Ev '^(/usr/lib/|/System/Library/)')" || grep_rc=$?
if [ "$grep_rc" -gt 1 ]; then
  echo "error: failed to filter otool -L output for $out (grep exit ${grep_rc})" >&2
  exit 1
fi
if [ -n "$bad_libs" ]; then
  echo "error: $out links non-system libraries:" >&2
  echo "$bad_libs" >&2
  exit 1
fi

echo "OK: built portable darwin/${arch} CLI at $out (MACOSX_DEPLOYMENT_TARGET=${deployment_target})"
printf '%s\n' "$otool_out"
