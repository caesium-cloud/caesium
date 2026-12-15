#!/usr/bin/env bash
# The executable tested on a bare host must also be the one shipped in
# the release image and exercised by the DinD integration lanes.
set -euo pipefail

tag="${1:?image tag including architecture}"
out="${2:?output path}"
tmp="$(mktemp -d)"
ctr=""
cleanup() {
  if [[ -n "$ctr" ]]; then docker rm -f "$ctr" >/dev/null; fi
  rm -rf "$tmp"
}
trap cleanup EXIT

extract_binary() {
  ctr="$(docker create "$1")"
  docker cp "$ctr:$2" "$3"
  docker rm -f "$ctr" >/dev/null
  ctr=""
}

extract_binary "caesium-cli-static:$tag" /cli/caesium "$tmp/cli"
for image in "caesiumcloud/caesium:$tag" "caesiumcloud/caesium:$tag-test"; do
  extract_binary "$image" /bin/caesium "$tmp/server"
  cmp "$tmp/cli" "$tmp/server" || { echo "CLI differs from $image" >&2; exit 1; }
done
install -m 0755 "$tmp/cli" "$out"
