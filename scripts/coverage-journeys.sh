#!/usr/bin/env bash
# Additional real integration journeys for integration-coverage.sh.
#
# This file is sourced by the collector, not run as a standalone command. It
# uses the already-built, immutable coverage image for each server and CLI,
# and an already-loaded full builder image only as the integration-test runner.
# It never builds or pulls images. Each lane writes into a separate raw
# GOCOVERDIR; only lanes with passing real-surface tests and clean process
# shutdown are merged into the collector's CLI/server profiles.

COVERAGE_JOURNEY_ACTIVE_IDS=()
# Image identity per ACTIVE_IDS entry (same index); empty means $IMAGE_ID.
COVERAGE_JOURNEY_ACTIVE_ID_IMAGES=()
COVERAGE_JOURNEY_BUILDER_IDS=()
COVERAGE_JOURNEY_PENDING_NAMES=()
COVERAGE_JOURNEY_PENDING_IMAGES=()
COVERAGE_JOURNEY_BUILDER_PENDING_NAMES=()
COVERAGE_JOURNEY_PREP_IDS=()
COVERAGE_JOURNEY_PREP_ID_LANES=()
COVERAGE_JOURNEY_PREP_PENDING_NAMES=()
COVERAGE_JOURNEY_PREP_PENDING_LANES=()
COVERAGE_JOURNEY_PREP_FAILED=false
COVERAGE_JOURNEY_PREP_LAST_EXIT_CODE=125
COVERAGE_JOURNEY_PREP_SIGNAL=""
COVERAGE_JOURNEY_PREP_CLEANUP_ACTIVE=false
COVERAGE_JOURNEY_PREP_SIGNAL_HANDLER_ACTIVE=false
COVERAGE_JOURNEY_PREP_POLL_INTERVAL=0.5
COVERAGE_JOURNEY_PREP_CLEANUP_POLL_LIMIT=120
COVERAGE_JOURNEY_TEMP_DIRS=()
COVERAGE_JOURNEY_SECRET_FILES=()
COVERAGE_JOURNEY_CLI_DIRS=()
COVERAGE_JOURNEY_SERVER_DIRS=()
COVERAGE_JOURNEY_GIT_TEMP_DIRS=()
COVERAGE_JOURNEY_GIT_DIR_IDENTITIES=()
COVERAGE_JOURNEY_NAMES=()
COVERAGE_JOURNEY_NAMED_ARGS=()
COVERAGE_JOURNEY_WORKER_PIDS=()
COVERAGE_JOURNEY_PARALLEL_ID_LEDGER="${COVERAGE_JOURNEY_PARALLEL_ID_LEDGER:-}"
COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER="${COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER:-}"
COVERAGE_BACKEND_PRODUCER_INPUTS=""
COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256=""
COVERAGE_BACKEND_MANIFEST_SHA256=""
COVERAGE_GIT_FIXTURE_ROOT=""
COVERAGE_GIT_HELPER_DIR=""
COVERAGE_GIT_SERVER_ID=""
COVERAGE_GIT_SERVER_NAME=""
COVERAGE_GIT_SERVER_ALIAS=""
COVERAGE_GIT_SOURCE_ID=""
COVERAGE_GIT_SOURCE_URL=""
COVERAGE_GIT_SOURCES_JSON=""
COVERAGE_GIT_TASK_IMAGE_REF=""
COVERAGE_GIT_INITIAL_COMMIT=""

