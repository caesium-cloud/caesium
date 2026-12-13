# Caesium Job Definition — LLM Authoring Reference

This document is the canonical reference for AI coding assistants generating Caesium job definitions. It covers the full YAML schema, validation rules, data contracts, and local development workflow.

## Quick Start Template

```yaml
apiVersion: v1
kind: Job
metadata:
  alias: <unique-job-name>       # Required. Unique across the Caesium installation.
  labels: {}                     # Optional key-value pairs for filtering.
  annotations: {}                # Optional free-form metadata.
  maxParallelTasks: 2            # Optional. Max concurrent tasks.
  taskTimeout: 5m                # Optional. Per-task timeout.
  runTimeout: 30m                # Optional. Whole-run timeout.
  priority: normal               # Optional. high | normal | low.
  concurrency:                   # Optional. Run-level admission policy.
    maxRuns: 1
    strategy: queue              # queue | replace | skip | fail
  rateLimits:                    # Optional. Shared resource budgets.
    - resource: warehouse-api
      limit: 120
      window: 1m
  schemaValidation: warn         # Optional. "" | "warn" | "fail"
trigger:
  type: cron                     # "cron", "http", or "event"
  configuration:
    cron: "0 2 * * *"            # POSIX 5-field cron expression
    timezone: "UTC"              # Optional, defaults to UTC
  defaultParams:                 # Optional run parameters
    key: value
volumes:                         # Optional BYO storage declarations.
  - name: work
    sources:
      docker: {bind: /mnt/nfs/caesium-work}
      kubernetes: {pvc: ci-shared-rwx}
steps:
  - name: step-one
    engine: docker               # "docker" (default), "podman", or "kubernetes"
    image: alpine:3.23
    command: ["sh", "-c", "echo hello"]
    rateLimit:                   # Optional. Consumes a metadata.rateLimits resource.
      resource: warehouse-api
      units: 1
    volumeMounts:
      - {volume: work, path: /work}
```

---

## Schema Reference

> The complete, authoritative field-by-field schema is generated from `pkg/jobdef` in **[job-schema-reference.md](job-schema-reference.md)** and kept in sync by CI. This section is a quick-reference of the fields you reach for most — consult the generated reference for the full set (including `$schema`, job- and step-level `cache`, `type: branch`, `nodeSelector`, and every mount/callback option).

### Structure at a glance

