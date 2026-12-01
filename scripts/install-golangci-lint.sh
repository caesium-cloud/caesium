#!/bin/sh
# Install a pinned golangci-lint release into bindir.
#
# GitHub release downloads intermittently redirect to a signed asset URL that
# is already expired and answer HTTP 618 (jwt:expired). curl --retry repeats
# that expired URL, so each attempt starts again from the release page. A
# checksum mismatch is a failed attempt, not a successful install.
set -eu

version="${1:?usage: install-golangci-lint.sh <version> <bindir>}"
bindir="${2:?usage: install-golangci-lint.sh <version> <bindir>}"
attempts="${GOLANGCI_LINT_INSTALL_ATTEMPTS:-6}"

case "$version" in
  v[0-9]*) ;;
  *)
    echo "golangci-lint: version must look like v2.13.2, got '$version'" >&2
    exit 1
    ;;
esac

case "$attempts" in
  ''|*[!0-9]*)
    echo "golangci-lint: GOLANGCI_LINT_INSTALL_ATTEMPTS must be a positive integer, got '$attempts'" >&2
    exit 1
    ;;
esac
if [ "$attempts" -lt 1 ]; then
  echo "golangci-lint: GOLANGCI_LINT_INSTALL_ATTEMPTS must be a positive integer, got '$attempts'" >&2
  exit 1
fi

ver="${version#v}"
machine=$(uname -m)
case "$machine" in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *)
    echo "golangci-lint: unsupported architecture '$machine'" >&2
    exit 1
    ;;
esac

# Official release archives. Update both digests when bumping the version.
case "${ver}-${arch}" in
  2.13.2-amd64) sum=2277d43b98ec0054280f2ac26b53268bae97682444678a59a657dd565da021d6 ;;
  2.13.2-arm64) sum=a2a4e0065aa41be71f7c5ac90f271b61751331e5d04314e62afe4027855f0893 ;;
  *)
    echo "golangci-lint: no checksum for ${version} linux/${arch}" >&2
    exit 1
    ;;
esac

name="golangci-lint-${ver}-linux-${arch}"
url="https://github.com/golangci/golangci-lint/releases/download/${version}/${name}.tar.gz"

mkdir -p "$bindir"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

attempt=1
while [ "$attempt" -le "$attempts" ]; do
  rm -f "$bindir/golangci-lint" "$tmp/archive.tar.gz"
  rm -rf "$tmp/${name}"
  if curl -fsSL -o "$tmp/archive.tar.gz" "$url" \
    && printf '%s  %s\n' "$sum" "$tmp/archive.tar.gz" | sha256sum -c - \
    && tar -xzf "$tmp/archive.tar.gz" -C "$tmp" \
    && install -m 0755 "$tmp/${name}/golangci-lint" "$bindir/golangci-lint" \
    && "$bindir/golangci-lint" version; then
    exit 0
  fi
  echo "golangci-lint: install attempt ${attempt} failed" >&2
  if [ "$attempt" -eq "$attempts" ]; then
    rm -f "$bindir/golangci-lint"
    echo "golangci-lint: install failed after ${attempt} attempts" >&2
    exit 1
  fi
  sleep "$attempt"
  attempt=$((attempt + 1))
done