stage_coverage_backend_inputs() {
  [[ "$CONTAINER_CLI" == docker ]] || { coverage_journey_fail "real cohort requires the pinned Docker daemon"; return 1; }
  local source="${CAESIUM_COVERAGE_BACKEND_INPUTS:-}"
  local staged="$ARTIFACTS/backend-producer-inputs.json"
  if [[ -z "$source" || "$source" != /* || ! -f "$source" || -L "$source" ]]; then
    coverage_journey_fail "CAESIUM_COVERAGE_BACKEND_INPUTS must name an absolute regular prereq JSON file"
    return 1
  fi
  if [[ -e "$staged" || -L "$staged" ]]; then
    coverage_journey_fail "refusing pre-existing backend prereq artifact $staged"
    return 1
  fi
  if [[ -e "$ARTIFACTS/backend-inputs.json" || -L "$ARTIFACTS/backend-inputs.json" ]]; then
    coverage_journey_fail "refusing pre-existing final backend manifest $ARTIFACTS/backend-inputs.json"
    return 1
  fi
  COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256="$(python3 - "$source" "$staged" <<'PY'
import hashlib
import json
import os
import pathlib
import sys

source, destination = map(pathlib.Path, sys.argv[1:])
try:
    data = source.read_bytes()
    value = json.loads(data)
    if not isinstance(value, dict):
        raise ValueError("prerequisite must be an object")
    descriptor = os.open(destination, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o400)
    with os.fdopen(descriptor, "wb") as staged:
        staged.write(data)
    os.chmod(destination, 0o400)
except (OSError, ValueError, json.JSONDecodeError):
    raise SystemExit("backend prerequisite could not be staged as immutable JSON")
print(hashlib.sha256(data).hexdigest())
PY
)" || {
    coverage_journey_fail "could not stage the backend producer prereq file"
    return 1
  }
  [[ "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" =~ ^[0-9a-f]{64}$ ]] || {
    coverage_journey_fail "staged backend prereq digest is invalid"
    return 1
  }
  COVERAGE_BACKEND_PRODUCER_INPUTS="$staged"
  local staged_socket
  staged_socket="$(python3 "$ROOT/scripts/coverage-journeys.py" validate-inputs --inputs "$staged" --sha256 "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256")" || return 1
  if [[ -n "${CAESIUM_SOCK:-}" && "$CAESIUM_SOCK" != "$staged_socket" ]]; then
    coverage_journey_fail "explicit socket differs from staged backend prerequisite"
    return 1
  fi
  SOCK="$staged_socket"
  export DOCKER_HOST="unix://$SOCK"
  unset DOCKER_CONTEXT DOCKER_TLS_VERIFY DOCKER_CERT_PATH DOCKER_API_VERSION
}

coverage_journey_run_local_retry() {
  local output="$RAW/journeys/local-retry" driver_log="$ARTIFACTS/journeys/local-retry-driver.log"
  local rc=0 path
  if [[ "$CONTAINER_CLI" != "docker" || -e "$output" || -L "$output" ]]; then
    coverage_journey_fail "local retry requires Docker and fresh original raw paths"
    return 1
  fi
  set +e
  python3 "$ROOT/scripts/coverage-local-retry.py" \
    --context "$PRODUCER_CONTEXT" --context-sha256 "$PRODUCER_CONTEXT_SHA256" \
    --inputs "$COVERAGE_BACKEND_PRODUCER_INPUTS" --inputs-sha256 "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" \
    --output "$output" --run >"$driver_log" 2>&1
  rc=$?
  set -e
  if [[ "$rc" -ne 0 ]]; then
    coverage_journey_log_redacted <"$driver_log" >&2 || true
    coverage_journey_fail "public no-server retry/natural drain journey refused"
    return 1
  fi
  if ! python3 "$ROOT/scripts/coverage-local-retry.py" \
    --context "$PRODUCER_CONTEXT" --context-sha256 "$PRODUCER_CONTEXT_SHA256" \
    --inputs "$COVERAGE_BACKEND_PRODUCER_INPUTS" --inputs-sha256 "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" \
    --output "$output" --validate; then
    coverage_journey_fail "local retry original process/raw/observation guards refused"
    return 1
  fi
  while IFS= read -r path; do
    [[ -n "$path" ]] && COVERAGE_JOURNEY_CLI_DIRS+=("$RAW/$path")
  done <"$output/cli-dirs.txt"
  while IFS= read -r path; do
    [[ -n "$path" ]] && COVERAGE_JOURNEY_SERVER_DIRS+=("$RAW/$path")
  done <"$output/server-dirs.txt"
  COVERAGE_JOURNEY_NAMES+=("local-retry")
}

coverage_journey_run_backends_validate() {
  local output="$1" driver_log="$2" rc="$3" path
  if [[ "$rc" -ne 0 ]]; then
    log "real backend coverage driver failed; sanitized diagnostic follows"
    coverage_journey_log_redacted <"$driver_log" >&2
    return 1
  fi
  if ! python3 "$ROOT/scripts/coverage-journeys.py" validate-backends \
    --context "$PRODUCER_CONTEXT" \
    --context-sha256 "$PRODUCER_CONTEXT_SHA256" \
    --inputs "$COVERAGE_BACKEND_PRODUCER_INPUTS" \
    --inputs-sha256 "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" \
    --output "$output" \
    --final-manifest "$ARTIFACTS/backend-inputs.json" \
    --cli-list "$RAW/journeys/backend-cli-dirs.txt" \
    --server-list "$RAW/journeys/backend-server-dirs.txt" \
    --candidate-sha "$CANDIDATE_SHA" \
    --image-id "$IMAGE_ID" \
    --builder-image-id "$BUILDER_RUN_IMAGE" \
    --platform "$PLATFORM" \
    --run-id "$ID" \
    --build-context "$BUILD_CONTEXT"; then
    coverage_journey_fail "real backend coverage provenance or raw profiles failed validation"
    return 1
  fi
  while IFS= read -r path; do
    [[ -n "$path" ]] && COVERAGE_JOURNEY_CLI_DIRS+=("$output/$path")
  done <"$RAW/journeys/backend-cli-dirs.txt"
  while IFS= read -r path; do
    [[ -n "$path" ]] && COVERAGE_JOURNEY_SERVER_DIRS+=("$output/$path")
  done <"$RAW/journeys/backend-server-dirs.txt"
  COVERAGE_BACKEND_MANIFEST_SHA256="$(python3 - "$ARTIFACTS/backend-inputs.json" <<'PY'
import hashlib
import pathlib
import sys
print(hashlib.sha256(pathlib.Path(sys.argv[1]).read_bytes()).hexdigest())
PY
)" || { coverage_journey_fail "cannot fingerprint validated backend manifest"; return 1; }
  [[ "$COVERAGE_BACKEND_MANIFEST_SHA256" =~ ^[0-9a-f]{64}$ ]] || {
    coverage_journey_fail "validated backend manifest digest is invalid"
    return 1
  }
  COVERAGE_JOURNEY_NAMES+=(backend-kubernetes backend-podman)
}

coverage_journey_run_backends() {
  local output="$RAW/journeys/backends"
  local driver_log="$ARTIFACTS/journeys/backend-driver.log"
  local rc=0
  if [[ "$CONTAINER_CLI" != "docker" ]]; then
    coverage_journey_fail "real backend coverage requires the same Docker daemon as the candidate image"
    return 1
  fi
  if [[ ! "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" =~ ^[0-9a-f]{64}$ || ! "$PRODUCER_CONTEXT_SHA256" =~ ^[0-9a-f]{64}$ ]]; then
    coverage_journey_fail "backend evidence is not bound to staged inputs and the verified producer context"
    return 1
  fi
  if [[ -e "$output" || -L "$output" ]]; then
    coverage_journey_fail "refusing pre-existing backend raw artifact path $output"
    return 1
  fi
  log "running actual Kubernetes and Podman coverage journeys on $PLATFORM"
  set +e
  python3 "$ROOT/scripts/coverage-backends.py" \
    --context "$PRODUCER_CONTEXT" \
    --context-sha256 "$PRODUCER_CONTEXT_SHA256" \
    --inputs "$COVERAGE_BACKEND_PRODUCER_INPUTS" \
    --inputs-sha256 "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" \
    --output "$output" \
    --backend both \
    --gate \
    --run >"$driver_log" 2>&1
  rc=$?
  set -e
  coverage_journey_run_backends_validate "$output" "$driver_log" "$rc"
}

coverage_journey_fail() {
  log "ERROR: coverage journey: $*"
  return 1
}

coverage_journey_track_id() {
  local id="$1" image="${2:-${IMAGE_ID:-}}"
  COVERAGE_JOURNEY_ACTIVE_IDS+=("$id")
  COVERAGE_JOURNEY_ACTIVE_ID_IMAGES+=("$image")
  if [[ -n "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" ]]; then
    [[ "$id" =~ ^[0-9a-f]{64}$ && "$image" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
    printf '%s\t%s\n' "$id" "$image" >>"$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" || return 1
  fi
}

coverage_journey_track_pending_name() {
  local name="$1" image="${2:-${IMAGE_ID:-}}"
  COVERAGE_JOURNEY_PENDING_NAMES+=("$name")
  COVERAGE_JOURNEY_PENDING_IMAGES+=("$image")
  if [[ -n "$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER" ]]; then
    [[ "$name" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$ && "$image" =~ ^sha256:[0-9a-f]{64}$ ]] || return 1
    printf '%s\t%s\n' "$name" "$image" >>"$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER" || return 1
  fi
}

coverage_journey_untrack_id() {
  local want="$1"
  local kept=() kept_images=()
  local id index
  if ((${#COVERAGE_JOURNEY_ACTIVE_IDS[@]} == 0)); then
    return
  fi
  for ((index = 0; index < ${#COVERAGE_JOURNEY_ACTIVE_IDS[@]}; index++)); do
    id="${COVERAGE_JOURNEY_ACTIVE_IDS[$index]}"
    [[ "$id" == "$want" ]] && continue
    kept+=("$id")
    kept_images+=("${COVERAGE_JOURNEY_ACTIVE_ID_IMAGES[$index]:-}")
  done
  if ((${#kept[@]})); then
    COVERAGE_JOURNEY_ACTIVE_IDS=("${kept[@]}")
    COVERAGE_JOURNEY_ACTIVE_ID_IMAGES=("${kept_images[@]}")
  else
    COVERAGE_JOURNEY_ACTIVE_IDS=()
    COVERAGE_JOURNEY_ACTIVE_ID_IMAGES=()
  fi
}

# The image a tracked container was created from, so removal guards it against
# that image (the LDAP fixture is not the Caesium image). Empty = $IMAGE_ID.
coverage_journey_active_image() {
  local want="$1" index
  for ((index = 0; index < ${#COVERAGE_JOURNEY_ACTIVE_IDS[@]}; index++)); do
    if [[ "${COVERAGE_JOURNEY_ACTIVE_IDS[$index]}" == "$want" ]]; then
      printf '%s' "${COVERAGE_JOURNEY_ACTIVE_ID_IMAGES[$index]:-}"
      return
    fi
  done
}

coverage_journey_resource() {
  local action="$1" kind="$2" name="$3"
  local image="${4:-}"
  local lane="${5:-}"
  if [[ "$kind" == container && "$action" != absent && -z "$image" ]]; then
    image="$IMAGE_ID"
  fi
  python3 "$ROOT/scripts/coverage-journeys.py" resource \
    --action "$action" --kind "$kind" --name "$name" \
    --owner "$CANDIDATE_SHA" --run-id "$ID" --lane "$lane" --image "$image"
}

coverage_journey_track_builder_id() {
  COVERAGE_JOURNEY_BUILDER_IDS+=("$1")
}

coverage_journey_untrack_builder_name() {
  local want="$1"
  local kept=()
  local name
  for name in "${COVERAGE_JOURNEY_BUILDER_PENDING_NAMES[@]}"; do
    [[ "$name" == "$want" ]] || kept+=("$name")
  done
  if ((${#kept[@]})); then
    COVERAGE_JOURNEY_BUILDER_PENDING_NAMES=("${kept[@]}")
  else
    COVERAGE_JOURNEY_BUILDER_PENDING_NAMES=()
  fi
}

coverage_journey_untrack_builder_id() {
  local want="$1"
  local kept=()
  local id
  for id in "${COVERAGE_JOURNEY_BUILDER_IDS[@]}"; do
    [[ "$id" == "$want" ]] || kept+=("$id")
  done
  if ((${#kept[@]})); then
    COVERAGE_JOURNEY_BUILDER_IDS=("${kept[@]}")
  else
    COVERAGE_JOURNEY_BUILDER_IDS=()
  fi
}

coverage_journey_stop_remove_owned_builder() {
  local id="$1" before after stop_rc=0 proof_rc=0
  before="$(coverage_journey_resource owned container "$id" "$BUILDER_RUN_IMAGE" git-source)" || return 1
  if ! printf '%s' "$before" | python3 -c 'import json,sys; d=json.load(sys.stdin); raise SystemExit(0 if d.get("State",{}).get("Running") is True and d.get("RestartCount")==0 else 1)'; then
    proof_rc=1
  else
    "$CONTAINER_CLI" stop -t 60 "$id" >/dev/null || stop_rc=$?
    [[ "$stop_rc" -eq 0 ]] || proof_rc=1
  fi
  if after="$("$CONTAINER_CLI" inspect "$id" 2>/dev/null)"; then
    if ! python3 -c 'import json,sys; owner,run_id,image,expected_id=sys.argv[1:]; items=json.load(sys.stdin); ok=isinstance(items,list) and len(items)==1; item=items[0] if ok else {}; labels=(item.get("Config") or {}).get("Labels") or {}; state=item.get("State") or {}; ok=ok and item.get("Id")==expected_id and labels.get("caesium.coverage.owner")==owner and labels.get("caesium.coverage.run")==run_id and labels.get("caesium.coverage.lane")=="git-source" and item.get("Image")==image and state.get("Running") is False and state.get("ExitCode")==0 and state.get("OOMKilled") is False and item.get("RestartCount")==0; raise SystemExit(0 if ok else 1)' \
        "$CANDIDATE_SHA" "$ID" "$BUILDER_RUN_IMAGE" "$id" <<<"$after"; then
      proof_rc=1
    fi
  else
    proof_rc=1
  fi
  coverage_journey_resource remove container "$id" "$BUILDER_RUN_IMAGE" git-source >/dev/null || return 1
  coverage_journey_untrack_builder_id "$id"
  [[ "$proof_rc" -eq 0 ]]
}

coverage_journey_prep_mark_failed() {
  COVERAGE_JOURNEY_PREP_FAILED=true
}

coverage_journey_prep_track_pending() {
  COVERAGE_JOURNEY_PREP_PENDING_NAMES+=("$1")
  COVERAGE_JOURNEY_PREP_PENDING_LANES+=("$2")
}

coverage_journey_prep_untrack_pending() {
  local want="$1" kept_names=() kept_lanes=() index
  for ((index = 0; index < ${#COVERAGE_JOURNEY_PREP_PENDING_NAMES[@]}; index++)); do
    if [[ "${COVERAGE_JOURNEY_PREP_PENDING_NAMES[$index]}" != "$want" ]]; then
      kept_names+=("${COVERAGE_JOURNEY_PREP_PENDING_NAMES[$index]}")
      kept_lanes+=("${COVERAGE_JOURNEY_PREP_PENDING_LANES[$index]}")
    fi
  done
  if ((${#kept_names[@]})); then
    COVERAGE_JOURNEY_PREP_PENDING_NAMES=("${kept_names[@]}")
    COVERAGE_JOURNEY_PREP_PENDING_LANES=("${kept_lanes[@]}")
  else
    COVERAGE_JOURNEY_PREP_PENDING_NAMES=()
    COVERAGE_JOURNEY_PREP_PENDING_LANES=()
  fi
}

coverage_journey_prep_track_id() {
  COVERAGE_JOURNEY_PREP_IDS+=("$1")
  COVERAGE_JOURNEY_PREP_ID_LANES+=("$2")
}

coverage_journey_prep_untrack_id() {
  local want="$1" kept_ids=() kept_lanes=() index
  for ((index = 0; index < ${#COVERAGE_JOURNEY_PREP_IDS[@]}; index++)); do
    if [[ "${COVERAGE_JOURNEY_PREP_IDS[$index]}" != "$want" ]]; then
      kept_ids+=("${COVERAGE_JOURNEY_PREP_IDS[$index]}")
      kept_lanes+=("${COVERAGE_JOURNEY_PREP_ID_LANES[$index]}")
    fi
  done
  if ((${#kept_ids[@]})); then
    COVERAGE_JOURNEY_PREP_IDS=("${kept_ids[@]}")
    COVERAGE_JOURNEY_PREP_ID_LANES=("${kept_lanes[@]}")
  else
    COVERAGE_JOURNEY_PREP_IDS=()
    COVERAGE_JOURNEY_PREP_ID_LANES=()
  fi
}

coverage_journey_prep_state_fields() {
  local expected_id="$1"
  python3 -c 'import json,sys; d=json.load(sys.stdin); state=d.get("State"); rid=d.get("Id"); running=state.get("Running") if isinstance(state,dict) else None; status=state.get("Status") if isinstance(state,dict) else None; code=state.get("ExitCode") if isinstance(state,dict) else None; oom=state.get("OOMKilled") if isinstance(state,dict) else None; finished=state.get("FinishedAt") if isinstance(state,dict) else None; restart=d.get("RestartCount"); ok=rid==sys.argv[1] and type(running) is bool and isinstance(status,str) and type(code) is int and type(oom) is bool and type(restart) is int and isinstance(finished,str); ok or sys.exit("builder preparation container state is malformed"); print("\t".join((str(rid),str(running).lower(),status,str(code),str(oom).lower(),str(restart),finished)))' "$expected_id"
}

coverage_journey_prep_snapshot() {
  local reference="$1" lane="$2"
  coverage_journey_resource owned container "$reference" "$BUILDER_RUN_IMAGE" "$lane"
}

coverage_journey_capture_prep_logs() {
  local id="$1" log_path="$2"
  "$CONTAINER_CLI" logs "$id" >"$log_path" 2>&1
}

coverage_journey_prep_wait_and_remove() {
  local id="$1" lane="$2" wait_seconds="$3" log_path="$4"
  local poll_limit attempt snapshot fields actual_id running status exit_code oom restarts finished_at
  if [[ ! "$wait_seconds" =~ ^[1-9][0-9]*$ ]]; then
    coverage_journey_prep_mark_failed
    return 1
  fi
  poll_limit=$((wait_seconds * 2))
  for ((attempt = 0; attempt < poll_limit; attempt++)); do
    if [[ -n "$COVERAGE_JOURNEY_PREP_SIGNAL" ]]; then
      coverage_journey_prep_mark_failed
      return 1
    fi
    if ! snapshot="$(coverage_journey_prep_snapshot "$id" "$lane")"; then
      coverage_journey_prep_mark_failed
      return 1
    fi
    if ! fields="$(printf '%s' "$snapshot" | coverage_journey_prep_state_fields "$id")"; then
      coverage_journey_prep_mark_failed
      return 1
    fi
    IFS=$'\t' read -r actual_id running status exit_code oom restarts finished_at <<<"$fields"
    if [[ "$running" == false ]]; then
      COVERAGE_JOURNEY_PREP_LAST_EXIT_CODE="$exit_code"
      if [[ "$actual_id" != "$id" || "$status" != exited || "$exit_code" != 0 || "$oom" != false \
          || "$restarts" != 0 || -z "$finished_at" || "$finished_at" == 0001-01-01T00:00:00Z ]]; then
        coverage_journey_capture_prep_logs "$id" "$log_path" || true
        coverage_journey_prep_mark_failed
        return 1
      fi
      if ! coverage_journey_capture_prep_logs "$id" "$log_path"; then
        coverage_journey_prep_mark_failed
        return 1
      fi
      if ! coverage_journey_resource remove container "$id" "$BUILDER_RUN_IMAGE" "$lane" >/dev/null; then
        coverage_journey_prep_mark_failed
        return 1
      fi
      coverage_journey_prep_untrack_id "$id"
      return 0
    fi
    sleep "$COVERAGE_JOURNEY_PREP_POLL_INTERVAL" || {
      coverage_journey_prep_mark_failed
      return 1
    }
  done
  coverage_journey_capture_prep_logs "$id" "$log_path" || true
  coverage_journey_prep_mark_failed
  return 1
}

coverage_journey_run_builder_prep() {
  local name="$1" lane="$2" log_path="$3" wait_seconds="$4"
  shift 4
  local allocation_path="$ARTIFACTS/journeys/$name.container-id"
  local launch_error="$log_path.launch-error" launch_rc=0 reported_id snapshot actual_id
  COVERAGE_JOURNEY_PREP_LAST_EXIT_CODE=125
  if ! coverage_journey_require_absent container "$name"; then
    coverage_journey_prep_mark_failed
    return 1
  fi
  if [[ -e "$allocation_path" || -L "$allocation_path" || -e "$launch_error" || -L "$launch_error" \
      || -e "$log_path" || -L "$log_path" ]]; then
    coverage_journey_prep_mark_failed
    coverage_journey_fail "refusing pre-existing builder preparation evidence path for '$name'"
    return 1
  fi
  coverage_journey_prep_track_pending "$name" "$lane"
  if "$CONTAINER_CLI" run -d --pull=never --platform "$PLATFORM" \
      --name "$name" \
      --label "caesium.coverage.owner=$CANDIDATE_SHA" \
      --label "caesium.coverage.run=$ID" \
      --label "caesium.coverage.lane=$lane" \
      "$@" >"$allocation_path" 2>"$launch_error"; then
    :
  else
    launch_rc=$?
  fi
  if [[ -n "$COVERAGE_JOURNEY_PREP_SIGNAL" || "$launch_rc" -ne 0 ]]; then
    coverage_journey_prep_mark_failed
    if [[ -s "$launch_error" ]]; then coverage_journey_log_redacted <"$launch_error" >&2; fi
    return 1
  fi
  reported_id="$(cat "$allocation_path")"
  if [[ ! "$reported_id" =~ ^[0-9a-f]{64}$ ]]; then
    coverage_journey_prep_mark_failed
    coverage_journey_fail "builder preparation '$name' did not return an immutable container ID"
    return 1
  fi
  if ! snapshot="$(coverage_journey_prep_snapshot "$name" "$lane")"; then
    coverage_journey_prep_mark_failed
    return 1
  fi
  actual_id="$(printf '%s' "$snapshot" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("Id", ""))')" || {
    coverage_journey_prep_mark_failed
    return 1
  }
  if [[ "$actual_id" != "$reported_id" ]]; then
    coverage_journey_prep_mark_failed
    coverage_journey_fail "builder preparation '$name' name resolved to a different immutable ID"
    return 1
  fi
  coverage_journey_prep_track_id "$actual_id" "$lane"
  coverage_journey_prep_untrack_pending "$name"
  if ! coverage_journey_prep_wait_and_remove "$actual_id" "$lane" "$wait_seconds" "$log_path"; then
    if [[ -s "$launch_error" ]]; then coverage_journey_log_redacted <"$launch_error" >&2; fi
    if [[ -s "$log_path" ]]; then coverage_journey_log_redacted <"$log_path" >&2; fi
    coverage_journey_fail "owned builder preparation '$name' did not finish and clean up successfully"
    return 1
  fi
}

coverage_journey_cleanup_prep_id() {
  local id="$1" lane="$2" snapshot fields actual_id running status exit_code oom restarts finished_at
  local stop_rc=0 attempt stopped=false
  if ! snapshot="$(coverage_journey_prep_snapshot "$id" "$lane")"; then
    return 1
  fi
  if ! fields="$(printf '%s' "$snapshot" | coverage_journey_prep_state_fields "$id")"; then
    return 1
  fi
  IFS=$'\t' read -r actual_id running status exit_code oom restarts finished_at <<<"$fields"
  if [[ "$running" == true ]]; then
    "$CONTAINER_CLI" stop -t 60 "$id" >/dev/null || stop_rc=$?
    for ((attempt = 0; attempt < COVERAGE_JOURNEY_PREP_CLEANUP_POLL_LIMIT; attempt++)); do
      if snapshot="$(coverage_journey_prep_snapshot "$id" "$lane")" \
          && fields="$(printf '%s' "$snapshot" | coverage_journey_prep_state_fields "$id")"; then
        IFS=$'\t' read -r actual_id running status exit_code oom restarts finished_at <<<"$fields"
        if [[ "$running" == false ]]; then stopped=true; break; fi
      else
        return 1
      fi
      sleep "$COVERAGE_JOURNEY_PREP_POLL_INTERVAL" || return 1
    done
    [[ "$stopped" == true ]] || return 1
    [[ "$stop_rc" -eq 0 ]] || coverage_journey_prep_mark_failed
  fi
  if [[ "$running" != false || "$actual_id" != "$id" || "$status" != exited \
      || "$finished_at" == "" || "$finished_at" == 0001-01-01T00:00:00Z ]]; then
    return 1
  fi
  if [[ "$exit_code" != 0 || "$oom" != false || "$restarts" != 0 ]]; then
    coverage_journey_prep_mark_failed
  fi
  coverage_journey_resource remove container "$id" "$BUILDER_RUN_IMAGE" "$lane" >/dev/null || return 1
  coverage_journey_prep_untrack_id "$id"
}

coverage_journey_cleanup_prep_pending() {
  local name="$1" lane="$2" snapshot id
  if snapshot="$(coverage_journey_prep_snapshot "$name" "$lane")"; then
    id="$(printf '%s' "$snapshot" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("Id", ""))')" || return 1
    [[ "$id" =~ ^[0-9a-f]{64}$ ]] || return 1
    coverage_journey_prep_track_id "$id" "$lane"
    coverage_journey_prep_untrack_pending "$name"
    coverage_journey_cleanup_prep_id "$id" "$lane"
    return $?
  fi
  if coverage_journey_resource absent container "$name" >/dev/null 2>&1; then
    coverage_journey_prep_untrack_pending "$name"
    return 0
  fi
  return 1
}

coverage_journey_cleanup_prep_resources() {
  local rc=0 index name lane id
  local pending_names=() pending_lanes=() ids=() lanes=()
  [[ "$COVERAGE_JOURNEY_PREP_CLEANUP_ACTIVE" != true ]] || return 1
  COVERAGE_JOURNEY_PREP_CLEANUP_ACTIVE=true
  if ((${#COVERAGE_JOURNEY_PREP_PENDING_NAMES[@]})); then
    pending_names=("${COVERAGE_JOURNEY_PREP_PENDING_NAMES[@]}")
    pending_lanes=("${COVERAGE_JOURNEY_PREP_PENDING_LANES[@]}")
    for ((index = 0; index < ${#pending_names[@]}; index++)); do
      name="${pending_names[$index]}"
      lane="${pending_lanes[$index]}"
      coverage_journey_cleanup_prep_pending "$name" "$lane" || rc=1
    done
  fi
  if ((${#COVERAGE_JOURNEY_PREP_IDS[@]})); then
    ids=("${COVERAGE_JOURNEY_PREP_IDS[@]}")
    lanes=("${COVERAGE_JOURNEY_PREP_ID_LANES[@]}")
    for ((index = 0; index < ${#ids[@]}; index++)); do
      id="${ids[$index]}"
      lane="${lanes[$index]}"
      coverage_journey_cleanup_prep_id "$id" "$lane" || rc=1
    done
  fi
  COVERAGE_JOURNEY_PREP_CLEANUP_ACTIVE=false
  return "$rc"
}

coverage_journey_prep_signal_handler() {
  COVERAGE_JOURNEY_PREP_SIGNAL="$1"
  coverage_journey_prep_mark_failed
  if [[ "$COVERAGE_JOURNEY_PREP_SIGNAL_HANDLER_ACTIVE" != true ]]; then
    COVERAGE_JOURNEY_PREP_SIGNAL_HANDLER_ACTIVE=true
    cleanup_coverage_journeys || true
    COVERAGE_JOURNEY_PREP_SIGNAL_HANDLER_ACTIVE=false
  fi
}

coverage_journey_with_prep_signal_cleanup() {
  local rc=0
  if [[ -n "$(trap -p INT)" || -n "$(trap -p TERM)" ]]; then
    coverage_journey_prep_mark_failed
    coverage_journey_fail "cannot install bounded preparation signal cleanup over an existing signal trap"
    return 1
  fi
  COVERAGE_JOURNEY_PREP_SIGNAL=""
  trap 'coverage_journey_prep_signal_handler INT' INT
  trap 'coverage_journey_prep_signal_handler TERM' TERM
  if "$@"; then rc=0; else rc=$?; fi
  trap - INT TERM
  if [[ -n "$COVERAGE_JOURNEY_PREP_SIGNAL" || "$rc" -ne 0 ]]; then
    coverage_journey_prep_mark_failed
    return 1
  fi
}

coverage_journey_require_absent() {
  coverage_journey_resource absent "$1" "$2" >/dev/null
}

coverage_journey_remove_owned() {
  local id="$1" image
  image="$(coverage_journey_active_image "$id")"
  coverage_journey_resource remove container "$id" "$image" >/dev/null || return 1
  coverage_journey_untrack_id "$id"
}

# Capture only this run's freshly allocated roots, before any container writes.
coverage_journey_git_dir_identity() {
  python3 - "$1" "$ARTIFACTS/journeys" "$ID" "${2:-}" <<'PY_IDENTITY'
import os
import pathlib
import re
import stat
import sys

path, parent = map(pathlib.Path, sys.argv[1:3])
run_id, expected = sys.argv[3:]
if (not path.is_absolute() or path != path.resolve() or parent != parent.resolve()
        or path.parent != parent or not re.fullmatch(
            r"git-source-(fixture|helper)-" + re.escape(run_id) + r"\.[A-Za-z0-9]{6}", path.name)):
    raise SystemExit("Git fixture root is not a canonical fresh owned path")
info = path.lstat()
identity = ":".join(map(str, (info.st_dev, info.st_ino, info.st_uid, info.st_gid)))
if not stat.S_ISDIR(info.st_mode) or (expected and identity != expected.rsplit(":", 1)[0]):
    raise SystemExit("Git fixture root identity changed")
if not expected and (info.st_uid, info.st_gid) != (os.geteuid(), os.getegid()):
    raise SystemExit("Git fixture root is not owned by the allocating host user")
root = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
try:
    if os.fstat(root) != info:
        raise SystemExit("Git fixture root changed during registration")
    marker = ".caesium-coverage-owned-root"
    if not expected:
        token = os.urandom(32).hex()
        descriptor = os.open(marker, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o400, dir_fd=root)
        try:
            if os.write(descriptor, token.encode()) != 64:
                raise SystemExit("Git fixture root marker could not be recorded")
        finally:
            os.close(descriptor)
    else:
        token = expected.rsplit(":", 1)[1]
        descriptor = os.open(marker, os.O_RDONLY | os.O_NOFOLLOW, dir_fd=root)
        try:
            entry = os.fstat(descriptor)
            if (not re.fullmatch(r"[0-9a-f]{64}", token) or not stat.S_ISREG(entry.st_mode)
                    or entry.st_size != 64 or entry.st_nlink != 1 or os.read(descriptor, 65) != token.encode()):
                raise SystemExit("Git fixture root marker changed")
        finally:
            os.close(descriptor)
finally:
    os.close(root)
print(identity + ":" + token)
PY_IDENTITY
}

coverage_journey_register_git_dir() {
  local path="$1" identity
  COVERAGE_JOURNEY_GIT_TEMP_DIRS+=("$path")
  identity="$(coverage_journey_git_dir_identity "$path")" || {
    coverage_journey_prep_mark_failed
    return 1
  }
  COVERAGE_JOURNEY_GIT_DIR_IDENTITIES+=("$identity")
}

coverage_journey_restore_git_dir() {
  local path="$1" expected="$2" index="$3" identity uid gid token script
  [[ "$COVERAGE_JOURNEY_PREP_FAILED" == false && -z "$COVERAGE_JOURNEY_PREP_SIGNAL" ]] \
    && ((${#COVERAGE_JOURNEY_ACTIVE_IDS[@]} == 0)) \
    && ((${#COVERAGE_JOURNEY_PENDING_NAMES[@]} == 0)) \
    && ((${#COVERAGE_JOURNEY_BUILDER_IDS[@]} == 0)) \
    && ((${#COVERAGE_JOURNEY_BUILDER_PENDING_NAMES[@]} == 0)) \
    && ((${#COVERAGE_JOURNEY_PREP_IDS[@]} == 0)) \
    && ((${#COVERAGE_JOURNEY_PREP_PENDING_NAMES[@]} == 0)) || return 1
  identity="$(coverage_journey_git_dir_identity "$path" "$expected")" || return 1
  IFS=: read -r _ _ uid gid token <<<"$identity"
  # Node is already in builder-full. Descriptor-relative NOFOLLOW traversal
  # validates the whole bounded tree before changing ownership or permissions.
  script="$(cat <<'JS_RESTORE'
const fs = require('fs');
const c = fs.constants;
let root;
try {
  if (![c.O_DIRECTORY, c.O_NOFOLLOW, c.O_NONBLOCK].every(Number.isInteger)) throw Error();
  const args = process.argv.slice(1), ids = args.slice(0, 2).map(Number);
  if (args.length !== 3 || !/^[0-9a-f]{64}$/.test(args[2])
      || !ids.every(x => Number.isInteger(x) && x >= 0 && x <= 2147483647)) throw Error();
  root = fs.openSync('/fixture', c.O_RDONLY | c.O_DIRECTORY | c.O_NOFOLLOW);
  const marker = fs.openSync(`/proc/self/fd/${root}/.caesium-coverage-owned-root`, c.O_RDONLY | c.O_NOFOLLOW | c.O_NONBLOCK);
  try {
    const s = fs.fstatSync(marker, {bigint:true}), bytes = Buffer.alloc(65);
    if (!s.isFile() || s.size !== 64n || s.nlink !== 1n
        || fs.readSync(marker, bytes, 0, 65, 0) !== 64 || bytes.subarray(0, 64).toString('ascii') !== args[2]) throw Error();
  } finally { fs.closeSync(marker); }
  const entries = new Map();
  const identity = s => [s.dev, s.ino, s.mode, s.nlink].map(String).join(':');
  const rootDev = fs.fstatSync(root, {bigint:true}).dev;
  function visit(fd, parts) {
    const s = fs.fstatSync(fd, {bigint:true});
    if (entries.size >= 10000 || parts.length > 32 || s.dev !== rootDev
        || (!s.isDirectory() && (!s.isFile() || s.nlink !== 1n))) throw Error();
    entries.set(JSON.stringify(parts), {parts, id:identity(s), mode:Number(s.mode & 0o777n), dir:s.isDirectory()});
    if (s.isDirectory()) {
      const dir = fs.opendirSync(`/proc/self/fd/${fd}`);
      try {
        let item;
        while ((item = dir.readSync()) !== null) {
          const child = fs.openSync(`/proc/self/fd/${fd}/${item.name}`, c.O_RDONLY | c.O_NOFOLLOW | c.O_NONBLOCK);
          try { visit(child, [...parts, item.name]); } finally { fs.closeSync(child); }
        }
      } finally { dir.closeSync(); }
    }
  }
  visit(root, []);
  function reopen(parts) {
    let fd = root;
    try {
      for (let i = 0; i < parts.length; i++) {
        const next = fs.openSync(`/proc/self/fd/${fd}/${parts[i]}`, c.O_RDONLY | c.O_NOFOLLOW | c.O_NONBLOCK);
        if (fd !== root) fs.closeSync(fd);
        fd = next;
        const expected = entries.get(JSON.stringify(parts.slice(0, i + 1)));
        if (!expected || identity(fs.fstatSync(fd, {bigint:true})) !== expected.id) throw Error();
      }
      return fd;
    } catch (e) { if (fd !== root) fs.closeSync(fd); throw e; }
  }
  for (const entry of [...entries.values()].reverse()) {
    const fd = reopen(entry.parts);
    try {
      if (identity(fs.fstatSync(fd, {bigint:true})) !== entry.id) throw Error();
      fs.fchownSync(fd, ids[0], ids[1]);
      fs.fchmodSync(fd, entry.mode | (entry.dir ? 0o700 : 0o600));
    } finally { if (fd !== root) fs.closeSync(fd); }
  }
  console.log(JSON.stringify({phase:'git-fixture-ownership-restored', entries:entries.size}));
} catch (e) {
  console.error('Git fixture ownership restoration refused');
  process.exitCode = 1;
} finally { if (root !== undefined) fs.closeSync(root); }
JS_RESTORE
)" || return 1
  coverage_journey_with_prep_signal_cleanup coverage_journey_run_builder_prep \
    "${ID}-journey-git-restore-$index" git-prep-restore \
    "$ARTIFACTS/journeys/git-restore-$ID-$index.log" 30 \
    --network none --read-only --user 0:0 \
    -v "$path:/fixture:rw" --entrypoint node "$BUILDER_RUN_IMAGE" -e "$script" "$uid" "$gid" "$token" \
    || return 1
  coverage_journey_git_dir_identity "$path" "$expected" >/dev/null
}

cleanup_coverage_journeys() {
  local id path rc=0 index pending_rc=0 pending_image
  if ((${#COVERAGE_JOURNEY_PENDING_NAMES[@]})); then
    if ((${#COVERAGE_JOURNEY_PENDING_NAMES[@]} != ${#COVERAGE_JOURNEY_PENDING_IMAGES[@]})); then
      pending_rc=1
    else
      for ((index = 0; index < ${#COVERAGE_JOURNEY_PENDING_NAMES[@]}; index++)); do
        id="${COVERAGE_JOURNEY_PENDING_NAMES[$index]}"
        pending_image="${COVERAGE_JOURNEY_PENDING_IMAGES[$index]}"
        coverage_journey_resource remove container "$id" "$pending_image" >/dev/null || pending_rc=1
      done
    fi
    if [[ "$pending_rc" -eq 0 ]]; then
      COVERAGE_JOURNEY_PENDING_NAMES=()
      COVERAGE_JOURNEY_PENDING_IMAGES=()
    else
      rc=1
    fi
  fi
  if ((${#COVERAGE_JOURNEY_ACTIVE_IDS[@]})); then
    for id in "${COVERAGE_JOURNEY_ACTIVE_IDS[@]}"; do
      coverage_journey_remove_owned "$id" || rc=1
    done
  fi
  if ((${#COVERAGE_JOURNEY_BUILDER_PENDING_NAMES[@]})); then
    for id in "${COVERAGE_JOURNEY_BUILDER_PENDING_NAMES[@]}"; do
      local pending_id
      pending_id="$("$CONTAINER_CLI" inspect -f '{{.Id}}' "$id" 2>/dev/null || true)"
      if [[ "$pending_id" =~ ^[0-9a-f]{64}$ ]]; then
        coverage_journey_track_builder_id "$pending_id"
        if coverage_journey_stop_remove_owned_builder "$pending_id"; then
          coverage_journey_untrack_builder_name "$id"
        else
          rc=1
        fi
      else
        coverage_journey_resource remove container "$id" "$BUILDER_RUN_IMAGE" git-source >/dev/null \
          && coverage_journey_untrack_builder_name "$id" || rc=1
      fi
    done
  fi
  if ((${#COVERAGE_JOURNEY_BUILDER_IDS[@]})); then
    for id in "${COVERAGE_JOURNEY_BUILDER_IDS[@]}"; do
      coverage_journey_stop_remove_owned_builder "$id" || rc=1
    done
  fi
  coverage_journey_cleanup_prep_resources || rc=1
  if ((${#COVERAGE_JOURNEY_SECRET_FILES[@]})); then
    for path in "${COVERAGE_JOURNEY_SECRET_FILES[@]}"; do rm -f "$path" || rc=1; done
  fi
  if ((${#COVERAGE_JOURNEY_TEMP_DIRS[@]})); then
    for path in "${COVERAGE_JOURNEY_TEMP_DIRS[@]}"; do rm -rf "$path" || rc=1; done
  fi
  if [[ "$rc" -eq 0 && "$COVERAGE_JOURNEY_PREP_FAILED" == false ]] \
      && ((${#COVERAGE_JOURNEY_ACTIVE_IDS[@]} == 0)) \
      && ((${#COVERAGE_JOURNEY_PENDING_NAMES[@]} == 0)) \
      && ((${#COVERAGE_JOURNEY_BUILDER_IDS[@]} == 0)) \
      && ((${#COVERAGE_JOURNEY_BUILDER_PENDING_NAMES[@]} == 0)) \
      && ((${#COVERAGE_JOURNEY_PREP_IDS[@]} == 0)) \
      && ((${#COVERAGE_JOURNEY_PREP_PENDING_NAMES[@]} == 0)); then
    if ((${#COVERAGE_JOURNEY_GIT_TEMP_DIRS[@]})); then
      if ((${#COVERAGE_JOURNEY_GIT_TEMP_DIRS[@]} != ${#COVERAGE_JOURNEY_GIT_DIR_IDENTITIES[@]})); then
        rc=1
      else
        for ((index = 0; index < ${#COVERAGE_JOURNEY_GIT_TEMP_DIRS[@]}; index++)); do
          path="${COVERAGE_JOURNEY_GIT_TEMP_DIRS[$index]}"
          if coverage_journey_restore_git_dir "$path" "${COVERAGE_JOURNEY_GIT_DIR_IDENTITIES[$index]}" "$index"; then
            rm -rf "$path" || rc=1
          else
            rc=1
            break
          fi
        done
      fi
    fi
  else
    rc=1
  fi
  if [[ "$rc" -ne 0 ]]; then
    : >"$ARTIFACTS/retained-owned-git-fixture-paths.txt"
    if ((${#COVERAGE_JOURNEY_GIT_TEMP_DIRS[@]})); then
      printf '%s\n' "${COVERAGE_JOURNEY_GIT_TEMP_DIRS[@]}" >"$ARTIFACTS/retained-owned-git-fixture-paths.txt"
    fi
    {
      printf 'preparation_failed=%s\n' "$COVERAGE_JOURNEY_PREP_FAILED"
      printf 'signal=%s\n' "${COVERAGE_JOURNEY_PREP_SIGNAL:-none}"
      for ((index = 0; index < ${#COVERAGE_JOURNEY_PREP_IDS[@]}; index++)); do
        printf 'container_id=%s\tlane=%s\n' \
          "${COVERAGE_JOURNEY_PREP_IDS[$index]}" "${COVERAGE_JOURNEY_PREP_ID_LANES[$index]}"
      done
      for ((index = 0; index < ${#COVERAGE_JOURNEY_PREP_PENDING_NAMES[@]}; index++)); do
        printf 'pending_name=%s\tlane=%s\n' \
          "${COVERAGE_JOURNEY_PREP_PENDING_NAMES[$index]}" "${COVERAGE_JOURNEY_PREP_PENDING_LANES[$index]}"
      done
      if ((${#COVERAGE_JOURNEY_GIT_TEMP_DIRS[@]})); then
        printf 'fixture_path=%s\n' "${COVERAGE_JOURNEY_GIT_TEMP_DIRS[@]}"
      fi
    } >"$ARTIFACTS/retained-owned-git-preparation.txt"
  fi
  if [[ "$rc" -ne 0 ]]; then
    : >"$ARTIFACTS/retained-owned-container-ids.txt"
    if ((${#COVERAGE_JOURNEY_ACTIVE_IDS[@]})); then
      printf '%s\n' "${COVERAGE_JOURNEY_ACTIVE_IDS[@]}" >"$ARTIFACTS/retained-owned-container-ids.txt"
    fi
    : >"$ARTIFACTS/retained-owned-builder-container-ids.txt"
    if ((${#COVERAGE_JOURNEY_BUILDER_IDS[@]})); then
      printf '%s\n' "${COVERAGE_JOURNEY_BUILDER_IDS[@]}" >"$ARTIFACTS/retained-owned-builder-container-ids.txt"
    fi
    : >"$ARTIFACTS/retained-owned-preparation-container-ids.txt"
    for ((index = 0; index < ${#COVERAGE_JOURNEY_PREP_IDS[@]}; index++)); do
      printf '%s\t%s\n' \
        "${COVERAGE_JOURNEY_PREP_IDS[$index]}" "${COVERAGE_JOURNEY_PREP_ID_LANES[$index]}" \
        >>"$ARTIFACTS/retained-owned-preparation-container-ids.txt"
    done
    : >"$ARTIFACTS/retained-owned-container-names.txt"
    if ((${#COVERAGE_JOURNEY_PENDING_NAMES[@]})); then
      printf '%s\n' "${COVERAGE_JOURNEY_PENDING_NAMES[@]}" >"$ARTIFACTS/retained-owned-container-names.txt"
    fi
    : >"$ARTIFACTS/retained-owned-builder-container-names.txt"
    if ((${#COVERAGE_JOURNEY_BUILDER_PENDING_NAMES[@]})); then
      printf '%s\n' "${COVERAGE_JOURNEY_BUILDER_PENDING_NAMES[@]}" >"$ARTIFACTS/retained-owned-builder-container-names.txt"
    fi
    : >"$ARTIFACTS/retained-owned-preparation-container-names.txt"
    for ((index = 0; index < ${#COVERAGE_JOURNEY_PREP_PENDING_NAMES[@]}; index++)); do
      printf '%s\t%s\n' \
        "${COVERAGE_JOURNEY_PREP_PENDING_NAMES[$index]}" "${COVERAGE_JOURNEY_PREP_PENDING_LANES[$index]}" \
        >>"$ARTIFACTS/retained-owned-preparation-container-names.txt"
    done
    coverage_journey_fail "owned cleanup incomplete; operator reconciliation required"
    return 1
  fi
  COVERAGE_JOURNEY_SECRET_FILES=()
  COVERAGE_JOURNEY_TEMP_DIRS=()
  COVERAGE_JOURNEY_GIT_TEMP_DIRS=()
  COVERAGE_JOURNEY_GIT_DIR_IDENTITIES=()
  COVERAGE_JOURNEY_PENDING_NAMES=()
  COVERAGE_JOURNEY_PENDING_IMAGES=()
  COVERAGE_JOURNEY_BUILDER_PENDING_NAMES=()
}

coverage_journey_log_redacted() {
  # Bootstrap/API keys must never be persisted in coverage artifacts or echoed
  # into CI logs, including when a test assertion prints a response body.
  sed -E 's/csk_[[:alnum:]_-]+/[REDACTED_API_KEY]/g'
}

coverage_journey_free_tcp_port() {
  python3 - <<'PY'
import socket

with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as listener:
    listener.bind(("0.0.0.0", 0))
    print(listener.getsockname()[1])
PY
}

coverage_journey_write_record() {
  local lane="$1" pattern="$2" min_pass="$3" test_rc="$4" passes="$5"
  local server_id="$6" stop_rc="$7" exit_code="$8" oom="$9"
  local complete="${10}" missing="${11}" killed="${12}" flush_rc="${13}"
  local named_result="${14}"
  local fixture_receipt="${15:-}" fixture_validation="${16:-}"
  local fixture_valid="${17:-true}"
  local git_server_id="${18:-}" git_cleanup="${19:-true}" builder_image="${20:-}"
  local lane_dir="$RAW/journeys/$lane"
  JOURNEY_RECORD_LANE="$lane" \
  JOURNEY_RECORD_PATTERN="$pattern" \
  JOURNEY_RECORD_MIN_PASS="$min_pass" \
  JOURNEY_RECORD_TEST_RC="$test_rc" \
  JOURNEY_RECORD_PASSES="$passes" \
  JOURNEY_RECORD_SERVER_ID="$server_id" \
  JOURNEY_RECORD_STOP_RC="$stop_rc" \
  JOURNEY_RECORD_EXIT_CODE="$exit_code" \
  JOURNEY_RECORD_OOM="$oom" \
  JOURNEY_RECORD_COMPLETE="$complete" \
  JOURNEY_RECORD_MISSING="$missing" \
  JOURNEY_RECORD_KILLED="$killed" \
  JOURNEY_RECORD_FLUSH_RC="$flush_rc" \
  JOURNEY_RECORD_NAMED_RESULT="$named_result" \
  JOURNEY_RECORD_FIXTURE_RECEIPT="$fixture_receipt" \
  JOURNEY_RECORD_FIXTURE_VALIDATION="$fixture_validation" \
  JOURNEY_RECORD_FIXTURE_VALID="$fixture_valid" \
  JOURNEY_RECORD_GIT_SERVER_ID="$git_server_id" \
  JOURNEY_RECORD_GIT_CLEANUP="$git_cleanup" \
  JOURNEY_RECORD_BUILDER_IMAGE="$builder_image" \
  JOURNEY_RECORD_SHA="$CANDIDATE_SHA" \
  JOURNEY_RECORD_IMAGE_ID="$IMAGE_ID" \
  JOURNEY_RECORD_BUILD_CONTEXT="$BUILD_CONTEXT" \
  JOURNEY_RECORD_IMAGE_PROVENANCE="$IMAGE_PROVENANCE" \
  JOURNEY_RECORD_VERIFIED="$IMAGE_VERIFIED" \
  JOURNEY_RECORD_TEST_LOG="$ARTIFACTS/journeys/$lane.log" \
  python3 - "$lane_dir/provenance.json" <<'PY'
import json
import hashlib
import os
import pathlib
import sys

def boolean(name):
    return os.environ[name] == "true"

named_result = json.loads(pathlib.Path(os.environ["JOURNEY_RECORD_NAMED_RESULT"]).read_text())
if not isinstance(named_result, dict) or not isinstance(named_result.get("required"), list) or not isinstance(named_result.get("passed"), list):
    raise SystemExit("named integration pass evidence is malformed")
fixture_evidence = None
fixture_receipt = os.environ["JOURNEY_RECORD_FIXTURE_RECEIPT"]
fixture_validation = os.environ["JOURNEY_RECORD_FIXTURE_VALIDATION"]
if fixture_receipt:
    receipt_path = pathlib.Path(fixture_receipt)
    if receipt_path.is_symlink() or not receipt_path.is_file():
        fixture_evidence = {"receipt_path": str(receipt_path), "available": False, "validated": False}
    else:
        fixture_evidence = {
            "receipt_path": str(receipt_path),
            "receipt_sha256": hashlib.sha256(receipt_path.read_bytes()).hexdigest(),
            "available": True,
            "validated": os.environ["JOURNEY_RECORD_FIXTURE_VALID"] == "true",
        }
    if fixture_evidence["validated"]:
        validation_path = pathlib.Path(fixture_validation)
        if validation_path.is_symlink() or not validation_path.is_file():
            raise SystemExit("Git-sync semantic receipt validation evidence is unavailable")
        validation = json.loads(validation_path.read_text())
        if validation.get("valid") is not True:
            raise SystemExit("Git-sync semantic receipt was not validated before provenance")
        fixture_evidence.update({
            "validation_path": str(validation_path),
            "validation_sha256": hashlib.sha256(validation_path.read_bytes()).hexdigest(),
        })

record = {
    "schema_version": 1,
    "source": "integration-journey",
    "lane": os.environ["JOURNEY_RECORD_LANE"],
    "kind": "gocoverdir-pair",
    "module": "github.com/caesium-cloud/caesium",
    "candidate_sha": os.environ["JOURNEY_RECORD_SHA"],
    "image_id": os.environ["JOURNEY_RECORD_IMAGE_ID"],
    "build_context": json.loads(os.environ["JOURNEY_RECORD_BUILD_CONTEXT"]),
    "image_provenance": os.environ["JOURNEY_RECORD_IMAGE_PROVENANCE"],
    "verified": boolean("JOURNEY_RECORD_VERIFIED"),
    "complete": boolean("JOURNEY_RECORD_COMPLETE"),
    "missing": boolean("JOURNEY_RECORD_MISSING"),
    "killed": boolean("JOURNEY_RECORD_KILLED"),
    "test": {
        "run_pattern": os.environ["JOURNEY_RECORD_PATTERN"],
        "minimum_passes": int(os.environ["JOURNEY_RECORD_MIN_PASS"]),
        "passed_scenarios": int(os.environ["JOURNEY_RECORD_PASSES"]),
        "exit_code": int(os.environ["JOURNEY_RECORD_TEST_RC"]),
        "log": os.environ["JOURNEY_RECORD_TEST_LOG"],
        "required_named_passes": named_result["required"],
        "passed_named_passes": named_result["passed"],
        "missing_named_passes": named_result.get("missing", []),
        "skipped_named_passes": named_result.get("skipped", []),
        "duplicate_named_passes": named_result.get("duplicate", []),
        "named_passes_valid": named_result.get("valid") is True,
        "fixture_receipt_valid": (os.environ["JOURNEY_RECORD_FIXTURE_VALID"] == "true") if fixture_receipt else None,
    },
    "server": {
        "container_id": os.environ["JOURNEY_RECORD_SERVER_ID"],
        "exit_code": int(os.environ["JOURNEY_RECORD_EXIT_CODE"]),
        "stop_rc": int(os.environ["JOURNEY_RECORD_STOP_RC"]),
        "flush_rc": int(os.environ["JOURNEY_RECORD_FLUSH_RC"]),
        "flush": "sigusr2",
        "signal": "SIGTERM",
        "oom_killed": boolean("JOURNEY_RECORD_OOM"),
    },
    "raw": {"cli": "cli", "server": "server"},
}
if fixture_evidence is not None:
    record["fixture_evidence"] = fixture_evidence
if os.environ["JOURNEY_RECORD_GIT_SERVER_ID"]:
    record["git_source_server"] = {
        "container_id": os.environ["JOURNEY_RECORD_GIT_SERVER_ID"],
        "image_id": os.environ["JOURNEY_RECORD_BUILDER_IMAGE"],
        "clean_stop_remove": os.environ["JOURNEY_RECORD_GIT_CLEANUP"] == "true",
    }
pathlib.Path(sys.argv[1]).write_text(json.dumps(record, indent=2) + "\n")
PY
}

coverage_journey_write_manifest() {
  local destination="$1" journeys_dir="$2"
  JOURNEY_MANIFEST_SHA="$CANDIDATE_SHA" \
  JOURNEY_MANIFEST_IMAGE_ID="$IMAGE_ID" \
  JOURNEY_MANIFEST_BUILD_CONTEXT="$BUILD_CONTEXT" \
  JOURNEY_MANIFEST_PROVENANCE="$IMAGE_PROVENANCE" \
  JOURNEY_MANIFEST_VERIFIED="$IMAGE_VERIFIED" \
  JOURNEY_MANIFEST_BACKEND_SHA256="$COVERAGE_BACKEND_MANIFEST_SHA256" \
  JOURNEY_MANIFEST_BACKEND_PATH="$ARTIFACTS/backend-inputs.json" \
  python3 - "$destination" "$journeys_dir" <<'PY'
import json
import os
import pathlib
import sys

records = []
for lane in ("local", "auth", "distributed", "owner-memory", "git-sync", "sso", "local-retry"):
    record = json.loads((pathlib.Path(sys.argv[2]) / lane / "provenance.json").read_text())
    if record["complete"] is not True or record["candidate_sha"] != os.environ["JOURNEY_MANIFEST_SHA"]:
        raise SystemExit("incomplete or foreign lane record: " + lane)
    if record["image_id"] != os.environ["JOURNEY_MANIFEST_IMAGE_ID"]:
        raise SystemExit("lane image differs from pinned candidate: " + lane)
    records.append(record)
backend_digest = os.environ["JOURNEY_MANIFEST_BACKEND_SHA256"]
if len(backend_digest) != 64 or any(ch not in "0123456789abcdef" for ch in backend_digest):
    raise SystemExit("validated backend contribution digest is missing")
manifest = {
    "schema_version": 1,
    "kind": "real-integration-coverage-journeys",
    "candidate_sha": os.environ["JOURNEY_MANIFEST_SHA"],
    "image_id": os.environ["JOURNEY_MANIFEST_IMAGE_ID"],
    "build_context": json.loads(os.environ["JOURNEY_MANIFEST_BUILD_CONTEXT"]),
    "image_provenance": os.environ["JOURNEY_MANIFEST_PROVENANCE"],
    "verified": os.environ["JOURNEY_MANIFEST_VERIFIED"] == "true",
    "complete": len(records) == 7,
    "lanes": records,
    "backend_contribution": {
        "path": os.environ["JOURNEY_MANIFEST_BACKEND_PATH"],
        "sha256": backend_digest,
        "complete": True,
        "backends": ["kubernetes", "podman"],
        "process_profiles": 14,
    },
    "merged_into": ["cli", "server"],
}
pathlib.Path(sys.argv[1]).write_text(json.dumps(manifest, indent=2) + "\n")
PY
}

coverage_journey_write_manifest_required() {
  coverage_journey_write_manifest "$@" || {
    coverage_journey_fail "cannot write complete real-journey manifest"
    return 1
  }
}

coverage_journey_server_env() {
  local mode="$1"
  COVERAGE_JOURNEY_SERVER_ENV=(
    CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key
    CAESIUM_EVENT_INGEST_API_KEY="${CAESIUM_EVENT_INGEST_API_KEY:-integration-test-key}"
    CAESIUM_LOG_LEVEL=debug
    CAESIUM_DATABASE_SHARDS=4
    CAESIUM_OPEN_LINEAGE_ENABLED=true
    CAESIUM_OPEN_LINEAGE_TRANSPORT=console
    CAESIUM_FRESHNESS_ENABLED=true
    CAESIUM_DATA_ASSERTIONS_ENABLED=true
    CAESIUM_RESOURCE_STATS_ENABLED=true
    CAESIUM_RESOURCE_STATS_SAMPLE_INTERVAL=100ms
    CAESIUM_RIGHT_SIZING_ENABLED=true
    CAESIUM_CONTRACT_ENFORCEMENT=fail
    CAESIUM_CONTRACT_DEPRECATION_WINDOW="${CAESIUM_CONTRACT_DEPRECATION_WINDOW:-5s}"
    CAESIUM_CACHE_PIN_DIGESTS=true
    CAESIUM_REGISTRY_AUTH=127.0.0.1=secret://env/CAESIUM_IT_REGISTRY_CREDS
    CAESIUM_IT_REGISTRY_CREDS=ci-user:ci-pass
    MARKETING_IT_TOKEN=it-marketing-token
    CAESIUM_CACHE_ENABLED=true
    CAESIUM_NOTIFICATION_WATCHER_INTERVAL=1s
    CAESIUM_RATE_LIMIT_PRUNER_ENABLED=true
    CAESIUM_RATE_LIMIT_PRUNE_INTERVAL=500ms
    CAESIUM_RUN_QUEUE_ENABLED=true
    CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true
    CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms
    CAESIUM_FANOUT_MAX_PARTITIONS=8
    CAESIUM_CANCEL_RECONCILE_INTERVAL=2s
  )
  case "$mode" in
    local)
      # Auth stays off. The policy file exists so startup validates secret
      # globs inside this instrumented process: internal/auth/policy/glob.go
      # otherwise never runs on a coverage server, and the diff ratchet
      # rejects the changed file. The auth lane stays file-less on purpose.
      COVERAGE_JOURNEY_SERVER_ENV+=(
        CAESIUM_AUTH_MODE=none
        CAESIUM_AUTH_POLICY_FILE=/etc/caesium/policy/policy.yaml
      )
      ;;
    auth)
      COVERAGE_JOURNEY_SERVER_ENV+=(
        CAESIUM_AUTH_MODE=api-key
        CAESIUM_AUTH_REQUIRE_TLS=false
        CAESIUM_AUTH_KEY_HASH_SECRET=agent-integration-auth-key-hash-secret-000001
        CAESIUM_CONNECTORS_ENABLED=true
        CAESIUM_CONNECTORS_CONFIG_FILE=/etc/caesium/connectors/connections.yaml
        TEMPORAL_TOKEN=agent-integration-connector-token
        CAESIUM_AGENT_REMEDIATION_ENABLED=true
        CAESIUM_AGENT_DEFAULT_PROFILE=triage-only
        CAESIUM_AGENT_MAX_CONCURRENT_SESSIONS=1
        CAESIUM_AGENT_SESSION_TIMEOUT=45s
        CAESIUM_AGENT_INCIDENT_COOLDOWN=1s
        CAESIUM_AGENT_APPROVAL_REDRIVE_INTERVAL=5s
        # LDAP sign-in and group refresh (identity-and-access E1b/E2) against
        # the OpenLDAP fixture this lane starts in the server's network
        # namespace, verified with the lane's throwaway CA. No policy file
        # here, so the fixture groups are mapped by env.
        CAESIUM_AUTH_LDAP_ENABLED=true
        CAESIUM_AUTH_LDAP_URL=ldaps://localhost:636
        CAESIUM_AUTH_LDAP_CA_FILE=/etc/caesium/ldap-tls/ca.crt
        CAESIUM_AUTH_LDAP_BIND_DN=cn=admin,dc=example,dc=org
        CAESIUM_AUTH_LDAP_BIND_PASSWORD=iaa-ldap-admin-secret
        CAESIUM_AUTH_LDAP_USER_BASE_DN=ou=people,dc=example,dc=org
        "CAESIUM_AUTH_LDAP_USER_FILTER=(&(uid={username})(!(description=disabled)))"
        CAESIUM_AUTH_LDAP_GROUP_BASE_DN=ou=groups,dc=example,dc=org
        "CAESIUM_AUTH_LDAP_GROUP_FILTER=(member={dn})"
        CAESIUM_AUTH_LDAP_GROUP_ATTRIBUTE=cn
        CAESIUM_AUTH_LDAP_TIMEOUT=5s
        "CAESIUM_AUTH_ROLE_MAPPING=iaa-ldap-marketing=operator;iaa-ldap-finance=viewer"
      )
      ;;
    git-sync)
      [[ -n "$COVERAGE_GIT_SOURCES_JSON" ]] \
        || { coverage_journey_fail "isolated Git source configuration is missing"; return 1; }
      COVERAGE_JOURNEY_SERVER_ENV+=(
        CAESIUM_AUTH_MODE=none
        CAESIUM_JOBDEF_GIT_ENABLED=true
        CAESIUM_JOBDEF_GIT_ONCE=false
        CAESIUM_JOBDEF_GIT_INTERVAL=500ms
        "CAESIUM_JOBDEF_GIT_SOURCES=$COVERAGE_GIT_SOURCES_JSON"
        # The namespace-allowlist scenario reads the system:git-sync audit rows
        # through the read-only DB console; /v1/auth/audit needs an auth mode.
        CAESIUM_DATABASE_CONSOLE_ENABLED=true
      )
      ;;
    distributed|owner-memory)
      COVERAGE_JOURNEY_SERVER_ENV+=(
        CAESIUM_AUTH_MODE=none
        CAESIUM_EXECUTION_MODE=distributed
        CAESIUM_NODE_ADDRESS=127.0.0.1:9001
        CAESIUM_INTERNAL_WAKEUP_TOKEN=integration-distributed-internal-token
        CAESIUM_INTERNAL_PORT=8443
        CAESIUM_RUN_OWNER_ENABLED=true
        CAESIUM_RUN_LEASE_TTL=30s
        CAESIUM_RUN_OWNER_DISPATCH_INTERVAL=500ms
        CAESIUM_RUN_OWNER_DISPATCH_DEADLINE=5m
        CAESIUM_WORKER_ENABLED=true
        CAESIUM_WORKER_POOL_SIZE=1
        CAESIUM_WORKER_POLL_INTERVAL=500ms
        CAESIUM_WORKER_RECLAIM_INTERVAL=500ms
        CAESIUM_WORKER_LEASE_TTL=30s
      )
      if [[ "$mode" == "owner-memory" ]]; then
        COVERAGE_JOURNEY_SERVER_ENV+=(
          CAESIUM_RUN_OWNER_IN_MEMORY=true
          CAESIUM_RUN_OWNER_DISPATCH_PROGRESS_DEADLINE=5s
        )
      fi
      ;;
    *)
      coverage_journey_fail "unknown server mode '$mode'"
      return 1
      ;;
  esac
}

coverage_journey_build_named_args() {
  local runner_log="$1"
  shift
  COVERAGE_JOURNEY_NAMED_ARGS=(--log "$runner_log")
  local required_name
  for required_name; do
    COVERAGE_JOURNEY_NAMED_ARGS+=(--required-name "$required_name")
  done
}

coverage_journey_prepare_git_sync_inner() {
  local lane_dir="$1"
  local helper_log="$ARTIFACTS/journeys/git-helper-build-$ID.log"
  local init_log="$ARTIFACTS/journeys/git-fixture-init-$ID.log"
  local git_log="$ARTIFACTS/journeys/git-source-server-$ID.log"
  local probe_log="$ARTIFACTS/journeys/git-source-probe-$ID.log"
  local state_path repo_path server_ready=0 probe_ready=0
  local actual_image running output

  [[ -n "$COVERAGE_BACKEND_PRODUCER_INPUTS" && -f "$COVERAGE_BACKEND_PRODUCER_INPUTS" \
      && ! -L "$COVERAGE_BACKEND_PRODUCER_INPUTS" \
      && "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" =~ ^[0-9a-f]{64}$ ]] \
    || { coverage_journey_fail "Git-sync requires the already-validated immutable task image prerequisite"; return 1; }
  COVERAGE_GIT_TASK_IMAGE_REF="$(python3 - "$COVERAGE_BACKEND_PRODUCER_INPUTS" "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" <<'PY'
import hashlib
import json
import pathlib
import re
import sys

path = pathlib.Path(sys.argv[1])
raw = path.read_bytes()
if hashlib.sha256(raw).hexdigest() != sys.argv[2]:
    raise SystemExit("task image prerequisite digest changed")
value = json.loads(raw)
reference = value.get("task_image_ref")
if not isinstance(reference, str) or not reference or re.search(r"[\x00-\x20]", reference):
    raise SystemExit("task image reference is absent or malformed")
print(reference)
PY
)" || { coverage_journey_fail "cannot read the pinned Git-sync task image reference"; return 1; }

  COVERAGE_GIT_SERVER_ALIAS="coverage-git-$ID"
  COVERAGE_GIT_SOURCE_ID="$COVERAGE_GIT_SERVER_ALIAS"
  COVERAGE_GIT_SOURCE_URL="git://$COVERAGE_GIT_SERVER_ALIAS:9418/coverage.git"
  COVERAGE_GIT_SERVER_NAME="${ID}-journey-git-source"
  coverage_journey_require_absent container "$COVERAGE_GIT_SERVER_NAME" || return 1
  COVERAGE_GIT_SOURCES_JSON="$(python3 - "$COVERAGE_GIT_SOURCE_URL" "$COVERAGE_GIT_SOURCE_ID" <<'PY'
import json
import sys
url, source_id = sys.argv[1:]
print(json.dumps([{
    "url": url,
    "ref": "main",
    "path": "jobs",
    "globs": ["**/*.job.yaml"],
    "source_id": source_id,
    "interval": "500ms",
    "once": False,
    "namespaces": ["default"],
}], separators=(",", ":")))
PY
)" || { coverage_journey_fail "cannot encode the isolated Git source configuration"; return 1; }
  COVERAGE_GIT_FIXTURE_ROOT="$(mktemp -d "$ARTIFACTS/journeys/git-source-fixture-$ID.XXXXXX")" \
    || { coverage_journey_fail "cannot create a fresh Git source fixture directory"; return 1; }
  coverage_journey_register_git_dir "$COVERAGE_GIT_FIXTURE_ROOT" || return 1
  COVERAGE_GIT_HELPER_DIR="$(mktemp -d "$ARTIFACTS/journeys/git-source-helper-$ID.XXXXXX")" \
    || { coverage_journey_fail "cannot create a fresh Git helper directory"; return 1; }
  coverage_journey_register_git_dir "$COVERAGE_GIT_HELPER_DIR" || return 1
  chmod 0777 "$COVERAGE_GIT_FIXTURE_ROOT" "$COVERAGE_GIT_HELPER_DIR" \
    || { coverage_journey_fail "cannot prepare owned Git fixture mounts"; return 1; }
  mkdir -p "$lane_dir/evidence" || { coverage_journey_fail "cannot create Git-sync evidence directory"; return 1; }
  if [[ -e "$lane_dir/evidence/git-sync.json" || -L "$lane_dir/evidence/git-sync.json" ]]; then
    coverage_journey_fail "refusing pre-existing Git-sync semantic receipt"
    return 1
  fi

  log "building uninstrumented Git fixture helper in the pinned builder image"
  local -a git_helper_cache_args=()
  if [[ -n "${CAESIUM_COVERAGE_GOCACHE:-}" && ! -L "$CAESIUM_COVERAGE_GOCACHE" ]]; then
    mkdir -p "$CAESIUM_COVERAGE_GOCACHE"
    if [[ -d "$CAESIUM_COVERAGE_GOCACHE" && ! -L "$CAESIUM_COVERAGE_GOCACHE" ]]; then
      git_helper_cache_args+=(-v "$CAESIUM_COVERAGE_GOCACHE:/root/.cache/go-build")
    fi
  fi
  if ! coverage_journey_run_builder_prep "${ID}-journey-git-helper-build" git-prep-build "$helper_log" 900 \
    --network none \
    ${git_helper_cache_args[@]+"${git_helper_cache_args[@]}"} \
    -v "$ROOT:/source:ro" -v "$COVERAGE_GIT_HELPER_DIR:/fixture-bin" -w /source \
    -e GOTOOLCHAIN=local -e GOPROXY=off -e GOFLAGS=-buildvcs=false \
    "$BUILDER_RUN_IMAGE" go build -tags=integration -o /fixture-bin/git-source ./test/fixtures/git-source \
  ; then
    log "Git fixture helper build failed; sanitized diagnostic follows"
    if [[ -f "$helper_log" ]]; then coverage_journey_log_redacted <"$helper_log" >&2; fi
    return 1
  fi
  [[ -f "$COVERAGE_GIT_HELPER_DIR/git-source" && ! -L "$COVERAGE_GIT_HELPER_DIR/git-source" ]] \
    || { coverage_journey_fail "builder did not produce the owned Git fixture helper"; return 1; }

  log "creating the local Git source fixture with native Git in the pinned builder"
  if ! coverage_journey_run_builder_prep "${ID}-journey-git-fixture-init" git-prep-init "$init_log" 300 \
    --network none \
    -v "$COVERAGE_GIT_HELPER_DIR:/fixture-bin:ro" -v "$COVERAGE_GIT_FIXTURE_ROOT:/fixture:rw" \
    --entrypoint /fixture-bin/git-source "$BUILDER_RUN_IMAGE" \
    init --repo /fixture/coverage.git --alias "$COVERAGE_GIT_SERVER_ALIAS" \
    --source-id "$COVERAGE_GIT_SOURCE_ID" --image "$COVERAGE_GIT_TASK_IMAGE_REF" \
    --url "$COVERAGE_GIT_SOURCE_URL"; then
    log "Git fixture initialization failed; sanitized diagnostic follows"
    if [[ -f "$init_log" ]]; then coverage_journey_log_redacted <"$init_log" >&2; fi
    return 1
  fi
  state_path="$COVERAGE_GIT_FIXTURE_ROOT/state.json"
  repo_path="$COVERAGE_GIT_FIXTURE_ROOT/coverage.git"
  if [[ -L "$COVERAGE_GIT_FIXTURE_ROOT" || ! -d "$COVERAGE_GIT_FIXTURE_ROOT" \
      || -L "$state_path" || ! -f "$state_path" || -L "$repo_path" || ! -d "$repo_path" ]]; then
    coverage_journey_fail "Git fixture state or repository is not a fresh regular owned path"
    return 1
  fi
  COVERAGE_GIT_INITIAL_COMMIT="$(python3 - "$state_path" "$COVERAGE_GIT_SERVER_ALIAS" "$COVERAGE_GIT_SOURCE_ID" "$COVERAGE_GIT_SOURCE_URL" "$COVERAGE_GIT_TASK_IMAGE_REF" <<'PY'
