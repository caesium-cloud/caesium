repo := "caesiumcloud"
image := "caesium"
builder_image := image + "-builder"
tag := "latest"
dockerfile := "build/Dockerfile"

# Auto-detect host architecture for supported targets (amd64/arm64).
# For other architectures, set CAESIUM_PLATFORM explicitly to a supported value.

docker_arch := if arch() == "aarch64" { "arm64" } else if arch() == "x86_64" { "amd64" } else { arch() }
platform := env("CAESIUM_PLATFORM", "linux/" + docker_arch)
target_arch := if platform == "linux/arm64" { "arm64" } else if platform == "linux/amd64" { "amd64" } else { docker_arch }
bld_dir := "/bld/caesium"
repo_dir := `pwd`
it_container := "caesium-server-test"
agent_it_container := "caesium-server-agent-test"
# The agent auth lane's OpenLDAP fixture (identity-and-access E1b), in the
# server's network namespace; scripts/ldap-fixture.sh pins the same digest.
agent_ldap_container := "caesium-ldap-agent-test"
openldap_image := "osixia/openldap:1.5.0@sha256:18742e9c449c9c1afe129d3f2f3ee15fb34cc43e5f940a20f3399728f41d7c28"
connectors_it_container := "caesium-server-connectors-test"
infra_it_container := "caesium-server-infra-test"
podman_it_container := "caesium-server-podman"
uid := `id -u`

# Podman support: set CAESIUM_PODMAN=true to use podman and localhost-prefixed local image refs.

podman := env("CAESIUM_PODMAN", "false")
container_cli := if podman == "true" { env("CAESIUM_CONTAINER_CLI", "podman") } else { env("CAESIUM_CONTAINER_CLI", "docker") }
xdg_runtime_dir := env("XDG_RUNTIME_DIR", "")
podman_sock := if xdg_runtime_dir != "" { xdg_runtime_dir + "/podman/podman.sock" } else { "/run/user/" + uid + "/podman/podman.sock" }
default_sock := if podman == "true" { podman_sock } else { "/var/run/docker.sock" }
local_image_ref := if podman == "true" { "localhost/" + repo + "/" + image } else { repo + "/" + image }
local_builder_ref := if podman == "true" { "localhost/" + repo + "/" + builder_image } else { repo + "/" + builder_image }
triage_agent_image := repo + "/triage-agent"
local_triage_agent_ref := if podman == "true" { "localhost/" + triage_agent_image } else { triage_agent_image }
stress_image := repo + "/resource-stress"
local_stress_ref := if podman == "true" { "localhost/" + stress_image } else { stress_image }

# The unit-pipeline reagent images (git-source, tf-discover, tf-warm, tf-runner)
# publish under the same Docker Hub org as the product image.
local_reagent_repo := if podman == "true" { "localhost/" + repo } else { repo }
reagent_toolchain_image := repo + "/caesium-reagent-toolchain"
local_reagent_toolchain_ref := if podman == "true" { "localhost/" + reagent_toolchain_image } else { reagent_toolchain_image }
# The single place the Terraform distribution/version is pinned; it flows into
# build/Dockerfile.reagents's ARG defaults. Changing TF_VERSION or TF_DIST also
# requires the matching TF_SHA256_LINUX_* build-args (checksum-verified).
tf_dist := env("CAESIUM_TF_DIST", "terraform")
tf_version := env("CAESIUM_TF_VERSION", "1.17.3")
publish_image_ref := repo + "/" + image
publish_builder_ref := repo + "/" + builder_image
sock := env("CAESIUM_SOCK", default_sock)
port := env("CAESIUM_PORT", "8080")
auth_mode := env("CAESIUM_AUTH_MODE", "none")
event_ingest_api_key := env("CAESIUM_EVENT_INGEST_API_KEY", "integration-test-key")
contract_deprecation_window := env("CAESIUM_CONTRACT_DEPRECATION_WINDOW", "5s")
agent_integration_run := env("CAESIUM_AGENT_INTEGRATION_RUN", "TestIntegrationTestSuite/(TestAgent|TestAuth|TestIncident|TestScoped|TestHold|TestResourceStats)")
# Minimum number of suite scenarios the auth lane must actually execute. The
# lane used to pass in 0.068s with every scenario skipped on an env guard the
# runner container never received; the recipe now counts `--- PASS` lines and
# fails below this floor so a hollow lane can never be green again.
agent_integration_min_pass := env("CAESIUM_AGENT_INTEGRATION_MIN_PASS", "3")
# Same hollow-lane floor shape as agent_integration_min_pass (H-1), applied to
# every other lane that filters with -run: a `-run` typo or a scenario that
# starts skipping en masse must fail the recipe, not exit 0 having run
# nothing. Chosen as roughly half the observed green-run PASS count.
distributed_integration_min_pass := env("CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS", "20")
owner_memory_integration_min_pass := env("CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS", "14")
# Suite-qualified: a bare method name matches no test at all.
infra_integration_run := env("CAESIUM_INFRA_INTEGRATION_RUN", "TestIntegrationTestSuite/(TestInfra|TestResourceStats)")
infra_integration_min_pass := env("CAESIUM_INFRA_INTEGRATION_MIN_PASS", "6")
# When true, product-image recipes (build / build-test / build-reagents /
# build-triage-agent / build-stress) skip if the tagged image already exists. CI sets this
# after docker-loading the images job's artifacts so the integration lanes
# never recompile. Local default is false: a stale image must not silently
# skip a rebuild after you edit source.
skip_image_build := env("CAESIUM_SKIP_IMAGE_BUILD", "false")
# CI loads a small precompiled runner; local runs still compile current sources.
integration_runner_image := env("CAESIUM_INTEGRATION_RUNNER_IMAGE", local_builder_ref + ":" + tag + "-full")
# A deliberately fake deploy key. The infra lane resolves it through the real
# secret://env provider and then asserts the value never reaches a task log —
# it is a canary, not a credential, and it opens nothing.
infra_deploy_key_env := "CAESIUM_INFRA_FAKE_DEPLOY_KEY"
infra_deploy_key_value := "caesium-infra-lane-canary-not-a-real-key"
agent_api_external_url := env("CAESIUM_AGENT_API_EXTERNAL_URL", "http://172.17.0.1:" + port)
# Keycloak lane (identity-and-access G1; docs/ci.md "Keycloak lane"). The
# image is digest-pinned because quay.io re-pushes its version tags. Bump it
# by replacing the version AND the digest (an index covering amd64 + arm64).
keycloak_image := "quay.io/keycloak/keycloak:26.8.2@sha256:8671e6d0c04be1cbad611282a4f01180c548af08a2b028686b00245e90c24406"
keycloak_port := "8180"
keycloak_it_container := "caesium-keycloak-test"
keycloak_server_container := "caesium-server-keycloak-test"
keycloak_apply_container := "caesium-keycloak-apply"
keycloak_runner_container := "caesium-keycloak-runner"
# Suite-qualified (a bare method name matches nothing). The lane is not
# proved by a count: integration-test-keycloak requires a top-level PASS for
# every scenario named in keycloak_required_scenarios and fails on any
# top-level Keycloak SKIP (internal/guardrails keeps the list equal to the
# TestKeycloak* methods in test/). Subtests never count.
keycloak_integration_run := env("CAESIUM_KEYCLOAK_INTEGRATION_RUN", "TestIntegrationTestSuite/TestKeycloak")
keycloak_required_scenarios := env("CAESIUM_KEYCLOAK_REQUIRED_SCENARIOS", "TestKeycloakSSOAdminLogin TestKeycloakSSOConfinedLogin TestKeycloakSSONoBindingDenied TestKeycloakSSOUnverifiedEmailDenied TestKeycloakSSOVerifiedEmailBinding TestKeycloakSSOAdminMintsNamespacedKey TestKeycloakGroupRefreshBrowserSession TestKeycloakGroupRefreshCLIOnlyAndRotation TestKeycloakStaleGroupsAfterIdPOutage TestKeycloakUserDisableKillsCredentials TestKeycloakCLILoginRoundTrip TestKeycloakIdPRevocationRevokesCredentials TestKeycloakNamespaceAllowDenyMatrix")
# The Keycloak bootstrap admin (master realm). The G3 scenarios drive the
# realm's admin REST API with it (group moves, user and client changes).
keycloak_admin_user := "kc-lane-admin"
keycloak_admin_password := "kc-lane-admin-console-password"
# G3 (design §11.1): group refresh is made due in seconds, not 15 minutes,
# on this lane only (the Go scenarios and ui-e2e-keycloak share it).
keycloak_group_refresh_interval := "5s"
keycloak_group_refresh_timeout := "3s"
keycloak_group_max_staleness := "15s"

# Local Docker registry used by `just k8s-distributed` to push freshly-built
# images into the cluster's containerd. Port 5050 sidesteps the macOS
# AirPlay Receiver, which binds 5000 by default.
k8s_registry_port := env("CAESIUM_K8S_REGISTRY_PORT", "5050")
k8s_registry_name := "caesium-dev-registry"

# Early-evidence lane (distributed-testing G3): B1's three-node owner-crash
# regression plus E5's SQL-work budget, reduced to one scenario evidence
# report that scripts/check-test-evidence.py validates against
# test/contracts/scenarios.json. The lane owns its own kind cluster and
# namespace; it never touches a pre-existing cluster (scripts/robustness.sh
# refuses to claim one).
robustness_image := repo + "/caesium-robustness"
local_robustness_ref := if podman == "true" { "localhost/" + robustness_image } else { robustness_image }
robustness_kind_image := env("CAESIUM_ROBUSTNESS_KIND_IMAGE", "kindest/node:v1.37.0")
robustness_task_image := env("CAESIUM_ROBUSTNESS_TASK_IMAGE", "alpine:3.25")
evidence_dir := env("CAESIUM_EVIDENCE_DIR", repo_dir + "/.tmp/evidence")
robustness_artifacts := env("CAESIUM_ROBUSTNESS_ARTIFACTS", evidence_dir + "/robustness")
replacement_artifacts := env("CAESIUM_REPLACEMENT_ARTIFACTS", evidence_dir + "/pod-replacement")
# check-test-evidence.py requires a real commit SHA, so a `-amd64` image tag
# can never stand in for it.
candidate_sha := env("CANDIDATE_SHA", `git rev-parse HEAD 2>/dev/null || echo unknown`)
# Suite-qualified: a bare method name matches no test at all.
sql_budget_run := env("CAESIUM_SQL_BUDGET_RUN", "TestIntegrationTestSuite/TestStatementBudgetFixedWorkload")

validate-platform:
    @if [ "{{ platform }}" != "linux/amd64" ] && [ "{{ platform }}" != "linux/arm64" ]; then \
      echo "Unsupported CAESIUM_PLATFORM '{{ platform }}' (supported: linux/amd64, linux/arm64)"; \
      exit 1; \
    fi

builder: validate-platform
    @if [ "{{ skip_image_build }}" = "true" ]; then \
        echo "Skipping builder (CAESIUM_SKIP_IMAGE_BUILD=true); consumers verify their loaded images."; \
    elif {{ container_cli }} image inspect {{ local_builder_ref }}:{{ tag }} >/dev/null 2>&1; then \
        echo "Builder image {{ local_builder_ref }}:{{ tag }} already exists, skipping build."; \
    else \
        {{ container_cli }} build --platform {{ platform }} \
            --build-arg TARGETARCH={{ target_arch }} \
            --target builder \
            -t {{ local_builder_ref }}:{{ tag }} \
            -f {{ dockerfile }}.build .; \
    fi

builder-full: validate-platform
    @if {{ container_cli }} image inspect {{ local_builder_ref }}:{{ tag }}-full >/dev/null 2>&1; then \
        echo "Builder image {{ local_builder_ref }}:{{ tag }}-full already exists, skipping build."; \
    else \
        {{ container_cli }} build --platform {{ platform }} \
            --build-arg TARGETARCH={{ target_arch }} \
            --target builder-full \
            -t {{ local_builder_ref }}:{{ tag }}-full \
            -f {{ dockerfile }}.build .; \
    fi

build: builder
    @if [ "{{ skip_image_build }}" = "true" ]; then \
        {{ container_cli }} image inspect {{ local_image_ref }}:{{ tag }} >/dev/null || exit 1; \
        echo "Release image {{ local_image_ref }}:{{ tag }} already present, skipping build (CAESIUM_SKIP_IMAGE_BUILD=true)."; \
    else \
        {{ container_cli }} build --platform {{ platform }} \
            --build-arg BUILDER_IMAGE={{ local_builder_ref }}:{{ tag }} \
            --target release \
            -t {{ local_image_ref }}:{{ tag }} \
            -f {{ dockerfile }} .; \
    fi

# Build for a specific platform (requires buildx + QEMU for cross-platform)
build-cross target_platform:
    docker buildx build --platform {{ target_platform }} \
        --target builder \
        -t {{ publish_builder_ref }}:{{ tag }} \
        -f {{ dockerfile }}.build --load .
    docker buildx build --platform {{ target_platform }} \
        --build-arg BUILDER_IMAGE={{ publish_builder_ref }}:{{ tag }} \
        --target release \
        -t {{ publish_image_ref }}:{{ tag }} \
        -f {{ dockerfile }} --load .

# Build and push multi-arch images for both builder and runtime
build-multiarch:
    docker buildx build --platform linux/amd64,linux/arm64 \
        --target builder \
        -t {{ publish_builder_ref }}:{{ tag }} \
        -f {{ dockerfile }}.build --push .
    docker buildx build --platform linux/amd64,linux/arm64 \
        --build-arg BUILDER_IMAGE={{ publish_builder_ref }}:{{ tag }} \
        --target release \
        -t {{ publish_image_ref }}:{{ tag }} \
        -f {{ dockerfile }} --push .

build-release: builder
    @if [ "{{ skip_image_build }}" = "true" ] && {{ container_cli }} image inspect {{ local_image_ref }}:{{ tag }} >/dev/null 2>&1; then \
        echo "Release image {{ local_image_ref }}:{{ tag }} already present, skipping build (CAESIUM_SKIP_IMAGE_BUILD=true)."; \
    else \
        {{ container_cli }} build --platform {{ platform }} \
            --build-arg BUILDER_IMAGE={{ local_builder_ref }}:{{ tag }} \
            --target release \
            -t {{ local_image_ref }}:{{ tag }} \
            -f {{ dockerfile }} .; \
    fi

build-test: builder
    @if [ "{{ skip_image_build }}" = "true" ]; then \
        {{ container_cli }} image inspect {{ local_image_ref }}:{{ tag }}-test >/dev/null || exit 1; \
        echo "Test image {{ local_image_ref }}:{{ tag }}-test already present, skipping build (CAESIUM_SKIP_IMAGE_BUILD=true)."; \
    else \
        {{ container_cli }} build --platform {{ platform }} \
            --build-arg BUILDER_IMAGE={{ local_builder_ref }}:{{ tag }} \
            --target test \
            -t {{ local_image_ref }}:{{ tag }}-test \
            -f {{ dockerfile }} .; \
    fi

build-triage-agent: validate-platform
    @if [ "{{ skip_image_build }}" = "true" ] && {{ container_cli }} image inspect {{ local_triage_agent_ref }}:{{ tag }} >/dev/null 2>&1; then \
        echo "Triage agent image {{ local_triage_agent_ref }}:{{ tag }} already present, skipping build (CAESIUM_SKIP_IMAGE_BUILD=true)."; \
    else \
        {{ container_cli }} build --platform {{ platform }} \
            -t {{ local_triage_agent_ref }}:{{ tag }} \
            -t {{ triage_agent_image }}:latest \
            -f build/Dockerfile.triage-agent .; \
    fi

# The fixture is always built from this checkout locally. CI loads the exact
# product artifact first; a missing tag fails closed instead of rebuilding.
build-stress: validate-platform
    @if [ "{{ skip_image_build }}" = "true" ]; then \
        {{ container_cli }} image inspect {{ local_stress_ref }}:{{ tag }} >/dev/null || exit 1; \
        echo "Stress image {{ local_stress_ref }}:{{ tag }} already present, skipping build (CAESIUM_SKIP_IMAGE_BUILD=true)."; \
    else \
        {{ container_cli }} build --platform {{ platform }} \
            -t {{ local_stress_ref }}:{{ tag }} \
            -f build/Dockerfile.stress .; \
    fi

# Verify the fixture's real resident allocation, release barrier, and OOM signal.
stress-image-test: build-stress
    bash build/stress/smoke.sh {{ container_cli }} {{ local_stress_ref }}:{{ tag }}

# ---------------------------------------------------------------------------
# The unit-pipeline reagents (docs/design/2026-08-25-dag-native-infrastructure-deployment-design.md).
# `reagents/` is a separate Go module, so it is invisible to the root `./...`
# and needs its own lint/test targets — these are wired into CI's lint and
# unit-test jobs alongside the root ones.
# ---------------------------------------------------------------------------

# Build the reagent toolchain image (Go + golangci-lint + pinned terraform).
reagents-toolchain: validate-platform
    @if [ "{{ skip_image_build }}" = "true" ] && {{ container_cli }} image inspect {{ local_reagent_toolchain_ref }}:{{ tag }} >/dev/null 2>&1; then \
        echo "Reagent toolchain image {{ local_reagent_toolchain_ref }}:{{ tag }} already exists, skipping build."; \
    else \
        {{ container_cli }} build --platform {{ platform }} \
            --build-arg TF_DIST={{ tf_dist }} \
            --build-arg TF_VERSION={{ tf_version }} \
            --target toolchain \
            -t {{ local_reagent_toolchain_ref }}:{{ tag }} \
            -f build/Dockerfile.reagents .; \
    fi