- `apiVersion: v1` and `kind: Job` (both required)
- `metadata` (required): `alias` (required, unique) · `labels` · `annotations` · `maxParallelTasks` · `taskTimeout` · `runTimeout` · `priority` (`high` | `normal` | `low`) · `concurrency` (`maxRuns` + `strategy`) · `rateLimits` · `schemaValidation` (`""` | `"warn"` | `"fail"`) · `replaySafe` · `cache` · `onUpstreamHold` (`skip` | `run` | `park`; data circuit breaker, [below](#data-assertions--the-circuit-breaker-server-gated)) · Kubernetes defaults (`serviceAccountName`, `podAnnotations`, `automountServiceAccountToken`)
- `trigger` (required): `type` (`cron` | `http` | `event`) + `configuration` + optional `defaultParams` — see the snippets below
- `volumes` (optional): named BYO storage sources mounted by steps
- `steps` (required, ≥1): see the step quick-reference below
- `callbacks` (optional): post-run notification hooks

### Trigger — Cron

```yaml
trigger:
  type: cron
  configuration:
    cron: "0 2 * * *"            # Required. 5-field POSIX cron.
    timezone: "America/New_York" # Optional. IANA timezone, defaults to UTC.
  defaultParams:                 # Optional. Injected as run parameters.
    logical_date: "{{ .LogicalDate }}"
```

### Trigger — HTTP

```yaml
trigger:
  type: http
  configuration:
    path: "my-job"               # Required. Served at POST /v1/hooks/my-job.
    secret: "secret://env/WEBHOOK_SECRET" # Optional. Shared secret for validation.
    signatureScheme: hmac-sha256 # Optional. hmac-sha256, hmac-sha1, bearer, basic.
    signatureHeader: X-Hub-Signature-256  # Optional. Header containing the signature.
    paramMapping:                # Optional. JSON body -> run params.
      branch: "$.ref"
      SHA: "$.after"
  defaultParams:
    SHA: "main"
```

Map a webhook field onto a step env value with scheduler interpolation (required for non-shell reagents such as `git-source`):

```yaml
steps:
  - name: checkout
    image: caesiumcloud/git-source:latest
    env:
      GIT_URL: "git@github.com:acme/infra.git"
      GIT_REF: "${CAESIUM_PARAM_SHA}"   # substituted before hash + container start
```

### Trigger — Event

```yaml
trigger:
  type: event
  configuration:
    events:                     # Required. One or more event patterns.
      - type: "deployment.*"    # Required. Exact event type or glob.
        source: "github-actions" # Optional. Exact source match.
        filter:                 # Optional. Dot-path string comparisons over event data.
          environment: "production"
          "repository.full_name": "acme/warehouse"
    paramMapping:               # Optional. JSON event data -> run params.
      commit: "$.commit"
      actor: "$.actor"
    defaultParams:              # Optional. String defaults merged before extracted params.
      triggered_by: event
```

For trigger chaining, match lifecycle events from `source: caesium`, for example `type: "run_completed"` with `filter.job_alias: "upstream-job"`. Caesium injects and increments the scheduler-owned `_trigger_depth` run param to stop runtime loops; do not set it in authored manifests.

### Run Scheduling Controls

Use `metadata.priority` to order pending work when the cluster is saturated. Valid values are `high`, `normal`, and `low`. Priority is ordering only; it does not preempt running tasks.

`metadata.taskTimeout` limits each execution attempt. A zero or omitted value
inherits `CAESIUM_TASK_TIMEOUT` (whose default `0` disables the task deadline).
`metadata.runTimeout` limits the whole execution window; zero or omitted means
no run deadline. Caesium records both values when it creates the run's task
rows, so a later `job apply` changes new runs only. Reopened terminal runs keep
the recorded limits and receive a fresh run-timeout window; owner or worker
failover within an active run keeps the original absolute deadline. When either
deadline expires, Caesium force-stops the exact Docker, Podman, or Kubernetes
atom and persists a failed task. A run deadline also fails every unfinished
task in the run, including pending and retry-waiting work.

Use `metadata.concurrency` to control new runs of the same job when prior runs are still active:

```yaml
metadata:
  alias: nightly-import
  concurrency:
    maxRuns: 1
    strategy: skip              # queue, replace, skip, or fail
```

`strategy: queue` parks overflow only when `CAESIUM_RUN_QUEUE_ENABLED` or `CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED` is true. Both default to false. With both false, an overflow start is refused and the error names the disabled queue consumer; a start that fits in `maxRuns` still runs.

Use `metadata.rateLimits` to declare shared resource budgets and `steps[].rateLimit` to consume units from one of those resources:

```yaml
metadata:
  alias: api-ingest
  rateLimits:
    - resource: warehouse-api
      limit: 120
      window: 1m
steps:
  - name: extract
    image: alpine:3.23
    rateLimit:
      resource: warehouse-api
      units: 2
```

`priority`, `concurrency`, `rateLimits`, and `steps[].rateLimit` are scheduling metadata, not execution inputs, so changing only these fields does not change the task cache identity.

### Steps (most-used fields)

| Field | Type | Required | Notes |
|---|---|---|---|
| `name` | string | yes | Unique within the job |
| `image` | string | yes | Container image reference |
| `engine` | string | no | `docker` (default), `podman`, `kubernetes` |
| `command` | array[string] | no | Container command |
| `env` | map | no | Environment variables (values may be `secret://` URIs). `${CAESIUM_PARAM_<NAME>}` is interpolated from run parameters **before** the cache hash and container start so a trigger param can reach a non-shell reagent (`GIT_REF: "${CAESIUM_PARAM_SHA}"`). Missing params fail the task. Only the braced form is expanded — not `$CAESIUM_PARAM_*`, `${CAESIUM_OUTPUT_*}`, or shell defaults. A command or other hashed field that contains `$CAESIUM_PARAM_<NAME>` still depends on that param for the cache key, so changing it is a miss. `${CAESIUM_PARAM_<NAME>:-default}` is neither expanded nor a cache dependency. Param keys are case-insensitive and collisions (`SHA` vs `sha`) are rejected. `secret://` env values are not interpolatable: a substitution that produces or changes a `secret://` URI fails the task. |
| `next` / `dependsOn` | string or array | no | DAG edges — fan-out / fan-in (see [DAG Wiring](#dag-wiring-rules)) |
| `retries` / `retryDelay` / `retryBackoff` | int / duration / bool | no | Retry policy |
| `triggerRule` | string | no | `all_success` (default), `all_done`, `all_failed`, `one_success`, `always`. A failure-tolerant rule (`all_done`/`always`/`one_success`/`all_failed`) runs the step regardless of the server's failure policy: under the default `CAESIUM_TASK_FAILURE_POLICY=halt` a failure skips every not-yet-started `all_success` step (`run halted after task "<name>" failed`) but still runs tolerant cleanup/notify steps whose rule is satisfied. |
| `outputSchema` / `inputSchema` | object / map | no | Data contracts (see [Data Contracts](#data-contracts-outputinput-schemas)) |
| `datasets` | object | no | Freshness and contract surface: `consumes` (dataset names or `{name, schema}` objects) and `produces` (datasets with `freshness`/`maxStaleness`/`watermark` SLOs plus optional `schema`/`schemaFrom`/`version` and the circuit-breaker fields `assertions`/`onViolation`/`release`). Excluded from the cache hash. See [Datasets & Freshness](#datasets--freshness-opt-in) and [Data Assertions & the Circuit Breaker](#data-assertions--the-circuit-breaker-server-gated) |
| `replaySafe` | bool | no | Durable mark that allows this step to be re-executed by quarantined what-if replay. Job-level `metadata.replaySafe: true` marks all steps; step-level `replaySafe: true` marks one. Recorded on the baseline task run; excluded from the cache hash |
| `rateLimit` | object | no | Consume units from a job-level `metadata.rateLimits` resource: `{resource, units}`. Excluded from the cache hash |
| `fanOut` | object | no | Materialize N parallel instances from a predecessor's `##caesium::partitions` marker: `{from, matchFrom?, env?, maxPartitions, maxParallel?, onEmpty?, failurePolicy?}`. Scheduling metadata — excluded from the cache hash. Each instance gets `$CAESIUM_PARTITION` and `$CAESIUM_PARTITION_JSON`. `dependsOn` on a partition object is a scheduling instruction, not data. |
| `cache` | bool or object | no | Task caching — `true`, `{enabled: false}`, `{ttl: "12h", version: 2}`, `{ttl: "never"}` for no expiry at all, `{chain: "values"}` (see [Cache chain](#cache-chain-breaking-a-noisy-upstream)), or `{pinDigests: true}` to resolve the image tag to its content digest and fold the digest (not the mutable tag) into the cache key so a moved tag misses instead of serving a stale hit (default `CAESIUM_CACHE_PIN_DIGESTS`). A mapping enables caching unless `enabled: false` is explicit; `enabled` must be a boolean. The resolved tag→digest mapping is a perf cache reused for `digestTTL` (default `CAESIUM_CACHE_DIGEST_TTL`, 5m); a moved tag is re-detected only after that window, or immediately with `{pinDigests: true, digestTTL: 0}`. Digests resolve on every engine (docker via the local daemon, podman/kubernetes via a registry manifest HEAD); private registries are authenticated server-side with `CAESIUM_REGISTRY_AUTH` (`host=secret://...` pairs — see [Image Digest Pinning and Private Registries](job-definitions.md#image-digest-pinning-and-private-registries)); there is no per-step credential field |
| `type` | string | no | `task` (default) or `branch` for conditional fan-out |
| `workdir` / `mounts` / `nodeSelector` | string / array / map | no | Working dir, bind mounts (`source`/`target`/`readOnly`), and distributed-mode node labels — full shape in the [generated reference](job-schema-reference.md) |
| `volumeMounts` | array | no | Mount a declared job volume: `{volume, path, readOnly?, subPath?}` |
| `serviceAccountName` / `podAnnotations` / `automountServiceAccountToken` | string / map / bool | no | Kubernetes workload-identity passthrough |
| `kueue` | object | no | Delegate admission to a [Kueue](https://kueue.sigs.k8s.io/) LocalQueue (kubernetes engine only): `{queueName: <local-queue>}`. Caesium stamps `kueue.x-k8s.io/queue-name` on the pod; Kueue gates scheduling against the queue's quota. Pure scheduling metadata — excluded from the cache hash. See [Delegating scheduling to Kueue](#delegating-scheduling-to-kueue) |

### Marking Replay-Safe Tasks

`replaySafe` is an operator-reviewed mark for quarantined what-if replay. Set it only on jobs or steps whose real command is safe to re-execute under replay. A job-level mark applies to every step:

```yaml
metadata:
  alias: backfill-preview
  replaySafe: true
```

A step-level mark applies to one task:

```yaml
steps:
  - name: summarize
    replaySafe: true
    image: alpine:3.23
```

Caesium records the effective value on the baseline `TaskRun` when that task runs. Later applies cannot retroactively authorize an older unsafe baseline, and `replaySafe` is excluded from the cache identity hash because it is control-plane metadata, not an execution input.

### Cache chain: breaking a noisy upstream

A step's identity hash is computed **before** it runs, so it can only contain the step's *inputs* — and by default those include every predecessor's identity hash. A shared upstream step whose identity churns therefore invalidates everything downstream of it. The canonical case is a source checkout: its hash contains the git ref, which moves on every commit.

`cache.chain: values` excludes predecessor identity hashes from a step's key while still hashing predecessor **outputs**:

| | `transitive` (default) | `values` |
|---|---|---|
| Predecessor identity hashes | hashed | **excluded** |
| Predecessor outputs | hashed | hashed |
| Everything else | hashed | hashed |

```yaml
steps:
  - name: checkout                 # identity moves on every commit
    image: ghcr.io/acme/git-checkout:1.4
    next: [plan]
  - name: plan
    image: ghcr.io/acme/planner:1.4
    cache:
      version: 1
      chain: values                # do not inherit checkout's churn
      ttl: never                   # keyed on a fingerprint, not a wall clock
```

`chain` layers job (`metadata.cache.chain`) → step like `pinDigests`. The mode is part of the identity, so switching a step between the two invalidates its existing entries.

**Sharp edge:** an upstream change that alters behaviour without altering its declared outputs leaves consumers cached. Make the upstream step's outputs a faithful summary of what it produced (a content digest, not a timestamp), and prefer per-step `chain` over the job-wide default. `caesium why` always renders `predecessor hashes excluded (chain: values)` so a skip is never unexplainable.

The shipped, worked example of this pattern is dependency-ordered Terraform
deployment: a per-stack `plan`/`apply` pair uses `chain: values` (plus
`ttl: never` on `apply`) to stop a shared checkout's churn from invalidating
every stack on every commit, while a changed upstream stack's *output* (e.g.
`vpc_id`) still busts its consumers. See
[`infrastructure-deployment.md`](infrastructure-deployment.md) and
`docs/examples/infra-deploy.job.yaml`.

### Delegating scheduling to Kueue

Caesium does not bin-pack, prioritize, or gang-schedule — it delegates that to [Kueue](https://kueue.sigs.k8s.io/), the Kubernetes-native queueing controller. Set `kueue.queueName` on a `kubernetes` step and Caesium stamps the `kueue.x-k8s.io/queue-name` label on the pod; Kueue's webhook then gates the pod (via the `kueue.x-k8s.io/admission` scheduling gate it injects) until the named LocalQueue has quota, and un-gates it on admission.

```yaml
steps:
  - name: train
    engine: kubernetes          # kueue is rejected on docker/podman
    image: ghcr.io/acme/trainer:1.4
    kueue:
      queueName: data-eng       # an existing Kueue LocalQueue in the pod namespace
```

The queue is scheduling metadata, **not** an execution input, so it is excluded from the cache identity hash (like secrets and workload identity): changing the queue never busts the cache. The cluster must have Kueue installed with the LocalQueue and its backing ClusterQueue provisioned — see [`kubernetes-deployment.md`](kubernetes-deployment.md#delegating-scheduling-to-kueue).

### Volumes

Declare storage once and mount it from steps. Caesium mounts user-provided storage; it does not create external storage or copy file contents.

```yaml
volumes:
  - name: work
    sources:
      docker: {bind: /mnt/nfs/caesium-work}
      podman: {bind: /mnt/nfs/caesium-work}
      kubernetes: {pvc: ci-shared-rwx}
steps:
  - name: produce
    image: alpine:3.23
    command: ["sh", "-c", "echo data > /work/out.txt && echo '##caesium::output {\"path\":\"/work/out.txt\"}'"]
    volumeMounts: [{volume: work, path: /work}]
  - name: consume
    image: alpine:3.23
    dependsOn: [produce]
    command: ["cat", "$CAESIUM_OUTPUT_PRODUCE_PATH"]
    volumeMounts: [{volume: work, path: /work, readOnly: true}]
```

Docker/Podman source kinds are `bind`, `volume`, and `tmpfs`. Kubernetes source kinds are `pvc`, `claimTemplate`, and generic `volumeSource`.

### Callbacks

```yaml
callbacks:
  - type: notification
    configuration:
      webhook_url: "https://hooks.slack.com/services/..."
      channel: "#pipelines"
      user_agent: "caesium"
```

### Datasets & Freshness (opt-in)

Declare the datasets steps produce and consume plus a freshness SLO, and Caesium can schedule on data arrival and staleness instead of a cron guess. The same dataset block can carry producer and consumer JSON Schemas for cross-job contract enforcement. All of this is scheduling or apply-time metadata, excluded from the cache identity hash. Freshness is feature-gated behind `CAESIUM_FRESHNESS_ENABLED=true`; contract enforcement is server-gated by `CAESIUM_CONTRACT_ENFORCEMENT`.

```yaml
metadata:
  alias: freshness-vendor-orders
  datasets:
    sources:                        # external upstreams nobody in Caesium produces
      - name: raw.vendor_orders
        expectedEvery: 24h          # cadence expectation; a late drop is stale-upstream, not an error
        external: true
        arrival:                    # advance the source watermark on a matching event
          event: {type: "webhook.s3", filter: {bucket: vendor-drops}}
          watermark: "$.object.last_modified"    # JSONPath into the event payload
    skipWhenFresh: true             # default when datasets are declared: skip the cron run when already fresh
trigger:
  type: cron
  configuration: {cron: "*/30 * * * *"}
steps:
  - name: extract-orders
    image: alpine:3.23
    command: ["sh", "-c", "... && echo '##caesium::output {\"processed_through\": \"2026-07-04T00:00:00Z\"}'"]
    datasets:
      consumes: [raw.vendor_orders]
      produces:
        - name: analytics.orders_daily
          freshness: 6h             # target staleness SLO
          maxStaleness: 12h         # hard bound; a breach emits freshness_violated
          watermark: {key: processed_through}    # the ##caesium::output key that advances the dataset (an output key, not a JSONPath)
```

- `steps[].datasets.consumes` / `produces[]` — a consumed name may resolve to a dataset produced by another job; `produces[].name` is required, `freshness`/`maxStaleness` are Go durations, `watermark.key` names the emitted output key.
- Contract schemas: producers use `produces[].schema` for an inline JSON Schema or `produces[].schemaFrom: output` to reuse the step `outputSchema`; `produces[].version` is bumped for intentional breaking changes. Consumers may use the object form `consumes: [{name, schema}]` for the subset they require. Scalar consumes remain valid and create name-level edges only.
- `metadata.datasets.sources[]` — external upstreams; `arrival.watermark` is a JSONPath into the event payload; optional `arrival.partition` is a JSONPath naming the partition that event advances (omit it for the whole-dataset watermark; a resolved partition does not move the dataset-level row); `external: true` tells cross-job lint not to demand a producing job. Freshness scheduling still reads the dataset-level watermark. A fanned producing task records its watermark on that task's partition, not on the dataset, when the partition is set.
- A purely data-derived job can drop cron with `trigger: {type: freshness}` (needs at least one consumed dataset and one produced dataset with `freshness`; declare it on the job, not via the trigger API). See the [generated reference](job-schema-reference.md#datasets--freshness).

### Cross-Job Contract Enforcement (server-gated)

Set `CAESIUM_CONTRACT_ENFORCEMENT=warn` or `fail` on the server; the empty default disables contract graph derivation and leaves `GET /v1/contracts/graph` unregistered. `CAESIUM_CONTRACT_DEPRECATION_WINDOW` defaults to `336h`. In fail mode, `POST /v1/jobdefs/apply` returns HTTP 409 for breaking findings scoped to the incoming apply. An unrelated pre-existing break does not block the apply, and a producer plus consumer migration in one batch passes without an acknowledgement.

Operator loop:

- `caesium job lint --server` and `caesium contract check --path jobs/ [--json]` check local manifests against persisted jobs. Use `job lint --server https://caesium.example` or `job lint --server=https://caesium.example` to select a server; bare `--server` uses `http://localhost:8080`. Both scope their findings to the linted job set plus its direct producers and consumers, so an unrelated break elsewhere on a shared server does not fail them.
- `caesium contract graph [--dataset ns/name] [--json]`, `GET /v1/contracts/graph`, and the Console `/contracts` route show the derived graph.
- `POST /v1/jobdefs/diff` returns per-job `contractFindings`; the Console JobDefs diff tab shows compatible/unknown/breaking badges with named consumers and teams.
- Intentional breaks use `caesium job apply --allow-breaking dataset=<name> --reason ...`. The acknowledgement is digest-scoped; producer and consumer applies warn during the deprecation window, then re-block after expiry because the window is evaluated at check time. The Console apply flow requires an ack reason before sending that request.

### Data Assertions & the Circuit Breaker (server-gated)

A step reports what it produced with `##caesium::metrics`; assertions on the produced dataset judge it; a violating dataset is **held**, and jobs that consume it are skipped instead of running on poison. Everything below is **refused at lint/apply unless `CAESIUM_DATA_ASSERTIONS_ENABLED=true`** is set in the server's environment and in the shell running `caesium job lint` / `job apply`. It is excluded from the cache hash. Full guide: [`job-definitions.md`](job-definitions.md#data-assertions--the-circuit-breaker); walkthrough: [`tour-data-loop.md`](tour-data-loop.md); manifest: [`examples/data-circuit-breaker.job.yaml`](examples/data-circuit-breaker.job.yaml).

```yaml
metadata:
  alias: orders-load
  cache: false                      # a cache hit evaluates nothing
steps:
  - name: load-orders
    image: alpine:3.23
    command: ["sh", "-c", "... && echo '##caesium::metrics {\"dataset\":\"warehouse/orders\",\"rowCount\":10400,\"max_event_time\":\"2026-07-03T01:12:00Z\"}'"]
    datasets:
      produces:
        - name: warehouse/orders
          assertions:
            rowCount: {min: 1000, deltaFromBaseline: "50%"}
            nullRate: {metric: null_rate_customer_id, max: 0.02}
            freshness: {watermark: max_event_time, maxLag: 26h}
            custom: [{metric: dedup_ratio, max: 0.05}]
          onViolation: hold         # warn (default) | fail | hold
          release: manual           # auto (default) | manual
---
metadata:
  alias: orders-report
  onUpstreamHold: skip              # skip (default) | run | park
steps:
  - name: build-report
    image: alpine:3.23
    datasets:
      consumes: [warehouse/orders]  # the admission gate reads this
```

- **Marker.** One stdout line, a flat JSON object: `echo '##caesium::metrics {"dataset":"<name>","rowCount":123}'`. `dataset` may be omitted only when the step declares exactly one produced dataset. Values are JSON numbers or RFC3339 strings (stored as epoch seconds); anything else is dropped. Lines merge last-write-wins; 16 KiB cap, separate from `##caesium::output`.
- **Assertions.** `rowCount` and `nullRate` (metrics `rowCount` / `nullRate`, or set `metric`), `custom[]` (`metric` required), each with at least one of `min` / `max` / `deltaFromBaseline` (a percentage string like `"50%"` of the median of the last clean samples); `freshness` takes a required `watermark` (an RFC3339 metric) and `maxLag` (positive duration). `min`/`max` enforce from run one; `deltaFromBaseline` is warn-only (`seeding`) until `CAESIUM_BASELINE_MIN_SAMPLES` (default 5) clean samples exist. A declared metric the step does not emit is a violation. Two assertions may not read the same metric on one dataset.
- **`onViolation`** (needs `assertions`): `warn` records, `fail` fails the task, `hold` lets the task succeed and holds the dataset. Do not emit `onViolation` without `assertions`.
- **`release`:** `auto` lets the holding job's next fully clean run release the hold; `manual` leaves it to `caesium dataset release <name> --reason ...` (auth required; refused under `CAESIUM_AUTH_MODE=none`) or an approved `release_hold` incident action.
- **`metadata.onUpstreamHold`:** `skip` (default) admits a run that consumes a held dataset straight to `skipped` with reason `dataset_hold:<ns>/<name>`; `run` opts the job out; `park` parks a durable `run_queue` row (`held_reason=dataset_hold`) that drains on hold release or force-starts near `metadata.sla.completedBy` (`deadline - p95 - buffer`).
- **Reads:** `caesium dataset holds|metrics|release`, `caesium why <run-id> --job-id <id> --task <name>` (names the hold behind a skipped run), `GET /v1/jobs/:id/runs/:run_id/assertions` (every check, passes included).

### Remediation (opt-in)

`metadata.remediation` opts a job into agent-in-the-loop incident remediation: a failing run opens an incident that a bounded, tiered, server-enforced policy (and a container-native agent) can retry, snooze, patch, or escalate — tier-3 actions always gated behind a human approval. Policy metadata; excluded from the cache identity hash. Feature-gated behind `CAESIUM_AGENT_REMEDIATION_ENABLED=true` with an active auth mode.

```yaml
metadata:
  alias: remediation-vendor-extract
  remediation:
    profile: vendor-extract-agent           # server-side AgentProfile (/v1/agentprofiles)
    classes: [transient_infra, data_unavailable, schema_violation, auth_failure]
    maxAttempts: 3
    autonomy:
      allow: [auto_retry_backoff, snooze_until_cron, notify, suppress_downstream_alerts]
      paramOverrides: {mode: [full, incremental]}    # keys must exist in trigger.defaultParams
      perClass: {auth_failure: {allow: [notify, escalate], requireApproval: [notify]}}
      requireApproval: [apply_jobdef_patch, override_schema_gate]
    escalation: {channel: data-oncall, after: 2h}
trigger:
  type: cron
  configuration: {cron: "15 3 * * *"}
  defaultParams: {mode: incremental}          # top-level; paramOverrides is validated against these
```

- `profile` (required) names a server-side `AgentProfile`; offline lint emits a scope note, server-side lint/apply verify it exists in the job's namespace or the cluster-shared `*` (the same applies to `escalation.channel`). The built-in `triage-only` profile is in `*`, so any namespace may reference it.
- `classes` (≥1): `transient_infra`, `schema_violation`, `sla_risk`, `data_unavailable`, `auth_failure`, `oom`, `quota`, `data_quality_hold`, `unknown`.
- Action names for `allow` / `perClass[].allow` / `perClass[].requireApproval` / `requireApproval`: `auto_retry_backoff`, `snooze_until_cron`, `snooze_retry`, `retry_from_failure`, `retry_callbacks`, `notify`, `quarantine_replay`, `rerun_with_params`, `pause_job`, `unpause_job`, `clear_cache_entry`, `suppress_downstream_alerts`, `extend_sla_once`, `release_hold`, `skip_task`, `override_schema_gate`, `apply_jobdef_patch`, `escalate`. A tier-3 action always creates an ApprovalRequest regardless of `allow`. `release_hold` is tier 2, and tier 3 when it carries tolerance windows. See the [generated reference](job-schema-reference.md#remediation).
- `perClass.<class>` (keys must be known failure classes) only ever NARROWS: `allow` intersects with the surrounding allow-list, `requireApproval` unions with it, `paramOverrides` keeps only the keys and values both permit. It cannot grant an action the job or its profile withholds; a class with no entry inherits the surrounding policy.

---

## Job Namespaces

`metadata.namespace` is the job's tenancy namespace. It defaults to `default`
and must be a DNS label: 1-63 lowercase letters, digits or hyphens, beginning
and ending with a letter or digit. Job aliases remain globally unique. Apply
updates the job's namespace; new runs, backfills and incidents carry that
ownership, while historical rows retain their original namespace. Namespace
changes invalidate cached step outputs. Export writes the namespace back into
the manifest. Offline lint checks its syntax.

## DAG Wiring Rules

1. **Implicit sequential**: When NO step declares `next` or `dependsOn`, steps link in order automatically.
2. **Explicit mode**: Once ANY step uses `next` or `dependsOn`, ALL edges must be declared explicitly.
3. **Fan-out**: Use `next: [step-a, step-b]` on a step.
4. **Fan-in/Join**: Use `dependsOn: [step-a, step-b]` on the joining step.
5. **Validation**: Cycles, self-references, unknown step names, and duplicate names are rejected.

---

## Data Contracts (Output/Input Schemas)

Enable runtime validation of structured data flowing between pipeline steps.

### Emitting Output

Tasks emit structured output by printing a magic line to stdout:

```sh
echo '##caesium::output {"row_count": 5000, "source": "warehouse"}'
```

### Consuming Output

Downstream steps receive predecessor outputs as environment variables:

```
$CAESIUM_OUTPUT_<STEP_NAME>_<KEY>
```

Keys are uppercased: `row_count` → `ROW_COUNT`, step name `extract` → `EXTRACT`.

### Dynamic fan-out

A producer emits a partition list; a downstream step with `fanOut` materializes N instances:

```sh
echo '##caesium::partitions ["2026-07-01","2026-07-02"]'
echo '##caesium::partitions [{"key":"dim_customer","fingerprint":"sha256:796463f964d8191727cb1126593e42a46ce2c032c3ed4daabb05f2db6dcdca2a","dependsOn":[]}]'
echo '##caesium::partition 2026-07-01'
```

Use `matchFrom: plan` to read a single matching plan by partition key. Both steps must fan from the same producer and the consumer must depend directly on both the producer and plan. The consumer still waits for the plan group to finish.

Each instance sees `$CAESIUM_PARTITION` (or `fanOut.env`) and `$CAESIUM_PARTITION_JSON` (the normalized object). `dependsOn` is a scheduling instruction — a container must not derive data behavior from it. Overflow, cycles, dangling `dependsOn`, and conflicting duplicate keys fail the producer (named key) and insert zero instance rows.

`fingerprint` and partition attributes enter the instance's cache identity (`dependsOn` is scheduling-only and excluded). With `cache.chain: values` on the fanned step, an instance whose key, fingerprint, attributes, and consumed predecessor outputs are unchanged cache-hits across a producer re-run; a changed fingerprint is always a miss. The default `chain: transitive` re-runs every instance when the producer's own identity moves. Per-unit data belongs in the fingerprint or partition attributes, not in the producer's scalar outputs.

Causal tooling is fan-out aware — each verb answers about the group or names one instance, never an arbitrary sibling:

- `caesium why <run> --task <t>` on a fanned step returns a **group summary** (`partitionCount`, `statusCounts`, `cacheHits`, `partitions[]` capped at 50 + `partitionsTruncated`, `firstFailure{partition,partitionIndex,taskRunId,status,attempt,error}`, `baseline.kind: "per_partition"`); `--partition <value>` (`GET .../why?task=<t>&partition=<v>`) returns the full single-instance explanation (`partition`, `taskRunId`); an unknown value 404s listing available partitions.
- `GET .../runs/:run_id/logs?task_id=<uuid>` on a fanned task with no selector → `400` `{message, partition_count, instances:[{task_run_id,partition,partition_index,status}]}`; select with `&task_run_id=<uuid>` or `&partition=<value>`; responses carry `X-Caesium-Task-Run-ID`/`X-Caesium-Partition` headers.
- `caesium receipt get` attests one entry per instance (`partition` key, label `step[value]`); no partition filter by design (it would change what the digest covers).
- `caesium run diff` aligns instances by partition value (never index): `Partitions added:`/`Partitions removed:` lines, a `PARTITION` column when any row has one, per-row `step[value] changes` blocks; `--json` carries `partition`, `partitionsAdded`, `partitionsRemoved`.
- `caesium run replay` replays a fanned baseline by re-expanding the group from the partition list recorded on the producer's execution descriptor (keys, fingerprints, attributes, `dependsOn` order preserved); the producer is never re-run to rediscover the list. It still `409`s when no list was recorded (a pre-capture baseline), when the recorded list disagrees with the baseline's instances, or when a reused producer cache entry recorded a different list; the error names the step and points at `caesium run partitions`.

### Declaring Schemas

```yaml
steps:
  - name: extract
    image: alpine:3.23
    outputSchema:
      type: object
      properties:
        row_count: { type: integer }
        source: { type: string }
      required: [row_count, source]
    command: ["sh", "-c", "echo '##caesium::output {\"row_count\": 5000, \"source\": \"warehouse\"}'"]

  - name: transform
    image: alpine:3.23
    dependsOn: [extract]
    inputSchema:
      extract:
        required: [row_count]
        properties:
          row_count: { type: integer }
    command: ["sh", "-c", "echo Processing $CAESIUM_OUTPUT_EXTRACT_ROW_COUNT rows"]
```

Set `metadata.schemaValidation` to `"warn"` (log violations) or `"fail"` (fail task on violation).

### Large-Object Reference Passing

Scalar `##caesium::output` payloads are capped at 64 KB total. To pass something
larger — a Parquet file, a model artifact, a dataframe — do **not** inline it.
Instead, write the payload to a **mounted volume** (BYO shared storage; see
`volumes` / `volumeMounts`) and emit a *reference* with the content digest:

```
##caesium::output-ref {"key":"frame","path":"/data/out.parquet","digest":"sha256:<64-hex>","size":734003200}
```

- `key` (required): the output key, exactly like a scalar output key.
- `path` (required): where the producer wrote the payload (a path inside a
  mounted volume the downstream step also mounts).
- `digest` (required): `sha256:` + the lowercase-hex SHA-256 of the payload
  bytes. Compute it deterministically, e.g. `sha256sum /data/out.parquet`.
- `size` (optional): payload size in bytes (advisory; used only by the
  operator-side `CAESIUM_OUTPUT_REF_MAX_BYTES` guard).

Only the reference (path + digest) crosses the step boundary and lands in the
database — never the payload. The digest is folded into the downstream step's
cache key, so a producer that re-emits a **byte-identical** payload (hence an
identical digest) yields a **cache hit** downstream; a changed payload changes
the digest and forces a re-run. This is content-verified, not path-heuristic.

Downstream steps receive:

```
$CAESIUM_OUTPUT_<STEP>_<KEY>          # the volume path to read
$CAESIUM_OUTPUT_<STEP>_<KEY>_DIGEST   # sha256:… to re-verify the bytes
```

Example — producer writes to a shared volume and references it; consumer reads
it back:

```yaml
volumes:
  - name: shared
    source: { bind: { path: /srv/caesium/shared } }   # BYO storage
steps:
  - name: extract
    image: alpine:3.23
    volumeMounts:
      - { volume: shared, path: /data }
    command: ["sh", "-c", "dd if=/dev/zero of=/data/out.bin bs=1M count=128 && echo \"##caesium::output-ref {\\\"key\\\":\\\"frame\\\",\\\"path\\\":\\\"/data/out.bin\\\",\\\"digest\\\":\\\"sha256:$(sha256sum /data/out.bin | cut -d' ' -f1)\\\",\\\"size\\\":134217728}\""]

  - name: transform
    image: alpine:3.23
    dependsOn: [extract]
    volumeMounts:
      - { volume: shared, path: /data }
    command: ["sh", "-c", "test \"$(sha256sum $CAESIUM_OUTPUT_EXTRACT_FRAME | cut -d' ' -f1)\" = \"${CAESIUM_OUTPUT_EXTRACT_FRAME_DIGEST#sha256:}\""]
```

Notes:
- The reference protocol is **opt-in and BYO**: nothing breaks if you never use
  it, and it adds no mandatory storage dependency. The volume is yours.
- A malformed reference line (missing `key`/`path`, or a non-`sha256:<64-hex>`
  digest) is skipped like any malformed output line; the step's other outputs
  still apply.
- Caesium does not move bytes for you (no SDK): the container writes the file and
  computes the digest; Caesium records and propagates the reference.

---

## Secret References

Use `secret://` URIs instead of hardcoding credentials:

| Provider | URI Pattern | Example |
|---|---|---|
| Environment | `secret://env/VAR_NAME` | `secret://env/DB_PASSWORD` |
| Kubernetes | `secret://k8s/<secret>/<key>` | `secret://k8s/db-creds/password` |
| Vault | `secret://vault/<path>?field=<key>` | `secret://vault/secret/data/db?field=password` |

Task log snapshots replace each non-empty resolved environment-secret value
with `[REDACTED]` before applying the 1 MiB retention cap. If a value occurs in
that placeholder or the truncation annotation, Caesium removes it from that
generated text too. Live and retained log
reads use that same sanitized snapshot, while structured `##caesium::` markers
are parsed from the original stream. Matching is exact, including values split
across runtime chunks; transformed or encoded forms are outside this guarantee.
If the executor cannot finish draining a secret-bearing runtime log after the
container exits, it fails the task because unread bytes may contain structured
outputs or fan-out partitions. It does not report a successful task with
missing marker data.
Historical snapshots are unchanged because Caesium does not retain the old
plaintext needed to repair them and does not re-resolve possibly rotated
secrets while serving logs.

Use a coordinated upgrade before relying on log scrubbing: drain or stop old
executors and API replicas, upgrade every replica, and only then admit new
executions. Mixed-version rolling operation cannot guarantee protection because
old binaries can retain or serve raw logs. The guarantee applies prospectively
to executions admitted after all replicas run the upgraded version.

---

## Local Development Commands

```sh
caesium job lint --path jobs/           # Validate YAML schemas and DAG topology
caesium job lint --path jobs/ --json    # Offline version-1 JSON report on stdout (files, counts, diagnostics, summary)
caesium job lint --server --json        # Unchanged server lint document; --json with --server does not use the offline report
caesium job preview --path job.yaml     # ASCII DAG visualization
caesium dev --once --path job.yaml      # Run job locally against Docker
caesium dev --once --path job.yaml --json  # One-shot version-1 execution report; --json without --once is an error
caesium dev --once --path job.yaml --param date=2026-09-15  # Override one trigger.defaultParams key; other defaults still apply
caesium dev --path job.yaml             # Watch mode — re-run on file save; does not stream JSON
caesium job diff --path jobs/           # Preview creates/updates vs server (add --prune for deletes)
caesium job apply --path jobs/          # Deploy definitions to running server
caesium job export <alias|job-id>       # Round-trip a live job back to YAML on stdout (-o writes a file)
caesium blame <job-id-or-alias>          # Attribute topology/image/command changes to commits/snapshots
caesium test --path jobs/               # Full validation suite
caesium test --path jobs/ --json        # Version-1 schema/DAG report on stdout
caesium test --path jobs/ --check-images # Strict gate for Docker-backed images
caesium test --scenario harness/        # Execute harness scenarios against the local runtime
caesium test --scenario harness/ --json # Version-1 harness report: scenarios, tasks, run/task ids, expected/actual
```

`caesium job lint --json` without `--server` writes that offline report and exits
nonzero when validation fails; stdout stays the JSON document and human
diagnostics go to stderr. `caesium test --json` uses the same report for a
schema/path check and for `--scenario` execution. A directory `--scenario`
still names the failing scenario file on each diagnostic. Failed metric checks
put the label set in the assertion name (`metric <name> {label=value} value`
or `delta`) so two checks of one metric stay distinct. A lineage impact
mismatch sets `actual` to the observed dataset names; a query error is a
separate assertion, not an empty name list. `caesium dev --once --json`
prints the execution report for the local run, including when a path is
missing or unreadable, and exits nonzero on failure. Watch mode does not
stream JSON.

All local manifest commands reject unknown structural fields and report the
source file, YAML path, and line before validation, execution, or apply. This
includes fields inside steps and Harness expectations. Intentionally open maps
such as `env`, trigger/callback `configuration`, annotations, and JSON Schema
objects still accept arbitrary keys. Files with a `.job.yaml` or `.job.yml`
suffix are treated as intended Caesium Jobs, so a misspelled or missing header
cannot be skipped during a directory scan. Grouped API versions are the
exception: Kubernetes `batch/v1` Jobs and other grouped Kubernetes resources
may coexist in scanned directories or multi-document `.job.yaml` files and are
ignored.

`caesium job apply`, `caesium job lint`, `caesium test --path`, and
`caesium dev --once` fail when they select zero Job definitions.
`caesium test --scenario` likewise fails when it selects zero scenarios. This
prevents an empty or mismatched path from producing a successful check or
deployment.

`caesium test --check-images` fails when an image used by a Docker step is
absent from the local Docker daemon, or when that daemon cannot be queried. It
performs no pull, so a passing result means only local Docker-cache presence.
An image used only by Podman or Kubernetes steps is reported as advisory and
does not probe Docker; neither result proves registry pullability, target
runtime availability, or Kubernetes node availability. If an image is shared
by Docker and another engine, the Docker check remains strict and prints the
other runtime caveats. The flag cannot be combined with `--scenario`, which has
no job definitions to inspect.

`caesium job export` calls `GET /v1/jobs/:id/manifest`, which rebuilds the
manifest server-side from the stored job (the inverse of the apply importer) and
answers `application/yaml` — or the same `Definition` as JSON with
`?format=json`. Stdout carries the manifest and nothing else. Two details were
never persisted and so cannot come back: a volume's alternative per-engine
`sources`, and job-level `serviceAccountName` /
`podAnnotations` / `automountServiceAccountToken`, which return on each
Kubernetes step instead (equivalent, since step-level overrides job-level).
A volume's `accessMode` is stored on the resolved mount and is restored on
the volume. In distributed run-owner mode, steps that share one
`ReadWriteOnce` volume are placed on the same worker; the task fails if that
worker has left the cluster.

`caesium blame` is scoped to the data stored in `dag_snapshot` and reports
`coverage: "topology+image+command+step-spec"`: topology, step image and
command, and every other step-level behavior field (`env`, node selectors and
other Kubernetes step fields, `retries`, `triggerRule`, `cache`, `inputSchema` /
`outputSchema`, volumes plus the source of each mounted volume, and so on). `env` values are recorded as a
`sha256:` digest, or verbatim for a `secret://` reference, so blame detects an
edit without revealing a literal value. Mounted volume sources are recorded as a kind (plus the claim name for a PVC) and a `sha256:` digest of the source body, because a raw Kubernetes `volumeSource` can carry credentials; a source edit is detected but its values are never stored. Job-level settings (`taskTimeout`,
`runTimeout`, `sla`) are not step fields and are not tracked. Each row also
carries the introducing snapshot's `author` (the applying principal, or
`git-source:<id>` for git sync) and `ref` (the provenance git ref); both are
empty for snapshots written before they were captured.

Snapshots written before the step spec was recorded have no behavior data.
Blame treats such a task's behavior as unknown, not empty: the first apply after
upgrade writes one extra snapshot per job (the broadened content hash differs),
and that snapshot is never reported as a change. Behavior edits are attributed
from the first snapshot that records behavior onwards. Snapshots are ordered by
a per-job insertion `sequence`, so two applies in the same instant stay in
order.

---

## Harness Scenarios

Use harness scenarios when you want executable assertions instead of schema-only validation. Scenario files should use a `.scenario.yaml` suffix and the `Harness` kind.

A scenario `params` map overrides `trigger.defaultParams` the same way `--param` does for `caesium dev`. Keys you omit keep the manifest default.

```yaml
apiVersion: v1
kind: Harness
scenarios:
  - name: nightly-etl-smoke
    path: ./nightly-etl.job.yaml
    params:
      date: "2026-09-15"
    expect:
      runStatus: succeeded
      tasks:
        - name: extract
          status: succeeded
          logContains:
            - extracting
        - name: load
          status: succeeded
```

Supported assertions:

- `expect.runStatus`: expected final run status (`succeeded`, `failed`, etc.)
- `expect.errorContains`: substring match against the run error
- `expect.tasks[].status`: expected task status
- `expect.tasks[].output`: expected output key/value subset
- `expect.tasks[].logContains`: required substrings in the retained log text.
  For secret-bearing tasks this is the sanitized text, so assert
  `[REDACTED]` (or surrounding safe text), never the resolved plaintext value.
- `expect.tasks[].schemaViolationCount`: exact number of runtime schema violations
- `expect.tasks[].cacheHit`: expected cache-hit boolean
- `expect.tasks[].errorContains`: substring match against the task error
- `expect.metrics[]`: Prometheus assertions with exact `value` or `delta`
- `expect.metrics[].labels`: metric labels, including `$job_id`, `$job_alias`, and `$task_id:<task-name>` placeholders
- `expect.lineage.totalEvents`: exact emitted OpenLineage event count
- `expect.lineage.eventTypes`: exact OpenLineage event-type counts (`START`, `COMPLETE`, `FAIL`, `ABORT`)
- `expect.lineage.jobNames`: required OpenLineage job names present in the emitted stream
- `expect.lineage.impact[]`: assertions over the **persisted** dataset graph (what the `/lineage/impact` query reads), not just the emitted events. Each entry sets `dataset` (the root dataset name, e.g. `<job-alias>.<step>.output`), a `downstream` list of dataset names that must be reachable from it, an optional `maxDepth` (0 = unbounded), and an optional `namespace` (defaults to the harness namespace). Catches the class of bug where datasets are emitted but never stored, so impact comes back empty.

Example with observability assertions:

```yaml
apiVersion: v1
kind: Harness
scenarios:
  - name: nightly-etl-observability
    path: ./nightly-etl.job.yaml
    expect:
      runStatus: succeeded
      metrics:
        - name: caesium_job_runs_total
          labels:
            job_id: $job_id
            status: succeeded
          value: 1
        - name: caesium_lineage_events_emitted_total
          labels:
            event_type: COMPLETE
            status: success
          delta: 4
      lineage:
        totalEvents: 8
        eventTypes:
          START: 4
          COMPLETE: 4
        jobNames:
          - nightly-etl
        impact:
          - dataset: nightly-etl.extract.output
            downstream:
              - nightly-etl.transform.output
```

---

## Common Patterns

### Sequential ETL Pipeline
```yaml
steps:
  - name: extract
    image: python:3.12-slim
    command: ["python", "extract.py"]
  - name: transform
    image: python:3.12-slim
    command: ["python", "transform.py"]
  - name: load
    image: python:3.12-slim
    command: ["python", "load.py"]
```

### Fan-Out / Fan-In
```yaml
steps:
  - name: setup
    image: alpine:3.23
    command: ["sh", "-c", "echo setup"]
    next: [branch-a, branch-b]
  - name: branch-a
    image: alpine:3.23
    command: ["sh", "-c", "echo a"]
    dependsOn: setup
  - name: branch-b
    image: alpine:3.23
    command: ["sh", "-c", "echo b"]
    dependsOn: setup
  - name: join
    image: alpine:3.23
    command: ["sh", "-c", "echo join"]
    dependsOn: [branch-a, branch-b]
    triggerRule: all_success
```

### HTTP-Triggered with Retries
```yaml
trigger:
  type: http
  configuration:
    path: "/hooks/deploy"
    secret: "deploy-webhook-secret"
steps:
  - name: deploy
    image: myorg/deployer:latest
    command: ["deploy", "--env", "staging"]
    retries: 3
    retryDelay: 30s
    retryBackoff: true
    env:
      DEPLOY_TOKEN: secret://vault/secret/data/deploy?field=token
```

### Data Contract Pipeline
```yaml
metadata:
  alias: contract-pipeline
  schemaValidation: fail
trigger:
  type: cron
  configuration:
    cron: "0 * * * *"
steps:
  - name: produce
    image: alpine:3.23
    outputSchema:
      type: object
      properties:
        count: { type: integer }
        status: { type: string }
      required: [count, status]
    command: ["sh", "-c", "echo '##caesium::output {\"count\": 42, \"status\": \"ok\"}'"]
  - name: consume
    image: alpine:3.23
    dependsOn: [produce]
    inputSchema:
      produce:
        required: [count]
        properties:
          count: { type: integer }
    command: ["sh", "-c", "echo Got $CAESIUM_OUTPUT_PRODUCE_COUNT items"]
```

---

## Generation Checklist

When generating a Caesium job definition, verify:

- [ ] `apiVersion: v1` and `kind: Job` are present
- [ ] `metadata.alias` is a unique, lowercase, hyphenated identifier
- [ ] Trigger type is `cron` (with valid 5-field cron expression) or `http` (with path)
- [ ] Every step has a unique `name` and an `image`
- [ ] DAG edges are consistent: if any step uses `next`/`dependsOn`, all edges are explicit
- [ ] `next` references only step names that exist; same for `dependsOn`
- [ ] No cycles in the DAG
- [ ] `outputSchema`/`inputSchema` use valid JSON Schema types
- [ ] `inputSchema` keys reference actual predecessor step names
- [ ] Cross-job contract schemas use `produces[].schema` or `schemaFrom: output`; consumer requirements use `consumes[].schema` object entries when enforcement should compare fields
- [ ] Assertions (`assertions` / `onViolation` / `release` / `onUpstreamHold`) appear only when the server and CLI run with `CAESIUM_DATA_ASSERTIONS_ENABLED=true`; a producer that declares `assertions` also prints a `##caesium::metrics` line for each metric asserted
- [ ] Secrets use `secret://` URIs, never hardcoded values
- [ ] Durations use Go format: `30s`, `5m`, `1h`
- [ ] File is saved with `.job.yaml` extension for Git sync glob matching