import json
import pathlib
import re
import sys

path = pathlib.Path(sys.argv[1])
alias, source_id, url, image = sys.argv[2:]
value = json.loads(path.read_text())
expected = {
    "schema_version": 1,
    "alias": alias,
    "source_id": source_id,
    "url": url,
    "ref": "main",
    "path": "jobs/imported.job.yaml",
    "image": image,
}
if any(value.get(key) != expected_value for key, expected_value in expected.items()):
    raise SystemExit("Git fixture state differs from its requested source configuration")
if set(value) != set(expected) | {"initial_commit", "git_version"} or type(value.get("schema_version")) is not int:
    raise SystemExit("Git fixture state schema is unexpected")
commit = value.get("initial_commit")
if not isinstance(commit, str) or not re.fullmatch(r"[0-9a-f]{40}", commit):
    raise SystemExit("Git fixture initial commit is not a full SHA-1")
git_version = value.get("git_version")
if not isinstance(git_version, str) or not git_version.startswith("git version "):
    raise SystemExit("Git fixture does not record native Git provenance")
print(commit)
PY
)" || { coverage_journey_fail "Git fixture initialization receipt is invalid"; return 1; }

  coverage_journey_require_absent container "$COVERAGE_GIT_SERVER_NAME" || return 1
  COVERAGE_JOURNEY_BUILDER_PENDING_NAMES+=("$COVERAGE_GIT_SERVER_NAME")
  COVERAGE_GIT_SERVER_ID="$("$CONTAINER_CLI" run -d --pull=never --platform "$PLATFORM" \
    --name "$COVERAGE_GIT_SERVER_NAME" \
    --label "caesium.coverage.owner=$CANDIDATE_SHA" \
    --label "caesium.coverage.run=$ID" \
    --label caesium.coverage.lane=git-source \
    --network "$NETWORK" --network-alias "$COVERAGE_GIT_SERVER_ALIAS" \
    -v "$COVERAGE_GIT_HELPER_DIR:/fixture-bin:ro" \
    -v "$COVERAGE_GIT_FIXTURE_ROOT:/fixture:ro" \
    --entrypoint /fixture-bin/git-source "$BUILDER_RUN_IMAGE" \
    serve --repo /fixture/coverage.git --url "$COVERAGE_GIT_SOURCE_URL" --listen 0.0.0.0:9418)" \
    || { coverage_journey_fail "could not start the owned private Git fixture server"; return 1; }
  [[ "$COVERAGE_GIT_SERVER_ID" =~ ^[0-9a-f]{64}$ ]] \
    || { coverage_journey_fail "Git fixture server has no immutable container ID"; return 1; }
  COVERAGE_JOURNEY_BUILDER_PENDING_NAMES=()
  coverage_journey_track_builder_id "$COVERAGE_GIT_SERVER_ID"
  actual_image="$("$CONTAINER_CLI" inspect -f '{{.Image}}' "$COVERAGE_GIT_SERVER_ID" 2>/dev/null || true)"
  [[ "$actual_image" == "$BUILDER_RUN_IMAGE" ]] \
    || { coverage_journey_fail "Git fixture server image differs from the pinned builder"; return 1; }

  for _ in $(seq 1 60); do
    running="$("$CONTAINER_CLI" inspect -f '{{.State.Running}}' "$COVERAGE_GIT_SERVER_ID" 2>/dev/null || true)"
    [[ "$running" == true ]] || break
    "$CONTAINER_CLI" logs "$COVERAGE_GIT_SERVER_ID" >"$git_log" 2>&1 || true
    if grep -Fxq '{"phase":"git-fixture-ready"}' "$git_log"; then
      server_ready=1
      break
    fi
    sleep 0.5
  done
  [[ "$server_ready" -eq 1 ]] || {
    log "Git fixture server did not prove bound readiness; sanitized logs follow"
    if [[ -f "$git_log" ]]; then coverage_journey_log_redacted <"$git_log" >&2; fi
    return 1
  }

  if ! coverage_journey_run_builder_prep "${ID}-journey-git-probe" git-prep-probe "$probe_log" 30 \
      --network "$NETWORK" -v "$COVERAGE_GIT_HELPER_DIR:/fixture-bin:ro" \
      --entrypoint git "$BUILDER_RUN_IMAGE" -c protocol.version=0 ls-remote \
      "$COVERAGE_GIT_SOURCE_URL" refs/heads/main; then
    log "native Git protocol-v0 readiness probe did not return the exact initial commit"
    if [[ -f "$probe_log" ]]; then coverage_journey_log_redacted <"$probe_log" >&2; fi
    return 1
  fi
  output="$(cat "$probe_log")"
  if [[ "$output" != "$COVERAGE_GIT_INITIAL_COMMIT$(printf '\t')refs/heads/main" ]]; then
    coverage_journey_prep_mark_failed
    log "native Git protocol-v0 readiness probe returned an unexpected ref"
    coverage_journey_log_redacted <"$probe_log" >&2
    return 1
  fi
  probe_ready=1
  [[ "$probe_ready" -eq 1 ]]
}

