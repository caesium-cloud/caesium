#!/usr/bin/env bash
# Capture Go pprof profiles separately from scripts/performance.sh so ABBA gate
# timing stays completely uninstrumented.
#
# Usage:
#   bash scripts/perf-profile.sh bench [pkg] [bench_pattern] [out_dir]
#   bash scripts/perf-profile.sh live  [workload] [out_dir]
#
# Environment:
#   CAESIUM_BUILDER_IMAGE         builder image (default caesiumcloud/caesium-builder:latest-full)
#   CAESIUM_PLATFORM              docker platform (default linux/arm64 on arm64 else linux/amd64)
#   CAESIUM_GOCACHE               optional host directory mounted to /root/.cache/go-build
#   CAESIUM_PERF_BENCHTIME        go test -benchtime (default 1s)
#   CAESIUM_PERF_TASK_IMAGE       task container image for live mode (default alpine:3.25)
#   CAESIUM_PERF_PROFILE_SECONDS  CPU profile duration for live mode (default 20)
#   CAESIUM_PERF_IDLE_SECONDS     idle profile duration for live mode (default 10)
#   CAESIUM_PERF_PPROF_ADDR       loopback pprof bind address (default 127.0.0.1:6060)
#   CAESIUM_PERF_MUTEX_FRACTION   CAESIUM_MUTEX_PROFILE_FRACTION (default 1)
#   CAESIUM_PERF_BLOCK_RATE       CAESIUM_BLOCK_PROFILE_RATE (default 0)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MODE="${1:-bench}"
shift || true

arch="$(uname -m)"
default_arch="amd64"
[[ "$arch" == "arm64" || "$arch" == "aarch64" ]] && default_arch="arm64"
PLATFORM="${CAESIUM_PLATFORM:-linux/${default_arch}}"
BUILDER_IMAGE="${CAESIUM_BUILDER_IMAGE:-caesiumcloud/caesium-builder:latest-full}"
TS="$(date -u +%Y%m%dT%H%M%SZ)"

cache_args=()
if [[ -n "${CAESIUM_GOCACHE:-}" ]]; then
  mkdir -p "$CAESIUM_GOCACHE"
  cache_args+=(-v "$CAESIUM_GOCACHE:/root/.cache/go-build")
fi

case "$MODE" in
  bench)
    PKG="${1:-./internal/run}"
    PATTERN="${2:-BenchmarkOwnerApplyCompletionLinear64}"
    OUT_DIR="${3:-$ROOT/.tmp/perf-profile/bench-${TS}}"
    BENCHTIME="${CAESIUM_PERF_BENCHTIME:-1s}"
    mkdir -p "$OUT_DIR"
    OUT_DIR="$(cd "$OUT_DIR" && pwd)"
    rm -f "$OUT_DIR/summary.json"

    docker run --rm --platform "$PLATFORM" \
      ${cache_args[@]+"${cache_args[@]}"} \
      -v "$ROOT:/bld/caesium" \
      -v "$OUT_DIR:/out" \
      -w /bld/caesium \
      -e GOFLAGS=-buildvcs=false \
      -e PKG="$PKG" \
      -e PATTERN="$PATTERN" \
      -e BENCHTIME="$BENCHTIME" \
      "$BUILDER_IMAGE" \
      sh -c '
        set -eu
        mkdir -p ui/dist && touch ui/dist/index.html
        go test -run="^$" -bench="$PATTERN" -benchmem -benchtime="$BENCHTIME" \
          -cpuprofile=/out/cpu.pb.gz -memprofile=/out/mem.pb.gz -memprofilerate=1 \
          -o /out/bench.test "$PKG" > /out/bench.txt 2>&1 || {
            status=$?
            cat /out/bench.txt >&2
            exit "$status"
          }
        cat /out/bench.txt
        go tool pprof -top -nodecount=30 /out/cpu.pb.gz >/out/cpu-top.txt
        go tool pprof -top -cum -nodecount=30 -hide="runtime\.|testing\.|syscall\." /out/cpu.pb.gz >/out/cpu-cum-app.txt
        go tool pprof -top -alloc_space -nodecount=30 /out/mem.pb.gz >/out/alloc-space-top.txt
        go tool pprof -top -alloc_objects -nodecount=30 /out/mem.pb.gz >/out/alloc-objects-top.txt
      '
    python3 - "$OUT_DIR" "$PKG" "$PATTERN" "$BENCHTIME" <<'PY'