# gofmt + go vet + golangci-lint over the nested reagents module.
reagents-lint: reagents-toolchain
    {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }}/reagents \
        -e GOFLAGS=-buildvcs=false \
        {{ local_reagent_toolchain_ref }}:{{ tag }} \
        sh -c 'set -eu; \
            unformatted=$(gofmt -l .); \
            if [ -n "$unformatted" ]; then echo "gofmt needed:"; echo "$unformatted"; exit 1; fi; \
            go vet ./...; \
            golangci-lint run ./...'

# Runs inside the toolchain stage so `terraform` is on PATH for the tests that
# drive it. The suite is hermetic: `terraform get` installs modules only (never
# providers) and the fixture's module sources are all relative, while
# git-source clones over file://. Verified to pass under `--network none`.

# Run the reagents module's unit tests (terraform on PATH; no network needed).
reagents-test: reagents-toolchain
    {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }}/reagents \
        -e GOFLAGS=-buildvcs=false \
        {{ local_reagent_toolchain_ref }}:{{ tag }} \
        go test -race ./...

# Build all four reagent role images (--target per role in Dockerfile.reagents).
build-reagents: validate-platform
    #!/usr/bin/env bash
    set -euo pipefail
    missing=0
    for role in git-source tf-discover tf-warm tf-runner; do
        if ! {{ container_cli }} image inspect "{{ local_reagent_repo }}/$role:{{ tag }}" >/dev/null 2>&1; then
            missing=1
            break
        fi
    done
    if [ "{{ skip_image_build }}" = "true" ] && [ "$missing" -eq 0 ]; then
        echo "Reagent role images already present, skipping build (CAESIUM_SKIP_IMAGE_BUILD=true)."
        exit 0
    fi
    for role in git-source tf-discover tf-warm tf-runner; do
        {{ container_cli }} build --platform {{ platform }} \
            --build-arg TF_DIST={{ tf_dist }} \
            --build-arg TF_VERSION={{ tf_version }} \
            --target "$role" \
            -t "{{ local_reagent_repo }}/$role:{{ tag }}" \
            -t "{{ repo }}/$role:latest" \
            -f build/Dockerfile.reagents .
    done

push:
    docker push {{ publish_image_ref }}:{{ tag }}

push-test:
    docker push {{ publish_image_ref }}:{{ tag }}-test

push-multiarch:
    docker push {{ publish_image_ref }}:{{ tag }}-amd64
    docker push {{ publish_image_ref }}:{{ tag }}-arm64
    docker manifest create {{ publish_image_ref }}:{{ tag }} \
        {{ publish_image_ref }}:{{ tag }}-amd64 \
        {{ publish_image_ref }}:{{ tag }}-arm64
    docker manifest push {{ publish_image_ref }}:{{ tag }}

# Put a runnable `caesium` CLI on the host at ./.tmp/caesium-cli/caesium.
#
#   just tag=v0.1.0 cli     # a specific release
#   just cli                # newest published release (resolved with gh)
#
# On Linux and macOS the native release binary (`caesium-linux-<arch>` or
# `caesium-darwin-<arch>`) is used when attached to the release (a real host
# binary, no container). Everywhere else — or for releases published before
# native darwin binaries — the CLI falls back to a thin wrapper that runs the
# release image.
#
# The wrapper resolves the host Docker/Podman socket at invocation time
# (DOCKER_HOST unix://, CAESIUM_SOCK, Docker Desktop paths, then the engine
# default) and mounts it so `caesium dev` can launch task containers.
cli:
    #!/usr/bin/env bash
    set -euo pipefail

    tag="{{ tag }}"
    if [ "$tag" = "latest" ]; then
        if ! command -v gh >/dev/null 2>&1; then
            echo "error: resolving the newest release needs the GitHub CLI (gh)." >&2
            echo "       Install gh, or pass a tag explicitly: just tag=vX.Y.Z cli" >&2
            exit 1
        fi
        tag="$(gh release view --json tagName --jq .tagName 2>/dev/null || true)"
        if [ -z "$tag" ]; then
            echo "error: this repository has no published GitHub release yet." >&2
            echo "       Pass a tag explicitly once one exists: just tag=vX.Y.Z cli" >&2
            exit 1
        fi
        echo "Resolved latest release: ${tag}"
    fi

    out_dir="{{ repo_dir }}/.tmp/caesium-cli"
    mkdir -p "$out_dir"

    # Preferred on Linux and macOS: the native binary attached to the release.
    os_name="$(uname -s)"
    if { [ "$os_name" = "Linux" ] || [ "$os_name" = "Darwin" ]; } && command -v gh >/dev/null 2>&1; then
        case "$os_name" in
            Linux) os_slug="linux" ;;
            Darwin) os_slug="darwin" ;;
        esac
        case "$(uname -m)" in
            x86_64|amd64) asset="caesium-${os_slug}-amd64" ;;
            aarch64|arm64) asset="caesium-${os_slug}-arm64" ;;
            *) asset="" ;;
        esac
        if [ -n "$asset" ] && \
           gh release download "$tag" --pattern "$asset" \
               --output "$out_dir/caesium" --clobber >/dev/null 2>&1; then
            chmod +x "$out_dir/caesium"
            echo "Installed the native ${asset} from release ${tag}:"
            echo "  $out_dir/caesium"
            exit 0
        fi
        echo "No ${asset:-native} asset on release ${tag}; falling back to the container wrapper."
    fi

    image="{{ publish_image_ref }}:${tag}"
    if {{ container_cli }} image inspect "$image" >/dev/null 2>&1; then
        echo "Using local image ${image} (skipping pull)."
    elif ! {{ container_cli }} pull "$image"; then
        echo "error: image ${image} does not exist (or is not pullable)." >&2
        echo "       Check the tag against https://hub.docker.com/r/{{ publish_image_ref }}/tags" >&2
        exit 1
    fi

    # Wrapper generation lives in scripts/caesium-cli-wrapper.sh so socket
    # lookup, kubeconfig mounts, and user/group selection can be tested without
    # a live daemon. The image ENTRYPOINT is /bin/caesium; --entrypoint is what
    # makes `caesium <args>` work.
    sh "{{ repo_dir }}/scripts/caesium-cli-wrapper.sh" generate \
        --output "$out_dir/caesium" \
        --image "$image" \
        --container-cli "{{ container_cli }}" \
        --podman "{{ podman }}" \
        --tag "$tag"
    echo "Wrote a ${image} CLI wrapper to:"
    echo "  $out_dir/caesium"
    echo "note: the wrapper mounts the host Docker/Podman socket (DOCKER_HOST / CAESIUM_SOCK) so local dev, harness, image checks, and reproduce can reach the daemon."
    echo "note: if KUBECONFIG, CAESIUM_KUBERNETES_CONFIG/.kube/config, or ~/.kube/config exists, file-referenced certs are flattened and the copy is mounted at /caesium-kube/.kube/config (host credential sharing)."
    if [ "$(uname -s)" != "Linux" ]; then
        echo "note: on $(uname -s) the wrapper cannot use host networking; address a server on this machine as http://host.docker.internal:8080"
    fi

# Build a native macOS `caesium` CLI binary from this checkout into
# ./.tmp/caesium-cli/caesium (arm64 or amd64, defaults to host arch).
build-darwin-cli arch="":
    bash "{{ repo_dir }}/scripts/build-darwin-cli.sh" "{{ repo_dir }}/.tmp/caesium-cli/caesium" "{{ arch }}"

unit-test: builder-full
    #!/usr/bin/env bash
    set -euo pipefail
    cache_args=()
    if [ -n "${CAESIUM_GOCACHE:-}" ]; then
        mkdir -p "$CAESIUM_GOCACHE"
        cache_args+=(-v "$CAESIUM_GOCACHE:/root/.cache/go-build")
    fi
    {{ container_cli }} run --rm --platform {{ platform }} \
        ${cache_args[@]+"${cache_args[@]}"} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }} \
        {{ local_builder_ref }}:{{ tag }}-full \
        sh -c 'trap "chmod -R a+rX /root/.cache/go-build 2>/dev/null || true" EXIT; mkdir -p ui/dist && touch ui/dist/index.html && go test -race -count=1 -coverprofile=coverage.txt -covermode=atomic -v ./...'

# Hermetic helper regressions whose implementations share the integration tag.
# Require every named test to pass; no cluster or Docker socket is supplied.
tagged-unit-test: builder-full
    #!/usr/bin/env bash
    set -euo pipefail
    cache_args=()
    if [ -n "${CAESIUM_GOCACHE:-}" ]; then
        mkdir -p "$CAESIUM_GOCACHE"
        cache_args+=(-v "$CAESIUM_GOCACHE:/root/.cache/go-build")
    fi
    {{ container_cli }} run --rm --platform {{ platform }} \
        ${cache_args[@]+"${cache_args[@]}"} \
        -v {{ repo_dir }}:{{ bld_dir }}:ro \
        -w {{ bld_dir }} \
        {{ local_builder_ref }}:{{ tag }}-full \
        sh -c 'trap "chmod -R a+rX /root/.cache/go-build 2>/dev/null || true" EXIT; python3 scripts/integration-hermetic-tests.py'

run: build
    {{ container_cli }} run --platform {{ platform }} \
        -d --name caesium-server \
        -p {{ port }}:8080 \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        -e CAESIUM_AUTH_MODE={{ auth_mode }} \
        -e CAESIUM_AUTH_REQUIRE_TLS=false \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        --user 0:0 \
        {{ local_image_ref }}:{{ tag }} start

rm:
    {{ container_cli }} rm -f caesium-server

# A selected precompiled runner must exist. Otherwise prepare the normal local
# compiler image once, before starting any integration server.
integration-runner: validate-platform
    @if [ -n "${CAESIUM_INTEGRATION_RUNNER_IMAGE:-}" ]; then \
        {{ container_cli }} image inspect {{ integration_runner_image }} >/dev/null; \
    else \
        just tag={{ tag }} builder-full; \
    fi