coverage_journey_prepare_git_sync() {
  coverage_journey_with_prep_signal_cleanup coverage_journey_prepare_git_sync_inner "$@"
}

coverage_journey_run_lane() {
  local lane="$1" mode="$2" pattern="$3" min_pass="$4" cli_dir="$5"
  shift 5
  local lane_dir="$RAW/journeys/$lane"
  local server_name="${ID}-journey-${lane}"
  local runner_name="${ID}-journey-runner-${lane}"
  local server_id="" ready=0 test_rc=125 passes=0
  local stop_rc=1 flush_rc=1 exit_code=1 oom=true killed=false complete=false missing=true
  local key="" auth_env="" runner_log="$ARTIFACTS/journeys/$lane.log"
  local named_result="$lane_dir/named-pass-results.json" named_rc=1 named_valid=false
  local fixture_receipt="" fixture_valid=true git_cleanup_rc=0
  local fixture_validation="$lane_dir/evidence/collector-validation.json" server_finished_at=""
  local agent_port="" CAESIUM_AGENT_API_EXTERNAL_URL=""
  local cli_raw="$lane_dir/cli" server_raw="$lane_dir/server"
  local ldap_tls="$lane_dir/ldap-tls" ldap_name="${ID}-journey-${lane}-ldap" ldap_id=""
  local ldap_image="${CAESIUM_COVERAGE_LDAP_IMAGE:-}"
  local -a server_args runner_args runner_payload_args

  coverage_journey_require_absent container "$server_name" || return 1
  if [[ -e "$lane_dir" || -L "$lane_dir" ]]; then
    coverage_journey_fail "refusing pre-existing lane artifact path $lane_dir"
    return 1
  fi
  mkdir -p "$cli_raw" "$server_raw" "$ARTIFACTS/journeys" \
    || { coverage_journey_fail "cannot create lane artifacts for '$lane'"; return 1; }
  chmod 0777 "$cli_raw" "$server_raw" \
    || { coverage_journey_fail "cannot prepare lane GOCOVERDIRs for '$lane'"; return 1; }
  : >"$runner_log" || { coverage_journey_fail "cannot create test log for '$lane'"; return 1; }

  if [[ "$mode" == "git-sync" ]]; then
    coverage_journey_prepare_git_sync "$lane_dir" || return 1
    fixture_receipt="$lane_dir/evidence/git-sync.json"
  fi

  coverage_journey_server_env "$mode" || return 1
  if [[ "$mode" == "auth" ]]; then
    agent_port="$(coverage_journey_free_tcp_port)" \
      || { coverage_journey_fail "cannot choose an isolated auth callback port"; return 1; }
    if [[ ! "$agent_port" =~ ^[0-9]{1,5}$ ]] || ((agent_port <= 0 || agent_port > 65535)); then
      coverage_journey_fail "auth callback port is invalid"
      return 1
    fi
    # Match the normal auth integration recipe's published-port route while
    # choosing a fresh port for this collector run. Do not inherit the
    # operator-facing justfile override into an isolated coverage server.
    CAESIUM_AGENT_API_EXTERNAL_URL="http://172.17.0.1:$agent_port"
    COVERAGE_JOURNEY_SERVER_ENV+=("CAESIUM_API_EXTERNAL_URL=$CAESIUM_AGENT_API_EXTERNAL_URL")
  fi
  server_args=(
    run -d --pull=never
    --name "$server_name"
    --label "caesium.coverage.owner=$CANDIDATE_SHA"
    --label "caesium.coverage.run=$ID"
    --label "caesium.coverage.lane=$lane"
    --platform "$PLATFORM"
    --network "$NETWORK"
    --privileged
    --user 10001:10001
    --group-add "$SOCK_GID"
    -e GOCOVERDIR=/var/lib/caesium/coverage
    -e CAESIUM_DATABASE_PATH=/var/lib/caesium/dqlite
    -e DOCKER_HOST=unix:///var/run/docker.sock
    -v "$SOCK:/var/run/docker.sock"
    -v "$server_raw:/var/lib/caesium/coverage"
  )
  if [[ -n "$agent_port" ]]; then
    server_args+=(-p "$agent_port:8080")
  fi
  if [[ "$mode" == "auth" ]]; then
    # The OpenLDAP fixture (scripts/ldap-fixture.sh) is a pre-pulled, pinned
    # image: this collector never pulls.
    [[ "$ldap_image" =~ ^sha256:[0-9a-f]{64}$ ]] \
      || { coverage_journey_fail "CAESIUM_COVERAGE_LDAP_IMAGE must name the prepared OpenLDAP fixture image by ID"; return 1; }
    coverage_journey_require_absent container "$ldap_name" || return 1
    bash "$ROOT/scripts/ldap-fixture.sh" tls "$ldap_tls" \
      || { coverage_journey_fail "cannot create the LDAP fixture's TLS material"; return 1; }
    server_args+=(
      -v "$ROOT/test/fixtures/connectors/connections.yaml:/etc/caesium/connectors/connections.yaml:ro"
      -v "$ldap_tls:/etc/caesium/ldap-tls:ro"
    )
  fi
  if [[ "$mode" == "local" ]]; then
    server_args+=(
      -v "$ROOT/test/testdata/policy/coverage-secret-glob.yaml:/etc/caesium/policy/policy.yaml:ro"
    )
  fi
  local env_value
  for env_value in "${COVERAGE_JOURNEY_SERVER_ENV[@]}"; do
    server_args+=(-e "$env_value")
  done
  server_args+=("$IMAGE_ID" start)

  log "starting real integration coverage lane '$lane' on $IMAGE_ID"
  coverage_journey_track_pending_name "$server_name" || return 1
  server_id="$("$CONTAINER_CLI" "${server_args[@]}")" || {
    coverage_journey_fail "could not start server for lane '$lane'"
    return 1
  }
  [[ -n "$server_id" ]] || { coverage_journey_fail "lane '$lane' server has no container id"; return 1; }
  coverage_journey_track_id "$server_id" || { coverage_journey_fail "cannot retain lane '$lane' server ownership"; return 1; }
  local actual_image
  actual_image="$("$CONTAINER_CLI" inspect -f '{{.Image}}' "$server_id" 2>/dev/null || true)"
  if [[ "$actual_image" != "$IMAGE_ID" ]]; then
    coverage_journey_fail "lane '$lane' server image $actual_image differs from pinned $IMAGE_ID"
    return 1
  fi

  for _ in $(seq 1 120); do
    if "$CONTAINER_CLI" run --pull=never --rm --platform "$PLATFORM" \
        --network "container:$server_id" --user 0:0 --entrypoint wget \
        "$IMAGE_ID" -q -O - http://127.0.0.1:8080/health 2>/dev/null | grep -q healthy; then
      ready=1
      break
    fi
    local running
    running="$("$CONTAINER_CLI" inspect -f '{{.State.Running}}' "$server_id" 2>/dev/null || true)"
    [[ "$running" == "true" ]] || break
    sleep 1
  done
  if [[ "$ready" -ne 1 ]]; then
    log "lane '$lane' server did not become healthy; sanitized logs follow"
    "$CONTAINER_CLI" logs "$server_id" 2>&1 | coverage_journey_log_redacted >&2 || true
    test_rc=125
  else
    if [[ "$lane" == "auth" ]]; then
      local server_logs
      server_logs="$("$CONTAINER_CLI" logs "$server_id" 2>&1 || true)"
      key="$(printf '%s\n' "$server_logs" | awk '/csk_/ { for (i = 1; i <= NF; i++) if ($i ~ /^csk_/) { print $i; exit } }' | tr -d '\r')"
      unset server_logs
      if [[ ! "$key" =~ ^csk_[[:alnum:]_-]+$ ]]; then
        coverage_journey_fail "auth lane did not emit a parseable bootstrap key"
        test_rc=125
      else
        auth_env="$(mktemp "${TMPDIR:-/tmp}/caesium-auth-env-$ID.XXXXXX")"
        chmod 0600 "$auth_env"
        COVERAGE_JOURNEY_SECRET_FILES+=("$auth_env")
        printf 'CAESIUM_AUTH_ADMIN_KEY=%s\nCAESIUM_API_KEY=%s\n' "$key" "$key" > "$auth_env"
      fi
      if [[ -n "$auth_env" ]]; then
        coverage_journey_track_pending_name "$ldap_name" "$ldap_image" || return 1
        ldap_id="$(CAESIUM_LDAP_IMAGE="$ldap_image" bash "$ROOT/scripts/ldap-fixture.sh" run "$CONTAINER_CLI" \
          "$ldap_name" "$server_id" "$ldap_tls" --pull=never --platform "$PLATFORM" \
          --label "caesium.coverage.owner=$CANDIDATE_SHA" --label "caesium.coverage.run=$ID" \
          --label "caesium.coverage.lane=$lane-ldap")" || ldap_id=""
        if [[ "$ldap_id" =~ ^[0-9a-f]{64}$ ]]; then
          coverage_journey_track_id "$ldap_id" "$ldap_image" || { coverage_journey_fail "cannot retain the LDAP fixture's ownership"; return 1; }
        fi
        if [[ ! "$ldap_id" =~ ^[0-9a-f]{64}$ ]] || ! bash "$ROOT/scripts/ldap-fixture.sh" wait "$CONTAINER_CLI" "$ldap_name" >&2; then
          coverage_journey_fail "auth lane OpenLDAP fixture did not start"
          rm -f "$auth_env"
          auth_env=""
          test_rc=125
        fi
      fi
    fi
    if [[ "$test_rc" -ne 125 || "$lane" != "auth" || -n "$auth_env" ]]; then
      # Keep the runner payload separate from lifecycle identity. GitSync uses
      # the detached prep helper below, which must supply its own unique name
      # and owner/run/lane labels for checked join and cleanup.
      runner_payload_args=(
        -v "$ROOT:/source"
        -v "$cli_dir:/coverage-cli:ro"
        -v "$SOCK:/var/run/docker.sock"
        -v "$cli_raw:/coverage"
        -e GOCOVERDIR=/coverage
        -e GOTOOLCHAIN=local
        -e GOPROXY=off
        -e GOFLAGS=-buildvcs=false
        -e CAESIUM_CLI_PATH=/coverage-cli/caesium
        -e CAESIUM_RESOURCE_STRESS_IMAGE="${CAESIUM_RESOURCE_STRESS_IMAGE:-caesiumcloud/resource-stress:latest}"
        -e CAESIUM_MAINTENANCE_JOURNEYS_REQUIRED=true
        -e CAESIUM_MANUAL_TRIGGER_API_KEY=integration-test-key
        -e CAESIUM_EVENT_INGEST_API_KEY="${CAESIUM_EVENT_INGEST_API_KEY:-integration-test-key}"
        -e DOCKER_HOST=unix:///var/run/docker.sock
        --network "container:$server_id"
        -w /source
      )
      if [[ "$mode" == "auth" ]]; then
        # This api-key server deliberately mounts no policy file (it drives the
        # env view and the 409 reload); CAESIUM_IT_AUTH_POLICY=none says so, and
        # requireAuthLane fails on any other auth lane without its fixture.
        runner_payload_args+=(
          --env-file "$auth_env"
          -e CAESIUM_AGENT_AUTH_LANE=true
          -e CAESIUM_IT_AUTH_POLICY=none
          -e CAESIUM_AUTH_MODE=api-key
          -e CAESIUM_AGENT_REMEDIATION_ENABLED=true
          -e CAESIUM_AUTH_KEY_HASH_SECRET=agent-integration-auth-key-hash-secret-000001
          -v "$lane_dir/ldap-tls:/coverage-ldap-tls:ro"
          -e CAESIUM_IT_LDAP_URL=ldaps://localhost:636
          -e CAESIUM_IT_LDAP_CA_FILE=/coverage-ldap-tls/ca.crt
        )
      elif [[ "$mode" == "distributed" || "$mode" == "owner-memory" ]]; then
        runner_payload_args+=(-e CAESIUM_EXECUTION_MODE=distributed)
        if [[ "$mode" == "owner-memory" ]]; then
          runner_payload_args+=(-e CAESIUM_RUN_OWNER_IN_MEMORY=true)
        fi
      elif [[ "$mode" == "git-sync" ]]; then
        runner_payload_args+=(
          -v "$COVERAGE_GIT_FIXTURE_ROOT:/fixture:rw"
          -v "$lane_dir/evidence:/coverage-evidence:rw"
          -e CAESIUM_JOBDEF_GIT_SYNC_LANE=true
          -e CAESIUM_JOBDEF_GIT_ENABLED=true
          -e CAESIUM_JOBDEF_GIT_ONCE=false
          -e CAESIUM_JOBDEF_GIT_INTERVAL=500ms
          -e "CAESIUM_JOBDEF_GIT_SOURCES=$COVERAGE_GIT_SOURCES_JSON"
          -e CAESIUM_JOBDEF_GIT_FIXTURE_ROOT=/fixture
          -e CAESIUM_JOBDEF_GIT_RECEIPT=/coverage-evidence/git-sync.json
        )
      fi
      if [[ "$mode" == "local" ]]; then
        # The local server mounts coverage-secret-glob.yaml (marketing capped at
        # one run); requireMarketingQuota fails, not skips, without this signal.
        runner_payload_args+=(-e CAESIUM_IT_POLICY_FIXTURE=coverage-secret-glob)
      fi
      if [[ -n "${COVERAGE_JOURNEY_TEST_BINARY:-}" ]]; then
        runner_payload_args+=(
          -v "$(dirname "$COVERAGE_JOURNEY_TEST_BINARY"):/coverage-test-bin:ro"
          -e "CAESIUM_INTEGRATION_TEST_BINARY=/coverage-test-bin/$(basename "$COVERAGE_JOURNEY_TEST_BINARY")"
        )
      fi
      runner_payload_args+=("$BUILDER_RUN_IMAGE" sh scripts/integration-test.sh -test.run "$pattern")
      runner_args=(
        run --pull=never --rm --platform "$PLATFORM"
        --name "$runner_name"
        --label "caesium.coverage.owner=$CANDIDATE_SHA"
        --label "caesium.coverage.run=$ID"
        --label "caesium.coverage.lane=$lane-runner"
        "${runner_payload_args[@]}"
      )
      if [[ "$mode" == "git-sync" ]]; then
        # This runner mutates /fixture too: join and remove its exact owned ID
        # before restoration, rather than rely on anonymous --rm acknowledgement.
        local git_runner_log="$ARTIFACTS/journeys/git-runner-$ID.log"
        if coverage_journey_with_prep_signal_cleanup coverage_journey_run_builder_prep \
            "${ID}-journey-git-runner" git-prep-test "$git_runner_log" 1800 "${runner_payload_args[@]}"; then
          test_rc=0
        else
          test_rc="$COVERAGE_JOURNEY_PREP_LAST_EXIT_CODE"
          # Clean join/removal failure cannot become a successful test result.
          [[ "$test_rc" -ne 0 ]] || test_rc=125
        fi
        if [[ -f "$git_runner_log" ]]; then
          coverage_journey_log_redacted <"$git_runner_log" | tee "$runner_log" || return 1
        fi
      else
        set +e
        coverage_journey_require_absent container "$runner_name" || return 1
        coverage_journey_track_pending_name "$runner_name" "$BUILDER_RUN_IMAGE" || {
          coverage_journey_fail "cannot retain lane '$lane' runner ownership"
          return 1
        }
        "$CONTAINER_CLI" "${runner_args[@]}" 2>&1 | coverage_journey_log_redacted | tee "$runner_log"
        local -a pipeline_status=("${PIPESTATUS[@]}")
        test_rc="${pipeline_status[0]:-125}"
        set -e
      fi
      passes="$(grep -cE '^[[:space:]]*--- PASS: TestIntegrationTestSuite/' "$runner_log" 2>/dev/null || true)"
      passes="${passes:-0}"
    fi
  fi

  if [[ -n "$ldap_id" ]]; then
    coverage_journey_remove_owned "$ldap_id" || { coverage_journey_fail "cannot remove the LDAP fixture"; return 1; }
  fi
  coverage_journey_build_named_args "$runner_log" "$@"
  set +e
  python3 "$ROOT/scripts/test_coverage_named_journeys.py" "${COVERAGE_JOURNEY_NAMED_ARGS[@]}" >"$named_result"
  named_rc=$?
  set -e
  [[ "$named_rc" -eq 0 ]] && named_valid=true
  if [[ -n "$fixture_receipt" ]]; then
    if [[ -L "$fixture_receipt" || ! -f "$fixture_receipt" || ! -s "$fixture_receipt" ]]; then
      fixture_valid=false
    fi
  fi

  if [[ -n "$auth_env" ]]; then
    rm -f "$auth_env"
    COVERAGE_JOURNEY_SECRET_FILES=()
  fi
  unset key

  log "flushing '$lane' server coverage via SIGUSR2 and stopping with SIGTERM"
  local stopped
  stopped="$(coverage_journey_resource stop container "$server_id")" || return 1
  flush_rc="$(printf '%s' "$stopped" | python3 -c 'import json,sys; print(json.load(sys.stdin)["flush_rc"])')"
  stop_rc="$(printf '%s' "$stopped" | python3 -c 'import json,sys; print(json.load(sys.stdin)["stop_rc"])')"
  exit_code="$(printf '%s' "$stopped" | python3 -c 'import json,sys; print(json.load(sys.stdin)["State"].get("ExitCode", 1))')"
  oom="$(printf '%s' "$stopped" | python3 -c 'import json,sys; print(str(json.load(sys.stdin)["State"].get("OOMKilled", True)).lower())')"
  server_finished_at="$(printf '%s' "$stopped" | python3 -c 'import json,sys; print(json.load(sys.stdin)["State"].get("FinishedAt", ""))')"
  if [[ "$oom" == "true" || "$exit_code" == "137" ]]; then
    killed=true
  fi
  if [[ "$mode" == "git-sync" && -n "$COVERAGE_GIT_SERVER_ID" ]]; then
    coverage_journey_stop_remove_owned_builder "$COVERAGE_GIT_SERVER_ID" || git_cleanup_rc=1
  fi
  if [[ -n "$fixture_receipt" ]]; then
    set +e
    python3 "$ROOT/scripts/test_coverage_named_journeys.py" validate-git-receipt \
      --receipt "$fixture_receipt" \
      --state "$COVERAGE_GIT_FIXTURE_ROOT/state.json" \
      --server-finished-at "$server_finished_at" >"$fixture_validation" 2>"$ARTIFACTS/journeys/git-sync-receipt-validation-$ID.log"
    local receipt_validation_rc=$?
    set -e
    if [[ "$receipt_validation_rc" -ne 0 ]]; then
      fixture_valid=false
      log "Git-sync semantic receipt failed validation; sanitized diagnostic follows"
      coverage_journey_log_redacted <"$ARTIFACTS/journeys/git-sync-receipt-validation-$ID.log" >&2 || true
    fi
  fi
  if [[ "$flush_rc" -eq 0 && "$stop_rc" -eq 0 && "$killed" == false && "$exit_code" == "0" ]] \
      && gocoverdir_complete "$cli_raw" && gocoverdir_complete "$server_raw" \
      && [[ "$test_rc" -eq 0 && "$passes" -ge "$min_pass" && "$named_valid" == true \
          && "$fixture_valid" == true && "$git_cleanup_rc" -eq 0 ]]; then
    complete=true
    missing=false
  else
    missing=$(gocoverdir_complete "$cli_raw" && gocoverdir_complete "$server_raw" && echo false || echo true)
  fi
  coverage_journey_remove_owned "$server_id" || complete=false
  coverage_journey_write_record "$lane" "$pattern" "$min_pass" "$test_rc" "$passes" \
    "$server_id" "$stop_rc" "$exit_code" "$oom" "$complete" "$missing" "$killed" "$flush_rc" "$named_result" \
    "$fixture_receipt" "$fixture_validation" "$fixture_valid" \
    "$COVERAGE_GIT_SERVER_ID" "$([[ "$git_cleanup_rc" -eq 0 ]] && echo true || echo false)" "$BUILDER_RUN_IMAGE" \
    || { coverage_journey_fail "cannot write provenance for lane '$lane'"; return 1; }

  if [[ "$test_rc" -ne 0 || "$passes" -lt "$min_pass" || "$named_valid" != true ]]; then
    log "lane '$lane' test command exit=$test_rc passes=$passes minimum=$min_pass named_passes_valid=$named_valid"
  fi
  if [[ "$complete" != "true" ]]; then
    log "lane '$lane' did not produce complete verified test+CLI+server evidence"
    if [[ "$test_rc" -ne 0 ]]; then
      log "lane '$lane' server logs (API keys redacted):"
      "$CONTAINER_CLI" logs "$server_id" 2>&1 | coverage_journey_log_redacted >&2 || true
    fi
    return 1
  fi

  COVERAGE_JOURNEY_CLI_DIRS+=("$cli_raw")
  COVERAGE_JOURNEY_SERVER_DIRS+=("$server_raw")
  COVERAGE_JOURNEY_NAMES+=("$lane")
}