import json, pathlib, sys
out, pkg, pattern, benchtime = sys.argv[1:]
p = pathlib.Path(out)
(p / "summary.json").write_text(json.dumps({
    "mode": "bench",
    "package": pkg,
    "pattern": pattern,
    "benchtime": benchtime,
    "files": sorted(f.name for f in p.iterdir() if f.is_file()),
}, indent=2) + "\n")
PY
    printf 'perf-profile: wrote %s\n' "$OUT_DIR"
    ;;

  live)
    WORKLOAD="${1:-open-api-read-mix}"
    OUT_DIR="${2:-$ROOT/.tmp/perf-profile/live-${TS}}"
    TASK_IMAGE="${CAESIUM_PERF_TASK_IMAGE:-alpine:3.25}"
    PROF_SECS="${CAESIUM_PERF_PROFILE_SECONDS:-20}"
    IDLE_SECS="${CAESIUM_PERF_IDLE_SECONDS:-10}"
    PPROF_ADDR="${CAESIUM_PERF_PPROF_ADDR:-127.0.0.1:6060}"
    MUTEX_FRAC="${CAESIUM_PERF_MUTEX_FRACTION:-1}"
    BLOCK_RATE="${CAESIUM_PERF_BLOCK_RATE:-0}"
    mkdir -p "$OUT_DIR"
    OUT_DIR="$(cd "$OUT_DIR" && pwd)"
    rm -f "$OUT_DIR/summary.json"

    # Build server binary and load driver once in /out/bin (no -overlay needed;
    # uses the built-in CAESIUM_PPROF_ADDR listener).
    mkdir -p "$OUT_DIR/bin"
    docker run --rm --platform "$PLATFORM" \
      ${cache_args[@]+"${cache_args[@]}"} \
      -v "$ROOT:/bld/caesium" \
      -v "$OUT_DIR:/out" \
      -w /bld/caesium \
      -e GOFLAGS=-buildvcs=false \
      "$BUILDER_IMAGE" \
      sh -c '
        set -eu
        mkdir -p ui/dist && touch ui/dist/index.html
        go build -o /out/bin/caesium .
        go build -o /out/bin/load-driver ./test/load
      '

    CTR="caesium-perf-profile-${TS}-$$"
    cleanup() {
      docker logs --timestamps "$CTR" >"$OUT_DIR/server.log" 2>&1 || true
      docker rm -f "$CTR" >/dev/null 2>&1 || true
      rm -rf "$OUT_DIR/bin"
    }
    trap cleanup EXIT

    docker run -d --platform "$PLATFORM" \
      --name "$CTR" \
      --privileged \
      -v /var/run/docker.sock:/var/run/docker.sock \
      -v "$OUT_DIR:/out" \
      -e DOCKER_HOST=unix:///var/run/docker.sock \
      -e CAESIUM_DATABASE_PATH=/tmp/dqlite \
      -e CAESIUM_LOG_LEVEL=info \
      -e CAESIUM_CACHE_ENABLED=true \
      -e CAESIUM_RUN_QUEUE_ENABLED=true \
      -e CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED=true \
      -e CAESIUM_RUN_QUEUE_DEQUEUE_INTERVAL=500ms \
      -e CAESIUM_PPROF_ADDR="$PPROF_ADDR" \
      -e CAESIUM_MUTEX_PROFILE_FRACTION="$MUTEX_FRAC" \
      -e CAESIUM_BLOCK_PROFILE_RATE="$BLOCK_RATE" \
      --entrypoint sh \
      "$BUILDER_IMAGE" \
      -c 'mkdir -p /tmp/dqlite && exec /out/bin/caesium start' >/dev/null

    fetch() {
      local url="$1" dest="$2"
      docker run --rm --platform "$PLATFORM" --network "container:$CTR" \
        -v "$OUT_DIR:/out" --entrypoint wget "$BUILDER_IMAGE" \
        -q -O "/out/$dest" "$url"
    }

    tries=0
    until docker run --rm --platform "$PLATFORM" --network "container:$CTR" \
        --entrypoint wget "$BUILDER_IMAGE" -q -O /dev/null http://127.0.0.1:8080/health; do
      tries=$((tries + 1))
      if [[ "$tries" -gt 40 ]]; then
        echo "perf-profile: server failed to become ready" >&2
        exit 1
      fi
      sleep 1
    done

    # Idle window.
    fetch "http://127.0.0.1:8080/metrics" "idle-before.prom"
    fetch "http://${PPROF_ADDR}/debug/pprof/heap?gc=1" "idle-before.heap.pb.gz"
    fetch "http://${PPROF_ADDR}/debug/pprof/profile?seconds=${IDLE_SECS}" "idle.cpu.pb.gz"
    fetch "http://${PPROF_ADDR}/debug/pprof/heap?gc=1" "idle-after.heap.pb.gz"
    fetch "http://127.0.0.1:8080/metrics" "idle-after.prom"

    # Workload window with concurrent CPU profile.
    fetch "http://127.0.0.1:8080/metrics" "workload-before.prom"
    fetch "http://${PPROF_ADDR}/debug/pprof/heap?gc=1" "workload-before.heap.pb.gz"
    fetch "http://${PPROF_ADDR}/debug/pprof/profile?seconds=${PROF_SECS}" "workload.cpu.pb.gz" &
    prof_pid=$!

    docker run --rm --platform "$PLATFORM" --network "container:$CTR" \
      -v "$ROOT:/bld/caesium:ro" \
      -v "$OUT_DIR:/out" \
      -v /var/run/docker.sock:/var/run/docker.sock:ro \
      --entrypoint /out/bin/load-driver \
      "$BUILDER_IMAGE" \
      -catalog /bld/caesium/test/performance/workloads.json \
      -catalog-workload "$WORKLOAD" \
      -server http://127.0.0.1:8080 \
      -image "$TASK_IMAGE" \
      -resource-container "$CTR" \
      -json-output /out/workload.json \
      2>"$OUT_DIR/workload.stderr" || {
        status=$?
        cat "$OUT_DIR/workload.stderr" >&2
        wait "$prof_pid" || true
        exit "$status"
      }

    wait "$prof_pid"
    fetch "http://${PPROF_ADDR}/debug/pprof/heap?gc=1" "workload-after.heap.pb.gz"
    fetch "http://${PPROF_ADDR}/debug/pprof/mutex" "workload.mutex.pb.gz"
    fetch "http://${PPROF_ADDR}/debug/pprof/block" "workload.block.pb.gz"
    fetch "http://${PPROF_ADDR}/debug/pprof/goroutine" "workload.goroutine.pb.gz"
    fetch "http://127.0.0.1:8080/metrics" "workload-after.prom"

    docker run --rm --platform "$PLATFORM" -v "$OUT_DIR:/out" --entrypoint sh "$BUILDER_IMAGE" -c '
      set -eu
      go tool pprof -top -nodecount=30 /out/workload.cpu.pb.gz >/out/workload-cpu-top.txt 2>&1
      go tool pprof -top -alloc_space -diff_base=/out/workload-before.heap.pb.gz -nodecount=30 /out/workload-after.heap.pb.gz >/out/workload-alloc-diff.txt 2>&1
      go tool pprof -top -nodecount=25 /out/workload.goroutine.pb.gz >/out/workload-goroutine-top.txt 2>&1
      go tool pprof -top -nodecount=25 /out/workload.mutex.pb.gz >/out/workload-mutex-top.txt 2>&1
    '

    python3 - "$OUT_DIR" "$WORKLOAD" "$TASK_IMAGE" "$PROF_SECS" "$IDLE_SECS" <<'PY'
