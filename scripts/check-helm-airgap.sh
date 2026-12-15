#!/usr/bin/env bash
set -euo pipefail

# Verify that every container image in helm/caesium (server, peer-discovery
# initContainer, and helm test pod) is configurable for air-gapped / private
# registry mirrors, digest pinning, and imagePullSecrets.

chart="./helm/caesium"

render() {
  helm template caesium "$chart" "$@"
}

assert_contains() {
  local haystack="$1" needle="$2" label="$3"
  if ! grep -Fq -- "$needle" <<<"$haystack"; then
    echo "FAIL ($label): expected to find '$needle'" >&2
    exit 1
  fi
}

assert_not_contains() {
  local haystack="$1" needle="$2" label="$3"
  if grep -Fq -- "$needle" <<<"$haystack"; then
    echo "FAIL ($label): unexpected '$needle'" >&2
    exit 1
  fi
}

# 1. Default values keep backwards-compatible pinned images.
default_out="$(render)"
assert_contains "$default_out" 'image: "caesiumcloud/caesium:' "default server image"
assert_contains "$default_out" 'image: "busybox:1.38.0"' "default peer-discovery image"
assert_contains "$default_out" 'image: "curlimages/curl:8.24.0"' "default test-connection image"

# 2. global.imageRegistry prefixes all three images (stripping trailing slash).
global_out="$(render --set global.imageRegistry=registry.internal:5000/)"
assert_contains "$global_out" 'image: "registry.internal:5000/caesiumcloud/caesium:' "global server image"
assert_contains "$global_out" 'image: "registry.internal:5000/busybox:1.38.0"' "global peer-discovery image"
assert_contains "$global_out" 'image: "registry.internal:5000/curlimages/curl:8.24.0"' "global test-connection image"
assert_not_contains "$global_out" 'image: "busybox:' "no unprefixed busybox"
assert_not_contains "$global_out" 'image: "curlimages/curl:' "no unprefixed curl"

# 3. Per-image registry, repository, tag, digest, and pullPolicy overrides.
digest="sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
custom_out="$(render \
  --set image.registry=mirror.corp \
  --set image.repository=platform/caesium \
  --set image.digest="$digest" \
  --set image.pullPolicy=Always \
  --set peerDiscovery.image.registry=mirror.corp \
  --set peerDiscovery.image.repository=mirror/busybox \
  --set peerDiscovery.image.tag=1.38.0-corp \
  --set peerDiscovery.image.pullPolicy=Never \
  --set test.image.registry=mirror.corp \
  --set test.image.repository=mirror/curl \
  --set test.image.digest="$digest" \
  --set test.image.pullPolicy=Never)"
assert_contains "$custom_out" "image: \"mirror.corp/platform/caesium@${digest}\"" "digest-pinned server image"
assert_contains "$custom_out" 'image: "mirror.corp/mirror/busybox:1.38.0-corp"' "custom peer-discovery image"
assert_contains "$custom_out" "image: \"mirror.corp/mirror/curl@${digest}\"" "digest-pinned test image"

# 4. global.imagePullSecrets and imagePullSecrets merge onto both StatefulSet and test Pod.
secrets_out="$(render \
  --set 'global.imagePullSecrets[0]=global-regcred' \
  --set 'imagePullSecrets[0].name=local-regcred')"
if [ "$(grep -c 'name: global-regcred' <<<"$secrets_out")" -ne 2 ]; then
  echo "FAIL (imagePullSecrets): expected global-regcred on both StatefulSet and test Pod" >&2
  exit 1
fi
if [ "$(grep -c 'name: local-regcred' <<<"$secrets_out")" -ne 2 ]; then
  echo "FAIL (imagePullSecrets): expected local-regcred on both StatefulSet and test Pod" >&2
  exit 1
fi

# 5. Numeric tag values (e.g. --set image.tag=123) render cleanly as strings.
numeric_out="$(render --set image.tag=123)"
assert_contains "$numeric_out" 'image: "caesiumcloud/caesium:123"' "numeric image tag"

echo "check-helm-airgap: all assertions passed"