coverage_journey_prepare_test_binary() {
  # Compile the uninstrumented ./test integration test binary once in the
  # pinned builder image so all five Go integration coverage lanes reuse it
  # instead of paying five redundant cold CGO compilations.
  local bin_dir build_log="$ARTIFACTS/journeys/integration-test-bin-build-$ID.log"
  local -a cache_args=()
  bin_dir="$(mktemp -d "$ARTIFACTS/coverage-test-bin-$ID.XXXXXX")" \
    || { coverage_journey_fail "cannot allocate integration test binary directory"; return 1; }
  COVERAGE_JOURNEY_TEMP_DIRS+=("$bin_dir")
  chmod 0777 "$bin_dir" || { coverage_journey_fail "cannot prepare integration test binary directory"; return 1; }
  if [[ -n "${CAESIUM_COVERAGE_GOCACHE:-}" && ! -L "$CAESIUM_COVERAGE_GOCACHE" ]]; then
    mkdir -p "$CAESIUM_COVERAGE_GOCACHE"
    if [[ -d "$CAESIUM_COVERAGE_GOCACHE" && ! -L "$CAESIUM_COVERAGE_GOCACHE" ]]; then
      cache_args+=(-v "$CAESIUM_COVERAGE_GOCACHE:/root/.cache/go-build")
    fi
  fi
  log "compiling uninstrumented integration test binary once in the pinned builder image"
  if ! coverage_journey_with_prep_signal_cleanup coverage_journey_run_builder_prep \
      "${ID}-journey-test-bin-build" test-bin-build "$build_log" 900 \
      --network none \
      ${cache_args[@]+"${cache_args[@]}"} \
      -v "$ROOT:/source" \
      -v "$bin_dir:/coverage-test-bin" \
      -w /source \
      -e GOTOOLCHAIN=local \
      -e GOPROXY=off \
      -e GOFLAGS=-buildvcs=false \
      "$BUILDER_RUN_IMAGE" \
      sh -c 'set -eu; trap "chmod -R a+rX /root/.cache/go-build 2>/dev/null || true" EXIT; mkdir -p ui/dist && touch ui/dist/index.html && go test -tags=integration -c -o /coverage-test-bin/integration.test ./test'; then
    log "integration test binary compilation failed; sanitized diagnostic follows"
    if [[ -f "$build_log" ]]; then coverage_journey_log_redacted <"$build_log" >&2; fi
    return 1
  fi
  if [[ ! -x "$bin_dir/integration.test" || -L "$bin_dir/integration.test" ]]; then
    coverage_journey_fail "pinned builder did not produce the integration test binary"
    return 1
  fi
  COVERAGE_JOURNEY_TEST_BINARY="$bin_dir/integration.test"
  export COVERAGE_JOURNEY_TEST_BINARY
}