integration-test: integration-runner
    just tag={{ tag }} integration-up
    @cli_dir={{ repo_dir }}/.tmp/caesium-cli; \
    rm -rf "$cli_dir"; \
    mkdir -p "$cli_dir"; \
    cli_ctr=$({{ container_cli }} create --platform {{ platform }} {{ local_image_ref }}:{{ tag }}-test true); \
    trap '{{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; rm -rf "$cli_dir"' EXIT; \
    {{ container_cli }} cp "$cli_ctr":/bin/caesium "$cli_dir/caesium"; \
    chmod +x "$cli_dir/caesium"; \
    {{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; \
    if {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -v {{ sock }}:/var/run/docker.sock \
        -e CAESIUM_RESOURCE_STRESS_IMAGE={{ local_stress_ref }}:{{ tag }} \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli/caesium \
        -e CAESIUM_TEST_SHARD_INDEX \
        -e CAESIUM_TEST_SHARD_COUNT \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_IT_POLICY_FIXTURE=two-namespaces \
        -e CAESIUM_IT_RESTART_TEMPLATE={{ it_container }} \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --network=container:{{ it_container }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh'; then \
      {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true; \
    else \
      echo "integration tests failed; caesium server logs:"; \
      {{ container_cli }} logs {{ it_container }} || true; \
      {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi

# The -test.run list below is the set of scenarios whose BEHAVIOUR differs in
# distributed mode, so each one must name a path the local lane cannot reach.
# TestDataAssertionsMetricsPersisted is there for the dataset-metric CLAIM FENCE
# (issue #438): the worker's post-task seam writes samples only while it still
# holds the TaskRun row's claim, and that fence exists ONLY on this lane — a
# wrong claim identity would silently drop every distributed sample, which the
# local-mode default lane cannot observe.
integration-test-distributed: integration-runner
    just tag={{ tag }} integration-up-distributed
    @cli_dir={{ repo_dir }}/.tmp/caesium-cli; \
    rm -rf "$cli_dir"; \
    mkdir -p "$cli_dir"; \
    cli_ctr=$({{ container_cli }} create --platform {{ platform }} {{ local_image_ref }}:{{ tag }}-test true); \
    trap '{{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; rm -rf "$cli_dir"' EXIT; \
    {{ container_cli }} cp "$cli_ctr":/bin/caesium "$cli_dir/caesium"; \
    chmod +x "$cli_dir/caesium"; \
    {{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; \
    log={{ repo_dir }}/.tmp/integration-test-distributed.log; \
    rm -f "$log" "$log.rc"; \
    { {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -v {{ sock }}:/var/run/docker.sock \
        -e CAESIUM_RESOURCE_STRESS_IMAGE={{ local_stress_ref }}:{{ tag }} \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli/caesium \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_EXECUTION_MODE=distributed \
        -e CAESIUM_IT_POLICY_FIXTURE=two-namespaces \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --network=container:{{ it_container }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh -test.run "TestIntegrationTestSuite/(TestRunConcurrencyStrategies|TestPriorityRunStartSurfacesAndCronDefault|TestFanOut|TestPlainFailure|TestSecretLogs|TestHaltPolicy|TestReplaceCancel|TestRetryAfterApplyExecutesRegisteredCommand|TestRetryValidatesAgainstTheRegisteredOutputSchema|TestDataAssertionsMetricsPersisted|TestResourceStats|TestCacheNamespaceMove|TestNamespaceLegacyPost|TestNamespaceQuotaRefusesReplayAtCap|TestReplayIntoMovedNamespaceDropsOldFreshnessViews|TestDistributedReplayH4DiffRetryAndLiveGauges)"' 2>&1; echo $? >"$log.rc"; } | tee "$log"; \
    rc=$(cat "$log.rc"); \
    passes=$(grep -cE '^[[:space:]]*--- PASS: TestIntegrationTestSuite/' "$log" 2>/dev/null || true); \
    passes=${passes:-0}; \
    if [ "$rc" -ne 0 ]; then \
      echo "distributed integration tests failed; caesium server logs:"; \
      {{ container_cli }} logs {{ it_container }} || true; \
      {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    if [ "$passes" -lt {{ distributed_integration_min_pass }} ]; then \
      echo "distributed integration lane executed only $passes scenario(s), expected at least {{ distributed_integration_min_pass }}: the lane is hollow (guards skipped almost everything)"; \
      {{ container_cli }} logs {{ it_container }} || true; \
      {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    if ! grep -qE '^[[:space:]]*--- PASS: TestIntegrationTestSuite/TestDistributedReplayH4DiffRetryAndLiveGauges([[:space:]]|$)' "$log"; then \
      echo "distributed integration lane did not record a PASS for TestDistributedReplayH4DiffRetryAndLiveGauges"; \
      {{ container_cli }} logs {{ it_container }} || true; \
      {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    echo "distributed integration lane executed $passes scenario(s) (minimum {{ distributed_integration_min_pass }})"; \
    {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true

integration-test-owner-memory: integration-runner
    just tag={{ tag }} integration-up-owner-memory
    @cli_dir={{ repo_dir }}/.tmp/caesium-cli; \
    rm -rf "$cli_dir"; \
    mkdir -p "$cli_dir"; \
    cli_ctr=$({{ container_cli }} create --platform {{ platform }} {{ local_image_ref }}:{{ tag }}-test true); \
    trap '{{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; rm -rf "$cli_dir"' EXIT; \
    {{ container_cli }} cp "$cli_ctr":/bin/caesium "$cli_dir/caesium"; \
    chmod +x "$cli_dir/caesium"; \
    {{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; \
    log={{ repo_dir }}/.tmp/integration-test-owner-memory.log; \
    rm -f "$log" "$log.rc"; \
    { {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -v {{ sock }}:/var/run/docker.sock \
        -e CAESIUM_RESOURCE_STRESS_IMAGE={{ local_stress_ref }}:{{ tag }} \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli/caesium \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_EXECUTION_MODE=distributed \
        -e CAESIUM_RUN_OWNER_IN_MEMORY=true \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --network=container:{{ it_container }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh -test.run "TestIntegrationTestSuite/(TestFanOut|TestPlainFailure|TestSecretLogs|TestHaltPolicy|TestResourceStats)"' 2>&1; echo $? >"$log.rc"; } | tee "$log"; \
    rc=$(cat "$log.rc"); \
    passes=$(grep -cE '^[[:space:]]*--- PASS: TestIntegrationTestSuite/' "$log" 2>/dev/null || true); \
    passes=${passes:-0}; \
    if [ "$rc" -ne 0 ]; then \
      echo "owner-memory integration tests failed; caesium server logs:"; \
      {{ container_cli }} logs {{ it_container }} || true; \
      {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    if [ "$passes" -lt {{ owner_memory_integration_min_pass }} ]; then \
      echo "owner-memory integration lane executed only $passes scenario(s), expected at least {{ owner_memory_integration_min_pass }}: the lane is hollow (guards skipped almost everything)"; \
      {{ container_cli }} logs {{ it_container }} || true; \
      {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    echo "owner-memory integration lane executed $passes scenario(s) (minimum {{ owner_memory_integration_min_pass }})"; \
    {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true

# The runner container is given the same CAESIUM_AUTH_MODE /
# CAESIUM_AGENT_REMEDIATION_ENABLED / CAESIUM_AUTH_KEY_HASH_SECRET that
# `integration-up-agent` gives the server. Keep the hash secret in sync with it:
# a mismatch makes every agent-session key the suite mints unlookupable, so the
# server answers 401 where the scenario expects 200.

# Run the integration suite against an auth-enabled, remediation-enabled server.
integration-test-agent: integration-runner
    {{ container_cli }} rm -f {{ agent_ldap_container }} >/dev/null 2>&1 || true
    bash {{ repo_dir }}/scripts/ldap-fixture.sh tls {{ repo_dir }}/.tmp/ldap-tls
    CAESIUM_AGENT_LDAP_TLS_DIR={{ repo_dir }}/.tmp/ldap-tls just tag={{ tag }} integration-up-agent
    @cli_dir={{ repo_dir }}/.tmp/caesium-cli; \
    rm -rf "$cli_dir"; \
    mkdir -p "$cli_dir"; \
    cli_ctr=$({{ container_cli }} create --platform {{ platform }} {{ local_image_ref }}:{{ tag }}-test true); \
    trap '{{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; rm -rf "$cli_dir"' EXIT; \
    {{ container_cli }} cp "$cli_ctr":/bin/caesium "$cli_dir/caesium"; \
    chmod +x "$cli_dir/caesium"; \
    {{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; \
    admin_key=""; \
    tries=0; \
    until admin_key="$({{ container_cli }} logs {{ agent_it_container }} 2>&1 | awk '/csk_/ { for (i = 1; i <= NF; i++) if ($i ~ /^csk_/) { print $i; exit } }' | tr -d '\r')" && [ -n "$admin_key" ]; do \
        tries=$((tries + 1)); \
        if [ "$tries" -gt 30 ]; then \
            echo "Agent auth bootstrap admin key did not appear in server logs"; \
            {{ container_cli }} logs {{ agent_it_container }} || true; \
            {{ container_cli }} rm -f {{ agent_ldap_container }} {{ agent_it_container }} >/dev/null 2>&1 || true; \
            exit 1; \
        fi; \
        sleep 1; \
    done; \
    printf '::add-mask::%s\n' "$admin_key"; \
    tries=0; \
    until curl -fsS -H "Authorization: Bearer $admin_key" http://127.0.0.1:{{ port }}/v1/agentprofiles >/dev/null; do \
        tries=$((tries + 1)); \
        if [ "$tries" -gt 30 ]; then \
            echo "Agent auth lane did not become ready or seed the default profile"; \
            {{ container_cli }} logs {{ agent_it_container }} || true; \
            {{ container_cli }} rm -f {{ agent_ldap_container }} {{ agent_it_container }} >/dev/null 2>&1 || true; \
            exit 1; \
        fi; \
        sleep 1; \
    done; \
    if ! CAESIUM_LDAP_IMAGE={{ openldap_image }} bash {{ repo_dir }}/scripts/ldap-fixture.sh run {{ container_cli }} {{ agent_ldap_container }} {{ agent_it_container }} {{ repo_dir }}/.tmp/ldap-tls >/dev/null \
        || ! bash {{ repo_dir }}/scripts/ldap-fixture.sh wait {{ container_cli }} {{ agent_ldap_container }}; then \
        echo "OpenLDAP fixture for the agent auth lane did not start"; \
        {{ container_cli }} rm -f {{ agent_ldap_container }} {{ agent_it_container }} >/dev/null 2>&1 || true; \
        exit 1; \
    fi; \
    log={{ repo_dir }}/.tmp/integration-test-agent.log; \
    rm -f "$log"; \
    rc=0; \
    {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -v {{ sock }}:/var/run/docker.sock \
        -e CAESIUM_RESOURCE_STRESS_IMAGE={{ local_stress_ref }}:{{ tag }} \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli/caesium \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_AUTH_ADMIN_KEY="$admin_key" \
        -e CAESIUM_API_KEY="$admin_key" \
        -e CAESIUM_AGENT_AUTH_LANE=true \
        -e CAESIUM_IT_LDAP_URL=ldaps://localhost:636 \
        -e CAESIUM_IT_LDAP_CA_FILE={{ bld_dir }}/.tmp/ldap-tls/ca.crt \
        -e CAESIUM_AUTH_MODE=api-key \
        -e CAESIUM_AGENT_REMEDIATION_ENABLED=true \
        -e CAESIUM_AUTH_KEY_HASH_SECRET=agent-integration-auth-key-hash-secret-000001 \
        -e CAESIUM_IT_AUTH_POLICY_PATH={{ bld_dir }}/.tmp/auth-policy/policy.yaml \
        -e CAESIUM_CONNECTORS_ENABLED=true \
        -e CAESIUM_CONNECTORS_CONFIG_FILE={{ bld_dir }}/test/fixtures/connectors/connections.yaml \
        -e TEMPORAL_TOKEN=agent-integration-connector-token \
        -e CAESIUM_TRIAGE_AGENT_IMAGE={{ triage_agent_image }}:latest \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --network=container:{{ agent_it_container }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh -test.run "{{ agent_integration_run }}"' >"$log" 2>&1 || rc=$?; \
    cat "$log"; \
    passes=$(grep -cE '^[[:space:]]*--- PASS: TestIntegrationTestSuite/' "$log" 2>/dev/null || true); \
    passes=${passes:-0}; \
    if [ "$rc" -ne 0 ]; then \
      echo "agent auth integration tests failed; caesium server logs:"; \
      {{ container_cli }} logs {{ agent_it_container }} || true; \
      {{ container_cli }} rm -f {{ agent_ldap_container }} {{ agent_it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    if [ "$passes" -lt {{ agent_integration_min_pass }} ]; then \
      echo "agent auth lane executed only $passes scenario(s), expected at least {{ agent_integration_min_pass }}: the lane is hollow (guards skipped every scenario)"; \
      {{ container_cli }} logs {{ agent_it_container }} || true; \
      {{ container_cli }} rm -f {{ agent_ldap_container }} {{ agent_it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    echo "agent auth lane executed $passes scenario(s) (minimum {{ agent_integration_min_pass }})"; \
    {{ container_cli }} rm -f {{ agent_ldap_container }} {{ agent_it_container }} >/dev/null 2>&1 || true

integration-down:
    {{ container_cli }} rm -f {{ it_container }}

integration-down-agent:
    {{ container_cli }} rm -f {{ agent_ldap_container }} {{ agent_it_container }}

integration-down-infra:
    {{ container_cli }} rm -f {{ infra_it_container }}

integration-down-podman:
    docker rm -f {{ podman_it_container }}

# Start the Podman integration server with full feature-gate parity (no policy
# file, preserving B1 namespace compatibility) and load the stress + reagent
# images into the host rootless Podman image store. Requires Podman to be
# installed and the Podman socket to be active
# (run: systemctl --user enable --now podman.socket).
# Keep the body free of blank lines: the env parity guardrail reads a recipe
# up to its first blank line.
integration-up-podman: build build-stress build-reagents
    #!/usr/bin/env bash
    set -euo pipefail
    PODMAN_SOCK="/run/user/$(id -u)/podman/podman.sock"
    docker save {{ local_stress_ref }}:{{ tag }} | podman load
    podman image inspect {{ local_stress_ref }}:{{ tag }} >/dev/null
    for role in git-source tf-discover tf-warm tf-runner; do
        docker save "{{ local_reagent_repo }}/$role:{{ tag }}" | podman load
        podman image inspect "{{ local_reagent_repo }}/$role:{{ tag }}" >/dev/null
    done
    docker rm -f {{ podman_it_container }} >/dev/null 2>&1 || true
    docker run -d --name {{ podman_it_container }} \
        --platform {{ platform }} \
        -p 8080:8080 \
        -v "${PODMAN_SOCK}:/run/podman/podman.sock" \
        -e CAESIUM_PODMAN_URI=unix:///run/podman/podman.sock \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_LOG_LEVEL=debug \
        -e CAESIUM_DATABASE_SHARDS=4 \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS \
        -e CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass \
        -e MARKETING_IT_TOKEN=it-marketing-token \
        -e CAESIUM_CACHE_ENABLED=true \
        -e CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s \
        -e CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true \
        -e CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms \
        -e CAESIUM_RUN_QUEUE_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
        -e CAESIUM_FANOUT_MAX_PARTITIONS=8 \
        -e CAESIUM_CANCEL_RECONCILE_INTERVAL=2s \
        -e {{ infra_deploy_key_env }}={{ infra_deploy_key_value }} \
        --user 0:0 \
        {{ repo }}/{{ image }}:{{ tag }} start

# Run integration tests (including TestInfra*) against a Caesium server using
# the Podman engine. Requires Podman to be installed and the Podman socket to
# be active (run: systemctl --user enable --now podman.socket).
integration-test-podman: integration-runner
    #!/usr/bin/env bash
    set -euo pipefail
    PODMAN_SOCK="/run/user/$(id -u)/podman/podman.sock"
    just tag={{ tag }} integration-up-podman
    cli_dir={{ repo_dir }}/.tmp/caesium-cli-podman
    rm -rf "$cli_dir"
    mkdir -p "$cli_dir"
    trap 'rm -rf "$cli_dir"; docker rm -f {{ podman_it_container }} >/dev/null 2>&1 || true' EXIT
    docker cp {{ podman_it_container }}:/bin/caesium "$cli_dir/caesium"
    chmod +x "$cli_dir/caesium"
    log={{ repo_dir }}/.tmp/integration-test-podman.log
    rm -f "$log"
    rc=0
    docker run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -e CAESIUM_TEST_ENGINE=podman \
        -v "${PODMAN_SOCK}:/run/podman/podman.sock" \
        -e CAESIUM_PODMAN_URI=unix:///run/podman/podman.sock \
        -e CAESIUM_RESOURCE_STRESS_IMAGE={{ local_stress_ref }}:{{ tag }} \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli-podman/caesium \
        -e CAESIUM_TEST_SHARD_INDEX \
        -e CAESIUM_TEST_SHARD_COUNT \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_INFRA_LANE=true \
        -e CAESIUM_REAGENT_IMAGE_TAG={{ tag }} \
        -e CAESIUM_HOST_PROJECT_ROOT={{ repo_dir }} \
        -e CAESIUM_INFRA_DEPLOY_KEY_REF=secret://env/{{ infra_deploy_key_env }} \
        -e CAESIUM_INFRA_DEPLOY_KEY_CANARY={{ infra_deploy_key_value }} \
        --network=container:{{ podman_it_container }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh' 2>&1 | tee "$log" || rc=$?
    if [ "$rc" -ne 0 ]; then
        echo "integration tests (podman) failed; caesium server logs:"
        docker logs {{ podman_it_container }} || true
        exit "$rc"
    fi
    if grep -Eq '^[[:space:]]*--- SKIP: TestIntegrationTestSuite/TestInfra' "$log"; then
        echo "podman integration lane skipped a TestInfra scenario" >&2
        docker logs {{ podman_it_container }} || true
        exit 1
    fi

# Run the TestInfra scenarios (and resource stats) against the Podman engine.
integration-test-infra-podman: integration-runner
    #!/usr/bin/env bash
    set -euo pipefail
    PODMAN_SOCK="/run/user/$(id -u)/podman/podman.sock"
    just tag={{ tag }} integration-up-podman
    cli_dir={{ repo_dir }}/.tmp/caesium-cli-podman-infra
    rm -rf "$cli_dir"
    mkdir -p "$cli_dir"
    trap 'rm -rf "$cli_dir"; docker rm -f {{ podman_it_container }} >/dev/null 2>&1 || true' EXIT
    docker cp {{ podman_it_container }}:/bin/caesium "$cli_dir/caesium"
    chmod +x "$cli_dir/caesium"
    log={{ repo_dir }}/.tmp/integration-test-infra-podman.log
    rm -f "$log"
    rc=0
    docker run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -e CAESIUM_TEST_ENGINE=podman \
        -v "${PODMAN_SOCK}:/run/podman/podman.sock" \
        -e CAESIUM_PODMAN_URI=unix:///run/podman/podman.sock \
        -e CAESIUM_RESOURCE_STRESS_IMAGE={{ local_stress_ref }}:{{ tag }} \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli-podman-infra/caesium \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_INFRA_LANE=true \
        -e CAESIUM_REAGENT_IMAGE_TAG={{ tag }} \
        -e CAESIUM_HOST_PROJECT_ROOT={{ repo_dir }} \
        -e CAESIUM_INFRA_DEPLOY_KEY_REF=secret://env/{{ infra_deploy_key_env }} \
        -e CAESIUM_INFRA_DEPLOY_KEY_CANARY={{ infra_deploy_key_value }} \
        --network=container:{{ podman_it_container }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh -test.run "{{ infra_integration_run }}" -test.timeout=20m' 2>&1 | tee "$log" || rc=$?
    passes=$(grep -cE '^[[:space:]]*--- PASS: TestIntegrationTestSuite/' "$log" 2>/dev/null || true)
    passes=${passes:-0}
    if [ "$rc" -ne 0 ]; then
        echo "infra integration tests (podman) failed; caesium server logs:"
        docker logs {{ podman_it_container }} || true
        exit "$rc"
    fi
    if [ "$passes" -lt {{ infra_integration_min_pass }} ]; then
        echo "podman infra integration lane executed only $passes scenario(s), expected at least {{ infra_integration_min_pass }}: the lane is hollow (guards skipped almost everything)" >&2
        docker logs {{ podman_it_container }} || true
        exit 1
    fi
    if grep -Eq '^[[:space:]]*--- SKIP: TestIntegrationTestSuite/TestInfra' "$log"; then
        echo "podman infra integration lane skipped a TestInfra scenario" >&2
        docker logs {{ podman_it_container }} || true
        exit 1
    fi
    echo "podman infra integration lane executed $passes scenario(s) (minimum {{ infra_integration_min_pass }})"

hydrate:
    {{ container_cli }} run --platform {{ platform }} \
        --rm \
        --network=host \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -v {{ repo_dir }}/docs/examples:/examples:ro \
        {{ local_image_ref }}:{{ tag }} job apply --server http://127.0.0.1:{{ port }} --path /examples

# Every integration server serves test/testdata/policy/two-namespaces.yaml
# (plan item H-1): `default`, `marketing` (secret rules, a run quota of one)
# and `finance` are declared, so undeclared namespaces are rejected there. The
# podman, kind/helm and coverage-journey lanes run without a policy file and
# keep accepting every valid namespace (B1 compatibility).
integration-up: build-stress build-test
    {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true
    # Keep this CI path sharded to exercise the multi-shard database router.
    {{ container_cli }} run -d --platform {{ platform }} \
        --name {{ it_container }} \
        --privileged \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --user 0:0 \
        -v {{ repo_dir }}/test/testdata/policy:/etc/caesium/policy-fixture:ro \
        -e CAESIUM_AUTH_POLICY_FILE=/etc/caesium/policy-fixture/two-namespaces.yaml \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_LOG_LEVEL=debug \
        -e CAESIUM_DATABASE_SHARDS=4 \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS \
        -e CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass \
        -e MARKETING_IT_TOKEN=it-marketing-token \
        -e CAESIUM_CACHE_ENABLED=true \
        -e CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s \
        -e CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true \
        -e CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms \
        -e CAESIUM_RUN_QUEUE_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
        -e CAESIUM_FANOUT_MAX_PARTITIONS=8 \
        -e CAESIUM_CANCEL_RECONCILE_INTERVAL=2s \
        {{ local_image_ref }}:{{ tag }}-test start

integration-up-distributed: build-stress build-test
    {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true
    # Keep this CI path sharded to exercise the multi-shard database router.
    {{ container_cli }} run -d --platform {{ platform }} \
        --name {{ it_container }} \
        --privileged \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --user 0:0 \
        -v {{ repo_dir }}/test/testdata/policy:/etc/caesium/policy-fixture:ro \
        -e CAESIUM_AUTH_POLICY_FILE=/etc/caesium/policy-fixture/two-namespaces.yaml \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_LOG_LEVEL=debug \
        -e CAESIUM_DATABASE_SHARDS=4 \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS \
        -e CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass \
        -e MARKETING_IT_TOKEN=it-marketing-token \
        -e CAESIUM_CACHE_ENABLED=true \
        -e CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s \
        -e CAESIUM_EXECUTION_MODE=distributed \
        -e CAESIUM_NODE_ADDRESS=127.0.0.1:9001 \
        -e CAESIUM_INTERNAL_WAKEUP_TOKEN=integration-distributed-internal-token \
        -e CAESIUM_INTERNAL_PORT=8443 \
        -e CAESIUM_RUN_OWNER_ENABLED=true \
        -e CAESIUM_RUN_LEASE_TTL=30s \
        -e CAESIUM_RUN_OWNER_DISPATCH_INTERVAL=500ms \
        -e CAESIUM_RUN_OWNER_DISPATCH_DEADLINE=5m \
        -e CAESIUM_WORKER_ENABLED=true \
        -e CAESIUM_WORKER_POOL_SIZE=1 \
        -e CAESIUM_WORKER_POLL_INTERVAL=500ms \
        -e CAESIUM_WORKER_RECLAIM_INTERVAL=500ms \
        -e CAESIUM_WORKER_LEASE_TTL=30s \
        -e CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true \
        -e CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms \
        -e CAESIUM_RUN_QUEUE_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
        -e CAESIUM_FANOUT_MAX_PARTITIONS=8 \
        -e CAESIUM_CANCEL_RECONCILE_INTERVAL=2s \
        {{ local_image_ref }}:{{ tag }}-test start

integration-up-owner-memory: build-stress build-test
    {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true
    {{ container_cli }} run -d --platform {{ platform }} \
        --name {{ it_container }} \
        --privileged \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --user 0:0 \
        -v {{ repo_dir }}/test/testdata/policy:/etc/caesium/policy-fixture:ro \
        -e CAESIUM_AUTH_POLICY_FILE=/etc/caesium/policy-fixture/two-namespaces.yaml \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_LOG_LEVEL=debug \
        -e CAESIUM_DATABASE_SHARDS=4 \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS \
        -e CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass \
        -e MARKETING_IT_TOKEN=it-marketing-token \
        -e CAESIUM_CACHE_ENABLED=true \
        -e CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s \
        -e CAESIUM_EXECUTION_MODE=distributed \
        -e CAESIUM_NODE_ADDRESS=127.0.0.1:9001 \
        -e CAESIUM_INTERNAL_WAKEUP_TOKEN=integration-distributed-internal-token \
        -e CAESIUM_INTERNAL_PORT=8443 \
        -e CAESIUM_RUN_OWNER_ENABLED=true \
        -e CAESIUM_RUN_OWNER_IN_MEMORY=true \
        -e CAESIUM_RUN_LEASE_TTL=30s \
        -e CAESIUM_RUN_OWNER_DISPATCH_INTERVAL=500ms \
        -e CAESIUM_RUN_OWNER_DISPATCH_DEADLINE=5m \
        -e CAESIUM_RUN_OWNER_DISPATCH_PROGRESS_DEADLINE=5s \
        -e CAESIUM_WORKER_ENABLED=true \
        -e CAESIUM_WORKER_POOL_SIZE=1 \
        -e CAESIUM_WORKER_POLL_INTERVAL=500ms \
        -e CAESIUM_WORKER_RECLAIM_INTERVAL=500ms \
        -e CAESIUM_WORKER_LEASE_TTL=30s \
        -e CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true \
        -e CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms \
        -e CAESIUM_RUN_QUEUE_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
        -e CAESIUM_FANOUT_MAX_PARTITIONS=8 \
        -e CAESIUM_CANCEL_RECONCILE_INTERVAL=2s \
        {{ local_image_ref }}:{{ tag }}-test start

# Isolation-context lane (identity-and-access C2): a four-node distributed
# cluster on its own Docker network — an owner serving the policy fixture whose
# worker withdraws the capability, a capable worker serving NO policy file, a
# worker with CAESIUM_WORKER_ISOLATION_V1_DISABLED=true, and a pull-only node
# (no run owner, no worker) serving a writable policy copy — so an isolated
# task can only land on the capable worker, under the owner's rules, and a
# reload that isolates a namespace fences its pull-lane rows. Two scenarios,
# TestDistributedIsolationContextReachesCapableWorker and
# TestDistributedIsolationReloadFencesPullLaneRows; they skip on every other
# lane. See scripts/integration-test-isolation.sh.
integration-test-isolation: integration-runner build-test
    @CONTAINER_CLI={{ container_cli }} \
    PLATFORM={{ platform }} \
    TEST_IMAGE={{ local_image_ref }}:{{ tag }}-test \
    RUNNER_IMAGE={{ integration_runner_image }} \
    SOCK={{ sock }} \
    REPO_DIR={{ repo_dir }} \
    BLD_DIR={{ bld_dir }} \
    bash scripts/integration-test-isolation.sh

# The infra lane runs its own server so it can coexist with the default lane,
# and it builds the reagent images the TestInfra scenarios mount. Those
# scenarios skip on lanes that do not enable CAESIUM_INFRA_LANE=true (see
# test/infra_fixture_test.go): default Docker shards and helm/kubernetes bring
# up servers without reagent images and would drift red otherwise. Both the
# Docker infra lanes and the Podman lanes (`integration-test-podman` /
# `integration-test-infra-podman`) load the reagents and run TestInfra*.
#
# CAESIUM_CACHE_ENABLED is set here (and, since #368, on integration-up too)
# because the whole point of this feature is change-gating: without it every
# "must not be cached" assertion passes vacuously and the cache-behaviour
# scenarios would measure nothing. Every cache scenario in test/ pins its own
# behavior via `metadata.cache: true` / `cache: false` (pkg/jobdef.applyCache
# layers a job/step declaration over the env default, so an explicit
# declaration always wins), so turning this on here does not change what any
# existing scenario asserts — it just makes the server-wide default itself
# exercised too, on every lane that starts its own server (this one, the
# default lane, podman, and the ui-e2e/ui-e2e-auth blocks in ci.yml).

# Start the infra lane's server (own container, reagent images built).
integration-up-infra: build-stress build-test build-reagents
    {{ container_cli }} rm -f {{ infra_it_container }} >/dev/null 2>&1 || true
    {{ container_cli }} run -d --platform {{ platform }} \
        --name {{ infra_it_container }} \
        --privileged \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --user 0:0 \
        -v {{ repo_dir }}/test/testdata/policy:/etc/caesium/policy-fixture:ro \
        -e CAESIUM_AUTH_POLICY_FILE=/etc/caesium/policy-fixture/two-namespaces.yaml \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_LOG_LEVEL=debug \
        -e CAESIUM_DATABASE_SHARDS=4 \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS \
        -e CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass \
        -e MARKETING_IT_TOKEN=it-marketing-token \
        -e CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s \
        -e CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true \
        -e CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms \
        -e CAESIUM_RUN_QUEUE_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
        -e CAESIUM_FANOUT_MAX_PARTITIONS=8 \
        -e CAESIUM_CANCEL_RECONCILE_INTERVAL=2s \
        -e CAESIUM_CACHE_ENABLED=true \
        -e {{ infra_deploy_key_env }}={{ infra_deploy_key_value }} \
        {{ local_image_ref }}:{{ tag }}-test start

# Run the TestInfra scenarios against the infra lane's server.
integration-test-infra: integration-runner
    just tag={{ tag }} integration-up-infra
    @cli_dir={{ repo_dir }}/.tmp/caesium-cli-infra; \
    rm -rf "$cli_dir"; \
    mkdir -p "$cli_dir"; \
    cli_ctr=$({{ container_cli }} create --platform {{ platform }} {{ local_image_ref }}:{{ tag }}-test true); \
    trap '{{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; rm -rf "$cli_dir"' EXIT; \
    {{ container_cli }} cp "$cli_ctr":/bin/caesium "$cli_dir/caesium"; \
    chmod +x "$cli_dir/caesium"; \
    {{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; \
    log={{ repo_dir }}/.tmp/integration-test-infra.log; \
    rm -f "$log" "$log.rc"; \
    { {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -v {{ sock }}:/var/run/docker.sock \
        -e CAESIUM_RESOURCE_STRESS_IMAGE={{ local_stress_ref }}:{{ tag }} \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli-infra/caesium \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        -e CAESIUM_INFRA_LANE=true \
        -e CAESIUM_REAGENT_IMAGE_TAG={{ tag }} \
        -e CAESIUM_HOST_PROJECT_ROOT={{ repo_dir }} \
        -e CAESIUM_INFRA_DEPLOY_KEY_REF=secret://env/{{ infra_deploy_key_env }} \
        -e CAESIUM_INFRA_DEPLOY_KEY_CANARY={{ infra_deploy_key_value }} \
        --network=container:{{ infra_it_container }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh -test.run "{{ infra_integration_run }}" -test.timeout=20m' 2>&1; echo $? >"$log.rc"; } | tee "$log"; \
    rc=$(cat "$log.rc"); \
    passes=$(grep -cE '^[[:space:]]*--- PASS: TestIntegrationTestSuite/' "$log" 2>/dev/null || true); \
    passes=${passes:-0}; \
    if [ "$rc" -ne 0 ]; then \
      echo "infra integration tests failed; caesium server logs:"; \
      {{ container_cli }} logs {{ infra_it_container }} || true; \
      {{ container_cli }} rm -f {{ infra_it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    if [ "$passes" -lt {{ infra_integration_min_pass }} ]; then \
      echo "infra integration lane executed only $passes scenario(s), expected at least {{ infra_integration_min_pass }}: the lane is hollow (guards skipped almost everything)"; \
      {{ container_cli }} logs {{ infra_it_container }} || true; \
      {{ container_cli }} rm -f {{ infra_it_container }} >/dev/null 2>&1 || true; \
      exit 1; \
    fi; \
    echo "infra integration lane executed $passes scenario(s) (minimum {{ infra_integration_min_pass }})"; \
    {{ container_cli }} rm -f {{ infra_it_container }} >/dev/null 2>&1 || true

# The auth lane serves an access policy file: a fresh copy of
# test/testdata/policy/two-namespaces.yaml in .tmp/auth-policy, whose
# directory is bind-mounted read-only so the TestAuthPolicy scenarios can
# replace the file from the runner (CAESIUM_IT_AUTH_POLICY_PATH) and watch
# the 1s poller pick it up.
integration-up-agent: build-stress build-test build-triage-agent
    @if [ -z "${CAESIUM_CONNECTORS_SERVER_CIDFILE:-}" ]; then {{ container_cli }} rm -f {{ agent_it_container }} >/dev/null 2>&1 || true; fi
    @rm -rf {{ repo_dir }}/.tmp/auth-policy && mkdir -p {{ repo_dir }}/.tmp/auth-policy && cp {{ repo_dir }}/test/testdata/policy/two-namespaces.yaml {{ repo_dir }}/.tmp/auth-policy/policy.yaml
    @if [ -n "${CAESIUM_CONNECTORS_SERVER_CIDFILE:-}" ]; then \
        [ ! -e "$CAESIUM_CONNECTORS_SERVER_CIDFILE" ] || { echo "server CID file already exists" >&2; exit 1; }; \
        set -- create --cidfile "$CAESIUM_CONNECTORS_SERVER_CIDFILE"; \
    else set -- run -d; fi; \
    if [ -n "${CAESIUM_CONNECTORS_SERVER_ARTIFACTS:-}" ]; then \
        set -- "$@" -v "$CAESIUM_CONNECTORS_SERVER_ARTIFACTS:/artifacts:ro" \
            --entrypoint /artifacts/control/start-server.sh \
            -e CAESIUM_DATABASE_CONSOLE_ENABLED=true; \
    fi; \
    if [ -n "${CAESIUM_CONNECTORS_NETWORK_ANCHOR:-}" ]; then \
        set -- "$@" --network="container:$CAESIUM_CONNECTORS_NETWORK_ANCHOR"; \
    else set -- "$@" -p {{ port }}:8080; fi; \
    if [ -n "${CAESIUM_AGENT_LDAP_TLS_DIR:-}" ]; then \
        set -- "$@" -v "$CAESIUM_AGENT_LDAP_TLS_DIR:/etc/caesium/ldap-tls:ro" \
            -e CAESIUM_AUTH_LDAP_ENABLED=true \
            -e CAESIUM_AUTH_LDAP_URL=ldaps://localhost:636 \
            -e CAESIUM_AUTH_LDAP_CA_FILE=/etc/caesium/ldap-tls/ca.crt \
            -e CAESIUM_AUTH_LDAP_BIND_DN=cn=admin,dc=example,dc=org \
            -e CAESIUM_AUTH_LDAP_BIND_PASSWORD=iaa-ldap-admin-secret \
            -e CAESIUM_AUTH_LDAP_USER_BASE_DN=ou=people,dc=example,dc=org \
            -e "CAESIUM_AUTH_LDAP_USER_FILTER=(&(uid={username})(!(description=disabled)))" \
            -e CAESIUM_AUTH_LDAP_GROUP_BASE_DN=ou=groups,dc=example,dc=org \
            -e "CAESIUM_AUTH_LDAP_GROUP_FILTER=(member={dn})" \
            -e CAESIUM_AUTH_LDAP_GROUP_ATTRIBUTE=cn \
            -e CAESIUM_AUTH_LDAP_TIMEOUT=5s; \
    fi; \
    {{ container_cli }} "$@" --platform {{ platform }} \
        --name {{ agent_it_container }} \
        --privileged \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --user 0:0 \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_LOG_LEVEL=debug \
        -e CAESIUM_DATABASE_SHARDS=4 \
        -e CAESIUM_AUTH_MODE=api-key \
        -e CAESIUM_AUTH_KEY_HASH_SECRET=agent-integration-auth-key-hash-secret-000001 \
        -e CAESIUM_AUTH_REQUIRE_TLS=false \
        -v {{ repo_dir }}/.tmp/auth-policy:/etc/caesium/policy:ro \
        -e CAESIUM_AUTH_POLICY_FILE=/etc/caesium/policy/policy.yaml \
        -e CAESIUM_AUTH_POLICY_RELOAD_INTERVAL=1s \
        -e CAESIUM_DATABASE_CONSOLE_ENABLED=true \
        -v "${CAESIUM_CONNECTORS_SERVER_CONFIG:-{{ repo_dir }}/test/fixtures/connectors/connections.yaml}:/etc/caesium/connectors/connections.yaml:ro" \
        -e CAESIUM_CONNECTORS_ENABLED=true \
        -e CAESIUM_CONNECTORS_CONFIG_FILE=/etc/caesium/connectors/connections.yaml \
        -e TEMPORAL_TOKEN=agent-integration-connector-token \
        -e CAESIUM_AGENT_REMEDIATION_ENABLED=true \
        -e CAESIUM_AGENT_DEFAULT_PROFILE=triage-only \
        -e CAESIUM_AGENT_MAX_CONCURRENT_SESSIONS=1 \
        -e CAESIUM_AGENT_SESSION_TIMEOUT=45s \
        -e CAESIUM_AGENT_INCIDENT_COOLDOWN=1s \
        -e CAESIUM_AGENT_APPROVAL_REDRIVE_INTERVAL=5s \
        -e CAESIUM_AGENT_HOLD_RECONCILE_INTERVAL=1s \
        -e CAESIUM_API_EXTERNAL_URL={{ agent_api_external_url }} \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS \
        -e CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass \
        -e MARKETING_IT_TOKEN=it-marketing-token \
        -e CAESIUM_CACHE_ENABLED=true \
        -e CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s \
        -e CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true \
        -e CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms \
        -e CAESIUM_RUN_QUEUE_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
        -e CAESIUM_FANOUT_MAX_PARTITIONS=8 \
        -e CAESIUM_CANCEL_RECONCILE_INTERVAL=2s \
        {{ local_image_ref }}:{{ tag }}-test start

# Owned authenticated connector server. The lane supplies the CID file and real fixture configuration.
integration-up-connectors: build-stress build-test
    @test -n "${CAESIUM_CONNECTORS_SERVER_CIDFILE:-}" || { echo "connector server requires an owned CID file" >&2; exit 1; }
    @if [ -n "${CAESIUM_CONNECTORS_SERVER_CIDFILE:-}" ]; then \
        [ ! -e "$CAESIUM_CONNECTORS_SERVER_CIDFILE" ] || { echo "server CID file already exists" >&2; exit 1; }; \
        set -- create --cidfile "$CAESIUM_CONNECTORS_SERVER_CIDFILE"; \
    else set -- run -d; fi; \
    if [ -n "${CAESIUM_CONNECTORS_SERVER_ARTIFACTS:-}" ]; then \
        set -- "$@" -v "$CAESIUM_CONNECTORS_SERVER_ARTIFACTS:/artifacts:ro" \
            --entrypoint /artifacts/control/start-server.sh \
            -e CAESIUM_DATABASE_CONSOLE_ENABLED=true; \
    fi; \
    if [ -n "${CAESIUM_CONNECTORS_NETWORK_ANCHOR:-}" ]; then \
        set -- "$@" --network="container:$CAESIUM_CONNECTORS_NETWORK_ANCHOR"; \
    else set -- "$@" -p {{ port }}:8080; fi; \
    {{ container_cli }} "$@" --platform {{ platform }} \
        --name {{ connectors_it_container }} \
        --privileged \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --user 0:0 \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_LOG_LEVEL=debug \
        -e CAESIUM_DATABASE_SHARDS=4 \
        -e CAESIUM_AUTH_MODE=api-key \
        -e CAESIUM_AUTH_KEY_HASH_SECRET=agent-integration-auth-key-hash-secret-000001 \
        -e CAESIUM_AUTH_REQUIRE_TLS=false \
        -v {{ repo_dir }}/test/testdata/policy:/etc/caesium/policy-fixture:ro \
        -e CAESIUM_AUTH_POLICY_FILE=/etc/caesium/policy-fixture/two-namespaces.yaml \
        -e CAESIUM_AUTH_POLICY_RELOAD_INTERVAL=1s \
        -v "${CAESIUM_CONNECTORS_SERVER_CONFIG:-{{ repo_dir }}/test/fixtures/connectors/connections.yaml}:/etc/caesium/connectors/connections.yaml:ro" \
        -e CAESIUM_CONNECTORS_ENABLED=true \
        -e CAESIUM_CONNECTORS_CONFIG_FILE=/etc/caesium/connectors/connections.yaml \
        -e TEMPORAL_TOKEN=agent-integration-connector-token \
        -e CAESIUM_AGENT_REMEDIATION_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS \
        -e CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass \
        -e MARKETING_IT_TOKEN=it-marketing-token \
        -e CAESIUM_CACHE_ENABLED=true \
        -e CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s \
        -e CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true \
        -e CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms \
        -e CAESIUM_RUN_QUEUE_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
        -e CAESIUM_FANOUT_MAX_PARTITIONS=8 \
        -e CAESIUM_CANCEL_RECONCILE_INTERVAL=2s \
        {{ local_image_ref }}:{{ tag }}-test start

# Keycloak lane (identity-and-access G1, design §12.2; docs/ci.md "Keycloak
# lane"). Keycloak owns the network namespace and publishes both ports on
# host loopback only (the realm has fixture credentials and no TLS); the
# Caesium server and every helper container join it. So the issuer
# http://127.0.0.1:8180/realms/caesium and the public base
# http://127.0.0.1:8080 are the same URLs for Caesium's back channel, the
# in-namespace Go runner and a host browser. Caesium serves the lane's own
# policy (test/testdata/keycloak/policy.yaml: the two-namespace fixture's
# namespaces plus the realm's bindings) and two jobs, one per namespace, are
# applied with the bootstrap admin key. On any failure the recipe prints
# redacted container logs, removes every lane container and exits with the
# original status; on success it leaves the lane up for a consumer
# (integration-test-keycloak, CI's ui-e2e-keycloak, ui-e2e-keycloak).
# The trap is installed before the first container starts, so a partial
# startup is cleaned up too. Keep the body free of blank lines: the env
# parity guardrail reads a recipe up to its first blank line.
integration-up-keycloak: build-stress build-test
    #!/usr/bin/env bash
    set -euo pipefail
    lane_down() {
        {{ container_cli }} rm -f {{ keycloak_runner_container }} {{ keycloak_apply_container }} {{ keycloak_server_container }} {{ keycloak_it_container }} >/dev/null 2>&1 || true
    }
    on_exit() {
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "Keycloak lane failed to start (exit $rc); redacted container output follows" >&2
            bash {{ repo_dir }}/scripts/lane-logs.sh {{ container_cli }} {{ keycloak_it_container }} {{ keycloak_server_container }} >&2
            lane_down
        fi
        exit "$rc"
    }
    trap on_exit EXIT
    lane_down
    running() {
        [ "$({{ container_cli }} inspect -f '{{{{.State.Running}}' "$1" 2>/dev/null || true)" = "true" ]
    }
    if ! {{ container_cli }} image inspect {{ keycloak_image }} >/dev/null 2>&1; then
        for attempt in 1 2 3; do
            if {{ container_cli }} pull {{ keycloak_image }}; then break; fi
            echo "Keycloak image pull attempt $attempt failed" >&2
            [ "$attempt" -eq 3 ] || sleep $((attempt * 10))
        done
    fi
    {{ container_cli }} image inspect {{ keycloak_image }} >/dev/null
    kc_ready=0
    for kc_attempt in 1 2; do
        {{ container_cli }} run -d --platform {{ platform }} --name {{ keycloak_it_container }} \
            -p 127.0.0.1:8080:8080 -p 127.0.0.1:{{ keycloak_port }}:{{ keycloak_port }} \
            -v {{ repo_dir }}/test/testdata/keycloak/caesium-realm.json:/opt/keycloak/data/import/caesium-realm.json:ro \
            -e KC_BOOTSTRAP_ADMIN_USERNAME={{ keycloak_admin_user }} \
            -e KC_BOOTSTRAP_ADMIN_PASSWORD={{ keycloak_admin_password }} \
            -e "JAVA_OPTS_KC_HEAP=-Xms256m -Xmx768m" \
            {{ keycloak_image }} start-dev --import-realm --http-port={{ keycloak_port }} --hostname=http://127.0.0.1:{{ keycloak_port }} >/dev/null
        tries=0
        until curl -fs -o /dev/null http://127.0.0.1:{{ keycloak_port }}/realms/caesium/.well-known/openid-configuration; do
            tries=$((tries + 1))
            running {{ keycloak_it_container }} || { echo "Keycloak exited before importing the caesium realm" >&2; exit 1; }
            [ "$tries" -le 180 ] || { echo "Keycloak did not serve the caesium realm within 180s" >&2; exit 1; }
            sleep 1
        done
        if python3 {{ repo_dir }}/scripts/verify-keycloak-realm.py --base-url http://127.0.0.1:{{ keycloak_port }} --realm-file {{ repo_dir }}/test/testdata/keycloak/caesium-realm.json; then
            kc_ready=1
            break
        fi
        if [ "$kc_attempt" -eq 1 ]; then
            echo "Keycloak realm groups claim verification failed on startup attempt 1; redacted Keycloak output before restart follows" >&2
            bash {{ repo_dir }}/scripts/lane-logs.sh {{ container_cli }} {{ keycloak_it_container }} >&2
            {{ container_cli }} rm -f {{ keycloak_it_container }} >/dev/null 2>&1 || true
        fi
    done
    [ "$kc_ready" -eq 1 ] || { echo "Keycloak did not serve expected realm groups claims after 2 startup attempts" >&2; exit 1; }
    {{ container_cli }} run -d --platform {{ platform }} \
        --name {{ keycloak_server_container }} \
        --network=container:{{ keycloak_it_container }} \
        --privileged \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --user 0:0 \
        -v {{ repo_dir }}/test/testdata/keycloak:/etc/caesium/keycloak-fixture:ro \
        -e CAESIUM_AUTH_POLICY_FILE=/etc/caesium/keycloak-fixture/policy.yaml \
        -e CAESIUM_AUTH_MODE=api-key \
        -e CAESIUM_AUTH_KEY_HASH_SECRET=keycloak-integration-auth-key-hash-secret-001 \
        -e CAESIUM_AUTH_REQUIRE_TLS=false \
        -e CAESIUM_AUTH_PUBLIC_BASE_URL=http://127.0.0.1:8080 \
        -e CAESIUM_AUTH_OIDC_ENABLED=true \
        -e CAESIUM_AUTH_OIDC_ISSUER_URL=http://127.0.0.1:{{ keycloak_port }}/realms/caesium \
        -e CAESIUM_AUTH_OIDC_CLIENT_ID=caesium \
        -e CAESIUM_AUTH_OIDC_CLIENT_SECRET=caesium-keycloak-lane-client-secret \
        -e CAESIUM_AUTH_GROUP_REFRESH_INTERVAL={{ keycloak_group_refresh_interval }} \
        -e CAESIUM_AUTH_GROUP_REFRESH_TIMEOUT={{ keycloak_group_refresh_timeout }} \
        -e CAESIUM_AUTH_GROUP_MAX_STALENESS={{ keycloak_group_max_staleness }} \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e CAESIUM_LOG_LEVEL=debug \
        -e CAESIUM_DATABASE_SHARDS=4 \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS \
        -e CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass \
        -e MARKETING_IT_TOKEN=it-marketing-token \
        -e CAESIUM_CACHE_ENABLED=true \
        -e CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s \
        -e CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true \
        -e CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms \
        -e CAESIUM_RUN_QUEUE_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
        -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
        -e CAESIUM_FANOUT_MAX_PARTITIONS=8 \
        -e CAESIUM_CANCEL_RECONCILE_INTERVAL=2s \
        {{ local_image_ref }}:{{ tag }}-test start >/dev/null
    admin_key=""
    tries=0
    until admin_key="$({{ container_cli }} logs {{ keycloak_server_container }} 2>&1 | awk '!found && /csk_/ { for (i = 1; i <= NF; i++) if ($i ~ /^csk_/) { print $i; found = 1; break } }' | tr -d '\r')" && [ -n "$admin_key" ]; do
        tries=$((tries + 1))
        running {{ keycloak_server_container }} || { echo "Caesium exited before printing its bootstrap admin key" >&2; exit 1; }
        [ "$tries" -le 60 ] || { echo "Caesium did not print its bootstrap admin key within 60s" >&2; exit 1; }
        sleep 1
    done
    if [ "${GITHUB_ACTIONS:-}" = "true" ]; then printf '::add-mask::%s\n' "$admin_key"; fi
    tries=0
    until curl -fs -o /dev/null http://127.0.0.1:8080/health; do
        tries=$((tries + 1))
        running {{ keycloak_server_container }} || { echo "Caesium exited during startup (OIDC discovery runs at startup)" >&2; exit 1; }
        [ "$tries" -le 120 ] || { echo "Caesium did not become healthy within 120s" >&2; exit 1; }
        sleep 1
    done
    CAESIUM_API_KEY="$admin_key" {{ container_cli }} run --rm --platform {{ platform }} \
        --name {{ keycloak_apply_container }} \
        --network=container:{{ keycloak_it_container }} \
        --entrypoint /bin/caesium \
        -e CAESIUM_API_KEY \
        -v {{ repo_dir }}/test/testdata/keycloak/jobs:/keycloak-jobs:ro \
        {{ local_image_ref }}:{{ tag }}-test job apply --path /keycloak-jobs --server http://127.0.0.1:8080
    echo "Keycloak lane is up: Caesium http://127.0.0.1:8080, Keycloak http://127.0.0.1:{{ keycloak_port }}/realms/caesium"

# Runs the TestKeycloak* scenarios against integration-up-keycloak. The trap
# is installed before startup: on failure it prints redacted logs first, then
# (always) removes every lane container, and the recipe exits with the
# original status. A run that lacks a top-level pass for any scenario in
# keycloak_required_scenarios, or that skips one, fails as hollow.
integration-test-keycloak: integration-runner
    #!/usr/bin/env bash
    set -euo pipefail
    cli_dir={{ repo_dir }}/.tmp/caesium-cli-keycloak
    log={{ repo_dir }}/.tmp/integration-test-keycloak.log
    cli_ctr=""
    on_exit() {
        rc=$?
        if [ "$rc" -ne 0 ]; then
            echo "Keycloak lane failed (exit $rc); redacted container output follows" >&2
            bash {{ repo_dir }}/scripts/lane-logs.sh {{ container_cli }} {{ keycloak_it_container }} {{ keycloak_server_container }} >&2
        fi
        [ -z "$cli_ctr" ] || {{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true
        {{ container_cli }} rm -f {{ keycloak_runner_container }} {{ keycloak_apply_container }} {{ keycloak_server_container }} {{ keycloak_it_container }} >/dev/null 2>&1 || true
        rm -rf "$cli_dir"
        exit "$rc"
    }
    trap on_exit EXIT
    just tag={{ tag }} integration-up-keycloak
    rm -rf "$cli_dir"
    mkdir -p "$cli_dir"
    cli_ctr="$({{ container_cli }} create --platform {{ platform }} {{ local_image_ref }}:{{ tag }}-test true)"
    {{ container_cli }} cp "$cli_ctr":/bin/caesium "$cli_dir/caesium"
    chmod +x "$cli_dir/caesium"
    admin_key="$({{ container_cli }} logs {{ keycloak_server_container }} 2>&1 | awk '!found && /csk_/ { for (i = 1; i <= NF; i++) if ($i ~ /^csk_/) { print $i; found = 1; break } }' | tr -d '\r')"
    [ -n "$admin_key" ] || { echo "Keycloak lane: bootstrap admin key not found in the server log" >&2; exit 1; }
    if [ "${GITHUB_ACTIONS:-}" = "true" ]; then printf '::add-mask::%s\n' "$admin_key"; fi
    rm -f "$log"
    rc=0
    CAESIUM_API_KEY="$admin_key" {{ container_cli }} run --rm --platform {{ platform }} \
        --name {{ keycloak_runner_container }} \
        --network=container:{{ keycloak_it_container }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli-keycloak/caesium \
        -e CAESIUM_API_KEY \
        -e CAESIUM_AUTH_MODE=api-key \
        -e CAESIUM_KEYCLOAK_LANE=true \
        -e CAESIUM_KEYCLOAK_URL=http://127.0.0.1:{{ keycloak_port }} \
        -e CAESIUM_KEYCLOAK_REALM=caesium \
        -e CAESIUM_KEYCLOAK_ADMIN_USER={{ keycloak_admin_user }} \
        -e CAESIUM_KEYCLOAK_ADMIN_PASSWORD={{ keycloak_admin_password }} \
        -e CAESIUM_KEYCLOAK_GROUP_REFRESH_INTERVAL={{ keycloak_group_refresh_interval }} \
        -e CAESIUM_KEYCLOAK_GROUP_MAX_STALENESS={{ keycloak_group_max_staleness }} \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh -test.run "{{ keycloak_integration_run }}"' >"$log" 2>&1 || rc=$?
    sed -E 's/(csk|css)_[A-Za-z0-9_-]+/[REDACTED_CREDENTIAL]/g' "$log"
    [ "$rc" -eq 0 ] || { echo "Keycloak lane scenarios failed (exit $rc)" >&2; exit "$rc"; }
    passes=0
    hollow=0
    for scenario in {{ keycloak_required_scenarios }}; do
        if grep -qE "^[[:space:]]*--- PASS: TestIntegrationTestSuite/${scenario} \(" "$log"; then
            passes=$((passes + 1))
        else
            echo "Keycloak lane: required scenario ${scenario} did not PASS (absent, skipped or failed)" >&2
            hollow=1
        fi
    done
    if grep -E '^[[:space:]]*--- SKIP: TestIntegrationTestSuite/TestKeycloak[A-Za-z0-9_]* \(' "$log" >&2; then
        echo "Keycloak lane: a Keycloak scenario skipped on its own lane" >&2
        hollow=1
    fi
    [ "$hollow" -eq 0 ] || { echo "Keycloak lane is hollow" >&2; exit 1; }
    echo "Keycloak lane: all $passes required Keycloak scenarios passed"

integration-down-keycloak:
    @{{ container_cli }} rm -f {{ keycloak_runner_container }} {{ keycloak_apply_container }} {{ keycloak_server_container }} {{ keycloak_it_container }} >/dev/null 2>&1 || true

# Local twin of CI's ui-e2e-keycloak: the Playwright `keycloak` project
# against integration-up-keycloak, driven from the host browser through the
# published ports. Redacted logs on failure; the lane is always torn down.
ui-e2e-keycloak:
    #!/usr/bin/env bash
    set -euo pipefail
    on_exit() {
        rc=$?
        if [ "$rc" -ne 0 ]; then
            bash {{ repo_dir }}/scripts/lane-logs.sh {{ container_cli }} {{ keycloak_it_container }} {{ keycloak_server_container }} >&2
        fi
        just tag={{ tag }} integration-down-keycloak
        exit "$rc"
    }
    trap on_exit EXIT
    just tag={{ tag }} integration-up-keycloak
    cd {{ repo_dir }}/ui
    npm ci
    npx playwright install chromium
    npm run test:e2e -- --project=keycloak

lint: builder-full
    #!/usr/bin/env bash
    set -euo pipefail
    cache_args=()
    if [ -n "${CAESIUM_GOCACHE:-}" ]; then
        mkdir -p "$CAESIUM_GOCACHE"
        cache_args+=(-v "$CAESIUM_GOCACHE:/root/.cache/go-build")
    fi
    if [ -n "${CAESIUM_GOLANGCI_LINT_CACHE:-}" ]; then
        mkdir -p "$CAESIUM_GOLANGCI_LINT_CACHE"
        cache_args+=(-v "$CAESIUM_GOLANGCI_LINT_CACHE:/root/.cache/golangci-lint")
    fi
    {{ container_cli }} run --rm --platform {{ platform }} \
        ${cache_args[@]+"${cache_args[@]}"} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }} \
        -e GOFLAGS=-buildvcs=false \
        {{ local_builder_ref }}:{{ tag }}-full \
        sh -c 'trap "chmod -R a+rX /root/.cache/go-build /root/.cache/golangci-lint 2>/dev/null || true" EXIT; \
            mkdir -p ui/dist && touch ui/dist/index.html && set -euo pipefail; \
            go fmt .; \
            go vet ./...; \
            golangci-lint run ./...'

ui-lint: builder-full
    {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }}/ui \
        {{ local_builder_ref }}:{{ tag }}-full \
        sh -c 'npm ci --prefer-offline && npm run lint'

ui-test: builder-full
    {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }}/ui \
        {{ local_builder_ref }}:{{ tag }}-full \
        sh -c 'npm ci --prefer-offline && npm test && npm run build:ci'

# Single npm ci covering lint + unit tests + production build. CI uses this
# so the two recipes above do not each reinstall node_modules.
ui-ci: builder-full
    {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }}/ui \
        {{ local_builder_ref }}:{{ tag }}-full \
        sh -c 'npm ci --prefer-offline && npm run lint && npm test && npm run build:ci'

ui-e2e-stopped-member: build
    cd ui && if [ ! -x node_modules/.bin/playwright ] || [ ! node_modules/.package-lock.json -nt package-lock.json ]; then npm ci; fi
    cd ui && npx playwright install chromium
    CAESIUM_CONTAINER_CLI={{ container_cli }} CAESIUM_CLUSTER_IMAGE={{ local_image_ref }}:{{ tag }} bash scripts/ui-stopped-member.sh

ui-e2e: build-release
    @{{ container_cli }} rm -f caesium-server >/dev/null 2>&1 || true
    bash -lc 'set -euo pipefail; \
        trap "{{ container_cli }} rm -f caesium-server >/dev/null 2>&1 || true" EXIT; \
        {{ container_cli }} run --platform {{ platform }} -d --name caesium-server -p {{ port }}:8080 \
            -v {{ sock }}:/var/run/docker.sock \
            -e DOCKER_HOST=unix:///var/run/docker.sock \
            -e CAESIUM_MANUAL_TRIGGER_API_KEY=e2e-test-key \
            -e CAESIUM_DATABASE_CONSOLE_ENABLED=true \
            -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
            -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
            -e CAESIUM_FRESHNESS_ENABLED=true \
            -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
            -e CAESIUM_RESOURCE_STATS_ENABLED=true \
            -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
            -e CAESIUM_RIGHT_SIZING_ENABLED=true \
            -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
            -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
            -e CAESIUM_CACHE_PIN_DIGESTS=true \
            -e CAESIUM_CACHE_ENABLED=true \
            -e CAESIUM_RUN_QUEUE_ENABLED=true \
            -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
            -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
            --user 0:0 {{ local_image_ref }}:{{ tag }} start >/dev/null; \
        tries=0; \
        until curl -sf http://127.0.0.1:{{ port }}/health >/dev/null; do \
            tries=$((tries + 1)); \
            if [ "$tries" -gt 30 ]; then \
                echo "Caesium did not become ready in time" >&2; \
                {{ container_cli }} logs caesium-server >&2 || true; \
                exit 1; \
            fi; \
            sleep 1; \
        done; \
        cd ui; \
        npm ci; \
        npx playwright install chromium; \
        npm run test:e2e -- --project=network-recovery'

ui-e2e-auth: build-release
    #!/usr/bin/env bash
    set -euo pipefail
    {{ container_cli }} rm -f caesium-server-auth >/dev/null 2>&1 || true
    cleanup() {
        {{ container_cli }} rm -f caesium-server-auth >/dev/null 2>&1 || true
    }
    trap cleanup EXIT
    {{ container_cli }} run --platform {{ platform }} -d --name caesium-server-auth -p {{ port }}:8080 \
        -v {{ sock }}:/var/run/docker.sock \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=e2e-test-key \
        -e CAESIUM_AUTH_MODE=api-key \
        -e CAESIUM_AUTH_KEY_HASH_SECRET=ui-e2e-auth-key-hash-secret-000001 \
        -e CAESIUM_AUTH_REQUIRE_TLS=false \
        -e CAESIUM_OPEN_LINEAGE_ENABLED=true \
        -e CAESIUM_OPEN_LINEAGE_TRANSPORT=console \
        -e CAESIUM_FRESHNESS_ENABLED=true \
        -e CAESIUM_DATA_ASSERTIONS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_ENABLED=true \
        -e CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms \
        -e CAESIUM_RIGHT_SIZING_ENABLED=true \
        -e CAESIUM_CONTRACT_ENFORCEMENT=fail \
        -e CAESIUM_CONTRACT_DEPRECATION_WINDOW={{ contract_deprecation_window }} \
        -e CAESIUM_CACHE_PIN_DIGESTS=true \
        -e CAESIUM_CACHE_ENABLED=true \
        -e CAESIUM_AGENT_REMEDIATION_ENABLED=true \
        --user 0:0 {{ local_image_ref }}:{{ tag }} start >/dev/null
    tries=0
    until node -e "fetch('http://127.0.0.1:{{ port }}/health').then((r) => process.exit(r.ok ? 0 : 1)).catch(() => process.exit(1))"; do
        tries=$((tries + 1))
        if [ "$tries" -gt 30 ]; then
            echo "Auth-enabled Caesium did not become ready in time" >&2
            {{ container_cli }} logs caesium-server-auth >&2 || true
            exit 1
        fi
        sleep 1
    done
    admin_key=""
    tries=0
    until admin_key="$({{ container_cli }} logs caesium-server-auth 2>&1 | awk '/csk_/ { for (i = 1; i <= NF; i++) if ($i ~ /^csk_/) { print $i; exit } }')" && [ -n "$admin_key" ]; do
        tries=$((tries + 1))
        if [ "$tries" -gt 30 ]; then
            echo "Auth bootstrap admin key did not appear in server logs" >&2
            {{ container_cli }} logs caesium-server-auth >&2 || true
            exit 1
        fi
        sleep 1
    done
    cd ui
    npm ci
    npx playwright install chromium
    CAESIUM_E2E_AUTH_ADMIN_KEY="$admin_key" npm run test:e2e -- --project=auth

helm-lint:
    helm lint ./helm/caesium

helm-template:
    helm template caesium ./helm/caesium --values ./helm/caesium/ci/test-values.yaml

helm-test:
    helm test caesium --timeout 120s

# Issue #493: replace every StatefulSet pod on retained PVCs, prove the pod IP
# really changed, and assert the replacement rejoins the dqlite cluster with its
# data and prior runs intact. Creates and deletes its own kind cluster.
helm-pod-replacement-test: build-release
    #!/usr/bin/env bash
    set -euo pipefail
    for cmd in kind kubectl helm curl python3; do
        command -v "$cmd" >/dev/null || { echo "required command not found: $cmd" >&2; exit 1; }
    done
    artifacts="{{ replacement_artifacts }}"
    # This directory is wiped; never let a stray env var point it somewhere real.
    case "$artifacts" in
        /*/*/*) ;;
        *) echo "refusing to clear CAESIUM_REPLACEMENT_ARTIFACTS=$artifacts (want an absolute path at least three levels deep)" >&2; exit 1 ;;
    esac
    rm -rf "$artifacts"
    mkdir -p "$artifacts"
    id="${CAESIUM_REPLACEMENT_ID:-rp-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:20])')}"
    CAESIUM_REPLACEMENT_ID="$id" \
    CAESIUM_REPLACEMENT_ARTIFACTS="$artifacts" \
    CAESIUM_REPLACEMENT_IMAGE="{{ local_image_ref }}:{{ tag }}" \
    CAESIUM_REPLACEMENT_KIND_IMAGE="{{ robustness_kind_image }}" \
    CAESIUM_REPLACEMENT_TASK_IMAGE="{{ robustness_task_image }}" \
        bash scripts/helm-pod-replacement.sh

# --------------------------------------------------------------------------
# Early-evidence lane (distributed-testing G3).
#
#   just early-evidence          full lane + evidence validation
#   just robustness-test         three-node owner-crash regression only
#   just integration-test-sql-budget   E5's SQL-work budget only
#   just check-evidence          re-validate already collected fragments
#
# CANDIDATE_SHA (default: HEAD) is the candidate identity in the report.
# CAESIUM_SKIP_IMAGE_BUILD=true consumes preloaded images, as the other CI
# integration lanes do. Promotion of this lane into ci-ok / required checks is
# deliberately NOT wired here; that is a separate step.
# --------------------------------------------------------------------------

# Compiled `./test/robustness` runner plus the candidate CLI. The subpackage
# tests are NOT in the precompiled ./test binary, so this image builds them
# explicitly with -tags=integration.
robustness-runner: validate-platform
    #!/usr/bin/env bash
    set -euo pipefail
    if [ "{{ skip_image_build }}" = "true" ]; then
        {{ container_cli }} image inspect {{ local_robustness_ref }}:{{ tag }} >/dev/null
        echo "Using preloaded {{ local_robustness_ref }}:{{ tag }}"
        exit 0
    fi
    just tag={{ tag }} build-release
    {{ container_cli }} build --platform {{ platform }} \
        --build-arg BUILDER_IMAGE={{ local_builder_ref }}:{{ tag }} \
        --build-arg CAESIUM_IMAGE={{ local_image_ref }}:{{ tag }} \
        --target robustness \
        -t {{ local_robustness_ref }}:{{ tag }} \
        -f build/Dockerfile.robustness .

robustness-test: robustness-runner
    #!/usr/bin/env bash
    set -euo pipefail
    for cmd in kind kubectl helm python3; do
        command -v "$cmd" >/dev/null || { echo "required command not found: $cmd" >&2; exit 1; }
    done
    artifacts="{{ robustness_artifacts }}"
    # This directory is wiped; never let a stray env var point it somewhere real.
    case "$artifacts" in
        /*/*/*) ;;
        *) echo "refusing to clear CAESIUM_ROBUSTNESS_ARTIFACTS=$artifacts (want an absolute path at least three levels deep)" >&2; exit 1 ;;
    esac
    rm -rf "$artifacts"
    mkdir -p "$artifacts" "{{ evidence_dir }}"
    id="${CAESIUM_ROBUSTNESS_ID:-rb-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:20])')}"
    {{ container_cli }} pull --platform {{ platform }} {{ robustness_kind_image }}
    {{ container_cli }} pull --platform {{ platform }} {{ robustness_task_image }}
    status=0
    CANDIDATE_SHA="{{ candidate_sha }}" \
    CAESIUM_ROBUSTNESS_ID="$id" \
    CAESIUM_ROBUSTNESS_ARTIFACTS="$artifacts" \
    CAESIUM_ROBUSTNESS_IMAGE="{{ local_robustness_ref }}:{{ tag }}" \
    CAESIUM_ROBUSTNESS_SERVER_IMAGE="{{ local_image_ref }}:{{ tag }}" \
    CAESIUM_ROBUSTNESS_KIND_IMAGE="{{ robustness_kind_image }}" \
    CAESIUM_ROBUSTNESS_TASK_IMAGE="{{ robustness_task_image }}" \
        bash scripts/robustness.sh || status=$?
    # Strip the run's generated internal token and kubeconfigs before anything
    # uploads this directory.
    python3 scripts/collect-evidence.py redact --artifacts "$artifacts" || true
    if ! python3 scripts/collect-evidence.py robustness \
            --artifacts "$artifacts" \
            --candidate-sha "{{ candidate_sha }}" \
            --out "{{ evidence_dir }}/robustness.json"; then
        echo "robustness evidence could not be collected from $artifacts" >&2
        if [ "$status" -eq 0 ]; then status=1; fi
    fi
    exit "$status"

# F3 seeded single-host soak (scripts/soak-tests.sh): an owned four-node kind
# cluster, three persistent members, the seeded plan for <profile> (short |
# nightly). The harness builds the candidate and runner from this clean
# checkout itself. The record lands in $CAESIUM_LANE_EVIDENCE_DIR/soak
# (soak.json, fault-schedule.jsonl, records/, samples/, containers/, logs/).
# mode=advisory (the nightly) records the verdict -- pass, fail or blocked --
# and exits 0, because the soak is known-failing on the F3 findings
# #598-#603; mode=enforcing requires `pass`. A missing or incomplete record is
# a harness error and fails in both modes. Reproduce a recorded plan with
# CAESIUM_SOAK_SEED=<soak.json seed>; CAESIUM_SOAK_DURATION overrides the
# profile's schedule budget. Hold the host Docker lane lock locally.
soak-tests profile="short" mode="advisory": lane-candidate-check
    #!/usr/bin/env bash
    set -euo pipefail
    case "{{ profile }}" in short|nightly) ;; *) echo "profile must be short or nightly" >&2; exit 2 ;; esac
    case "{{ mode }}" in advisory|enforcing) ;; *) echo "mode must be advisory or enforcing" >&2; exit 2 ;; esac
    lane="{{ lane_evidence_dir }}/soak"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane"
    status=0
    CAESIUM_SOAK_ARTIFACTS="$lane" CAESIUM_SOAK_PROFILE="{{ profile }}" \
        bash scripts/soak-tests.sh || status=$?
    echo "soak-tests: scripts/soak-tests.sh exit $status"
    # The kubeconfig names a deleted cluster; never let it reach an upload.
    rm -f "$lane"/kubeconfig* "$lane/internal-token.txt"
    result="$(python3 scripts/soak-report.py result --artifacts "$lane")"
    python3 -c 'import json, sys; r = json.load(open(sys.argv[1])); print("soak-tests: result=%s profile=%s seed=%s (%s) failed_gates=%s" % (r.get("result"), r.get("profile"), r.get("seed"), r.get("seed_source"), ",".join(r.get("failed_gates") or []) or "none")); print("soak-tests: detail: %s" % (r.get("detail") or "")[:2000])' "$lane/soak.json" || true
    case "$result" in
        pass)
            exit 0
            ;;
        fail|blocked)
            if [ "{{ mode }}" = "advisory" ]; then
                echo "soak-tests: advisory mode; the $result verdict above is recorded, not enforced (known findings #598-#603)"
                exit 0
            fi
            exit 1
            ;;
        *)
            echo "soak-tests: no verdict was recorded (result=$result); the harness did not complete" >&2
            exit 1
            ;;
    esac

# E5's SQL-work budget against the existing `integration-up` server. The full
# sharded suite still runs this scenario in the `integration` lane; this focused
# recipe exists so the scenario emits scenario evidence with an observed
# topology/mode/flag set and a retained /metrics counter artifact.
integration-test-sql-budget: integration-runner
    #!/usr/bin/env bash
    set -euo pipefail
    just tag={{ tag }} integration-up
    out="{{ evidence_dir }}/sql-budget"
    rm -rf "$out"
    mkdir -p "$out"
    cli_dir={{ repo_dir }}/.tmp/caesium-cli
    rm -rf "$cli_dir"
    mkdir -p "$cli_dir"
    cli_ctr=$({{ container_cli }} create --platform {{ platform }} {{ local_image_ref }}:{{ tag }}-test true)
    trap '{{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true; rm -rf "$cli_dir"; {{ container_cli }} rm -f {{ it_container }} >/dev/null 2>&1 || true' EXIT
    {{ container_cli }} cp "$cli_ctr":/bin/caesium "$cli_dir/caesium"
    chmod +x "$cli_dir/caesium"
    {{ container_cli }} rm -f "$cli_ctr" >/dev/null 2>&1 || true
    status=0
    # The test image starts dockerd before caesium; wait for /health here so a
    # slow daemon start reads as a setup failure, not a budget failure.
    if ! {{ container_cli }} run --rm --platform {{ platform }} \
            --network=container:{{ it_container }} \
            {{ integration_runner_image }} \
            sh -c 'for _ in $(seq 1 90); do \
                     wget -q -O /dev/null http://127.0.0.1:{{ port }}/health && exit 0; \
                     sleep 2; \
                   done; exit 1'; then
        echo "caesium server did not become ready; logs:" >&2
        {{ container_cli }} logs {{ it_container }} 2>&1 | tail -n 100 >&2 || true
        exit 1
    fi
    {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -v {{ sock }}:/var/run/docker.sock \
        -e CAESIUM_CLI_PATH={{ bld_dir }}/.tmp/caesium-cli/caesium \
        -e CAESIUM_EVENT_INGEST_API_KEY={{ event_ingest_api_key }} \
        -e DOCKER_HOST=unix:///var/run/docker.sock \
        --network=container:{{ it_container }} \
        -w {{ bld_dir }} \
        {{ integration_runner_image }} \
        sh -c 'sh scripts/integration-test.sh -test.run "{{ sql_budget_run }}"' \
        2>&1 | tee "$out/statement-budget.log" || status=1
    # Independent counter artifact, scraped from the same live server.
    {{ container_cli }} run --rm --platform {{ platform }} \
        --network=container:{{ it_container }} \
        {{ integration_runner_image }} \
        wget -q -O - "http://127.0.0.1:{{ port }}/metrics" >"$out/metrics.prom" || status=1
    {{ container_cli }} logs {{ it_container }} >"$out/server.log" 2>&1 || true
    # Fail closed rather than aborting before the evidence is collected: an
    # absent inspect leaves collect-evidence with nothing to read.
    {{ container_cli }} inspect {{ it_container }} >"$out/server-inspect.json" || status=1
    image_id=$({{ container_cli }} image inspect --format '{{ "{{.Id}}" }}' {{ local_image_ref }}:{{ tag }}-test)
    if ! python3 scripts/collect-evidence.py sql-work-budget \
            --inspect "$out/server-inspect.json" \
            --metrics "$out/metrics.prom" \
            --log "$out/statement-budget.log" \
            --candidate-sha "{{ candidate_sha }}" \
            --server-image-id "$image_id" \
            --out "{{ evidence_dir }}/sql-budget.json"; then
        echo "SQL-work-budget evidence could not be collected from $out" >&2
        if [ "$status" -eq 0 ]; then status=1; fi
    fi
    if [ "$status" -ne 0 ]; then
        echo "SQL-work budget failed; caesium server logs:"
        tail -n 200 "$out/server.log" || true
    fi
    exit "$status"

# Merge the lane fragments and fail closed on a missing artifact, a missing or
# skipped scenario, a disabled gate, wrong topology/mode/flags, a wrong
# candidate identity or absent fault evidence.
check-evidence:
    #!/usr/bin/env bash
    set -euo pipefail
    python3 scripts/collect-evidence.py report \
        --out "{{ evidence_dir }}/evidence.json" \
        "{{ evidence_dir }}/sql-budget.json" \
        "{{ evidence_dir }}/robustness.json"
    python3 scripts/check-test-evidence.py \
        --manifest test/contracts/scenarios.json \
        --report "{{ evidence_dir }}/evidence.json" \
        --require early \
        --strict

early-evidence: integration-test-sql-budget robustness-test check-evidence

# --------------------------------------------------------------------------
# System-suite lanes (distributed-testing G6). Each recipe runs one complete
# suite, reduces its own artifacts to scenario evidence with
# scripts/collect-lane-evidence.py and validates that report against the
# committed manifest with check-test-evidence.py --require <gate> --strict.
# Artifacts land under $CAESIUM_LANE_EVIDENCE_DIR/<lane>/ (default
# .tmp/lane-evidence/<lane>/); `evidence.json` there is the lane report that
# CI uploads and `ci-ok` re-validates.
#
#   merge-blocking candidates (W8 decision record order of retention):
#     just lifecycle-standalone  F4 v0.1.0 -> candidate single-node upgrade
#     just generated-fuzz        C2 native fuzzing, short mode
#     just generated-oracles     C3 checker-strength mutation validator
#     just coverage-ratchets     G2 coverage collection against the ratchets
#   nightly set (workflow_dispatch now; scheduled by G4 later):
#     just core-robustness       B3 fenced TestCore (demoted: over the budget)
#     just lifecycle-cluster     F2 persistent three-voter qualification
#     just console-recovery      D3 console journey across an owner crash
#     just performance-gate      E4 performance gate (advisory until the
#                                 runner is calibrated)
#
# Every recipe needs a clean, committed candidate: CANDIDATE_SHA (default
# HEAD) must be HEAD. Hold the host Docker lane lock for any local run.
# --------------------------------------------------------------------------

lane_evidence_dir := env("CAESIUM_LANE_EVIDENCE_DIR", repo_dir + "/.tmp/lane-evidence")
fuzz_seconds := env("CAESIUM_FUZZ_SECONDS", "10s")
lifecycle_prev_image := env("CAESIUM_LIFECYCLE_PREV_IMAGE", "caesiumcloud/caesium:v0.1.0")
lifecycle_kind_image := env("CAESIUM_LIFECYCLE_KIND_IMAGE", "kindest/node:v1.37.0")

# Refuse to run a lane anywhere but a clean checkout of the named candidate.
lane-candidate-check:
    #!/usr/bin/env bash
    set -euo pipefail
    head="$(git rev-parse HEAD)"
    if [ "{{ candidate_sha }}" != "$head" ]; then
        echo "CANDIDATE_SHA {{ candidate_sha }} is not this checkout's HEAD $head" >&2
        exit 2
    fi
    if [ -n "$(git status --porcelain)" ]; then
        git status --porcelain | head -40 >&2
        echo "system-suite lanes need a clean, committed candidate" >&2
        exit 2
    fi

# Server image built with the `testfault` tag (B2's durable-event hook), on top
# of the release and runner images. Only the nightly core lane deploys it.
robustness-instrumented: robustness-runner
    {{ container_cli }} build --platform {{ platform }} \
        --build-arg BUILDER_IMAGE={{ local_builder_ref }}:{{ tag }} \
        --build-arg CAESIUM_IMAGE={{ local_image_ref }}:{{ tag }} \
        --target instrumented-server \
        -t {{ local_image_ref }}:{{ tag }}-testfault \
        -f build/Dockerfile.robustness .

# B3 fenced core suite (nightly; demoted from the merge budget by measurement).
# Set CAESIUM_ROBUSTNESS_INSTRUMENTED_IMAGE (see robustness-instrumented) to add
# the durable-event crash subtest that gate nightly-core requires.
core-robustness gate="nightly-core": lane-candidate-check
    #!/usr/bin/env bash
    set -euo pipefail
    lane="{{ lane_evidence_dir }}/core-robustness"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane"
    status=0
    # robustness-test also writes an owner-crash fragment; keep it inside this
    # lane's directory so the early-evidence fragments are never overwritten.
    CAESIUM_ROBUSTNESS_RUN='^TestCore$' \
    CAESIUM_EVIDENCE_DIR="$lane/harness" \
    CAESIUM_ROBUSTNESS_ARTIFACTS="$lane/robustness" \
        just tag={{ tag }} robustness-test || status=$?
    if ! python3 scripts/collect-lane-evidence.py core \
            --artifacts "$lane/robustness" \
            --candidate-sha "{{ candidate_sha }}" \
            --out "$lane/core.json"; then
        echo "core-robustness: evidence could not be collected" >&2
        status=1
    fi
    python3 scripts/collect-lane-evidence.py report --gate "{{ gate }}" \
        --out "$lane/evidence.json" "$lane/core.json" || status=1
    python3 scripts/check-test-evidence.py --manifest test/contracts/scenarios.json \
        --report "$lane/evidence.json" --require "{{ gate }}" --strict || status=1
    exit "$status"

# F4 single-node previous-release upgrade qualification. Locally the harness
# builds the candidate itself from this clean checkout (built-by-this-run).
# CI instead supplies the release image its `images` job built from the same
# commit, sets CAESIUM_LIFECYCLE_ALLOW_UNVERIFIED_IMAGE=1 (recorded by the
# script) and passes the producer-recorded image id as
# CAESIUM_LIFECYCLE_EXPECTED_IMAGE_ID; the collector fails the row unless the
# qualified image is exactly that one.
lifecycle-standalone: lane-candidate-check
    #!/usr/bin/env bash
    set -euo pipefail
    lane="{{ lane_evidence_dir }}/lifecycle-standalone"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane/artifacts"
    sha="{{ candidate_sha }}"
    candidate="${CAESIUM_LIFECYCLE_CANDIDATE_IMAGE:-caesiumcloud/caesium:$sha}"
    expected="${CAESIUM_LIFECYCLE_EXPECTED_IMAGE_ID:-}"
    if [ "${CAESIUM_LIFECYCLE_ALLOW_UNVERIFIED_IMAGE:-0}" = "1" ] && [ -z "$expected" ]; then
        echo "an overridden (supplied) candidate needs CAESIUM_LIFECYCLE_EXPECTED_IMAGE_ID from its producer" >&2
        exit 2
    fi
    id="${CAESIUM_LIFECYCLE_ID:-lifecycle-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:12])')}"
    status=0
    CANDIDATE_SHA="$sha" \
    CAESIUM_LIFECYCLE_ID="$id" \
    CAESIUM_LIFECYCLE_ARTIFACTS="$lane/artifacts" \
    CAESIUM_LIFECYCLE_PREV_IMAGE="{{ lifecycle_prev_image }}" \
    CAESIUM_LIFECYCLE_CANDIDATE_IMAGE="$candidate" \
        bash scripts/lifecycle-tests.sh || status=$?
    args=()
    if [ -n "$expected" ]; then args+=(--expected-image-id "$expected"); fi
    if ! python3 scripts/collect-lane-evidence.py lifecycle --mode standalone \
            --artifacts "$lane/artifacts" --candidate-sha "$sha" ${args[@]+"${args[@]}"} \
            --out "$lane/lifecycle.json"; then
        echo "lifecycle-standalone: evidence could not be collected" >&2
        status=1
    fi
    python3 scripts/collect-lane-evidence.py report --gate lifecycle \
        --out "$lane/evidence.json" "$lane/lifecycle.json" || status=1
    python3 scripts/check-test-evidence.py --manifest test/contracts/scenarios.json \
        --report "$lane/evidence.json" --require lifecycle --strict || status=1
    exit "$status"

# C2 native fuzz targets in short mode (CAESIUM_FUZZ_SECONDS per target,
# default 10s) plus the -race renewal repeat matrix, inside builder-full.
# Pass the loaded builder explicitly; never retag a shared latest-full image.
generated-fuzz: lane-candidate-check builder-full
    #!/usr/bin/env bash
    set -euo pipefail
    lane="{{ lane_evidence_dir }}/generated-fuzz"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane/fuzz"
    builder="{{ local_builder_ref }}:{{ tag }}-full"
    builder_id="$({{ container_cli }} image inspect --format '{{ "{{.Id}}" }}' "$builder")"
    echo "{{ candidate_sha }}" >"$lane/fuzz/candidate-sha.txt"
    # CAESIUM_FUZZ_GOCACHE names a Go build/fuzz cache kept between runs (CI
    # restores it with actions/cache). Go's cache is content-addressed: a
    # stale entry can only miss, never stand in for changed source. The
    # script's GOCACHE is $CAESIUM_FUZZ_ARTIFACT_DIR/gocache.
    seed="${CAESIUM_FUZZ_GOCACHE:-}"
    if [ -n "$seed" ] && [ -d "$seed" ]; then
        mv "$seed" "$lane/fuzz/gocache"
    fi
    status=0
    CAESIUM_BUILDER_IMAGE="$builder_id" \
    CAESIUM_FUZZ_SECONDS="{{ fuzz_seconds }}" \
    CAESIUM_FUZZ_ARTIFACT_DIR="$lane/fuzz" \
        sh scripts/fuzz-tests.sh || status=$?
    # The container writes as root; on a Linux host hand the artifacts back to
    # this user before touching them.
    {{ container_cli }} run --rm --platform {{ platform }} -v "$lane/fuzz:/fuzz-artifacts" "$builder" \
        chown -R "$(id -u):$(id -g)" /fuzz-artifacts || status=1
    # The GOCACHE is large and not evidence (the exported corpus is): keep it
    # for the next run when asked to, otherwise drop it.
    if [ -n "$seed" ]; then
        rm -rf "$seed"
        mv "$lane/fuzz/gocache" "$seed" || status=1
    else
        rm -rf "$lane/fuzz/gocache"
    fi
    if ! python3 scripts/collect-lane-evidence.py generated \
            --fuzz-dir "$lane/fuzz" \
            --candidate-sha "{{ candidate_sha }}" --builder-image-id "$builder_id" \
            --out "$lane/fuzz.json"; then
        echo "generated-fuzz: evidence could not be collected" >&2
        status=1
    fi
    python3 scripts/collect-lane-evidence.py report --gate generated-fuzz \
        --out "$lane/evidence.json" "$lane/fuzz.json" || status=1
    python3 scripts/check-test-evidence.py --manifest test/contracts/scenarios.json \
        --report "$lane/evidence.json" --require generated-fuzz --strict || status=1
    exit "$status"

# C3 checker-strength validator: candidate probes plus eight known-bad
# mutations in an isolated clone, inside builder-full (bash and python3 are
# added to the container for the validator's own tooling).
generated-oracles: lane-candidate-check builder-full
    #!/usr/bin/env bash
    set -euo pipefail
    lane="{{ lane_evidence_dir }}/generated-oracles"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane"
    builder="{{ local_builder_ref }}:{{ tag }}-full"
    builder_id="$({{ container_cli }} image inspect --format '{{ "{{.Id}}" }}' "$builder")"
    status=0
    {{ container_cli }} run --rm --platform {{ platform }} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }} \
        -e ORACLE_TEST_TIMEOUT_SECONDS \
        "$builder" \
        sh -c 'apk add --no-cache bash python3 >/dev/null && git config --global --add safe.directory "*" && bash scripts/validate-test-oracles.sh' \
        2>&1 | tee "$lane/oracles.log" || status=1
    if ! python3 scripts/collect-lane-evidence.py generated \
            --oracle-log "$lane/oracles.log" \
            --candidate-sha "{{ candidate_sha }}" --builder-image-id "$builder_id" \
            --out "$lane/oracles.json"; then
        echo "generated-oracles: evidence could not be collected" >&2
        status=1
    fi
    python3 scripts/collect-lane-evidence.py report --gate generated-oracles \
        --out "$lane/evidence.json" "$lane/oracles.json" || status=1
    python3 scripts/check-test-evidence.py --manifest test/contracts/scenarios.json \
        --report "$lane/evidence.json" --require generated-oracles --strict || status=1
    exit "$status"

generated-tests: generated-oracles generated-fuzz

# G2 coverage collection against scripts/coverage-ratchet.json. The changed
# Go paths come from CAESIUM_COVERAGE_CHANGED_PATHS (CI writes them from the
# event's base) or, locally, the script's own merge-base with master.
coverage-ratchets: lane-candidate-check builder
    #!/usr/bin/env bash
    set -euo pipefail
    lane="{{ lane_evidence_dir }}/coverage-ratchets"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane/artifacts"
    sha="{{ candidate_sha }}"
    id="${CAESIUM_COVERAGE_ID:-cov-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:12])')}"
    status=0
    CANDIDATE_SHA="$sha" \
    CAESIUM_COVERAGE_ID="$id" \
    CAESIUM_COVERAGE_ARTIFACTS="$lane/artifacts" \
    CAESIUM_BUILDER_IMAGE="${CAESIUM_BUILDER_IMAGE:-{{ local_builder_ref }}:{{ tag }}}" \
        bash scripts/integration-coverage.sh collect || status=$?
    if ! python3 scripts/collect-lane-evidence.py coverage \
            --report "$lane/artifacts/report.json" --candidate-sha "$sha" \
            --out "$lane/coverage.json"; then
        echo "coverage-ratchets: evidence could not be collected" >&2
        status=1
    fi
    python3 scripts/collect-lane-evidence.py report --gate coverage \
        --out "$lane/evidence.json" "$lane/coverage.json" || status=1
    python3 scripts/check-test-evidence.py --manifest test/contracts/scenarios.json \
        --report "$lane/evidence.json" --require coverage --strict || status=1
    exit "$status"

# F2 persistent three-voter cluster qualification (nightly). Cluster mode
# always builds and archive-verifies its own candidate from this checkout.
lifecycle-cluster: lane-candidate-check
    #!/usr/bin/env bash
    set -euo pipefail
    lane="{{ lane_evidence_dir }}/lifecycle-cluster"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane/artifacts"
    sha="{{ candidate_sha }}"
    id="${CAESIUM_LIFECYCLE_ID:-lifecycle-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:12])')}"
    # Cluster mode refuses an artifact directory inside the candidate checkout.
    work="$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/caesium-$id.XXXXXX")"
    status=0
    CANDIDATE_SHA="$sha" \
    CAESIUM_LIFECYCLE_MODE=cluster \
    CAESIUM_LIFECYCLE_ID="$id" \
    CAESIUM_LIFECYCLE_ARTIFACTS="$work" \
    CAESIUM_LIFECYCLE_CANDIDATE_IMAGE="caesiumcloud/caesium:$sha" \
    CAESIUM_LIFECYCLE_KIND_IMAGE="{{ lifecycle_kind_image }}" \
        bash scripts/lifecycle-tests.sh || status=$?
    # Keep the qualification and its observations; image archives, the
    # compiled runner and kubeconfigs are neither evidence nor uploadable.
    tar -C "$work" --exclude='*.tar' --exclude='kubeconfig*' --exclude='lifecycle.test' -cf - . \
        | tar -C "$lane/artifacts" -xf - || status=1
    rm -rf "$work"
    if ! python3 scripts/collect-lane-evidence.py lifecycle --mode cluster \
            --artifacts "$lane/artifacts" --candidate-sha "$sha" \
            --out "$lane/lifecycle.json"; then
        echo "lifecycle-cluster: evidence could not be collected" >&2
        status=1
    fi
    python3 scripts/collect-lane-evidence.py report --gate nightly-cluster-lifecycle \
        --out "$lane/evidence.json" "$lane/lifecycle.json" || status=1
    python3 scripts/check-test-evidence.py --manifest test/contracts/scenarios.json \
        --report "$lane/evidence.json" --require nightly-cluster-lifecycle --strict || status=1
    exit "$status"

# D3 console journey (nightly): B1's TestOwnerCrash on a kept kind cluster,
# then the Playwright `cluster-recovery` project against it. The cluster is
# always deleted afterwards; deletion never replaces the result.
console-recovery: lane-candidate-check robustness-runner
    #!/usr/bin/env bash
    set -euo pipefail
    for cmd in kind kubectl helm python3 npx; do
        command -v "$cmd" >/dev/null || { echo "required command not found: $cmd" >&2; exit 1; }
    done
    lane="{{ lane_evidence_dir }}/console-recovery"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane/robustness"
    art="$lane/robustness"
    sha="{{ candidate_sha }}"
    id="${CAESIUM_ROBUSTNESS_ID:-rb-d3-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:12])')}"
    cleanup() {
        if [ -f "$art/owned-clusters.txt" ]; then
            while read -r name; do
                [ -n "$name" ] && kind delete cluster --name "$name" >/dev/null 2>&1 || true
            done <"$art/owned-clusters.txt"
        fi
        kind delete cluster --name "$id" >/dev/null 2>&1 || true
    }
    trap cleanup EXIT
    {{ container_cli }} pull --platform {{ platform }} {{ robustness_kind_image }}
    {{ container_cli }} pull --platform {{ platform }} {{ robustness_task_image }}
    status=0
    CANDIDATE_SHA="$sha" \
    CAESIUM_ROBUSTNESS_KEEP_CLUSTER=1 \
    CAESIUM_ROBUSTNESS_ID="$id" \
    CAESIUM_ROBUSTNESS_ARTIFACTS="$art" \
    CAESIUM_ROBUSTNESS_IMAGE="{{ local_robustness_ref }}:{{ tag }}" \
    CAESIUM_ROBUSTNESS_SERVER_IMAGE="{{ local_image_ref }}:{{ tag }}" \
    CAESIUM_ROBUSTNESS_KIND_IMAGE="{{ robustness_kind_image }}" \
    CAESIUM_ROBUSTNESS_TASK_IMAGE="{{ robustness_task_image }}" \
        bash scripts/robustness.sh || status=$?
    pw=99
    if [ "$status" -eq 0 ]; then
        secret="$(python3 -c 'import secrets; print(secrets.token_hex(24))')"
        pw=0
        (cd ui && npm ci --prefer-offline >/dev/null && \
            CAESIUM_ROBUSTNESS_ID="$id" \
            CAESIUM_ROBUSTNESS_ARTIFACTS="$art" \
            CAESIUM_ROBUSTNESS_TASK_IMAGE="caesium-robustness-task:$id" \
            CAESIUM_ROBUSTNESS_SERVER_IMAGE="{{ local_image_ref }}:$sha" \
            CAESIUM_AUTH_KEY_HASH_SECRET="$secret" \
            npx playwright test --project=cluster-recovery e2e/cluster-recovery.spec.ts) || pw=$?
        echo "console-recovery: Playwright exit $pw"
        [ "$pw" -eq 0 ] || status=1
    else
        echo "console-recovery: the owner-crash precondition failed; the journey did not run" >&2
    fi
    python3 scripts/collect-evidence.py redact --artifacts "$art" || true
    if ! python3 scripts/collect-lane-evidence.py console \
            --artifacts "$art" --candidate-sha "$sha" --playwright-exit "$pw" \
            --out "$lane/console.json"; then
        echo "console-recovery: evidence could not be collected" >&2
        status=1
    fi
    python3 scripts/collect-lane-evidence.py report --gate nightly-console \
        --out "$lane/evidence.json" "$lane/console.json" || status=1
    python3 scripts/check-test-evidence.py --manifest test/contracts/scenarios.json \
        --report "$lane/evidence.json" --require nightly-console --strict || status=1
    exit "$status"

# E4 performance gate (nightly). Defaults reproduce the calibrated settings
# (closed-baseline, 10 repeats, load + benchmarks + browser + bundle).
# CAESIUM_PERF_BASE_SHA defaults to the candidate: a same-code A/A control that
# still judges the candidate against the fixed baseline. mode=advisory keeps
# the evidence and records the verdict (including the fixed baseline's
# refusal on an uncalibrated runner) without failing; mode=enforcing requires
# the e4 row to pass the nightly-performance gate. A missing gate record or
# unreadable evidence fails in both modes.
performance-gate mode="advisory": lane-candidate-check
    #!/usr/bin/env bash
    set -euo pipefail
    case "{{ mode }}" in advisory|enforcing) ;; *) echo "mode must be advisory or enforcing" >&2; exit 2 ;; esac
    lane="{{ lane_evidence_dir }}/performance-gate"
    case "$lane" in /*/*/*) ;; *) echo "refusing to clear $lane" >&2; exit 1 ;; esac
    rm -rf "$lane"
    mkdir -p "$lane/artifacts"
    sha="{{ candidate_sha }}"
    id="${CAESIUM_PERF_ID:-perf-$(python3 -c 'import uuid; print(uuid.uuid4().hex[:12])')}"
    status=0
    CAESIUM_PERF_ID="$id" \
    CAESIUM_PERF_ARTIFACTS="$lane/artifacts" \
    CAESIUM_PERF_BASE_SHA="${CAESIUM_PERF_BASE_SHA:-$sha}" \
    CAESIUM_PERF_CANDIDATE_SHA="$sha" \
    CAESIUM_PERF_WORKLOADS="${CAESIUM_PERF_WORKLOADS:-closed-baseline}" \
    CAESIUM_PERF_REPEATS="${CAESIUM_PERF_REPEATS:-10}" \
    CAESIUM_PERF_BROWSER="${CAESIUM_PERF_BROWSER:-1}" \
    CAESIUM_PERF_BUNDLE="${CAESIUM_PERF_BUNDLE:-1}" \
        bash scripts/performance.sh || status=$?
    echo "performance-gate: scripts/performance.sh exit $status"
    collected=0
    if python3 scripts/collect-lane-evidence.py performance \
            --artifacts "$lane/artifacts" --candidate-sha "$sha" \
            --out "$lane/performance.json"; then
        collected=1
        python3 scripts/collect-lane-evidence.py report --gate nightly-performance \
            --out "$lane/evidence.json" "$lane/performance.json" || collected=0
    fi
    if [ "$collected" -ne 1 ]; then
        echo "performance-gate: no gate record or evidence was produced" >&2
        exit 1
    fi
    python3 -c 'import json, sys; row = json.load(open(sys.argv[1]))["scenarios"][0]; perf = row.get("performance") or {}; print("performance-gate: e4 row status=%s overall=%s verdicts=%s host_id=%s" % (row["status"], perf.get("overall"), perf.get("verdicts"), perf.get("host_id")))' "$lane/evidence.json"
    if [ "{{ mode }}" = "enforcing" ]; then
        python3 scripts/check-test-evidence.py --manifest test/contracts/scenarios.json \
            --report "$lane/evidence.json" --require nightly-performance --strict || status=1
        exit "$status"
    fi
    echo "performance-gate: advisory mode; the verdict above is recorded, not enforced"
    exit 0

# Run the deterministic Go benchmark ratchet (allocs/op, B/op, sql_stmts/op,
# sql_writes/op) inside the builder image and check against scripts/perf-ratchet.json.
perf-ratchet *args: builder-full
    #!/usr/bin/env bash
    set -euo pipefail
    out="{{ repo_dir }}/.tmp/perf-ratchet-bench.txt"
    mkdir -p "{{ repo_dir }}/.tmp"
    read -r pattern benchtime packages < <(python3 -c 'import json; d = json.load(open("scripts/perf-ratchet.json"))["benchmarks"]; print(d["pattern"], d.get("benchtime", "100ms"), " ".join(d["packages"]))')
    cache_args=()
    if [ -n "${CAESIUM_GOCACHE:-}" ]; then
        mkdir -p "$CAESIUM_GOCACHE"
        cache_args+=(-v "$CAESIUM_GOCACHE:/root/.cache/go-build")
    fi
    {{ container_cli }} run --rm --platform {{ platform }} \
        ${cache_args[@]+"${cache_args[@]}"} \
        -v {{ repo_dir }}:{{ bld_dir }} \
        -w {{ bld_dir }} \
        -e GOFLAGS=-buildvcs=false \
        -e PATTERN="$pattern" \
        -e BENCHTIME="$benchtime" \
        -e PACKAGES="$packages" \
        {{ local_builder_ref }}:{{ tag }}-full \
        sh -c 'set -eu; mkdir -p ui/dist && touch ui/dist/index.html && set -f; go test -run="^$" -bench="$PATTERN" -benchmem -benchtime="$BENCHTIME" -count=3 $PACKAGES' \
        | tee "$out"
    python3 scripts/check-perf-ratchet.py --ratchet scripts/perf-ratchet.json --input "$out" {{ args }}

# Run the deterministic benchmark ratchet and tighten any improved ceilings.
perf-ratchet-tighten reason:
    just tag={{ tag }} perf-ratchet --tighten --reason "{{ reason }}"

# Capture Go pprof profiles (bench or live) separately from scripts/performance.sh.
perf-profile mode="bench" *args:
    CAESIUM_PLATFORM="{{ platform }}" CAESIUM_BUILDER_IMAGE="${CAESIUM_BUILDER_IMAGE:-{{ local_builder_ref }}:{{ tag }}-full}" bash scripts/perf-profile.sh "{{ mode }}" {{ args }}

# Spin up the local dev registry and configure the cluster's containerd to
# pull from it via host.docker.internal. Idempotent. Targets Docker Desktop
# Kubernetes; other clusters (Kind, Minikube) need different wiring.
k8s-registry-up:
    @if ! kubectl cluster-info >/dev/null 2>&1; then echo "Error: Kubernetes cluster not reachable. Ensure Docker Desktop K8s or Kind is running." && exit 1; fi
    @ctx="$(kubectl config current-context)"; \
        if [ "$ctx" != "docker-desktop" ]; then \
            echo "Warning: detected context '$ctx'. This helper is verified on Docker Desktop. Other clusters may need different setup."; \
        fi
    @if ! {{ container_cli }} inspect {{ k8s_registry_name }} >/dev/null 2>&1; then \
        echo "Starting local registry on 127.0.0.1:{{ k8s_registry_port }}..."; \
        {{ container_cli }} run -d --restart=always --name {{ k8s_registry_name }} \
            -p 127.0.0.1:{{ k8s_registry_port }}:5000 registry:2 >/dev/null; \
    elif [ "$({{ container_cli }} inspect -f '{{ "{{.State.Running}}" }}' {{ k8s_registry_name }})" != "true" ]; then \
        echo "Restarting stopped local registry {{ k8s_registry_name }}..."; \
        {{ container_cli }} start {{ k8s_registry_name }} >/dev/null; \
    else \
        echo "Local registry {{ k8s_registry_name }} already running."; \
    fi
    @./scripts/k8s-registry-bypass.sh {{ k8s_registry_port }}

# Tear down the local dev registry (does not affect deployed pods).
k8s-registry-down:
    -{{ container_cli }} rm -f {{ k8s_registry_name }}

# Deploy Caesium in a distributed 3-node Raft cluster on local Kubernetes.
# Tags the image with a unique dev tag, pushes to the local registry, and
# helm-deploys with pullPolicy=Always so each invocation rolls out the freshly
# built bits. See `k8s-registry-up` for the registry/containerd wiring.
k8s-distributed: build-release k8s-registry-up
    @dev_tag="dev-$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"; \
        if ! git diff --quiet 2>/dev/null || ! git diff --cached --quiet 2>/dev/null; then \
            dev_tag="${dev_tag}-dirty-$(date +%s)"; \
        fi; \
        echo "Pushing image to local dev registry as ${dev_tag}..."; \
        {{ container_cli }} tag {{ local_image_ref }}:{{ tag }} localhost:{{ k8s_registry_port }}/{{ image }}:${dev_tag}; \
        {{ container_cli }} push localhost:{{ k8s_registry_port }}/{{ image }}:${dev_tag} >/dev/null; \
        helm upgrade --install caesium ./helm/caesium \
            --set replicaCount=3 \
            --set image.repository=host.docker.internal:{{ k8s_registry_port }}/{{ image }} \
            --set image.tag=${dev_tag} \
            --set image.pullPolicy=Always \
            --set config.extraEnv[0].name=CAESIUM_EXECUTION_MODE \
            --set config.extraEnv[0].value=distributed \
            --set config.extraEnv[1].name=CAESIUM_FRESHNESS_ENABLED \
            --set-string config.extraEnv[1].value=true \
            --set config.extraEnv[2].name=CAESIUM_CONTRACT_ENFORCEMENT \
            --set-string config.extraEnv[2].value=fail \
            --set config.extraEnv[3].name=CAESIUM_CACHE_PIN_DIGESTS \
            --set-string config.extraEnv[3].value=true \
            --set config.extraEnv[4].name=CAESIUM_RESOURCE_STATS_ENABLED \
            --set-string config.extraEnv[4].value=true \
            --set config.extraEnv[5].name=CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL \
            --set-string config.extraEnv[5].value=100ms \
            --set config.extraEnv[6].name=CAESIUM_RIGHT_SIZING_ENABLED \
            --set-string config.extraEnv[6].value=true \
            --set kubernetes.engine.enabled=true \
            --set persistence.enabled=false \
            --wait
    @echo "Caesium distributed cluster is ready."

# Stop the local Kubernetes deployment
k8s-down:
    helm uninstall caesium

# Run the Phase 0 load harness against a locally-running Caesium server.
# Expects the server to already be up (just run) and reachable at CAESIUM_LOAD_SERVER.
# Writes a JSON/markdown report to docs/load-baseline-YYYY-MM-DD.md by default.
#
# Key env vars (all have defaults):
#   CAESIUM_LOAD_SERVER        — server URL (default: http://127.0.0.1:8080)
#   CAESIUM_LOAD_JOBS          — number of synthetic jobs (default: 10)
#   CAESIUM_LOAD_FAN_OUT       — DAG fan-out width per layer (default: 4)
#   CAESIUM_LOAD_DEPTH         — DAG depth / number of layers (default: 3)
#   CAESIUM_LOAD_TASK_DURATION — per-task sleep duration (default: 1s)
#   CAESIUM_LOAD_CONCURRENCY   — runs triggered in parallel (default: 1)
#   CAESIUM_MANUAL_TRIGGER_API_KEY — API key if auth is enabled
#
load-test: builder
    #!/usr/bin/env bash
    set -euo pipefail
    # Host networking preserves localhost URLs on Linux and Docker Desktop
    # installations with host networking enabled. No daemon socket is needed.
    # Output paths are relative to the mounted checkout (absolute paths must
    # be inside {{ bld_dir }}). Configure flags with CAESIUM_LOAD_* variables.
    {{ container_cli }} run --rm --platform {{ platform }} --network host \
        -v "{{ repo_dir }}:{{ bld_dir }}" -w "{{ bld_dir }}" \
        -e CAESIUM_MANUAL_TRIGGER_API_KEY \
        {{ local_builder_ref }}:{{ tag }} go run ./test/load \
        -server "${CAESIUM_LOAD_SERVER:-http://127.0.0.1:8080}" \
        -jobs "${CAESIUM_LOAD_JOBS-10}" \
        -fan-out "${CAESIUM_LOAD_FAN_OUT-4}" \
        -depth "${CAESIUM_LOAD_DEPTH-3}" \
        -task-duration "${CAESIUM_LOAD_TASK_DURATION-1s}" \
        -concurrency "${CAESIUM_LOAD_CONCURRENCY-1}" \
        -sample-rate "${CAESIUM_LOAD_SAMPLE_RATE-5s}" \
        -timeout "${CAESIUM_LOAD_TIMEOUT-30m}" \
        -engine "${CAESIUM_LOAD_ENGINE:-docker}" \
        -image "${CAESIUM_LOAD_IMAGE:-busybox:1.38.0}" \
        -output "${CAESIUM_LOAD_OUTPUT:-}" \
        -json-output "${CAESIUM_LOAD_JSON_OUTPUT:-}"

# Port-forward to the Caesium service (run in background or separate terminal)
k8s-port-forward:
    @echo "Port-forwarding Caesium UI to http://localhost:{{ port }}..."
    kubectl port-forward service/caesium {{ port }}:8080

# View logs for all Caesium pods
k8s-logs:
    kubectl logs -l app.kubernetes.io/name=caesium --all-containers=true -f --tail=100

# Hydrate example jobs into the Kubernetes-hosted Caesium instance.
# Uses examples-k8s/ (engine: kubernetes) so the steps run as pods inside
# the cluster — the docker-engine examples in docs/examples/ would fail
# here because pods don't have access to the host Docker daemon.
k8s-hydrate:
    {{ container_cli }} run --platform {{ platform }} \
        --rm \
        --network=host \
        -v {{ repo_dir }}/docs/examples-k8s:/examples:ro \
        {{ local_image_ref }}:{{ tag }} job apply --server http://host.docker.internal:{{ port }} --path /examples

# Whether `clean-worktrees` actually deletes. Default is a dry run:
#   just clean-worktrees              # list what would go
#   just force=true clean-worktrees   # delete it
force := "false"

# Prune the agent worktrees under .claude/worktrees/.
#
# Parallel exec-plan waves leave one `git worktree` per sub-agent behind. By
# 2026-09-07 there were 18 checkouts under .claude/worktrees/ — roughly 675k
# lines of duplicated tree — long after every one of their branches had been
# squash-merged into master. Nothing removed them, because `git worktree prune`
# only drops entries whose directory is already gone.
#
# A checkout is removable when it has no uncommitted changes AND its work has
# landed on master: reachable from master (a real merge or fast-forward), a tree
# identical to master, or a merged pull request whose merged head is EXACTLY this
# checkout's HEAD. That last check is what covers this repo's squash-merge
# workflow, where a branch's commits never become master's ancestors; comparing
# against the PR's merged head (not just "a merged PR exists for this branch") is
# what stops a branch with newer, unmerged commits from being deleted.
#
# A checkout sitting exactly ON the master tip is never removable, whatever the
# other tests say: that is a freshly-branched agent that has not committed yet,
# and both "reachable from master" and "tree identical to master" match it.
#
# Everything else is reported and left alone — a live agent's lane is never
# someone else's to delete. The recipe runs from any checkout: it always operates
# on the MAIN worktree's .claude/worktrees/.
clean-worktrees:
    #!/usr/bin/env bash
    set -uo pipefail
    self="$(git -C "{{ repo_dir }}" rev-parse --show-toplevel)"
    main_wt="$(git -C "{{ repo_dir }}" worktree list --porcelain | awk '/^worktree /{print substr($0, 10); exit}')"
    cd "$main_wt" || exit 1
    git worktree prune
    have_gh=no
    command -v gh >/dev/null 2>&1 && have_gh=yes
    master_tip="$(git rev-parse master)"
    removable=0
    kept=0
    for wt in .claude/worktrees/*/; do
        [ -d "$wt" ] || continue
        dir="$(cd "$wt" && pwd)"
        if [ "$dir" = "$self" ]; then
            echo "KEEP    $wt (this checkout)"
            kept=$((kept + 1))
            continue
        fi
        branch="$(git -C "$dir" symbolic-ref --quiet --short HEAD || echo '(detached)')"
        if [ -n "$(git -C "$dir" status --porcelain)" ]; then
            echo "KEEP    $wt [$branch] uncommitted changes"
            kept=$((kept + 1))
            continue
        fi
        head="$(git -C "$dir" rev-parse HEAD)"
        if [ "$head" = "$master_tip" ]; then
            echo "KEEP    $wt [$branch] sitting on the master tip (nothing committed yet)"
            kept=$((kept + 1))
            continue
        fi
        landed=""
        if git merge-base --is-ancestor "$head" master 2>/dev/null; then
            landed="reachable from master"
        elif git diff --quiet master "$head" 2>/dev/null; then
            landed="tree identical to master"
        elif [ "$have_gh" = yes ] && [ "$branch" != "(detached)" ]; then
            merged_head="$(gh pr list --state merged --head "$branch" --limit 1 --json headRefOid --jq '.[].headRefOid' 2>/dev/null)"
            if [ -n "$merged_head" ] && [ "$merged_head" = "$head" ]; then
                landed="merged pull request at this exact HEAD"
            fi
        fi
        if [ -n "$landed" ]; then
            echo "REMOVE  $wt [$branch] ($landed)"
            removable=$((removable + 1))
            if [ "{{ force }}" = "true" ]; then
                git worktree remove --force "$dir"
            fi
        else
            echo "KEEP    $wt [$branch] not landed on master"
            kept=$((kept + 1))
        fi
    done
    echo
    if [ "{{ force }}" != "true" ]; then
        echo "dry run: $removable removable, $kept kept. Re-run with 'just force=true clean-worktrees' to delete."
    else
        echo "removed $removable worktree(s), kept $kept."
    fi

# Real Temporal 1.32.0 / CLI 1.9.1 / SDK 1.53.0 fixture self-qualification.
# This uses tracked integration-up-agent; F2 adds connector HTTP/browser routes.
connectors-fixture-check: integration-runner
    CAESIUM_CONTAINER_CLI={{ container_cli }} CAESIUM_PLATFORM={{ platform }} \
        CAESIUM_CONNECTORS_TAG={{ tag }} CAESIUM_CONNECTORS_BUILDER_IMAGE={{ local_builder_ref }}:{{ tag }}-full \
        sh scripts/connectors-fixture.sh check

# Advisory connector lane: real Temporal, public HTTP/Console, and isolated config skew.
integration-test-connectors: validate-platform
    @if [ "${CAESIUM_CONNECTORS_CI_HANDOFF:-false}" != "true" ]; then \
        CAESIUM_CONTAINER_CLI="{{ container_cli }}" CAESIUM_PLATFORM="{{ platform }}" \
            just tag="{{ tag }}" integration_runner_image="{{ integration_runner_image }}" integration-runner; \
    fi
    CANDIDATE_SHA={{ candidate_sha }} CAESIUM_CONTAINER_CLI={{ container_cli }} CAESIUM_PLATFORM={{ platform }} \
        CAESIUM_CONNECTORS_TAG={{ tag }} CAESIUM_CONNECTORS_BUILDER_IMAGE={{ local_builder_ref }}:{{ tag }}-full \
        bash scripts/connectors-test.sh
