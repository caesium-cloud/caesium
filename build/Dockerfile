# Nix builds one self-contained executable for the CLI, server and DinD
# test server. Keep the expensive toolchain and console layers reusable.
FROM nixos/nix:2.35.6@sha256:b49cb33f3a7e5cf3933ad8774529de0e3807ec5cf54987aa7ccdfb49f2fc55ed AS source
WORKDIR /src
# Keep the image's unprivileged nixbld users, including for libuv tests.
ENV NIX_CONFIG="experimental-features = nix-command flakes"
# An emulated Nix process cannot load a target-architecture seccomp filter.
# Leave Nix's default intact on native builders.
ARG BUILDARCH
ARG TARGETARCH
RUN if [ "$BUILDARCH" != "$TARGETARCH" ]; then \
      printf '\nfilter-syscalls = false\n' >> /etc/nix/nix.conf; \
    fi
COPY flake.nix flake.lock ./
COPY nix/ nix/
COPY build/patches/ build/patches/
RUN nix build --no-link --impure -L --file nix/container.nix go dqlite
COPY ui/ ui/
RUN nix build --no-link -L .#ui
COPY go.mod go.sum caesium.go ./
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
COPY pkg/ pkg/
COPY docs/examples/minimal.job.yaml docs/examples/minimal.job.yaml

FROM source AS package
RUN nix build --impure -L --file nix/container.nix caesium && cp result/bin/caesium /caesium && \
    go_path="$(nix build --no-link --print-out-paths .#go)" && \
    echo "$("$go_path/bin/go" env GOVERSION) $go_path" > /toolchain

FROM scratch AS cli-static
COPY --from=package /caesium /cli/caesium
ENTRYPOINT ["/cli/caesium"]

# -------- Release image (no DinD) --------
FROM alpine:3.25 AS release
RUN apk add --no-cache ca-certificates tzdata && \
    adduser -D -H -u 10001 caesium && \
    mkdir -p /var/lib/caesium/dqlite && \
    chown 10001:10001 /var/lib/caesium/dqlite
COPY --chown=0:0 --from=package /caesium /bin/caesium
COPY --from=package /toolchain /usr/share/caesium/toolchain
USER 10001:10001
ENTRYPOINT ["/bin/caesium"]

# Nightly robustness only. Reuse the release derivation, adding one build tag.
# The release, CLI and integration images have no dependency on this stage.
FROM source AS instrumented-compile
RUN nix build --impure -L --file nix/container.nix instrumented && \
    cp result/bin/caesium /caesium && \
    grep -q 'caesium-testfault-control' /caesium

FROM release AS instrumented-server
COPY --from=instrumented-compile /caesium /bin/caesium

# -------- Test image (DinD for integration) --------
FROM docker:29.10.2-alpine3.25 AS test
RUN apk add --no-cache tzdata && \
    mkdir -p /var/lib/caesium/dqlite && \
    chown 10001:10001 /var/lib/caesium/dqlite
COPY --chown=0:0 --from=package /caesium /bin/caesium

# Wrapper to start dockerd (DinD) and then the app
RUN printf '#!/bin/sh\nset -e\n\n# start docker daemon in background\n dockerd-entrypoint.sh dockerd &\n\n# wait for docker to be ready\ntries=0\nuntil docker info >/dev/null 2>&1; do\n  tries=$((tries+1))\n  if [ "$tries" -gt 60 ]; then\n    echo "Docker daemon did not become ready in time" >&2\n    exit 1\n  fi\n  sleep 1\ndone\n\n# run caesium\nexec /bin/caesium "$@"\n' > /usr/local/bin/start-caesium.sh && chmod +x /usr/local/bin/start-caesium.sh

ENTRYPOINT ["/usr/local/bin/start-caesium.sh"]