run_coverage_journeys() {
  if [[ "$CONTAINER_CLI" != "docker" ]]; then
    coverage_journey_fail "selected live integration journeys require the Docker daemon and Docker test engine"
    return 1
  fi
  if [[ "$IMAGE_PROVENANCE" != "built-by-this-run" || "$IMAGE_VERIFIED" != "true" ]]; then
    coverage_journey_fail "real journeys require the coverage image built and verified by this collection"
    return 1
  fi
  mkdir -p "$RAW/journeys" "$ARTIFACTS/journeys"
  chmod 0777 "$RAW/journeys"

  # Extract the candidate CLI from the exact same immutable image as each
  # instrumented server. The test runner itself is not part of the coverage
  # profile; it only invokes this candidate binary and public HTTP surfaces.
  local cli_dir cli_ctr cli_digest lane
  cli_dir="$(mktemp -d "$ARTIFACTS/coverage-cli-$ID.XXXXXX")"
  COVERAGE_JOURNEY_TEMP_DIRS+=("$cli_dir")
  cli_ctr="$("$CONTAINER_CLI" create --pull=never --platform "$PLATFORM" \
    --label "caesium.coverage.owner=$CANDIDATE_SHA" \
    --label "caesium.coverage.run=$ID" \
    --label caesium.coverage.lane=cli-extract \
    --entrypoint true "$IMAGE_ID")" || {
      coverage_journey_fail "could not create candidate CLI extraction container"
      return 1
    }
  coverage_journey_track_id "$cli_ctr" || { coverage_journey_fail "cannot retain candidate CLI extraction ownership"; return 1; }
  if ! "$CONTAINER_CLI" cp "$cli_ctr:/bin/caesium" "$cli_dir/caesium"; then
    coverage_journey_fail "could not extract candidate CLI from $IMAGE_ID"
    return 1
  fi
  coverage_journey_remove_owned "$cli_ctr" || return 1
  chmod 0755 "$cli_dir/caesium"
  cli_digest="$(python3 - "$cli_dir/caesium" <<'PY'
import hashlib
import pathlib
import sys
print(hashlib.sha256(pathlib.Path(sys.argv[1]).read_bytes()).hexdigest())
PY
)" || { coverage_journey_fail "cannot fingerprint candidate CLI"; return 1; }
  [[ "$cli_digest" =~ ^[0-9a-f]{64}$ ]] || { coverage_journey_fail "candidate CLI digest is invalid"; return 1; }
  printf '{"schema_version":1,"candidate_sha":"%s","image_id":"%s","cli_sha256":"%s","image_provenance":"%s","verified":%s}\n' \
    "$CANDIDATE_SHA" "$IMAGE_ID" "$cli_digest" "$IMAGE_PROVENANCE" "$IMAGE_VERIFIED" \
    > "$ARTIFACTS/journeys/cli-image.json" || { coverage_journey_fail "cannot record candidate CLI identity"; return 1; }

  # Each regex is suite-qualified. Distributed and owner-memory filters match
  # the checked-in justfile lanes; the local/auth filters add existing live
  # API/CLI journeys that exercise changed caller paths without relying on
  # synthetic handler or unit profiles.
  local local_pattern auth_pattern distributed_pattern owner_pattern
  local_pattern='TestIntegrationTestSuite/(TestEventAndTriggerCLIWithWebhookReceiptLog|TestEventIngestRoutesEventTriggerJob|TestWebhookPathFiresHTTPAndEventTriggers|TestJobApplyThenExportInspectsDeployedPipeline|TestJobDiffCLIPrintsBreakingContractFindings|TestJobApplyReconcilesExistingDefinition|TestCacheHitSkipsExecution|TestCacheHitDAGOutputPropagation|TestCacheChainValuesBreaksUpstreamChurn|TestCacheManagementListAndInvalidate|TestCacheInvalidationForcesReexecution|TestFreshnessEvaluatorStateTransitions|TestFreshnessConsumedSnapshotTakenAtRunStart|TestFreshnessDerivedRunExecutesWithoutConcurrencyPolicy|TestFreshnessDerivedRunExecutesUnderConcurrencyPolicy|TestFreshnessDerivedRunHonoursJobPause|TestFreshnessDerivedRunCoalescesAJobsStaleOutputs|TestArrivalEventAdvancesSourceDatasetWatermark|TestLineageImpactReturnsDownstream|TestBackfillCLILifecycle|TestBackfillBasicHappyPath|TestBackfillListAndGet|TestBackfillReprocessNone|TestBackfillReprocessAll|TestBackfillValidationEndBeforeStart|TestNotificationChannelAndPolicyByID|TestReplayRESTEndpointIdempotencyAndSafety|TestReplayRESTEndpointConcurrentIdempotency|TestReplayRESTEndpointBaselineWithoutTaskRunsIs4xx|TestReplayMatrixCachePrunedFailsClosed|TestReplayMatrixBaselineScopedReplaySafeGate|TestRunReplayCLIJSONStdoutIdempotencyAndDiff|TestRunRetryCLIRoutesOverServer|TestReproduceCLIDryRunAndRunMode|TestReproduceDescriptorEndpointRoundTrip|TestDataAssertionsFeatureFlagIsReportedByLiveServer|TestDataAssertionsDatasetOperatorReads|TestRunAssertionsShowPassingAndViolatedResults|TestRunListPaginationPagesRealRuns)'
  auth_pattern='TestIntegrationTestSuite/(TestAgentProfileCLIListJSONStdout|TestAgentProfileCRUD|TestAgentProfileCreateRejectsUnsupportedSecretProvider|TestJobdefLintVerifiesRemediationProfileReference|TestAuthKeyLifecycleCLI|TestAuthAuditCLI|TestAuthKeysREST|TestAuthJobApplyCLI|TestNotificationChannelAndPolicyMutationsAreAudited)'
  local_pattern="${local_pattern%)}|TestCaesiumWhyExplainsHitAndMiss|TestRunDiffAttributesChangedField|TestRunDiffRESTEndpointCoversHTTPSurface|TestReproducibilityReceiptRoundTrip|TestContractGraphCLIJSONReportsInferredEdge|TestContractsGraphEndpointReportsInferredEdgeAndFeatureFlag|TestJobLintServerJSONReportsContractFinding|TestContractCheckFailsOnBreakingLocalChange|TestCheckImagesCLIGatesLocalDockerAvailability|TestAtomSpecPersistence|TestDatasetRESTAndCLIListSurfacesManualAdvance|TestIncidentRoutesGatedOffByDefault|TestDevOnceExecutesDAG|TestDevOnceRunTimeoutStopsAndRemovesContainer|TestDevOnceSIGINTStopsAndRemovesContainer|TestTestCommandValidatesDefinitions|TestTestCommandRunsHarnessScenarioWithObservabilityAssertions|TestFreshnessCronTickSkipsFreshOutput|TestAutomaticRetryDelayConstantAndBackoff|TestCacheCLIListsInvalidatesAndPrunes|TestNativeTaskSIGTERMResultClassification)"
  local_pattern="${local_pattern%)}|TestRunReplayCLIReexecutesQuarantinedLocal)"
  auth_pattern="${auth_pattern%)}|TestIncidentCLIListJSONStdout|TestIncidentApprovalDecisionsCLI|TestIncidentApprovalWhyExplains|TestIncidentEscalationDeliversNotifiableEvent|TestIncidentOpenedEventObservable|TestIncidentApplyJobdefPatchCannotEditItsOwnPolicy|TestIncidentApprovalSecondPendingRequestStaysDecidable|TestIncidentPerClassNarrowingGatesTheMatchingClass|TestIncidentPerClassNarrowingIgnoresNonMatchingClass|TestScopedKeyWhoamiAllowed|TestScopedKeyAllowDenyMatrix|TestHoldDatasetCLIReleaseReopensTheGate|TestIncidentBundleFromRealFailure|TestPublicListingsOrderByAndRefuseInvalidTerms)"

  local_pattern="${local_pattern%)}|TestJobSchemaNamespaceDocumentation|TestCacheNamespaceMove)"
  # Namespace run quota (identity-and-access D1 + D2): the local server's
  # policy caps marketing at one run, so these drive the admission gate, the
  # dequeuer's quota drain, the retry refusals, the backfill wait and the
  # `caesium job queue` hold.
  local_pattern="${local_pattern%)}|TestNamespaceQuotaHoldsSecondPolicyFreeRun|TestNamespaceQuotaRefusesRetryAtCap|TestNamespaceQuotaBackfillWaitsAndCompletes)"
  # Queued-run cancel (DELETE /v1/jobs/:id/queue/:queue_id, whose handler D1
  # scoped to the row's queued namespace): a queue-policy job parks its second
  # run and the scenario cancels the row through the live endpoint.
  local_pattern="${local_pattern%)}|TestJobQueueCancelEndpointDeletesUnclaimedRowOnly)"
  # Exercise the running-run cancel endpoint via the CLI on the live server.
  local_pattern="${local_pattern%)}|TestOperatorCancelStopsOneRunAndLeavesAnother)"
  # Park run disposition on upstream dataset holds (#397): opens a real hold,
  # parks a `park` consumer run with `dataset_hold`, releases the hold, and
  # observes the leader-gated hold drainer promote the parked row.
  local_pattern="${local_pattern%)}|TestDataAssertionsOnUpstreamHoldParkDrainsOnRelease)"
  # Namespace secret scoping end to end (identity-and-access C5): the local
  # server's fixture gives marketing env/MARKETING_* only, so a FINANCE_
  # reference is refused by server lint and at run time (config class in
  # `caesium why`), and the allowed reference resolves.
  local_pattern="${local_pattern%)}|TestSecretScopeMarketingAllowList)"
  auth_pattern="${auth_pattern%)}|TestIncidentNamespaceLifecycle)"
  # The access policy endpoints (GET/POST /v1/auth/policy): this api-key server
  # mounts no policy file, so the scenario drives the no-file env view and 409.
  auth_pattern="${auth_pattern%)}|TestAuthPolicyShowAndReloadSurface)"
  # User and session administration (/v1/auth/users*, /v1/auth/sessions and
  # `caesium auth user`): the api-key lifecycle and the non-cluster-admin
  # denials. The cookie-admin scenario rewrites a policy file, which this
  # server does not mount, so it runs on the agent lane only.
  auth_pattern="${auth_pattern%)}|TestAuthUserAdministrationLifecycle|TestAuthUserAdministrationDeniesNonClusterAdmins)"
  # Declared namespaces for cluster viewers (GET /v1/auth/namespaces).
  auth_pattern="${auth_pattern%)}|TestAuthNamespacesRoute)"
  # User-bound API keys (E4): validation, listing under the user, rotation
  # refusal and every revocation path. Its user matches no binding, so it
  # passes on this no-policy server; the policy-dependent grant scenario
  # (TestAuthUserBoundKeyGrantsFollowPolicy) runs on the agent lane only.
  auth_pattern="${auth_pattern%)}|TestAuthUserBoundKeyLifecycle)"
  # Confined job writes and trigger tenancy (identity-and-access B9): the
  # confined apply, legacy create, webhook-path race and trigger PATCH. Rule 1
  # only, which needs no policy file (this server mounts none) nor a catalog
  # connection.
  auth_pattern="${auth_pattern%)}|TestAuthJobdefApplyLateRefusalRollsBack|TestAuthLegacyJobCreateConfined|TestAuthTriggerTenancyWebhookPathRace|TestAuthTriggerPatchRechecksTenancy)"
  # Namespace-aware DAG snapshots (identity-and-access B7): blame, topology
  # and topology history of a moved job read by viewers confined to each side.
  # Needs neither a policy file nor a catalog connection.
  auth_pattern="${auth_pattern%)}|TestAuthDagSnapshotsFollowNamespaceMoves)"
  # Canonical job aliases (W6-α): a whitespace alias is refused through
  # `caesium job apply`, the apply route and the legacy create route.
  local_pattern="${local_pattern%)}|TestJobApplyRejectsNonCanonicalAlias)"
  # Offline JSON (issue 511): job lint --json, test --json, and dev --once --json
  # exercise the report writers. Unit tests do not count toward this profile.
  local_pattern="${local_pattern%)}|TestJobLintJSONReportsFailingLocalManifest|TestTestJSONReportsSchemaFailureAndHarnessScenario|TestDevOnceJSONRunsLocalJob)"
  # run get/wait/logs (issue #510). fetch.go has no init of its own, so this
  # journey is what covers it on the instrumented CLI.
  local_pattern="${local_pattern%)}|TestRunCLIVerifyLoop)"
  # Saved-field job diff (issue #544): schemaValidation, retries, an edge
  # rewire, and a redacted env change through caesium job diff --server.
  local_pattern="${local_pattern%)}|TestJobDiffCLIReportsSavedFields)"
  # Confined dataset reads and writes (identity-and-access B6): the producer
  # checks behind a confined viewer's derivations and a confined manual
  # advance. Rule 1 only, no catalog connection.
  auth_pattern="${auth_pattern%)}|TestAuthDatasetConfinedProducerChecks)"
  # Aggregate redaction (identity-and-access B5): a marketing-confined viewer
  # reads the lineage impact query and the contract graph over default-
  # namespace jobs, so the confined redaction path runs. Needs no policy file.
  auth_pattern="${auth_pattern%)}|TestAuthAggregateRedactionConfinedToOwnNamespaces)"
  # CLI login (identity-and-access E5): `caesium login --no-browser`/`--code`
  # and the --no-open loopback flow through the live /auth/cli/* routes, the
  # stored credential driving whoami and cache list, and `caesium logout`'s
  # self-revocation. Grants are compared with the user's own session, so the
  # scenarios need no policy file; the refusal scenario spends two limiter
  # windows and runs on the agent lane only.
  auth_pattern="${auth_pattern%)}|TestAuthCLILoginManualCodeFlow|TestAuthCLILoginLoopbackFlow)"
  # Deprecated shared secrets (identity-and-access A6): a principal presenting
  # the ingest and fire secrets is audited under the legacy actors and read
  # back through `caesium auth audit`. Needs no policy file.
  auth_pattern="${auth_pattern%)}|TestAuthLegacySecretAudited)"
  # LDAP sign-in and SSO group refresh (identity-and-access E1b/E2): the
  # no_binding refusal, a directory group change reaching a session and a
  # CLI-only key, a disabled entry revoking both, and stale_groups until a
  # new sign-in, against the OpenLDAP fixture this lane starts. Groups are
  # mapped by CAESIUM_AUTH_ROLE_MAPPING (no policy file); one 401 each in
  # the last two.
  auth_pattern="${auth_pattern%)}|TestAuthLDAPLoginNoBindingBody|TestAuthLDAPGroupRefreshFollowsDirectory|TestAuthLDAPDisabledEntryRevokesCredentials|TestAuthStaleGroupsRefusedUntilRelogin)"
  # List narrowing (identity-and-access W7-delta F2): ?namespace= on the job,
  # trigger and incident lists as a marketing-confined viewer, so the narrowing
  # branches of the three list services run. Needs no policy file.
  auth_pattern="${auth_pattern%)}|TestAuthListNamespaceNarrow)"
  auth_pattern="${auth_pattern%)}|TestAuthTaskApprovalDecisions|TestAuthTaskApprovalNotifications|TestAuthTaskApprovalTimeout)"
  # A dataset hold with recorded downstream consumers (data-circuit-breaker F1):
  # TestHoldDatasetCLIReleaseReopensTheGate holds a dataset nothing consumes, so
  # the stored impact cone stays empty. This one reads the incident as a confined
  # viewer. Real lineage, so it needs no policy file nor a catalog connection.
  auth_pattern="${auth_pattern%)}|TestHoldIncidentCollapsesForeignImpactForConfinedReader)"
  # release_hold through the approval pipeline (data-circuit-breaker F2): a real
  # hold's bundle, metric series and boundary refusal over REST and MCP, then the
  # approved release. Needs no policy file.
  auth_pattern="${auth_pattern%)}|TestHoldReleaseActionRunsThroughApproval)"
  # apply_jobdef_patch on a job with git provenance and no write credential
  # (data-circuit-breaker F3): the approval preview, then the degrade to escalate.
  # Reaches no forge. Needs no policy file.
  auth_pattern="${auth_pattern%)}|TestIncidentGitProvenancePatchDegradesToEscalate)"
  auth_pattern="${auth_pattern%)}|TestIncidentBitbucketDataCenterPatchWithoutGrant)"

  # `caesium why` on a hold-skipped run (data-circuit-breaker F5): a real
  # breach, a refused consumer, the exact summary, a repeat breach and a
  # release. It reaches the admission snapshot, the explainer and the CLI's
  # hold rendering, none of which the other journeys touch.
  local_pattern="${local_pattern%)}|TestWhyExplainsHoldSkippedRun)"
  local_pattern="${local_pattern%)}|TestBitbucketPushWebhook)"

  local_pattern="${local_pattern%)}|TestReproduceDescriptorRetention)"
  auth_pattern="${auth_pattern%)}|TestReproduceDescriptorRetention)"

  local -a local_named_passes=(
    TestCaesiumWhyExplainsHitAndMiss
    TestRunDiffAttributesChangedField
    TestRunDiffRESTEndpointCoversHTTPSurface
    TestReproducibilityReceiptRoundTrip
    TestContractGraphCLIJSONReportsInferredEdge
    TestContractsGraphEndpointReportsInferredEdgeAndFeatureFlag
    TestJobLintServerJSONReportsContractFinding
    TestContractCheckFailsOnBreakingLocalChange
    TestCheckImagesCLIGatesLocalDockerAvailability
    TestAtomSpecPersistence
    TestDatasetRESTAndCLIListSurfacesManualAdvance
    TestIncidentRoutesGatedOffByDefault
    TestDevOnceExecutesDAG
    TestDevOnceRunTimeoutStopsAndRemovesContainer
    TestDevOnceSIGINTStopsAndRemovesContainer
    TestTestCommandValidatesDefinitions
    TestTestCommandRunsHarnessScenarioWithObservabilityAssertions
    TestFreshnessCronTickSkipsFreshOutput
    TestAutomaticRetryDelayConstantAndBackoff
    TestCacheCLIListsInvalidatesAndPrunes
    TestNativeTaskSIGTERMResultClassification
    TestJobSchemaNamespaceDocumentation
    TestCacheNamespaceMove
    TestNamespaceQuotaHoldsSecondPolicyFreeRun
    TestNamespaceQuotaRefusesRetryAtCap
    TestNamespaceQuotaBackfillWaitsAndCompletes
    TestJobQueueCancelEndpointDeletesUnclaimedRowOnly
    TestOperatorCancelStopsOneRunAndLeavesAnother
    TestJobApplyRejectsNonCanonicalAlias
    TestSecretScopeMarketingAllowList
    TestWhyExplainsHoldSkippedRun
    TestBitbucketPushWebhook
  )
  local -a auth_named_passes=(
    TestIncidentCLIListJSONStdout
    TestIncidentApprovalDecisionsCLI
    TestIncidentApprovalWhyExplains
    TestIncidentEscalationDeliversNotifiableEvent
    TestIncidentOpenedEventObservable
    TestIncidentApplyJobdefPatchCannotEditItsOwnPolicy
    TestIncidentApprovalSecondPendingRequestStaysDecidable
    TestIncidentPerClassNarrowingGatesTheMatchingClass
    TestIncidentPerClassNarrowingIgnoresNonMatchingClass
    TestScopedKeyWhoamiAllowed
    TestScopedKeyAllowDenyMatrix
    TestHoldDatasetCLIReleaseReopensTheGate
    TestIncidentBundleFromRealFailure
    TestPublicListingsOrderByAndRefuseInvalidTerms
    TestIncidentNamespaceLifecycle
    TestAuthPolicyShowAndReloadSurface
    TestAuthUserAdministrationLifecycle
    TestAuthUserAdministrationDeniesNonClusterAdmins
    TestAuthNamespacesRoute
    TestAuthUserBoundKeyLifecycle
    TestAuthJobdefApplyLateRefusalRollsBack
    TestAuthLegacyJobCreateConfined
    TestAuthTriggerTenancyWebhookPathRace
    TestAuthTriggerPatchRechecksTenancy
    TestAuthDagSnapshotsFollowNamespaceMoves
    TestAuthDatasetConfinedProducerChecks
    TestAuthAggregateRedactionConfinedToOwnNamespaces
    TestAuthCLILoginManualCodeFlow
    TestAuthCLILoginLoopbackFlow
    TestAuthLegacySecretAudited
    TestAuthLDAPLoginNoBindingBody
    TestAuthLDAPGroupRefreshFollowsDirectory
    TestAuthLDAPDisabledEntryRevokesCredentials
    TestAuthStaleGroupsRefusedUntilRelogin
    TestAuthListNamespaceNarrow
    TestAuthTaskApprovalDecisions
    TestAuthTaskApprovalNotifications
    TestAuthTaskApprovalTimeout
    TestHoldIncidentCollapsesForeignImpactForConfinedReader
    TestHoldReleaseActionRunsThroughApproval
    TestIncidentGitProvenancePatchDegradesToEscalate
    TestIncidentBitbucketDataCenterPatchWithoutGrant
  )
  local -a distributed_named_passes=(
    TestNodeWorkersRoute
    TestAutomaticRetryDelayConstantAndBackoff
    TestReplayIntoMovedNamespaceDropsOldFreshnessViews
  )
  distributed_pattern='TestIntegrationTestSuite/(TestRunConcurrencyStrategies|TestPriorityRunStartSurfacesAndCronDefault|TestFanOut|TestPlainFailure|TestSecretLogs|TestHaltPolicy|TestReplaceCancel|TestRetryAfterApplyExecutesRegisteredCommand|TestRetryValidatesAgainstTheRegisteredOutputSchema|TestDataAssertionsMetricsPersisted|TestResourceStats|TestNodeWorkersRoute|TestAutomaticRetryDelayConstantAndBackoff)'
  # identity-and-access W7-ε: a moved-namespace replay re-executes (distributed only).
  distributed_pattern="${distributed_pattern%)}|TestReplayIntoMovedNamespaceDropsOldFreshnessViews)"
  owner_pattern='TestIntegrationTestSuite/(TestFanOut|TestPlainFailure|TestSecretLogs|TestHaltPolicy|TestResourceStats)'

  local local_min_pass=39
  local auth_min_pass=21
  local distributed_min_pass owner_min_pass
  distributed_min_pass="$(coverage_journey_minimum_passes CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS 20)" || {
    coverage_journey_fail "CAESIUM_DISTRIBUTED_INTEGRATION_MIN_PASS must be a non-negative decimal integer with at most nine digits"
    return 1
  }
  owner_min_pass="$(coverage_journey_minimum_passes CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS 14)" || {
    coverage_journey_fail "CAESIUM_OWNER_MEMORY_INTEGRATION_MIN_PASS must be a non-negative decimal integer with at most nine digits"
    return 1
  }
  local -a local_lane_command=(coverage_journey_run_lane local local "$local_pattern" "$local_min_pass" "$cli_dir" "${local_named_passes[@]}")
  local -a auth_lane_command=(coverage_journey_run_lane auth auth "$auth_pattern" "$auth_min_pass" "$cli_dir" "${auth_named_passes[@]}")
  local -a distributed_lane_command=(coverage_journey_run_lane distributed distributed "$distributed_pattern" "$distributed_min_pass" "$cli_dir" "${distributed_named_passes[@]}")
  local -a owner_lane_command=(coverage_journey_run_lane owner-memory owner-memory "$owner_pattern" "$owner_min_pass" "$cli_dir")
  # Compile ./test once before fanning out into isolated journey containers so
  # the lanes do not redundantly compile the same integration test binary.
  coverage_journey_prepare_test_binary || return 1
  # Each lane has unique container labels/names, raw directories, test logs and
  # server databases. Bound concurrency at three (longest lanes first) so auth
  # backfills the freed slot while local runs, without flooding the hosted
  # runner or merging incomplete lane evidence. Keep git-sync outside the
  # parallel worker subshells because its preparation installs bounded INT/TERM
  # signal cleanup that refuses pre-existing worker traps.
  coverage_journey_run_parallel_pair integration-lanes \
    local "${#local_lane_command[@]}" "${local_lane_command[@]}" \
    distributed "${#distributed_lane_command[@]}" "${distributed_lane_command[@]}" \
    owner-memory "${#owner_lane_command[@]}" "${owner_lane_command[@]}" \
    auth "${#auth_lane_command[@]}" "${auth_lane_command[@]}" || return 1

  # Start the isolated Kubernetes + Podman backend journeys concurrently with
  # git-sync, persistent SSO, and local-retry in the parent shell (each owns
  # disjoint networks, containers, and output directories), then join and
  # validate all four.
  local backend_output="$RAW/journeys/backends"
  local backend_driver_log="$ARTIFACTS/journeys/backend-driver.log"
  local backend_pid="" backend_rc=0 wave2_rc=0
  if [[ "$CONTAINER_CLI" != "docker" ]]; then
    coverage_journey_fail "real backend coverage requires the same Docker daemon as the candidate image"
    return 1
  fi
  if [[ ! "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" =~ ^[0-9a-f]{64}$ || ! "$PRODUCER_CONTEXT_SHA256" =~ ^[0-9a-f]{64}$ ]]; then
    coverage_journey_fail "backend evidence is not bound to staged inputs and the verified producer context"
    return 1
  fi
  if [[ -e "$backend_output" || -L "$backend_output" ]]; then
    coverage_journey_fail "refusing pre-existing backend raw artifact path $backend_output"
    return 1
  fi
  log "running actual Kubernetes and Podman coverage journeys on $PLATFORM (concurrent with git-sync, SSO, and local-retry)"
  python3 "$ROOT/scripts/coverage-backends.py" \
    --context "$PRODUCER_CONTEXT" \
    --context-sha256 "$PRODUCER_CONTEXT_SHA256" \
    --inputs "$COVERAGE_BACKEND_PRODUCER_INPUTS" \
    --inputs-sha256 "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" \
    --output "$backend_output" \
    --backend both \
    --gate \
    --run >"$backend_driver_log" 2>&1 &
  backend_pid=$!
  COVERAGE_JOURNEY_WORKER_PIDS+=("$backend_pid")

  coverage_journey_run_lane \
    git-sync git-sync \
    'TestIntegrationTestSuite/(TestJobdefGitSyncLocalRepositoryUpdatesAndPrunes|TestJobdefGitSyncNamespaceAllowlistSkipsForeignManifests)' \
    2 "$cli_dir" TestJobdefGitSyncLocalRepositoryUpdatesAndPrunes TestJobdefGitSyncNamespaceAllowlistSkipsForeignManifests || wave2_rc=1

  local sso_log sso_rc=0
  if [[ "$wave2_rc" -eq 0 ]]; then
    sso_log="$(mktemp "$ARTIFACTS/journeys/sso-driver-$ID.XXXXXX.log")" \
      || { coverage_journey_fail "cannot allocate SSO driver log"; wave2_rc=1; }
  fi
  if [[ "$wave2_rc" -eq 0 ]]; then
    set +e
    python3 "$ROOT/scripts/coverage-journeys.py" sso \
      --root "$ROOT" \
      --artifacts "$ARTIFACTS/journeys" \
      --raw "$RAW" \
      --coverage-image "$IMAGE_ID" \
      --builder-image "$BUILDER_RUN_IMAGE" \
      --platform "$PLATFORM" \
      --candidate-sha "$CANDIDATE_SHA" \
      --run-id "$ID" \
      --build-context "$BUILD_CONTEXT" \
      --docker-socket "$SOCK" \
      --socket-gid "$SOCK_GID" \
      --backend-inputs "$COVERAGE_BACKEND_PRODUCER_INPUTS" \
      --backend-inputs-sha256 "$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" \
      --image-provenance "$IMAGE_PROVENANCE" \
      --verified "$IMAGE_VERIFIED" >"$sso_log" 2>&1
    sso_rc=$?
    set -e
    if [[ "$sso_rc" -ne 0 ]]; then
      log "persistent SSO journey failed; sanitized driver log follows"
      coverage_journey_log_redacted <"$sso_log" >&2
      wave2_rc=1
    else
      coverage_journey_log_redacted <"$sso_log"
    fi
  fi
  local sso_record="$RAW/journeys/sso/provenance.json"
  local sso_cli_list="$RAW/journeys/sso/cli-dirs.txt"
  local sso_server_list="$RAW/journeys/sso/server-dirs.txt"
  if [[ "$wave2_rc" -eq 0 ]]; then
    if ! SSO_RECORD_SHA="$CANDIDATE_SHA" SSO_RECORD_IMAGE_ID="$IMAGE_ID" SSO_RECORD_RUN_ID="$ID" \
        SSO_RECORD_INPUTS_SHA256="$COVERAGE_BACKEND_PRODUCER_INPUTS_SHA256" \
        SSO_RECORD_RAW_ROOT="$RAW" \
        python3 - "$sso_record" "$COVERAGE_BACKEND_PRODUCER_INPUTS" "$sso_cli_list" "$sso_server_list" <<'PY'