import json, pathlib, re, sys
out, workload, task_image, prof_secs, idle_secs = sys.argv[1:]
p = pathlib.Path(out)

def parse_prom(path: pathlib.Path) -> dict[str, float]:
    vals: dict[str, float] = {}
    if not path.is_file():
        return vals
    for line in path.read_text(errors="replace").splitlines():
        if not line or line.startswith("#"):
            continue
        parts = line.rsplit(" ", 1)
        if len(parts) != 2:
            continue
        try:
            vals[parts[0]] = float(parts[1])
        except ValueError:
            pass
    return vals

def delta(before_name: str, after_name: str) -> dict[str, float]:
    b, a = parse_prom(p / before_name), parse_prom(p / after_name)
    out_d: dict[str, float] = {}
    for k in ("process_cpu_seconds_total", "go_memstats_alloc_bytes_total", "go_memstats_mallocs_total",
              "go_gc_cycles_total_gc_cycles_total", "go_sched_goroutines_goroutines",
              "go_goroutines", "process_open_fds", "process_resident_memory_bytes", "caesium_task_cache_entries"):
        if k in a:
            out_d[k] = a[k] - b.get(k, 0.0) if k.endswith("_total") else a[k]
    return out_d

summary = {
    "mode": "live",
    "workload": workload,
    "task_image": task_image,
    "profile_seconds": int(prof_secs),
    "idle_seconds": int(idle_secs),
    "idle_metrics": delta("idle-before.prom", "idle-after.prom"),
    "workload_metrics": delta("workload-before.prom", "workload-after.prom"),
}
(p / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
PY
    printf 'perf-profile: wrote %s\n' "$OUT_DIR"
    ;;

  *)
    echo "usage: $0 {bench|live} ..." >&2
    exit 2
    ;;
esac