import datetime
import hashlib
import json
import os
import pathlib
import re
import sys

record_path, inputs_path, cli_list_path, server_list_path = map(pathlib.Path, sys.argv[1:])
raw_root = pathlib.Path(os.environ["SSO_RECORD_RAW_ROOT"]).resolve()
record = json.loads(record_path.read_text())
inputs_raw = inputs_path.read_bytes()
inputs = json.loads(inputs_raw)
if hashlib.sha256(inputs_raw).hexdigest() != os.environ["SSO_RECORD_INPUTS_SHA256"]:
    raise SystemExit("SSO backend prerequisite digest changed")
if record.get("complete") is not True or record.get("missing") is not False or record.get("killed") is not False:
    raise SystemExit("SSO record is incomplete")
if record.get("candidate_sha") != os.environ["SSO_RECORD_SHA"]:
    raise SystemExit("SSO record belongs to a different candidate")
if record.get("image_id") != os.environ["SSO_RECORD_IMAGE_ID"]:
    raise SystemExit("SSO record differs from the pinned candidate image")
collector_run_id = record.get("collector_run_id")
if (collector_run_id != os.environ["SSO_RECORD_RUN_ID"]
        or not isinstance(collector_run_id, str)
        or not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,38}[a-z0-9])?", collector_run_id)):
    raise SystemExit("SSO record is not bound to this collector run identity")
generations = record.get("server_generations")
if not isinstance(generations, list) or len(generations) != 2:
    raise SystemExit("SSO record does not contain both server generations")
if [item.get("generation") for item in generations] != [1, 2]:
    raise SystemExit("SSO server generations are not ordered 1 then 2")
for item in generations:
    if item.get("image_id") != os.environ["SSO_RECORD_IMAGE_ID"]:
        raise SystemExit("SSO server generation used a different image")
    if item.get("flush_rc") != 0 or item.get("stop_rc") != 0 or item.get("exit_code") != 0 or item.get("oom_killed") is not False or item.get("running") is not False or item.get("restart_count") != 0:
        raise SystemExit("SSO server generation did not flush and stop cleanly")
if not generations[0].get("container_id") or generations[0].get("container_id") == generations[1].get("container_id"):
    raise SystemExit("SSO server process identity did not change across restart")
for field in ("database_mount_sha256", "server_environment_sha256"):
    if not generations[0].get(field) or generations[0].get(field) != generations[1].get(field):
        raise SystemExit("SSO server restart changed its persistent database or auth configuration")
if record.get("backend_inputs_sha256") != os.environ["SSO_RECORD_INPUTS_SHA256"]:
    raise SystemExit("SSO shutdown journey used a different backend prerequisite file")
if record.get("task_image_id") != inputs.get("task_image_id") or record.get("task_image_ref") != inputs.get("task_image_ref"):
    raise SystemExit("SSO shutdown task image differs from its immutable backend prerequisite")
shutdown = record.get("shutdown_cancellation")
if not isinstance(shutdown, dict):
    raise SystemExit("SSO shutdown cancellation evidence is missing")
for field in ("job_id", "run_id", "task_id", "task_run_id"):
    if not isinstance(shutdown.get(field), str) or not re.fullmatch(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}", shutdown[field]):
        raise SystemExit("SSO shutdown run/task identity is invalid")
if not isinstance(shutdown.get("runtime_id"), str) or not re.fullmatch(r"[0-9a-f]{64}", shutdown["runtime_id"]):
    raise SystemExit("SSO shutdown runtime identity is invalid")
if record.get("task_docker_image_id") != inputs.get("task_docker_image_id", inputs.get("task_image_id")):
    raise SystemExit("SSO native task image differs from its Docker prerequisite")
if shutdown.get("task_image_id") != record.get("task_image_id"):
    raise SystemExit("SSO shutdown task image differs from its pinned backend prerequisite")
if (shutdown.get("initial_run_status"), shutdown.get("initial_task_status")) != ("running", "running"):
    raise SystemExit("SSO shutdown did not observe its exact run/task running before termination")
expected_hold_command = ("while [ ! -e /caesium-shutdown-control/release ]; do sleep 0.1; done; "
                        "echo '##caesium::output {\"shutdown\":\"retried-" + collector_run_id + "\"}'")
expected_hold_digest = hashlib.sha256(expected_hold_command.encode()).hexdigest()
if (shutdown.get("hold_strategy") != "read-only-host-release-marker"
        or shutdown.get("hold_command_sha256") != expected_hold_digest
        or shutdown.get("release_marker_absent_before_signal") is not True
        or shutdown.get("release_marker_absent_before_webhook") is not True):
    raise SystemExit("SSO shutdown did not hold the exact task behind an unreleased host marker")
if shutdown.get("native_runtime_removed") is not True or shutdown.get("verified_after_generation") != 2:
    raise SystemExit("SSO shutdown did not prove native cleanup and same-database restart")
expected_trigger_path = "/hooks/coverage-shutdown-" + collector_run_id
if (shutdown.get("recovery_mode") != "lost-driver-failure-then-explicit-cli-retry"
        or shutdown.get("inflight_trigger_path") != expected_trigger_path
        or shutdown.get("retained_after_generation") != 2
        or shutdown.get("generation2_automatic_reexecution") is not False
        or (shutdown.get("retained_run_status"), shutdown.get("retained_task_status")) != ("running", "running")
        or shutdown.get("retained_task_run_id") != shutdown.get("task_run_id")
        or shutdown.get("retained_runtime_id") != shutdown.get("runtime_id")):
    raise SystemExit("SSO generation 2 did not retain the original durable run/task before recovery")
attempt_before_signal = shutdown.get("attempt_before_signal")
retained_attempt = shutdown.get("retained_attempt")
final_attempt = shutdown.get("final_attempt")
if (not isinstance(attempt_before_signal, int) or isinstance(attempt_before_signal, bool) or attempt_before_signal < 1
        or not isinstance(retained_attempt, int) or isinstance(retained_attempt, bool)
        or not isinstance(final_attempt, int) or isinstance(final_attempt, bool)
        or retained_attempt != attempt_before_signal or final_attempt != attempt_before_signal):
    raise SystemExit("SSO operator retry changed or omitted the original TaskRun attempt")
webhook = shutdown.get("inflight_webhook")
if (not isinstance(webhook, dict) or webhook.get("status") != 202
        or webhook.get("path") != expected_trigger_path or webhook.get("http_triggers_accepted") != 1
        or webhook.get("http_runs_started") != 1
        or not isinstance(webhook.get("receipt_id"), str)
        or not re.fullmatch(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}", webhook["receipt_id"])):
    raise SystemExit("SSO public webhook receipt for the in-flight run is incomplete")
inflight = shutdown.get("inflight_trigger")
if (not isinstance(inflight, dict) or inflight.get("skip_log_lines") != 1
        or inflight.get("run_ids") != [shutdown.get("run_id")] or inflight.get("task_containers") != []):
    raise SystemExit("SSO generation 2 did not prove the in-flight trigger started nothing")
lease_ttl = shutdown.get("run_lease_ttl_seconds")
recovery = shutdown.get("recovery")
if (not isinstance(lease_ttl, int) or isinstance(lease_ttl, bool) or lease_ttl <= 0
        or not isinstance(recovery, dict) or recovery.get("lease_ttl_seconds") != lease_ttl
        or recovery.get("floor_seconds") != 2 * lease_ttl or recovery.get("ceiling_seconds") != 4 * lease_ttl
        or (recovery.get("run_status"), recovery.get("task_status"), recovery.get("task_run_status")) != ("failed", "failed", "failed")
        or recovery.get("error") != ("the server driving this run stopped before it finished; "
                                     "its unfinished tasks were not re-executed, and a container one of them started may still be running")
        or recovery.get("task_run_id") != shutdown.get("task_run_id")
        or recovery.get("attempt") != shutdown.get("attempt_before_signal")
        or recovery.get("runtime_id") != shutdown.get("runtime_id")
        or recovery.get("run_ids") != [shutdown.get("run_id")] or recovery.get("task_containers") != []
        or recovery.get("release_marker_absent") is not True):
    raise SystemExit("SSO recovery did not fail the exact run and TaskRun with the lost-driver error")
retry = shutdown.get("retry_cli")
if (not isinstance(retry, dict) or retry.get("lane") != "shutdown-retry" or retry.get("accepted") is not True
        or retry.get("output") != "Retrying run " + shutdown["run_id"] + " (job " + shutdown["job_id"] + ")"):
    raise SystemExit("SSO operator retry was not confirmed by the candidate CLI")
running = shutdown.get("retry_runtime_running")
if (not isinstance(running, dict) or running.get("runtime_id") == shutdown.get("runtime_id")
        or running.get("runtime_id") != shutdown.get("final_runtime_id")
        or not isinstance(running.get("runtime_id"), str)
        or not re.fullmatch(r"[0-9a-f]{64}", running["runtime_id"])
        or running.get("task_run_id") != shutdown.get("task_run_id")
        or running.get("attempt") != shutdown.get("attempt_before_signal")
        or running.get("release_marker_absent") is not True or running.get("running") is not True):
    raise SystemExit("SSO release marker lacks a distinct running replacement bound to the original TaskRun")
running_native = running.get("native")
if (not isinstance(running_native, dict) or running_native.get("runtime_id") != running.get("runtime_id")
        or running_native.get("run_id") != shutdown.get("run_id")
        or running_native.get("task_id") != shutdown.get("task_id")
        or running_native.get("docker_image_id") != record.get("task_docker_image_id")
        or running_native.get("task_config_id") != record.get("task_image_id")
        or running_native.get("command_sha256") != expected_hold_digest
        or not isinstance(shutdown.get("control_mount_source_sha256"), str)
        or not re.fullmatch(r"[0-9a-f]{64}", shutdown["control_mount_source_sha256"])
        or running_native.get("control_mount_source_sha256") != shutdown.get("control_mount_source_sha256")
        or running_native.get("control_mount_destination") != "/caesium-shutdown-control"
        or running_native.get("control_mount_read_only") is not True
        or running_native.get("running") is not True):
    raise SystemExit("SSO replacement TaskRun lacks an exact native-running witness")
if shutdown.get("release_marker_after_running_observation") is not True:
    raise SystemExit("SSO release marker preceded the positively observed Gen2 runtime")
expected_output = {"shutdown": "retried-" + collector_run_id}
if shutdown.get("retry_output") != expected_output:
    raise SystemExit("SSO retried TaskRun did not persist the expected structured output")
release = shutdown.get("release_marker")
if (not isinstance(release, dict)
        or release.get("strategy") != "read-only-host-release-marker"
        or release.get("written") is not True
        or release.get("sha256") != hashlib.sha256(b"release-v1\n").hexdigest()):
    raise SystemExit("SSO operator retry lacks the controlled task-release marker")
if ((shutdown.get("final_run_status"), shutdown.get("final_task_status"), shutdown.get("final_task_run_status")) != ("succeeded", "succeeded", "succeeded")
        or shutdown.get("final_task_run_id") != shutdown.get("task_run_id")):
    raise SystemExit("SSO operator retry did not complete the exact original run/task/TaskRun IDs")
if (not isinstance(shutdown.get("final_runtime_id"), str)
        or not re.fullmatch(r"[0-9a-f]{64}", shutdown["final_runtime_id"])
        or shutdown["final_runtime_id"] == shutdown["runtime_id"]):
    raise SystemExit("SSO operator retry did not bind a new native runtime identity")
native = shutdown.get("native_before_signal")
native_initial = shutdown.get("native_initial_running")
if (not isinstance(native, dict) or not isinstance(native_initial, dict) or native.get("running") is not True
        or native.get("command_sha256") != expected_hold_digest
        or native_initial.get("command_sha256") != expected_hold_digest
        or not isinstance(shutdown.get("control_mount_source_sha256"), str)
        or not re.fullmatch(r"[0-9a-f]{64}", shutdown["control_mount_source_sha256"])
        or native.get("control_mount_source_sha256") != shutdown.get("control_mount_source_sha256")
        or native_initial.get("control_mount_source_sha256") != shutdown.get("control_mount_source_sha256")
        or native.get("control_mount_destination") != "/caesium-shutdown-control"
        or native_initial.get("control_mount_destination") != "/caesium-shutdown-control"
        or native.get("control_mount_read_only") is not True
        or native_initial.get("control_mount_read_only") is not True):
    raise SystemExit("SSO shutdown lacks a native running witness")
for field in ("run_id", "task_id", "runtime_id"):
    if native.get(field) != shutdown.get(field):
        raise SystemExit("SSO native running witness differs from the admitted run/task")
if native.get("docker_image_id") != record.get("task_docker_image_id") or native.get("task_config_id") != record.get("task_image_id"):
    raise SystemExit("SSO native running witness differs from the Docker task image")
def timestamp(value):
    if not isinstance(value, str):
        raise SystemExit("SSO process timestamp is missing")
    try:
        result = datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError as exc:
        raise SystemExit("SSO process timestamp is invalid") from exc
    if result.tzinfo is None or result.year <= 1:
        raise SystemExit("SSO process timestamp is unqualified")
    return result
original_finish = timestamp(generations[0].get("finished_at"))
timestamp(generations[1].get("finished_at"))
generation2_started = timestamp(recovery.get("generation2_started_at"))
recovered = timestamp(recovery.get("completed_at"))
if (generation2_started <= original_finish
        or not (2 * lease_ttl <= (recovered - generation2_started).total_seconds() <= 4 * lease_ttl)):
    raise SystemExit("SSO recovery finalized the run outside its lease-derived bound")
task_started = timestamp(shutdown.get("task_started_at"))
run_completed = timestamp(shutdown.get("run_completed_at"))
task_completed = timestamp(shutdown.get("task_completed_at"))
release_written = timestamp(release.get("written_at"))
running_observed = timestamp(running.get("observed_at"))
running_started = timestamp(running.get("task_started_at"))
if (task_started <= recovered or running_started <= recovered
        or running_started > running_observed or release_written <= running_observed
        or task_started < running_started or run_completed <= max(recovered, release_written)
        or task_completed <= max(task_started, release_written)):
    raise SystemExit("SSO original TaskRun did not execute and complete after recovery and the operator's retry")
if shutdown.get("native_runtime_absent_after_generation") != 2 or shutdown.get("native_runtime_absent_generations") != [1, 2]:
    raise SystemExit("SSO native runtime absence was not verified after both server generations")
if shutdown.get("native_runtime_absent_ids_by_generation") != {"1": shutdown.get("runtime_id"), "2": running.get("runtime_id")}:
    raise SystemExit("SSO generation 1 and 2 runtime absences do not bind their exact native identities")
if shutdown.get("retry_runtime_absent_after_completion") is not True:
    raise SystemExit("SSO replacement native runtime was not verified absent after TaskRun completion")
cleanup_absences = shutdown.get("native_runtime_cleanup_absences")
if (not isinstance(cleanup_absences, list) or len(cleanup_absences) != 2
        or [item.get("runtime_id") for item in cleanup_absences] != [shutdown.get("runtime_id"), shutdown.get("final_runtime_id")]
        or not all(item.get("absent") is True for item in cleanup_absences)):
    raise SystemExit("SSO original and retried native runtimes lack exact cleanup absence proof")
elapsed = shutdown.get("replay_restart_elapsed_seconds")
if not isinstance(elapsed, (int, float)) or isinstance(elapsed, bool) or not (0 <= elapsed < 55):
    raise SystemExit("SSO shutdown/restart exceeded the existing replay-age budget")

def profile_path(relative, label):
    if not isinstance(relative, str) or not relative or "\\" in relative:
        raise SystemExit("SSO " + label + " raw path is invalid")
    rel = pathlib.PurePosixPath(relative)
    if rel.is_absolute() or ".." in rel.parts:
        raise SystemExit("SSO " + label + " raw path escapes collector output")
    path = raw_root.joinpath(*rel.parts)
    if any(part.is_symlink() for part in (path, *path.parents) if part != raw_root.parent):
        raise SystemExit("SSO " + label + " raw path traverses a symlink")
    resolved = path.resolve(strict=True)
    if not resolved.is_relative_to(raw_root):
        raise SystemExit("SSO " + label + " raw path resolves outside collector output")
    return resolved, rel.as_posix()

def validate_process(process, source, lane):
    if not isinstance(process, dict) or process.get("source") != source or process.get("lane") != lane:
        raise SystemExit("SSO " + lane + " process provenance identity is invalid")
    for field, value in (("candidate_sha", os.environ["SSO_RECORD_SHA"]), ("image_id", os.environ["SSO_RECORD_IMAGE_ID"])):
        if process.get(field) != value:
            raise SystemExit("SSO " + lane + " process used a different candidate")
    if process.get("kind") != "gocoverdir" or process.get("module") != "github.com/caesium-cloud/caesium" or process.get("complete") is not True or process.get("missing") is not False or process.get("killed") is not False:
        raise SystemExit("SSO " + lane + " process is incomplete")
    if process.get("running") is not False or process.get("restart_count") != 0:
        raise SystemExit("SSO " + lane + " process did not exit exactly once")
    if process.get("oom_killed") is not False:
        raise SystemExit("SSO " + lane + " process was OOM-killed")
    if source == "cli" and process.get("exit_code") != 0:
        raise SystemExit("SSO " + lane + " CLI process did not exit cleanly")
    if source == "server" and process.get("exit_code") != 0:
        raise SystemExit("SSO " + lane + " server did not exit after SIGTERM")
    if not isinstance(process.get("container_id"), str) or not re.fullmatch(r"[0-9a-f]{64}", process["container_id"]):
        raise SystemExit("SSO " + lane + " immutable container identity is invalid")
    raw_dir, raw_rel = profile_path(process.get("raw_dir"), lane)
    provenance_path, _ = profile_path(process.get("provenance_path"), lane + " provenance")
    try:
        saved_provenance = json.loads(provenance_path.read_text())
    except (OSError, json.JSONDecodeError) as exc:
        raise SystemExit("SSO " + lane + " saved process provenance is invalid") from exc
    if saved_provenance != process:
        raise SystemExit("SSO " + lane + " saved process provenance differs from the final record")
    files = {}
    for path in sorted(raw_dir.iterdir()):
        if not path.is_file() or path.is_symlink() or path.stat().st_size <= 0 or not path.name.startswith(("covmeta.", "covcounters.")):
            raise SystemExit("SSO " + lane + " raw profile contains missing or foreign files")
        files[path.name] = hashlib.sha256(path.read_bytes()).hexdigest()
    if not any(name.startswith("covmeta.") for name in files) or not any(name.startswith("covcounters.") for name in files) or process.get("files") != files:
        raise SystemExit("SSO " + lane + " raw coverage hashes are incomplete or changed")
    if source == "cli":
        if process.get("flush") != "process-exit" or process.get("signal") is not None or process.get("stop_rc") is not None or process.get("flush_rc") is not None:
            raise SystemExit("SSO " + lane + " CLI process-exit record is invalid")
    else:
        if process.get("flush") != "sigusr2" or process.get("signal") != "SIGTERM" or process.get("flush_rc") != 0 or process.get("stop_rc") != 0:
            raise SystemExit("SSO " + lane + " server signal/flush record is invalid")
    return raw_rel

cli_processes = record.get("cli_processes")
if not isinstance(cli_processes, list) or [p.get("lane") for p in cli_processes if isinstance(p, dict)] != ["shutdown-apply", "shutdown-start", "shutdown-retry"]:
    raise SystemExit("SSO shutdown apply/start/retry CLI process inventory is incomplete")
cli_dirs = [validate_process(item, "cli", item["lane"]) for item in cli_processes]
if len(set(cli_dirs)) != 3:
    raise SystemExit("SSO shutdown CLI processes reused a GOCOVERDIR")
server_dirs = []
for generation, item in enumerate(generations, start=1):
    if item.get("complete") is not True or item.get("missing") is not False or item.get("killed") is not False:
        raise SystemExit("SSO server generation lacks complete process coverage")
    if item.get("schema_version") != 1 or item.get("source") != "server" or item.get("module") != "github.com/caesium-cloud/caesium" or item.get("candidate_sha") != os.environ["SSO_RECORD_SHA"]:
        raise SystemExit("SSO server generation provenance schema is invalid")
    if item.get("oom_killed") is not False:
        raise SystemExit("SSO server generation was OOM-killed")
    server_dirs.append(validate_process(item, "server", f"sso-server-g{generation}"))
if len(set(server_dirs)) != 2 or set(cli_dirs) & set(server_dirs):
    raise SystemExit("SSO server and CLI processes reused a GOCOVERDIR")
for path in (cli_list_path, server_list_path):
    if path.exists() or path.is_symlink():
        raise SystemExit("refusing pre-existing SSO process profile list")
for path, values in ((cli_list_path, cli_dirs), (server_list_path, server_dirs)):
    descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(descriptor, "w") as stream:
        stream.writelines(value + "\n" for value in values)
PY
  then
      coverage_journey_fail "persistent SSO provenance is missing or inconsistent"
      wave2_rc=1
    fi
  fi
  if [[ "$wave2_rc" -eq 0 ]]; then
    local process_dir
    while IFS= read -r process_dir; do
      [[ -n "$process_dir" ]] && COVERAGE_JOURNEY_CLI_DIRS+=("$RAW/$process_dir")
    done <"$sso_cli_list"
    while IFS= read -r process_dir; do
      [[ -n "$process_dir" ]] && COVERAGE_JOURNEY_SERVER_DIRS+=("$RAW/$process_dir")
    done <"$sso_server_list"
    COVERAGE_JOURNEY_NAMES+=(sso)
    coverage_journey_run_local_retry || wave2_rc=1
  fi

  # Always join the concurrent Kubernetes/Podman backend driver before
  # returning, then validate its provenance and raw profiles in the parent.
  if [[ "$wave2_rc" -ne 0 ]]; then
    kill -TERM "$backend_pid" 2>/dev/null || true
  fi
  set +e
  wait "$backend_pid"
  backend_rc=$?
  set -e
  COVERAGE_JOURNEY_WORKER_PIDS=()
  if [[ "$wave2_rc" -ne 0 ]]; then
    return 1
  fi
  coverage_journey_run_backends_validate "$backend_output" "$backend_driver_log" "$backend_rc" || return 1

  coverage_journey_write_manifest_required "$RAW/journeys/manifest.json" "$RAW/journeys" || return 1
  log "collected seven exact-image real integration journeys; original process raws retained"
}

coverage_journey_minimum_passes() {
  local variable="$1" hard_minimum="$2" value="${!1:-$2}"
  [[ "$hard_minimum" =~ ^[0-9]+$ && "$value" =~ ^[0-9]+$ && ${#value} -le 9 ]] || return 1
  value=$((10#$value))
  hard_minimum=$((10#$hard_minimum))
  ((value < hard_minimum)) && value="$hard_minimum"
  printf '%s\n' "$value"
}

coverage_journey_enable_parallel_resource_tracking() {
  local ledger
  mkdir -p "$AUDIT" || return 1
  if [[ -n "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" || -n "$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER" ]]; then
    [[ -n "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" && -n "$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER" \
        && -f "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" && ! -L "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" \
        && -f "$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER" && ! -L "$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER" ]] || {
      coverage_journey_fail "parallel resource ledgers are incomplete or unsafe"
      return 1
    }
    return 0
  fi
  if [[ -z "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" && -z "$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER" ]]; then
    COVERAGE_JOURNEY_PARALLEL_ID_LEDGER="$AUDIT/parallel-lane-container-ids.txt"
    COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER="$AUDIT/parallel-lane-container-names.txt"
    export COVERAGE_JOURNEY_PARALLEL_ID_LEDGER COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER
  fi
  for ledger in "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" "$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER"; do
    [[ "$ledger" == /* && ! -e "$ledger" && ! -L "$ledger" ]] || {
      coverage_journey_fail "refusing pre-existing or unsafe parallel resource ledger"
      return 1
    }
    (umask 077; set -o noclobber; : >"$ledger") || {
      coverage_journey_fail "cannot create fresh parallel resource ledger"
      return 1
    }
  done
}

coverage_journey_run_parallel_worker() {
  local -a command=("$@")
  # This function itself runs as a background subshell. Each worker owns only
  # its lane's resources and temp files; parent-owned CLI extraction survives.
  COVERAGE_JOURNEY_ACTIVE_IDS=()
  COVERAGE_JOURNEY_ACTIVE_ID_IMAGES=()
  COVERAGE_JOURNEY_PENDING_NAMES=()
  COVERAGE_JOURNEY_PENDING_IMAGES=()
  COVERAGE_JOURNEY_BUILDER_IDS=()
  COVERAGE_JOURNEY_BUILDER_PENDING_NAMES=()
  COVERAGE_JOURNEY_PREP_IDS=()
  COVERAGE_JOURNEY_PREP_ID_LANES=()
  COVERAGE_JOURNEY_PREP_PENDING_NAMES=()
  COVERAGE_JOURNEY_PREP_PENDING_LANES=()
  COVERAGE_JOURNEY_TEMP_DIRS=()
  COVERAGE_JOURNEY_SECRET_FILES=()
  COVERAGE_JOURNEY_GIT_TEMP_DIRS=()
  COVERAGE_JOURNEY_GIT_DIR_IDENTITIES=()
  COVERAGE_JOURNEY_WORKER_PIDS=()
  set +e
  trap 'coverage_journey_parallel_worker_signal INT' INT
  trap 'coverage_journey_parallel_worker_signal TERM' TERM
  trap 'coverage_journey_parallel_worker_signal HUP' HUP
  # Keep the lane in this resource-owning shell. A trapped signal is deferred
  # while the foreground runner is active; the parent first removes the exact
  # registered runner and server containers, which releases that foreground
  # client before the worker trap performs local secret/temp cleanup.
  "${command[@]}"
  local rc=$?
  cleanup_coverage_journeys || rc=1
  return "$rc"
}

coverage_journey_parallel_worker_signal() {
  local signal="$1" rc=1
  trap - INT TERM HUP
  cleanup_coverage_journeys || rc=1
  case "$signal" in INT) exit 130 ;; TERM) exit 143 ;; HUP) exit 129 ;; esac
  exit "$rc"
}

coverage_journey_attach_parallel_lane() {
  local lane="$1" path="$RAW/journeys/$1/provenance.json"
  if ! python3 - "$path" "$lane" "$CANDIDATE_SHA" "$IMAGE_ID" <<'PY'
import json
import pathlib
import sys

path, lane, candidate, image = sys.argv[1:]
value = json.loads(pathlib.Path(path).read_text())
if (value.get("source") != "integration-journey" or value.get("lane") != lane
        or value.get("complete") is not True or value.get("candidate_sha") != candidate
        or value.get("image_id") != image or value.get("raw") != {"cli": "cli", "server": "server"}):
    raise SystemExit("parallel journey lane receipt is incomplete or foreign")
PY
  then
    coverage_journey_fail "parallel lane '$lane' receipt is incomplete or foreign"
    return 1
  fi
  for path in "$RAW/journeys/$lane/cli" "$RAW/journeys/$lane/server"; do
    [[ -d "$path" && ! -L "$path" ]] || { coverage_journey_fail "parallel lane '$lane' raw profile is unavailable"; return 1; }
  done
  COVERAGE_JOURNEY_CLI_DIRS+=("$RAW/journeys/$lane/cli")
  COVERAGE_JOURNEY_SERVER_DIRS+=("$RAW/journeys/$lane/server")
  COVERAGE_JOURNEY_NAMES+=("$lane")
}

coverage_journey_run_parallel_pair() {
  local pair="$1"
  shift
  local -a lanes=() offsets=() counts=() all_args=() logs=() pids=() rcs=()
  local lane argc index offset=0
  while (($#)); do
    [[ "$#" -ge 2 ]] || { coverage_journey_fail "malformed parallel lane invocation for '$pair'"; return 1; }
    lane="$1"
    argc="$2"
    shift 2
    [[ "$argc" =~ ^[0-9]+$ && "$argc" -ge 1 && "$argc" -le "$#" ]] \
      || { coverage_journey_fail "invalid parallel lane command length for '$lane'"; return 1; }
    lanes+=("$lane")
    offsets+=("$offset")
    counts+=("$argc")
    for ((index = 0; index < argc; index++)); do
      all_args+=("$1")
      shift
    done
    offset=$((offset + argc))
  done
  local total="${#lanes[@]}"
  ((total >= 1)) || { coverage_journey_fail "parallel journey group '$pair' has no lanes"; return 1; }
  local max_jobs="${COVERAGE_JOURNEY_MAX_PARALLEL:-3}"
  [[ "$max_jobs" =~ ^[0-9]+$ && "$max_jobs" -ge 1 ]] || max_jobs=3

  coverage_journey_enable_parallel_resource_tracking || return 1
  for ((index = 0; index < total; index++)); do
    local log_path="$ARTIFACTS/journeys/parallel-$pair-${lanes[$index]}-$ID.log"
    [[ ! -e "$log_path" && ! -L "$log_path" ]] || {
      coverage_journey_fail "refusing pre-existing parallel lane log $log_path"
      return 1
    }
    logs+=("$log_path")
    pids+=("")
    rcs+=("")
  done

  local next_to_launch=0 completed=0 active=0
  local -a active_indices=()
  while ((completed < total)); do
    while ((next_to_launch < total && active < max_jobs)); do
      local cmd_offset="${offsets[$next_to_launch]}"
      local cmd_count="${counts[$next_to_launch]}"
      local -a cmd=("${all_args[@]:$cmd_offset:$cmd_count}")
      coverage_journey_run_parallel_worker "${cmd[@]}" >"${logs[$next_to_launch]}" 2>&1 &
      pids[$next_to_launch]=$!
      active_indices+=("$next_to_launch")
      COVERAGE_JOURNEY_WORKER_PIDS+=("${pids[$next_to_launch]}")
      next_to_launch=$((next_to_launch + 1))
      active=$((active + 1))
    done
    # Fast path when no further lanes are queued: block on wait in order.
    if ((next_to_launch == total)); then
      local -a remaining=("${active_indices[@]}")
      active_indices=()
      for index in "${remaining[@]}"; do
        local wrc=0
        wait "${pids[$index]}" || wrc=$?
        rcs[$index]="$wrc"
        completed=$((completed + 1))
        active=$((active - 1))
      done
      COVERAGE_JOURNEY_WORKER_PIDS=()
      break
    fi
    # Bounded-pool path: reap any finished worker and immediately backfill.
    local reaped=0
    local -a still_active=() still_pids=()
    for index in "${active_indices[@]}"; do
      if ! coverage_journey_parallel_worker_live "${pids[$index]}"; then
        local wrc=0
        wait "${pids[$index]}" || wrc=$?
        rcs[$index]="$wrc"
        completed=$((completed + 1))
        active=$((active - 1))
        reaped=1
      else
        still_active+=("$index")
        still_pids+=("${pids[$index]}")
      fi
    done
    active_indices=()
    if ((${#still_active[@]})); then
      active_indices=("${still_active[@]}")
    fi
    COVERAGE_JOURNEY_WORKER_PIDS=()
    if ((${#still_pids[@]})); then
      COVERAGE_JOURNEY_WORKER_PIDS=("${still_pids[@]}")
    fi
    if ((reaped == 0)); then
      sleep 0.2
    fi
  done

  local failed=0 status_summary=""
  for ((index = 0; index < total; index++)); do
    coverage_journey_log_redacted <"${logs[$index]}"
    status_summary="${status_summary:+$status_summary }${lanes[$index]}=${rcs[$index]}"
    if [[ "${rcs[$index]}" -ne 0 ]]; then
      failed=1
    fi
  done
  if [[ "$failed" -ne 0 ]]; then
    coverage_journey_fail "parallel journey group '$pair' failed ($status_summary)"
    return 1
  fi
  for lane in "${lanes[@]}"; do
    coverage_journey_attach_parallel_lane "$lane" || return 1
  done
}

coverage_journey_cancel_parallel_workers() {
  local pid rc=0 live
  if (("${#COVERAGE_JOURNEY_WORKER_PIDS[@]}")); then
    for pid in "${COVERAGE_JOURNEY_WORKER_PIDS[@]}"; do
      kill -TERM "$pid" 2>/dev/null || true
    done
    # Keep removing exact registered resources while a worker is live. A
    # foreground `docker run` can still be creating the named container when
    # the first removal sees it as absent; retrying closes that window before
    # the join, instead of leaving the runner blocked behind a late create.
    while :; do
      live=0
      for pid in "${COVERAGE_JOURNEY_WORKER_PIDS[@]}"; do
        if coverage_journey_parallel_worker_live "$pid"; then live=1; fi
      done
      [[ "$live" -eq 1 ]] || break
      coverage_journey_cleanup_parallel_resources || rc=1
      sleep 0.1
    done
    for pid in "${COVERAGE_JOURNEY_WORKER_PIDS[@]}"; do
      wait "$pid" 2>/dev/null || rc=1
    done
    # Close the create/remove race: a worker can be signaled just as the
    # daemon is making its pre-registered name inspectable. The first pass
    # releases a foreground client; this post-join pass proves no late object
    # from that worker survived.
    coverage_journey_cleanup_parallel_resources || rc=1
  fi
  COVERAGE_JOURNEY_WORKER_PIDS=()
  return "$rc"
}

coverage_journey_parallel_worker_live() {
  local state
  state="$(ps -p "$1" -o stat= 2>/dev/null)" || return 1
  [[ -n "$state" && "${state:0:1}" != Z ]]
}

coverage_journey_cleanup_parallel_resources() {
  local ledger value image extra rc=0
  for ledger in "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" "$COVERAGE_JOURNEY_PARALLEL_NAME_LEDGER"; do
    [[ -n "$ledger" ]] || continue
    if [[ -L "$ledger" || ! -f "$ledger" ]]; then
      coverage_journey_fail "parallel resource ledger is unavailable or unsafe"
      rc=1
      continue
    fi
    while IFS=$'\t' read -r value image extra; do
      [[ -n "$value" ]] || continue
      [[ -z "$extra" && "$image" =~ ^sha256:[0-9a-f]{64}$ ]] || { rc=1; continue; }
      if [[ "$ledger" == "$COVERAGE_JOURNEY_PARALLEL_ID_LEDGER" ]]; then
        [[ "$value" =~ ^[0-9a-f]{64}$ ]] || { rc=1; continue; }
      else
        [[ "$value" =~ ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$ ]] || { rc=1; continue; }
      fi
      coverage_journey_resource remove container "$value" "$image" >/dev/null || rc=1
    done <"$ledger"
  done
  return "$rc"
}

merge_coverage_journeys() {
  local path
  for path in "$RAW/cli" "$RAW/server" "${COVERAGE_JOURNEY_CLI_DIRS[@]}" "${COVERAGE_JOURNEY_SERVER_DIRS[@]}"; do
    gocoverdir_complete "$path" || { coverage_journey_fail "required original raw profile missing: $path"; return 1; }
  done
  merge_gocoverdirs "$RAW/cohort-cli" "$RAW/cli" "${COVERAGE_JOURNEY_CLI_DIRS[@]}" || return 1
  merge_gocoverdirs "$RAW/cohort-server" "$RAW/server" "${COVERAGE_JOURNEY_SERVER_DIRS[@]}" || return 1
}
