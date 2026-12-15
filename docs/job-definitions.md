# Caesium Job Definitions

Caesium jobs can be authored as YAML manifests that follow the `job.v1` schema. Manifest files are typically stored in source control and applied to the platform via the importer tooling (see `internal/jobdef`).

To seed a local development environment with the examples referenced in this guide, start the server (`just run`) and execute:

```sh
just hydrate
```

The command mounts `docs/examples/` into a short-lived CLI container and applies each manifest via the REST API.

For the in-cluster Kubernetes deployment (`just k8s-distributed`), use `just k8s-hydrate` instead. It loads a parallel set of manifests under `docs/examples-k8s/` whose steps declare `engine: kubernetes`, so each step runs as a pod inside the cluster rather than against the host Docker daemon (which is unreachable from cluster pods).

## Minimal Example

```yaml
$schema: https://yourorg.io/schemas/job.v1.json
apiVersion: v1
kind: Job
metadata:
  alias: nightly-etl
trigger:
  type: cron
  configuration:
    cron: "0 2 * * *"
    timezone: "UTC"
  defaultParams:
    dataset: "warehouse"
    cadence: "nightly"
steps:
  - name: extract
    image: alpine:3.25
    command: ["sh", "-c", "echo extracting data"]
  - name: transform
    image: alpine:3.25
    command: ["sh", "-c", "echo transforming data"]
  - name: load
    image: alpine:3.25
    command: ["sh", "-c", "echo loading data"]
```

## Explicit DAG with Callbacks

```yaml
$schema: https://yourorg.io/schemas/job.v1.json
apiVersion: v1
kind: Job
metadata:
  alias: csv-to-parquet
trigger:
  type: cron
  configuration:
    cron: "0 * * * *"
    timezone: "America/New_York"
callbacks:
  - type: notification
    configuration:
      webhook_url: "https://hooks.slack.com/services/T000/B000/XYZ"
      channel: "#data-pipelines"
      mention: "@oncall"
steps:
  - name: list
    engine: docker
    image: busybox:1.38.0
    command: ["sh", "-c", "echo listing s3://demo/csv/*.csv > /out/files.json"]
  - name: convert
    engine: docker
    image: busybox:1.38.0
    command: ["sh", "-c", "echo converting /in/files.json > /out/manifest.json"]
  - name: publish
    engine: docker
    image: busybox:1.38.0
    command: ["sh", "-c", "echo publishing /out/manifest.json to s3://demo/parquet/"]
```

## DAG Branching & Joins

```yaml
$schema: https://yourorg.io/schemas/job.v1.json
apiVersion: v1
kind: Job
metadata:
  alias: fanout-job
trigger:
  type: http
  configuration:
    path: "/hooks/run"
    secret: "redacted"
steps:
  - name: start
    engine: docker
    image: alpine:3.25
    command: ["sh", "-c", "echo run"]
    next:
      - branch-a
      - branch-b
  - name: branch-a
    engine: docker
    image: alpine:3.25
    command: ["sh", "-c", "echo task a"]
    dependsOn: start
    retries: 2
    retryDelay: 30s
    retryBackoff: true
  - name: branch-b
    engine: docker
    image: alpine:3.25
    command: ["sh", "-c", "echo task b"]
    dependsOn: start
  - name: join
    engine: docker
    image: alpine:3.25
    command: ["sh", "-c", "echo join"]
    triggerRule: one_success
    dependsOn:
      - branch-a
      - branch-b
```

## Approval gates

Use a gate to hold a step after its dependencies are ready and before cache
lookup or container creation. For example, a validated deployment can wait
up to four hours for a member of the data leads group.

```yaml
steps:
  - name: validate
    image: busybox:1.38.0
    command: ["echo", "validate"]
  - name: deploy
    dependsOn: [validate]
    image: busybox:1.38.0
    command: ["echo", "deploy"]
    gate:
      type: approval
      approvers: ["@data-leads"]
      timeout: 4h
      on_timeout: fail
```

One listed approver must approve. Each entry matches an exact identity,
either an IdP group prefixed with `@`, a verified email, `user:<UUID>` or
`key:<UUID>` for a standalone API key. User-bound keys use their owner's
identity. Use a user or group selector for a human-only gate. The approver
also needs operator or admin access to both the job and run namespaces.
Use an authenticated server. Without authentication no decision can be made.

A waiting step appears as `awaiting_approval` in run detail and in the
[approval feed](rest-api.md#task-approvals). A configured notification
callback receives an extra best-effort POST with that status, `gate_id`
and `approval_task_id` when the gate opens. The usual completion callback
still fires. A rejection fails the task. The required positive `timeout`
uses Go duration syntax. Expiry fails the task by default. Under the
`halt` policy, both rejection and failed expiry also stop unstarted
independent steps unless their trigger rules tolerate failure. Set
`on_timeout: skip` to skip it and evaluate downstream trigger rules normally.
A run deadline or cancellation can close the run sooner.

The run freezes its gate configuration at task registration. A worker takeover
preserves the deadline and decision. Automatic retries share the decision.
Retrying the failed run issues a fresh gate for each reset step. In distributed
mode the waiting task retains its worker slot and lease. The local scheduler
defers it without occupying a task slot. Gate an ordinary step, such as a
single review step after a fanned plan. The gated step itself cannot use
`fanOut` or be marked replay-safe, including via `metadata.replaySafe`.

## Dynamic Fan-Out

The DAG shapes above are fixed when the manifest is applied. `fanOut` instead lets a single catalog step materialize N parallel `TaskRun` **instances** at run time, driven by a predecessor's emitted partition list — the DAG shape itself never changes, only the run-scoped instance count is dynamic. It composes with the edges above: `next`/`dependsOn` still wire the one fanned step into the graph, not its instances.

```yaml
steps:
  - name: list-files
    image: alpine:3.25
    command: ["sh", "-c", "echo '##caesium::partitions [\"alpha\",\"bravo\",\"charlie\"]'"]
    next: [process-file]

  - name: process-file
    image: alpine:3.25
    dependsOn: [list-files]
    fanOut:
      from: list-files        # must already be a declared predecessor of this step
      env: CAESIUM_PARTITION  # optional; this is the default
      maxPartitions: 64
      maxParallel: 4
      onEmpty: skip
      failurePolicy: continue
    command: ["sh", "-c", "echo processing $CAESIUM_PARTITION"]
    next: [publish]

  - name: publish               # fan-in: runs once, after every instance is terminal
    image: alpine:3.25
    dependsOn: [process-file]
```

`fanOut` fields:

- `matchFrom` (optional) names one direct fan-out predecessor that expands from the same `from` step. For example, `dependsOn: [discover, plan]` with `fanOut: {from: discover, matchFrom: plan, maxPartitions: 8}` makes each apply instance read its own plan by partition key. The group barrier stays in place. Only the matching successful or cached instance supplies outputs and identity on that edge. A missing or unsuccessful match fails the consumer. Other edges still aggregate. See [Terraform fan-out](infrastructure-deployment.md#the-fan-out-form).
- `from` (required): the predecessor step whose `##caesium::partitions`/`##caesium::partition` markers drive expansion. It must already be a declared predecessor of this step (fan-out cannot reach across a branch or an unrelated step); `fanOut` is not allowed on `type: branch` steps; and a step that is itself another step's `fanOut.from` cannot also carry `fanOut` — chained fan-out is rejected.
- `env` (optional, default `CAESIUM_PARTITION`): the env var name each instance sees carrying its partition key. Must be a legal environment variable name, and may not be `CAESIUM_PARTITION_JSON` or fall in the reserved `CAESIUM_PARAM_*`/`CAESIUM_OUTPUT_*` namespaces.
- `maxPartitions` (required, `> 0`): cap on emitted partitions, itself bounded by the server hard cap `CAESIUM_FANOUT_MAX_PARTITIONS` (default 1024). A producer that emits more than the cap **fails loudly** — the list is never silently truncated.
- `maxParallel` (optional, `>= 0`, default: no group-specific cap): in-flight cap for this group only. `0` or omitted means no cap beyond the job-level `metadata.maxParallelTasks` pool, which always applies as well.
- `onEmpty` (optional, default `skip`): `skip` resolves the fanned step (and anything downstream gated on `all_success`) as skipped when the producer emits zero partitions; `fail` fails the run instead.
- `failurePolicy` (optional, default `fail_fast`): `fail_fast` cancels every sibling instance that has not yet started (pending, or claimed but with no container yet) the moment one instance exhausts its retries; a sibling whose container is already running finishes on its own. `continue` lets independent siblings keep running to completion — only the failed instance's in-group dependents (see `dependsOn` below) resolve `skipped` — but the group, and therefore the run, still ends `failed` once any instance fails; `continue` changes how much work finishes, not whether the run succeeds.

### Partition markers

The predecessor step (`fanOut.from`) emits the partition list on stdout as a single `##caesium::partitions` line carrying a JSON array — a bare string element is shorthand for `{key: <string>}`:

```sh
# String-list form
echo '##caesium::partitions ["alpha","bravo","charlie"]'

# Object form: key + optional fingerprint/dependsOn/free-form scalar attributes
echo '##caesium::partitions [{"key":"alpha","fingerprint":"sha256:<64-hex>"},{"key":"bravo","fingerprint":"sha256:<64-hex>","dependsOn":["alpha"]}]'

# Single-partition shorthand (string form only)
echo '##caesium::partition alpha'
```

- `key` (required): the partition identity. Trimmed, must be non-empty valid UTF-8, and capped at 256 bytes.
- `fingerprint` (optional): a content digest — `sha256:` followed by exactly 64 lowercase hex characters. It enters the instance's cache identity. Combined with `cache.chain: values` on the fanned step, an instance whose `key`, `fingerprint`, partition attributes, and consumed predecessor outputs are unchanged cache-hits across a producer re-run — only partitions whose fingerprint, attributes, or consumed outputs moved re-execute. Fingerprints stay authoritative: a changed fingerprint is always a miss. The default `chain: transitive` still re-runs every instance when the producer's own identity moves.
- `dependsOn` (optional): sibling `key`s from the same emitted list that must reach terminal success before this instance becomes ready. It is a **scheduling instruction only** — a container must not derive data behavior from it — and is excluded from the cache identity hash. A dangling reference (a key not in the emitted set), a self-reference, or a cycle across the group fails the producer.
- Any other object key is a free-form scalar attribute (string/number/bool), capped at 16 attributes per partition; attributes enter the cache identity like `key`.
- Duplicate `key`s are deduplicated when byte-identical; a duplicate `key` emitted with a **different** payload fails the producer.

Each instance receives its `key` on `$CAESIUM_PARTITION` (or `fanOut.env`) and the full normalized object on `$CAESIUM_PARTITION_JSON`. Overflowing `maxPartitions`, a malformed `fingerprint`, or a `dependsOn` cycle/dangling-key fails the producing task and materializes zero instance rows for the group.

### Retrying a fanned group

- `caesium run partitions <run-id> --job-id <job-id> --task <name> [--status failed] [--limit N] [--offset N] [--json]` lists a fanned task's materialized instances — value, index, status, attempt, cache-hit, and (when present) fingerprint/depends_on. By default it pages through the whole group (the REST endpoint returns `total`, `limit`, `offset` and `next_offset`); an explicit `--limit`/`--offset` fetches one page and prints a truncation note on stderr so `--json` stays parseable. `caesium run retry --partition <value>` resolves the instance with the keyed `?partition=<value>` lookup, so it works past the first page.
- `caesium run cancel --job-id <job-id> --run-id <run-id> [--json]` cancels one running run through `POST /v1/jobs/:id/runs/:run_id/cancel`. It needs operator in the job's current namespace and the run's persisted namespace. A run that is not running is a conflict. `--json` prints only the cancelled run on stdout.
- `caesium run retry --job-id <job-id> --run-id <run-id>` retries a failed run: succeeded and cache-hit instances are preserved; failed instances reset for re-execution; instances that were skipped because an in-group `dependsOn` predecessor failed are also reset so the retry can reach them once that predecessor succeeds. Passing `--server` explicitly routes this through `POST /v1/jobs/:id/runs/:run_id/retry` instead of the in-process store, matching `--partition`'s transport; omitting `--server` keeps the local-mode in-process path, which is refused when `CAESIUM_AUTH_POLICY_FILE` is set (namespace quotas are enforced by the server; see [identity-and-access.md](identity-and-access.md#run-quotas)).
- `caesium run retry --job-id <job-id> --run-id <run-id> --task <name> --partition <value>` resets a single **failed** instance by partition value and re-executes it (local and distributed). It does **not** cascade to dependents that already succeeded — retry the group, or the specific downstream instances, if that's what you need. Succeeded, cached, skipped, and cancelled instances are refused, as is a failed instance whose dependencies can no longer be satisfied in this run (an in-group `dependsOn` sibling or an upstream step that finished without succeeding under the step's `triggerRule`) — retry the run instead. A partition retry accepted into a run that also holds other, un-retried failures re-executes only the reset instance (plus whatever its success releases) and leaves the run failed.

### Explaining a skipped task

`caesium why <run-id> --job-id <job-id> --task <name>` answers for a task that never ran too. Its verdict is `SKIPPED` (beside `CACHE_HIT`, `CACHE_MISS`, `CACHE_DISABLED` and `UNKNOWN`), `skipReason` carries the reason recorded on the task row, and the summary leads with it: `SKIPPED — trigger rule "all_success" not satisfied`. A skipped task has no input diff, so `baseline.kind` is `none`. A fanned step is `SKIPPED` at group level when every instance was.

A run that the data circuit breaker refused (a consumed dataset is held) has a skipped task for every step, so any step name explains it. The summary reads

```text
SKIPPED — dataset /orders held since run 8f2c… (assertion rowCount.min: observed 12 vs bound 1000; hold 51d0…)
```

and `trigger.hold` carries the same facts as data: `disposition` (`skipped`), and per hold `holdId`, `datasetNamespace`, `dataset`, `openedAt`, `heldSinceRunId` (the run whose breach opened the hold), `violations[]` (`metric`, `assertion`, `observed`, `bound`) and `detail`. The table form prints one row per hold under `Dataset holds`. `datasetNamespace` is the dataset's own namespace (empty today), not a tenancy namespace; the line reads `dataset /orders` for that reason.

- **Fixed at skip time.** Admission records the holds on the run it skips. A repeat breach later replaces the hold's verdicts and a release closes it; neither changes the explanation of a run already skipped. A run skipped after the repeat breach carries the new verdicts.
- **Several held datasets.** The summary names the oldest hold in full (the one in the run's `skip_reason`) and the others by dataset and hold id (`; also held: /users (hold …)`); `trigger.hold.holds` lists them all.
- **Admitted past a hold.** A job with `metadata.onUpstreamHold: run` runs on held data. `why` on any of its tasks appends `admitted by metadata.onUpstreamHold: run on dataset … held since run … (…)` to the summary, and `trigger.hold.disposition` is `admitted`.
- **Runs skipped before this was recorded.** They read `SKIPPED — dataset /orders held (no assertion detail was recorded for this run; hold …)`, built from the skip reason and task row alone. A skip whose reason names no dataset falls back to the row's own text.
- **Who sees what.** The dataset name and hold id are shown to every reader of the run: its job declares the dataset under `datasets.consumes`, and its task rows carry both. The rest belongs to the tenant that produced the data, so a namespace-confined reader gets it only where it may read that tenant's runs, the same rule `GET /v1/datasets/holds` applies. The run that opened the hold appears (`held since run …`) only if that run's namespace is readable. The assertion, observed value and bound appear only if the namespace of the run whose breach the hold then carried is readable, and a `deltaFromBaseline` bound that came from a baseline not computed over that run's own namespace is withheld (`bound withheld`). A run whose namespace cannot be determined counts as unreadable. What is withheld is omitted from the JSON, `detail` becomes `withheld`, and the summary says so: `SKIPPED — dataset /orders held (assertion detail withheld; hold …)`. An unconfined reader, and a reader of the producing namespace, get the full line.

### Reading a run's assertion results

`data_violations` on a task lists only the checks that broke. With `CAESIUM_DATA_ASSERTIONS_ENABLED=true`, `GET /v1/jobs/:id/runs/:run_id/assertions` returns what the evaluator decided for **every** declared check of every task instance, the ones that held included. The run page and the task panel render it beside the violation rows.

```json
{"run_id": "…", "job_id": "…", "tasks": [{
  "task_id": "…", "fanned": false, "instance_count": 1,
  "verdict_counts": {"violated": 1},
  "instances": [{
    "task_run_id": "…", "status": "succeeded", "attempt": 1, "cache_hit": false, "verdict": "violated",
    "results": [
      {"dataset": "warehouse/orders", "metric": "rowCount", "assertion": "min", "outcome": "passed", "observed": 1500, "bound": 1000},
      {"dataset": "warehouse/orders", "metric": "dedup_ratio", "assertion": "max", "outcome": "violated", "disposition": "warn", "observed": 0.31, "bound": 0.05, "message": "…"}
    ]}]}]}
```

- **Outcome.** `passed`, `violated` (with `disposition`: `warn`, `hold`, `fail`, or `seeding` when the cold start kept it from being enforced), `unavailable` (the marker stream was lost, `reason` is `log_unreadable` or `marker_stream_truncated`), or `undecided` (a `deltaFromBaseline` check had nothing to compare against, `reason` is `no_baseline` or `zero_median`). A metric that never arrived is one `violated` result with `assertion: missing`, as in `data_violations`. A pass against a baseline shorter than `CAESIUM_BASELINE_MIN_SAMPLES` is `passed` with `seeding: true` and is shown as a cold-start pass, never as a clean one.
- **Fixed at evaluation time.** The results are written by the post-task evaluator, with the baseline and the contract of that moment, in the same single write that records violations. A later manifest edit or a baseline that has since moved changes none of them. A task with no assertions writes nothing.
- **Per instance, latest attempt.** Results belong to one task instance (`task_run_id`) and its current attempt; a retry clears them before the new attempt records its own. A fanned step has one verdict per partition, and the group is described by `verdict_counts` (`passed`, `seeding`, `undecided`, `violated`, `not_evaluated`, `not_recorded`), never by one partition's answer. `instances` is capped at 100 per step (`instances_truncated`), violated partitions first; the counts cover all of them.
- **Cache hits and old rows.** A task served from cache runs no assertion. When its step declares assertions, the cache hit records that on the task's own row at the time (in the same write that marks it cached), so its instance has `cache_hit: true`, `verdict: not_evaluated` and no `results`, and a later edit to the job's assertions does not change it. A cache hit on a step with no assertions, a quarantined replay, and a cached run recorded before this was written record nothing and show no assertions. A run recorded before results existed has none; its violations are still in `data_violations`, an instance with violations and no results reads `verdict: violated`, and nothing is reported as passed.
- **Who sees what.** The route is mounted only while the circuit breaker is on, and is gated like the run read. A namespace-confined reader gets a result's baseline evidence (`baseline_median`, `baseline_samples`, the `bound` derived from them, and the message) only when it was computed over the run's own namespace; otherwise it is dropped and `bound_withheld: true` says so. This is the rule `data_violations` and `GET /v1/datasets/holds` follow. Results are not carried in task events or the run payload.

### Explaining, diffing, and replaying a fanned group

Caesium's causal tooling (`why`, logs, receipts, `run diff`, quarantined `replay`) is fan-out aware: a fanned step has N instances with N distinct identity hashes, so each tool either answers about the *group* or requires you to name *which* instance.

- **`caesium why <run-id> --job-id <job-id> --task <name>`** on a fanned step returns the group summary rather than an arbitrary sibling's explanation: `partitionCount`, `statusCounts` (a status histogram), `cacheHits`, up to 50 `partitions` values (`partitionsTruncated` beyond that), and — when any instance failed — `firstFailure` (`partition`, `partitionIndex`, `taskRunId`, `status`, `attempt`, `error`, and `failureClass` when the incident classifier assigns one). `baseline.kind` is `per_partition`, signaling there is no single baseline to diff against. Add `--partition <value>` (REST: `GET /v1/jobs/:id/runs/:run_id/why?task=<t>&partition=<v>`) for the full single-instance explanation, which carries `partition` and `taskRunId`; an unknown value 404s with the available partitions listed.

  ```sh
  $ caesium why <run-id> --job-id <job-id> --task process-file
  Fan-out group (3 partitions):
  SUCCEEDED   2
  FAILED      1
  PARTITIONS  alpha, bravo, charlie

  First failure: partition "bravo" (index 1, attempt 3): exit code 1

  Select one instance for the field-level explanation: --partition <value>

  $ caesium why <run-id> --job-id <job-id> --task process-file --partition bravo
  ```

- **Logs** (`GET /v1/jobs/:id/runs/:run_id/logs?task_id=<uuid>`) on a fanned task without a selector return `400` with a JSON body — `{message, partition_count, instances: [{task_run_id, partition, partition_index, status}]}` — instead of guessing which container to stream. Select an instance with `&task_run_id=<uuid>` or `&partition=<value>`; a resolved response carries `X-Caesium-Task-Run-ID` and `X-Caesium-Partition` headers so the caller always knows which instance it got.

- **`caesium receipt get`** attests one entry per instance — there is intentionally no partition filter, since filtering would change what the content digest covers. Each fanned entry carries a `partition` key and labels as `process-file[bravo]`; a stderr note reports how many of the run's receipt entries are fan-out instances.

- **`caesium run diff <left-run> <right-run> --job-id <job-id>`** aligns fanned instances by partition **value**, never index, so a producer that reorders its list doesn't spuriously report every partition as both added and removed. The table gains a `PARTITION` column whenever any compared row has one, `Partitions added:`/`Partitions removed:` lines summarize the headline change, and each instance's field-change block is headed `process-file[bravo] changes`. `--json` carries `partition` on each task row plus top-level `partitionsAdded`/`partitionsRemoved`.

- **`caesium run replay`** re-executes changed steps from the immutable baseline execution descriptor in both local Docker or Podman mode and distributed mode. Quarantine suppresses cache publication, callbacks, lineage, and production metrics on either executor. It replays a fanned baseline by **re-expanding the group from the partition list recorded on its producer's execution descriptor** — never by re-running the producer to rediscover it, which would reproduce a different run than the one under investigation. The replayed group comes back at the recorded width with the recorded keys, fingerprints, attributes and `dependsOn` ordering, so each instance keeps its own per-partition identity and can resolve from its own cache entry. A param override re-executes an instance when that instance's hashed fields reference the overridden parameter, or when a predecessor it depends on re-executes. An instance that references none of the overridden parameters, and whose predecessors are unchanged, stays a cache hit. The producer re-runs when it references the override; its freshly emitted list is ignored either way. Replay still refuses (`409`) the cases it genuinely cannot reconstruct: a baseline recorded before descriptors captured partition lists, a recorded list that disagrees with the instances the baseline materialized, or a reused producer cache entry whose own recorded list disagrees with the baseline's. The CLI's error names the offending step and points at `caesium run partitions <run-id> --task <name>` to inspect the group.

See `docs/examples/dynamic-fanout.job.yaml` for a runnable three-step example — a producer, a fanned step whose partitions carry fingerprints and one `dependsOn` edge, and a fan-in publish step — and the [generated schema reference](job-schema-reference.md#fan-out) for the authoritative field table.

## Authoring Guidelines

- `apiVersion`/`kind` are fixed (`v1`, `Job`).
- `metadata.alias` must be unique per Caesium installation.
- `metadata.namespace` owns the job and defaults to `default`. Use a DNS label (1-63 lowercase letters, digits or hyphens, with a letter or digit at each end). Offline lint validates syntax. Applying a new namespace preserves the job ID and historical run, backfill and incident ownership; future runs use the new namespace and cached outputs from the previous owner are invalidated. `caesium job export` round-trips the namespace.

  When upgrading an existing installation to namespace-aware persistence, stop every node first and restart only upgraded nodes. Mixed-version rolling upgrades are unsupported in this pre-alpha release. Migration assigns `default` to existing NULL/empty ownership before tightening constraints. If incident active keys collide, migration stops without changing either history and identifies both rows for reconciliation.
- `engine` defaults to `docker` if omitted.
- `trigger.defaultParams` seeds run parameters for cron-triggered executions and is persisted onto the resulting run. Caesium also injects a scheduler-owned `logical_date` parameter for cron fires so each scheduled slot has a stable identity.
- Manual runs reject scheduler-owned parameter keys (`_`-prefixed keys and `logical_date`) with HTTP 400. Console Re-run preserves business inputs and removes these keys so trigger depth, freshness provenance, and scheduled-slot identity belong to the new execution. Use backfill to execute a scheduled logical slot.
- HTTP triggers require `configuration.path`. Caesium serves the webhook at `POST /v1/hooks/<path>`. Existing manifests may spell the path as `/hooks/<path>` or `/v1/hooks/<path>`; Caesium normalizes those forms to the same route.
- HTTP triggers may optionally define `secret`, `signatureScheme`, `signatureHeader`, and `paramMapping` to validate incoming webhook requests and extract JSON payload fields into run parameters.
- For signed Bitbucket pushes, see [Bitbucket Cloud and Data Center](infrastructure-deployment.md#bitbucket-cloud-and-data-center). The optional `configuration.bitbucketPush` object selects one repository and branch and supplies the exact commit as `SHA`.
- Event triggers require `configuration.events`, a non-empty list of patterns with `type`, optional `source`, and optional string `filter` map. Event `type` accepts exact names or globs such as `webhook.*`; `filter` keys are dot paths into the event `data` payload.
- Event triggers may define `configuration.paramMapping` to extract JSON event-data fields into run params and `configuration.defaultParams` to seed string params before extracted event params are merged.
- Trigger chaining uses event triggers over lifecycle events with `source: caesium`, such as `run_completed` filtered by `job_alias`. Caesium owns the `_trigger_depth` run param for runtime cycle protection; do not set it manually.
- `next` accepts either a single string or a list, enabling fan-out to multiple successors. Use `dependsOn` to express joins/fan-in; both fields accept the step name(s) they reference.
- When no step declares `next` or `dependsOn`, the importer preserves the historical behaviour of linking each step to the following entry automatically. Once you opt into DAG fields, you are responsible for specifying the required edges explicitly.
- Steps support retry controls via `retries`, `retryDelay`, and `retryBackoff`.
- Steps support Airflow-style trigger rules via `triggerRule`. Supported values are `all_success` (the default: every predecessor succeeded), `all_done` (every predecessor reached a terminal status, including `failed` and `skipped`), `all_failed`, `one_success`, and `always` (an alias of `all_done`). A step whose rule is not satisfied once its predecessors resolve is skipped with the reason `trigger rule "<rule>" not satisfied`.
- Trigger rules and the server's failure policy (`CAESIUM_TASK_FAILURE_POLICY`, default `halt`) compose as follows. Under both policies a failed step resolves its own successors by their rules: an `all_success` successor is skipped, an `all_done`/`always`/`one_success`/`all_failed` one is evaluated and runs if satisfied. The policies differ only in what happens to the **rest** of the DAG:
  - `halt` stops the run from admitting new work. Every step that has not started and whose rule is `all_success` is skipped with the reason `run halted after task "<name>" failed`, on the local and the distributed executor alike. Steps that have already started (including a fan-out group with at least one started instance) finish on their own. Steps with a failure-tolerant rule (`all_done`, `always`, `one_success`, `all_failed`) are never halted: they are evaluated as their predecessors resolve — the failure itself, the halt-skips, and later completions — so a cleanup or notification step runs "no matter what" even in an otherwise-halted run, and an `all_done` step downstream of a halted branch still runs because a skipped predecessor satisfies `all_done`. An `all_success` step downstream of a tolerant step is still new work and is halted.
  - `continue` admits everything: independent branches run to completion and only the failed step's `all_success` descendants are skipped.
  - Under either policy the run ends `failed` once any step has failed, whatever the cleanup steps then do; `continue` (and a tolerant rule) changes how much work runs, not whether the run succeeds. No task row is left `pending` on a terminal run.
- Cancelling a running run is not a task failure, so it does not apply the failure policy or a tolerant trigger rule. `caesium run cancel` (and `POST /v1/jobs/:id/runs/:run_id/cancel`) marks the run and every task that has not already finished `cancelled`. A cleanup step that would run under `all_done`, `always`, `one_success`, or `all_failed` after a failure is not started. Logs and outcomes already recorded on finished tasks are kept.
- `callbacks.configuration` is stored as JSON. The built-in `notification` callback accepts `url`/`webhook_url` plus optional `headers` and `user_agent` keys.
- Callback payloads POST a JSON body containing job/run metadata (`job_id`, `job_alias`, `run_id`, `status`, `error`, `started_at`, `completed_at`) and task entries (`task_id`, `engine`, `image`, `command`, `status`, `runtime_id`, `error`).
- Callback attempts are recorded with status/error/timestamps so failed hooks can be inspected and retried (via `caesium run retry-callbacks --job-id <job> --run-id <run>` or the REST endpoint `POST /v1/jobs/:id/runs/:run_id/callbacks/retry`).
- Each callback is attempted once per run completion, even when more than one server finishes the same run. A retried run is a new completion and delivers again, and `retry-callbacks` always re-sends. A server that dies mid-delivery leaves that attempt `running`, and `retry-callbacks` does not pick it up, because the target may already have received it.
- Each attempt also records the transport detail needed to triage a failed hook, exposed on `callbacks[]` in `GET /v1/jobs/:id/runs/:run_id` and rendered in the Console's run detail Callbacks section:
  - `http_status` — the status code the target answered with. Omitted when the attempt never got a response at all (DNS/connect/TLS failure, timeout), which is how a transient network failure is distinguished from a permanent `4xx`.
  - `response_body` — the target's response body, truncated to 4 KiB and passed through the secret scrubber before it is stored.
  - `retry_count` — the delivery attempts that preceded this one for the same callback on the same run: `0` for the dispatch at run completion, `1` for the first `retry-callbacks` retry, and so on. Each retry writes its own attempt row.
- `metadata.labels`/`metadata.annotations` are persisted and exposed through the REST API and CLI tooling.
- `metadata.priority` accepts `high`, `normal`, or `low` and orders future run/task scheduling without preempting work already running.
- `metadata.concurrency` controls run-level admission for the same job with `maxRuns` and `strategy` (`queue`, `replace`, `skip`, or `fail`).
- `metadata.rateLimits` declares shared resource budgets as `{resource, limit, window}`. `window` must be a duration string such as `30s` or `1m`.
- `steps[].rateLimit` consumes units from a named job-level `metadata.rateLimits` resource via `{resource, units}`.
- Priority, concurrency, and rate-limit fields are scheduling metadata; changing only these fields does not change the task cache identity.
- Steps can set container options directly on the manifest via `env`, `workdir`, and `mounts`. Environment values are passed to every runtime, while bind mounts map host paths (`source`) into the container at `target` (set `readOnly: true` when needed). These fields are optional and default to the runtime image configuration.
- Step `env` values may contain `${CAESIUM_PARAM_<NAME>}` references. The scheduler substitutes them from the run's parameters **before** computing the task cache hash and **before** starting the container, so a trigger-supplied param can reach a reagent that does not go through a shell (for example `GIT_REF: "${CAESIUM_PARAM_SHA}"` on `git-source`). `NAME` is matched case-insensitively against the run param key (`SHA` and `sha` both satisfy `${CAESIUM_PARAM_SHA}`), and keys that differ only by case are rejected as collisions. A referenced param that is not set fails the task; the token is never left in place and never replaced with an empty string unless the param is present and empty. Only the braced `${CAESIUM_PARAM_*}` form is expanded — this is not a general shell expander (`$CAESIUM_PARAM_SHA`, `${CAESIUM_OUTPUT_*}`, `${FOO}`, and `${CAESIUM_PARAM_SHA:-default}` are passed through unchanged). Command/args are not interpolated by the scheduler; a `sh -c` command can still expand `$CAESIUM_PARAM_*` itself because those variables are injected into every container. `secret://` env values are not interpolatable: a substitution that produces or changes a `secret://` URI fails the task so secret identifiers stay fixed in the job definition.
- Job-level `volumes` declare user-provided storage, and `steps[].volumeMounts` mount those volumes by name. Caesium mounts the storage; it does not provision or copy the bytes.
- Kubernetes steps may set `serviceAccountName`, `podAnnotations`, and `automountServiceAccountToken`; metadata-level values act as defaults for Kubernetes steps. Docker/Podman identity is attached through normal `env` and `mounts` once those fields are applied at runtime.

## Scheduling Controls

`metadata.maxParallelTasks` limits how many steps can run concurrently within one run. The scheduling fields below control admission and ordering across runs and shared resources.

```yaml
metadata:
  alias: warehouse-import
  priority: high
  concurrency:
    maxRuns: 1
    strategy: skip
  rateLimits:
    - resource: warehouse-api
      limit: 120
      window: 1m
steps:
  - name: extract
    image: alpine:3.25
    rateLimit:
      resource: warehouse-api
      units: 2
```

Valid priorities are `high`, `normal`, and `low`. Valid concurrency strategies are `queue`, `replace`, `skip`, and `fail`. A step-level `rateLimit.resource` must match one of the job-level `metadata.rateLimits[].resource` entries.

### Inspecting the run queue

`strategy: queue` parks overflow runs in a durable run queue that a leader-gated
dequeuer drains priority-first, when `CAESIUM_RUN_QUEUE_ENABLED` or
`CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED` is true. Both default to false. A start
that still fits in `maxRuns` runs either way. With both flags false, an overflow
start is refused with `409` and nothing is written; the message names those
flags and the disabled queue consumer. A dequeuer that is running only to drain
namespace-quota rows does not drain a job's own queue, so that refusal still
applies. Rows already parked stay listed. While both flags are false, `caesium
job queue` and the job-detail panel say the queue consumer is disabled instead
of "Waiting for a run slot". Inspect a queue that is actually draining with
`caesium job queue <alias>` (add `--json` for machine-readable output) or
`GET /v1/jobs/:id/queue`; the job-detail page shows the same rows.

Every row carries a `claim_state`, because a queued run is claimed by exactly
one dequeuer at a time and that claim is a **lease**:

| `claim_state` | `stale` | Meaning |
|---------------|---------|---------|
| `pending`     | `false` | Unclaimed. With a full dequeuer running, it is waiting for a run slot. With both queue flags false, `pending_reason` names the disabled consumer. |
| `claimed`     | `false` | A dequeuer holds a live claim and is starting the run. Normally a sub-second state. |
| `stale`       | `true`  | The claim outlived its lease: the dequeuer that took the row died mid-drain. The row waits on the leader's reaper, not on capacity. |

A stale row is still listed (with `claimed_by` naming the node that took it) so
queue depth stays honest and the one row an operator most needs to see is not
the only invisible one. The leader releases it automatically on its next drain,
after which it reads `pending` again. Cancelling a claimed or stale row returns
`409` until the reaper releases it.

The lease is `CAESIUM_RUN_QUEUE_CLAIM_STALE_AFTER` (default `2m`); the reaper
and the queue view share it, so a row shown as `stale` is exactly a row the
reaper is about to release.

A row can also wait on its namespace rather than its job: with an access policy
file, a namespace's `quotas.maxConcurrentRuns` parks trigger and manual starts
in this queue whatever the job's strategy, and such rows carry
`held_reason: namespace_quota` (the `REASON` column of `caesium job queue`).
They drain as runs in the namespace finish; see
[identity-and-access.md](identity-and-access.md#run-quotas).

### Starting runs from other systems: outcomes and idempotency

`POST /v1/jobs/:id/run` answers every accepted start with `202` and a JSON body
whose `outcome` field says what the concurrency policy and data circuit breaker
decided:

| `outcome` | Body | Meaning |
|-----------|------|---------|
| `created` | The run itself (`id`, `status`, `tasks`, …) plus `outcome` | A run was created and is executing. |
| `queued` | `{outcome, job_id, queue_id}` | `strategy: queue` parked the start; the dequeuer creates the run when a slot frees. |
| `skipped` | `{outcome, job_id, reason, run_id?}` | Nothing will execute. `reason` is `max_concurrency` (`strategy: skip`) or `dataset_hold` (a consumed dataset is held; `run_id` names the terminal `skipped` run the hold recorded). |
| `dropped` | `{outcome, job_id, queue_id}` | Only on an idempotent retry: the start was queued, but its queue entry was cancelled or evicted before it ran. |

`strategy: fail` still refuses with `409`, and a paused job with `409`. Overflow
under `strategy: queue` also refuses with `409` when both queue flags are false;
the message names `CAESIUM_RUN_QUEUE_ENABLED` and
`CAESIUM_RUN_QUEUE_DEQUEUER_ENABLED`. A `409` records nothing.

A caller that retries (an orchestrator activity, a CI job, anything
at-least-once) should send an `Idempotency-Key` header, up to 255 bytes, scoped
to the job. The first request with a key is admitted normally and its outcome
recorded in the same transaction as the run. A later request with the same key
and the same `params`/`priority` returns that outcome instead of starting
another run, with the header `Idempotent-Replayed: true`:

- a `created` start returns the run as it is now, so a retry after it finished
  sees its terminal status;
- a `queued` start returns `queued` until the dequeuer promotes it, and then the
  promoted run (`created`), so re-posting the same key is how a caller resolves a
  queued start to its run ID;
- a `skipped` start stays `skipped`: one key is one admission decision, and
  freeing the slot later does not turn a retry into a run.

Concurrent requests with the same key resolve to one admission. The same key
with different `params` or `priority` is refused with `422`. A refusal (`409`)
records nothing, so retrying it with the same key re-attempts admission. A paused
job still answers a retry of a start admitted before the pause.

The CLI exposes the same contract. `caesium run start --idempotency-key <key>`
prints the run ID on stdout, including when the key matched an earlier start.
A queued start prints nothing on stdout and exits `0`; a skipped or dropped start
exits non-zero. See [temporal.md](temporal.md) for driving runs from a Temporal
workflow.

## Freshness-Driven Scheduling

A cron expression is a guess about when data will have arrived. Freshness-driven scheduling inverts that: steps declare the datasets they produce and consume plus a freshness SLO on each output, and Caesium derives execution from data arrival and staleness — run when upstream data has arrived and my output is stale against its SLO, skip when nothing changed, and surface `stale-upstream` (an observable state with a reason) instead of a failed run when upstream is late. The whole surface is scheduling metadata and never enters the cache identity hash. Enable it with `CAESIUM_FRESHNESS_ENABLED=true`; dataset state is exposed via the `GET /v1/datasets*` REST surface and the Console freshness view.

```yaml
metadata:
  alias: freshness-vendor-orders
  datasets:
    sources:                       # external upstreams nobody in Caesium produces
      - name: raw.vendor_orders
        expectedEvery: 24h         # cadence expectation; a late drop is stale-upstream, not an error
        external: true
        arrival:                   # advance the source watermark on a matching event
          event:
            type: "webhook.s3"
            filter: {bucket: vendor-drops}
          watermark: "$.object.last_modified"   # JSONPath into the event payload
    skipWhenFresh: true            # cron becomes a heartbeat; skip when already fresh (default when datasets are declared)
trigger:
  type: cron
  configuration: {cron: "*/30 * * * *"}
steps:
  - name: extract-orders
    image: alpine:3.25
    command: ["sh", "-c", "... && echo '##caesium::output {\"processed_through\": \"2026-07-04T00:00:00Z\"}'"]
    datasets:
      consumes: [raw.vendor_orders]
      produces:
        - name: analytics.orders_daily
          freshness: 6h            # target staleness SLO consumers tolerate
          maxStaleness: 12h        # hard bound; a breach emits freshness_violated
          watermark: {key: processed_through}   # names the ##caesium::output key that advances the dataset
```

- `steps[].datasets.consumes` names datasets a step reads; a consumed name may resolve to a dataset produced by another job (cross-job resolution is a registry/lint concern, not a single-definition error).
- `steps[].datasets.produces[]` declares produced datasets. `name` is required; `freshness` and `maxStaleness` are Go durations; `watermark.key` names the `##caesium::output` key the step emits to advance the dataset (an output key, not a JSONPath).
- `metadata.datasets.sources[]` declares external upstreams with an optional `expectedEvery` cadence, an `external` flag (so cross-job lint does not demand a producing job), and an `arrival` binding whose `watermark` is a JSONPath into the ingested event payload. Optional `arrival.partition` is a second JSONPath naming the dynamic-fanout partition that event advances. Omit it and the event advances the whole-dataset watermark, exactly as before. A resolved partition is a separate watermark of the same dataset: it does not advance or verify the dataset-level row, and an empty partition does not collide with a named one. An unresolved partition path records nothing. A fanned producing task does the same with its partition value — each partition has its own watermark, and a task with no partition still advances the dataset. Freshness scheduling and skip-when-fresh keep reading the dataset-level watermark (the empty partition); they do not roll partitions up or fire once per partition.
- A purely data-derived job can drop cron entirely with `trigger: {type: freshness}` — the evaluator owns the cadence. Such a job must declare at least one consumed dataset and one produced dataset with a `freshness` SLO, and cannot be created through the trigger API (declare it on the job definition). The `freshness` trigger type is feature-gated behind `CAESIUM_FRESHNESS_ENABLED`.

## Cross-Job Contract Enforcement

Contract enforcement uses the same `steps[].datasets` block to compare producer dataset schemas against what downstream consumers require before a manifest is applied. It is separate from runtime `metadata.schemaValidation`: runtime validation checks one run's actual step outputs, while contract enforcement checks the proposed job definitions against the persisted cross-job graph.

Declare the producer side with either an inline JSON Schema or by reusing the step output contract:

```yaml
steps:
  - name: export-customers
    image: alpine:3.25
    outputSchema:
      type: object
      required: [customer_id, row_count]
      properties:
        customer_id: {type: string}
        row_count: {type: integer}
    datasets:
      produces:
        - name: lake.vendor_customers
          schemaFrom: output
          version: 1
```

Declare the consumer side with the object form of `consumes` when the consumer has a required schema subset. Scalar consumes such as `consumes: [lake.vendor_customers]` remain valid and create name-level edges only.

```yaml
steps:
  - name: load-customers
    image: alpine:3.25
    datasets:
      consumes:
        - name: lake.vendor_customers
          schema:
            type: object
            required: [customer_id]
            properties:
              customer_id: {type: string}
```

Enable server-side checks with `CAESIUM_CONTRACT_ENFORCEMENT=warn` or `CAESIUM_CONTRACT_ENFORCEMENT=fail`; the empty default disables graph derivation and does not register `GET /v1/contracts/graph`. `CAESIUM_CONTRACT_DEPRECATION_WINDOW` defaults to `336h` and controls how long an acknowledged breaking edge-set digest stays in warning mode. The window is evaluated at check time: during the window producer and consumer applies warn, and after expiry the same unresolved break blocks again.

Operator surfaces:

- `caesium job lint --server` posts local definitions to `POST /v1/jobdefs/lint` and reports contract findings against persisted jobs. Use `--server https://caesium.example` or `--server=https://caesium.example` to select a target; bare `--server` uses `http://localhost:8080`. Findings are scoped to the linted job set — the linted jobs plus their direct producers and consumers on the server — so an unrelated breaking pair elsewhere on a shared server does not fail the lint, while a break the linted jobs participate in does.
- `caesium contract check --path jobs/ [--json]` runs the contract-only server check.
- `caesium contract graph [--dataset ns/name] [--json]` and `GET /v1/contracts/graph` expose the derived graph; the Console `/contracts` view renders the same graph.
- `POST /v1/jobdefs/diff` includes per-job `contractFindings`; the Console JobDefs diff tab renders compatible/unknown/breaking badges with named consumers and teams.
- In fail mode, `POST /v1/jobdefs/apply` returns HTTP 409 for breaking findings. The CLI escape hatch is explicit: `caesium job apply --allow-breaking dataset=<name> --reason ...`. The Console apply flow requires the ack reason before sending that intentional-break request.

Enforcement is scoped to the incoming apply. A pre-existing broken contract between other jobs does not block an unrelated manifest apply, and a coordinated producer plus consumer migration applied in the same batch passes without an acknowledgement because the new consumer schema is the comparison target. The read surfaces (`caesium job lint --server`, `caesium contract check`, `POST /v1/jobdefs/lint`) apply the same scope: graph derivation still unions the posted definitions with every persisted job, but the reported `contracts` section only covers edges touching one of the posted aliases.

## Data Assertions & the Circuit Breaker

Schema validation catches the wrong *shape*. It does not catch a truncated feed, a join key that went 40% null, or a watermark stuck on yesterday, and a successful task that emits those feeds poison to every job downstream. The circuit breaker works on the **dataset**, not the run: a step reports what it observed, declared assertions judge it against absolute bounds and a rolling baseline, and a violating dataset is *held*. Jobs that consume a held dataset are skipped with a reason instead of running on it, one alert fires at the source, and the hold ends on a human decision or the next clean run. [`tour-data-loop.md`](tour-data-loop.md) runs the whole loop in ten minutes; [`examples/data-circuit-breaker.job.yaml`](examples/data-circuit-breaker.job.yaml) is the manifest it uses.

The whole surface is off by default. Set `CAESIUM_DATA_ASSERTIONS_ENABLED=true` on the server **and** in the shell of `caesium job lint` and `caesium job apply`: with it unset, a manifest that declares `assertions`, `onViolation`, `release`, or `metadata.onUpstreamHold` is refused with a message naming the variable, and the REST routes below return 404. Everything here is post-task or admission metadata and never enters the cache identity hash.

```yaml
metadata:
  alias: orders-load
  cache: false                       # a cache hit runs no assertion and records no sample
steps:
  - name: load-orders
    image: alpine:3.25
    command: ["sh", "-c", "... && echo '##caesium::metrics {\"dataset\":\"warehouse/orders\",\"rowCount\":10400,\"max_event_time\":\"2026-07-03T01:12:00Z\"}'"]
    datasets:
      produces:
        - name: warehouse/orders
          assertions:
            rowCount: {min: 1000, deltaFromBaseline: "50%"}
            freshness: {watermark: max_event_time, maxLag: 26h}
          onViolation: hold          # warn (default) | fail | hold
          release: manual            # auto (default) | manual
---
metadata:
  alias: orders-report
  onUpstreamHold: skip               # skip (default) | run | park
steps:
  - name: build-report
    image: alpine:3.25
    datasets:
      consumes: [warehouse/orders]
```

### The `##caesium::metrics` marker

A step self-reports with one stdout line, the same zero-SDK contract as `##caesium::output`:

```sh
echo '##caesium::metrics {"dataset":"warehouse/orders","rowCount":10400,"null_rate_customer_id":0.001,"max_event_time":"2026-07-03T01:12:00Z"}'
```

- `dataset` selects the declared dataset the line describes. Omit it when the step declares exactly one produced dataset; on a step that declares none or several, a line without it is dropped and logged.
- Every other key is a metric. A value is a JSON number, or an RFC3339 timestamp stored as epoch seconds so a watermark compares with a lag bound. Booleans, nulls, objects and other strings are dropped.
- Several lines merge, the last write winning per dataset and metric. A malformed line is skipped without failing the task. Samples are capped at 16 KiB per task, separately from the 64 KiB `##caesium::output` budget, so a chatty emitter cannot evict real outputs; an overflow drops the samples that do not fit.
- Samples are recorded for undeclared metrics too, which gives an assertion added later a baseline to start from. Caesium never reads the data, so the breaker catches accidents, not an image that prints flattering numbers.

### Assertions

`steps[].datasets.produces[].assertions` takes any of these. Each `rowCount`, `nullRate`, and `custom[]` entry must declare at least one of `min`, `max`, `deltaFromBaseline`, and `min` may not exceed `max`.

| Assertion | Reads | Fields |
| --- | --- | --- |
| `rowCount` | metric `rowCount`, or `metric` | `metric`, `min`, `max`, `deltaFromBaseline` |
| `nullRate` | metric `nullRate`, or `metric` | `metric`, `min`, `max`, `deltaFromBaseline` |
| `freshness` | the RFC3339 metric named by `watermark` | `watermark`, `maxLag` (both required; `maxLag` a positive Go duration) |
| `custom[]` | any scalar metric | `metric` (required), `min`, `max`, `deltaFromBaseline` |

- **Bounds.** `min` and `max` are absolute and enforce from the first run. `deltaFromBaseline: "50%"` allows the value to differ from the median of the last `CAESIUM_BASELINE_WINDOW` (default 20) clean samples by at most half the median. Clean means succeeded, not held, not quarantined. Below `CAESIUM_BASELINE_MIN_SAMPLES` (default 5) clean samples it is recorded as `seeding` and never fails a task or opens a hold, so turning assertions on is safe.
- **A missing metric is a violation.** A declared metric the step never emitted is recorded as `assertion: missing`, so an assertion cannot be disabled by not reporting. When the evidence itself was lost (an unreadable log, or the 16 KiB cap) the result is the warn-only `unavailable` with a `reason`, never a hold.
- **One metric, one assertion.** Two assertions on the same dataset that read the same metric are rejected. Give one an explicit `metric`.
- **Fan-out.** A fanned producer records and evaluates one sample per partition; the verdicts collapse into the dataset's single hold. An assertion over a group total is not expressible; emit the aggregate from a fan-in step.
- **Replay.** A quarantined replay records nothing, opens no hold, and releases none.
- **Results.** `data_violations` on a task lists what broke; [Reading a run's assertion results](#reading-a-runs-assertion-results) lists every check, passes included.

### `onViolation` and `release`

`onViolation` is `warn` (the default), `fail`, or `hold`, and requires `assertions`. `warn` persists the violation and emits `data_violation_recorded`, like `metadata.schemaValidation: warn`. `fail` fails the task like `schemaValidation: fail`. `hold` lets the task **succeed**, because the work is done and a retry would reproduce the same data, and holds the dataset.

A dataset has at most one active hold. A repeat violation adds to its occurrence count and does not alert again; `dataset_held` fires once per hold. A hold ends three ways:

- **A clean run.** With `release: auto` (the default) the next run of the *holding job* whose assertions all pass releases it. Another producer's clean run does not. `release: manual` turns this off.
- **A human.** `caesium dataset release <name> --reason "..."` or `POST /v1/datasets/holds/:id/release`, recorded with the principal and an audit row. It is disabled under `CAESIUM_AUTH_MODE=none` because an unauthenticated release would let anyone clear the gate. `--tolerate <assertion>=<duration>` records an advisory window; Caesium does not enforce it, and a new breach inside it holds again.
- **An approved agent action.** With `CAESIUM_AGENT_REMEDIATION_ENABLED=true`, each hold opens a `data_quality_hold` incident in the producing job's namespace carrying the violation, its baseline, and the impact cone. An agent can propose `release_hold`; it is tier 2, and tier 3 (a human approves) when it carries tolerance windows or the job's policy requires approval. An approved release is the same operator release: same service, same audit row. The incident closes on the release, not on a green run.

Release is level-triggered. Runs that were skipped stay skipped; retry them if you want them. See [Agent-in-the-Loop Remediation](#agent-in-the-loop-remediation) for the policy block and [Pull requests for agent patches](#pull-requests-for-agent-patches) for the producer-fix route.

### Consumers

A job is gated on the datasets named in `steps[].datasets.consumes`. A run admitted while one is held is created in terminal `skipped` with reason `dataset_hold:<namespace>/<name>`, one skipped task per step, and a non-paging `run_held_upstream` event. This happens at admission, in the transaction that creates the run, for cron, event, HTTP, manual, and queued starts and for backfill dates. `caesium run start` exits non-zero on such a start and names the skipped run. `metadata.onUpstreamHold: run` opts a job out; `why` then says it was admitted past the hold. `metadata.onUpstreamHold: park` parks a durable `run_queue` row (`held_reason=dataset_hold`) with the job's resolved `metadata.sla.completedBy` deadline and latest safe start (`deadline - p95 - buffer`); a dedicated leader-gated release drainer promotes it as soon as all blocking holds clear, or force-starts it once `now >= deadline - p95 - buffer` (recording `disposition: forced` for `why`). A run already running when a hold lands is not interrupted.

A held dataset also reads `held` (not fresh) to [freshness scheduling](#freshness-driven-scheduling), so it never satisfies a `freshness` trigger, and it derives no consumer run unless that consumer sets `onUpstreamHold: run`.

### Operating it

| Command | What it does |
| --- | --- |
| `caesium dataset holds [--status active\|released\|all] [--all-namespaces] [--json]` | List holds, newest first, with the reason, occurrence count, and hold id. |
| `caesium dataset metrics <name> --metric <metric> [--json]` | Recent samples of one metric beside the clean rolling baseline; each point says whether it was in the baseline. |
| `caesium dataset release <name> --reason "..." [--tolerate <assertion>=<duration>]` | Release the active hold on a dataset. |
| `caesium why <run-id> --job-id <id> --task <name>` | For a skipped run: the held dataset, the violated assertion, the observed value against its bound, and the hold id. See [Explaining a skipped task](#explaining-a-skipped-task). |
| `caesium incident list`, `caesium incident get <id>` | The `data_quality_hold` incident a hold opened, with its evidence and timeline. |
| `caesium incident approve <id> --approval <approval-id>` | Approve a proposed `release_hold`. |

The server exposes `GET /v1/datasets/holds`, `GET /v1/datasets/:ns/:name/metrics`, `POST /v1/datasets/holds/:id/release`, and `GET /v1/jobs/:id/runs/:run_id/assertions` ([REST reference](rest-api.md#datasets-incidents-and-the-agent-runtime)); the Console shows holds, a badge on held datasets in the lineage graph with the downstream cone shaded, and per-assertion results with a baseline sparkline. `GET /v1/system/features` reports `data_assertions_enabled`. Prometheus: `caesium_dataset_holds_total{reason}`, `caesium_dataset_holds_active`, `caesium_data_assertions_total{result}`, `caesium_runs_held_upstream_total`. Tuning: `CAESIUM_BASELINE_WINDOW`, `CAESIUM_BASELINE_MIN_SAMPLES`, and `CAESIUM_DATASET_METRIC_RETENTION` (default `2160h`); the design is [`design/data-circuit-breaker.md`](design/data-circuit-breaker.md).

## Agent-in-the-Loop Remediation

`metadata.remediation` opts a job into autonomous incident remediation: when a run fails, Caesium opens an incident, classifies the failure, and lets a bounded, server-enforced policy retry, snooze, patch, or escalate — with tier-3 actions always gated behind a human approval, and a container-native agent driving the diagnosis over Caesium's causal primitives (`why`, run diff, receipts, lineage impact, quarantined replay). The block is policy metadata enforced server-side; it never enters the cache identity hash. Enable it with `CAESIUM_AGENT_REMEDIATION_ENABLED=true` and an active auth mode.

```yaml
metadata:
  alias: remediation-vendor-extract
  remediation:
    profile: vendor-extract-agent          # references a server-side AgentProfile (/v1/agentprofiles)
    classes: [transient_infra, data_unavailable, schema_violation, auth_failure]
    maxAttempts: 3                          # bound attempts before force-escalation
    autonomy:
      allow: [auto_retry_backoff, snooze_until_cron, notify, suppress_downstream_alerts]
      paramOverrides:                       # whitelist rerun_with_params values per trigger.defaultParams key
        mode: [full, incremental]
      perClass:                             # narrow the policy for a specific failure class
        auth_failure:
          allow: [notify, escalate]         # intersects with autonomy.allow above
          requireApproval: [notify]         # unions with autonomy.requireApproval
      requireApproval: [apply_jobdef_patch, override_schema_gate]
    escalation: {channel: data-oncall, after: 2h}
trigger:
  type: cron
  configuration: {cron: "15 3 * * *"}
  defaultParams: {mode: incremental}        # top-level; paramOverrides keys are validated against these
```

- `profile` (required) names a server-side `AgentProfile`. Offline `caesium job lint` cannot verify it and emits a scope note; server-side lint (`POST /v1/jobdefs/lint`) and apply verify that it exists and that it lives in the job's `metadata.namespace` or the cluster-shared namespace `*`, and reject anything else with an error naming the profile and its namespace. The built-in `triage-only` profile is cluster-shared (`*`), so every namespace may reference it. A job in a non-`default` namespace that references a `default` profile fails lint and apply until the profile is recreated in the job's namespace or in `*`; already-applied jobs keep running.
- `classes` (at least one) selects the failure classes the policy applies to: `transient_infra`, `schema_violation`, `sla_risk`, `data_unavailable`, `auth_failure`, `oom`, `quota`, `data_quality_hold`, `unknown`.
- `autonomy.allow`, `autonomy.perClass[].allow`, `autonomy.perClass[].requireApproval`, and `autonomy.requireApproval` accept remediation action names: `auto_retry_backoff`, `snooze_until_cron`, `snooze_retry`, `retry_from_failure`, `retry_callbacks`, `notify`, `quarantine_replay`, `rerun_with_params`, `pause_job`, `unpause_job`, `clear_cache_entry`, `suppress_downstream_alerts`, `extend_sla_once`, `release_hold`, `skip_task`, `override_schema_gate`, `apply_jobdef_patch`, `escalate`. A tier-3 action always creates an ApprovalRequest regardless of `allow`. `release_hold` is tier 2, and tier 3 when it carries tolerance windows.
- `autonomy.perClass.<class>` narrows the policy for one failure class. Keys must name a known failure class (`caesium job lint` rejects anything else); each value takes `allow`, `paramOverrides`, and `requireApproval`. **A per-class block is a constraint, never a grant** — the server merges it over the resolved policy (this job block over its `AgentProfile` playbook) *before* deciding the action's tier, and it can only remove permissions relative to both:
  - `allow` **intersects**: an action must be permitted by the surrounding policy *and* named in the class block. When the surrounding `allow` is absent (so tier defaults govern), only tier 0/1 actions survive, and a class block therefore cannot grant a tier-2 action.
  - `requireApproval` **unions**: approval gates are additive, so a class block can send more actions to a human but can never drop a gate the job or profile imposed.
  - `paramOverrides` takes the **most restrictive**: only keys present in both survive, with only the values both permit; an absent surrounding whitelist still denies every key.
  - Anything the class block does not mention is inherited unchanged, and a failure class with no entry uses the surrounding policy as-is.
  - An omitted list and an explicitly empty one are **different policies**, at both levels: omitting `allow` leaves autonomy unconfigured (each action's own tier decides), while `allow: []` configures an allow-list that grants nothing. Both survive `caesium job apply` intact, so `perClass.<class>.allow: []` is how you say "this failure class gets no autonomous action at all".
- `escalation` forces a hand-off to a NotificationChannel when the incident is unresolved within `after`; at least one of `channel`/`after` is required when `escalation` is set. Server-side lint and apply require the named `channel` to exist in the job's namespace or `*`, the same rule as `profile`.

## Volumes And Workload Identity

Volumes are bring-your-own storage. Use `sources` for portable manifests that run locally with Docker/Podman and in production on Kubernetes; use `source` only for single-engine jobs.

```yaml
volumes:
  - name: work
    sources:
      docker:
        bind: /mnt/nfs/caesium-work
      podman:
        bind: /mnt/nfs/caesium-work
      kubernetes:
        pvc: ci-shared-rwx

steps:
  - name: plan
    engine: kubernetes
    image: hashicorp/terraform:1.17.3
    command: ["sh", "-c", "terraform plan -out=/work/tf.plan && echo '##caesium::output {\"plan\":\"/work/tf.plan\"}'"]
    volumeMounts:
      - {volume: work, path: /work}

  - name: apply
    engine: kubernetes
    image: hashicorp/terraform:1.17.3
    dependsOn: [plan]
    serviceAccountName: caesium-deployer
    volumeMounts:
      - {volume: work, path: /work, readOnly: true}
    command: ["terraform", "apply", "$CAESIUM_OUTPUT_PLAN_PLAN"]
```

Supported source kinds:

| Engine | Source kinds |
|--------|--------------|
| Docker/Podman | `bind`, `volume`, `tmpfs` |
| Kubernetes | `pvc`, `claimTemplate`, `volumeSource` |

Kubernetes `claimTemplate` creates an inline ephemeral PVC for one pod/step. Use a pre-provisioned RWX `pvc` for shared cross-step storage. In distributed Docker/Podman deployments, named volumes are node-local; use a `bind` path backed by shared network storage when steps may run on different workers.

`accessMode` is stored on each step's resolved mount. In distributed run-owner mode, steps that mount the same `ReadWriteOnce` volume are placed on the worker that already ran an earlier step mounting it. A volume only one step mounts, and every other access mode, stay on round-robin. If that worker has left the cluster, the task fails instead of opening the volume on another worker. A single local daemon does not place tasks. The pin is the Caesium worker: it does not set a Kubernetes pod `nodeAffinity`, so a `ReadWriteOnce` PVC can still be mounted by pods on different nodes. Per-step scratch (`tmpfs`, `claimTemplate`, `emptyDir`, `ephemeral`) is not shared, even when its access mode is `ReadWriteOnce`.

[`infrastructure-deployment.md`](infrastructure-deployment.md) is a worked example of exactly this shared-storage requirement at scale: a Terraform deployment pipeline shares a source tree and a provider-mirror volume across nine steps, needs `pvc:` (not `claimTemplate`) for both, and needs `ReadWriteMany` on the provider mirror because parallel `init` calls read it from different pods.

Workload identity is also bring-your-own. For Kubernetes, create and secure the ServiceAccount in the cluster, then reference it with `serviceAccountName`. Operators should bound which ServiceAccounts Caesium may use through Kubernetes RBAC and admission policy; otherwise a user who can apply a job may select an overly privileged ServiceAccount.

## Caching

Caesium supports Smart Incremental Execution through step-level caching. When enabled, a completed task's output is stored and reused on subsequent runs if the task's inputs have not changed. Cache entries are keyed by a SHA-256 hash of the task's identity: image, command, environment variables (after `${CAESIUM_PARAM_*}` substitution), mounts, predecessor outputs, the run parameters that identity references, and cache version. A run parameter enters a task's key only when a hashed field contains `${CAESIUM_PARAM_<NAME>}` or the shell form `$CAESIUM_PARAM_<NAME>`. `${CAESIUM_PARAM_<NAME>:-default}` is not a reference. Live runs and replay hash that same subset, so a replay cannot hit a live entry that was keyed differently. A parameter no field references does not move that task's key.

For cron-triggered jobs, Caesium automatically injects `logical_date` into run parameters on every scheduled fire. A step whose command or env references `${CAESIUM_PARAM_LOGICAL_DATE}` or `$CAESIUM_PARAM_LOGICAL_DATE` does not share a cache key between a run scheduled for `2026-03-31T06:00:00Z` and the next run scheduled for `2026-04-01T06:00:00Z`. A step that does not reference `logical_date` can still hit across those slots. Scheduled runs of a referencing step cache within the same logical slot; cross-day reuse of that step requires an explicit job design.

### Enabling Cache

Cache can be enabled at the job level or overridden per step. Step-level settings take precedence over job-level defaults.

| Scope | Field | Example |
|-------|-------|---------|
| Job default | `metadata.cache` | `true`, `{enabled: false, ttl: "24h"}`, or `{chain: "values"}` |
| Step override | `steps[].cache` | `true`, `false`, or `{enabled: false, ttl: "12h", version: 2, chain: "values"}` |
| Global | env `CAESIUM_CACHE_ENABLED=true` | Enables caching for all jobs |

### Configuration Options

- **`true` / `false`** -- enable or disable caching.
- **`enabled`** -- explicit boolean enable/disable inside the mapping form. A mapping enables caching when this field is omitted.
- **`ttl`** -- duration string controlling how long an entry remains valid (e.g. `"1h"`, `"24h"`, `"7d"`). Expired entries are ignored and the task re-executes. The literal `ttl: never` suppresses expiry entirely and overrides any inherited `CAESIUM_CACHE_TTL` default -- use it for a step keyed on a content fingerprint, which should not be re-executed just because a wall clock moved.
- **`version`** -- integer that forms part of the cache key. Bump this value to force re-execution without modifying the rest of the manifest.
- **`chain`** -- `transitive` (default) or `values`; selects whether predecessor *identity hashes* enter this step's key. See [Cache Chain](#cache-chain).

### Cache Chain

A step's identity hash is computed **before** it executes -- that is what decides whether to execute at all. A step's key can therefore only contain its *inputs*, and by default those inputs include every predecessor's identity hash. Change anything upstream and the change cascades to every step downstream of it.

That default is right until a shared upstream step's identity churns for reasons that do not change what it produces. The canonical case is a source checkout: its hash contains the git ref, which moves on **every** commit, so a one-line edit anywhere invalidates every downstream step in the repo. There is no upstream fix -- the checkout cannot hash its own output tree into its own key, because the key must exist before the step runs. The chain has to be broken downstream.

`cache.chain: values` does that:

| | `transitive` (default) | `values` |
|---|---|---|
| Predecessor identity hashes | hashed | **excluded** |
| Predecessor outputs | hashed | hashed |
| Everything else (image, command, env, mounts, params, partition, `version`) | hashed | hashed |

The meaning is *"my key is what I consume, not my predecessors' internal churn."* A predecessor that re-ran but published the same outputs leaves this step cached; a predecessor that publishes a **changed output** still invalidates it, because outputs are still hashed.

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
      ttl: never                   # keyed on a fingerprint, not a clock
```

On a **fanned** step the same knob is per-instance: each partition's `key`, `fingerprint`, and scalar attributes are already in its cache identity (`dependsOn` is scheduling-only and excluded), and `chain: values` stops the producer's own hash churn from re-keying units whose fingerprint and attributes did not move. Set it on the fanned consumer (not the producer):

```yaml
  - name: process-file
    cache:
      chain: values
      ttl: never
    fanOut: {from: list-files, maxPartitions: 64}
```

Per-unit data belongs in the fingerprint or in partition attributes, not in the producer's scalar outputs — a listing step that emits `##caesium::output {"unit_count":"41"}` still re-keys every instance when the count moves.

`chain` layers job -> step exactly like `pinDigests`, so `metadata.cache.chain: values` is a job-wide default for every step that omits it.

> **Sharp edge.** `values` is a sharper knife than the default. An upstream change that alters behaviour **without** altering its declared outputs will leave consumers cached. That is exactly what is wanted here, and exactly what will surprise someone eventually. Two mitigations: make the upstream step's outputs a faithful summary of what it produced (a content digest or fingerprint, not a timestamp), and prefer setting `chain` on the specific steps that need it rather than at `metadata.cache`, which hides the sharp edge behind a job-wide default. `caesium why` always names the exclusion -- `predecessor hashes excluded (chain: values)` -- so a skip is never unexplainable:
>
> ```sh
> caesium why <run-id> --job-id <job-id> --task plan
> # CACHE HIT — every hashed input identical to the cached run; predecessor hashes excluded (chain: values)
> #
> # note: predecessor hashes excluded (chain: values)
> ```

### When to Use

Caching is appropriate for idempotent, side-effect-free tasks such as data transformations, report generation, or artifact builds where the same inputs always produce the same outputs. Avoid caching tasks that write to external systems, send notifications, or depend on state outside the declared inputs.

### Cache Behavior

- A cache hit requires the task identity to match, including the run parameters that task references, upstream outputs, mounts, volumes, and Kubernetes identity settings.
- Shared-volume file contents are not content-addressed by Caesium. If a downstream cache must change when a file changes, emit the file path and a content hash as normal `##caesium::output` values.
- Scheduled cron runs inject `logical_date`. That parameter invalidates cache across distinct cron slots for steps that reference it.
- Manual reruns hit cache only when they use the same effective parameters as the original run, for steps that reference those parameters.
- Backfills also carry `logical_date`, so each replayed slot gets its own cache key on steps that reference it.
- Expired entries are ignored even if the hash still matches. `ttl: never` writes a null expiry, so the entry is valid until it is invalidated or pruned.
- Bumping `cache.version` forces a miss without changing the rest of the manifest.
- Under `chain: values` a predecessor's identity hash is not part of the key, so a predecessor re-run with unchanged outputs is a hit; a changed predecessor **output** is still a miss. The chain mode itself is part of the identity, so switching a step between `transitive` and `values` invalidates its existing entries.

### Best Practices

- Model the business date explicitly. For scheduled work, read `CAESIUM_PARAM_LOGICAL_DATE` instead of relying on wall-clock time inside the script. Referencing it — `${CAESIUM_PARAM_LOGICAL_DATE}` in env, or `$CAESIUM_PARAM_LOGICAL_DATE` in the command — is what puts the slot in that step's cache key.
- Cache only deterministic steps whose outputs are fully explained by declared inputs, params, env, and upstream outputs.
- Keep side effects out of cached steps. Notifications, webhooks, external writes, and mutable API mutations should usually set `cache: false`.
- Use `cache.version` when you change step semantics but want a clean invalidation boundary.
- Use `ttl` to cap staleness when the same logical slot may be rerun over a longer operator window.
- If you want reuse across multiple scheduled slots, pass a coarser-grained param yourself, such as `reporting_week`, and key your logic off that instead of the raw cron timestamp.

### Cache Management

**CLI**

```sh
caesium cache list --job-id <id>
caesium cache invalidate --job-id <id> [--task <name>]
caesium cache prune
```

**REST API**

| Method | Path | Description |
|--------|------|-------------|
| `GET` | `/v1/jobs/:id/cache` | List cache entries for a job |
| `DELETE` | `/v1/jobs/:id/cache` | Invalidate all entries for a job |
| `DELETE` | `/v1/jobs/:id/cache/:task_name` | Invalidate a single task entry |
| `POST` | `/v1/cache/prune` | Remove expired entries across all jobs |

### Example

```yaml
$schema: https://yourorg.io/schemas/job.v1.json
apiVersion: v1
kind: Job
metadata:
  alias: daily-report
  cache:
    ttl: "24h"
trigger:
  type: cron
  configuration:
    cron: "0 6 * * *"
    timezone: "UTC"
steps:
  - name: fetch-data
    image: alpine:3.25
    command: ["sh", "-c", "echo fetching data"]
    cache: true
  - name: transform
    image: alpine:3.25
    command: ["sh", "-c", "echo transforming"]
    cache:
      ttl: "12h"
      version: 2
  - name: notify
    image: alpine:3.25
    command: ["sh", "-c", "echo sending notification"]
    cache: false
```

In this manifest, `fetch-data` inherits the job-level 24-hour TTL, `transform` overrides it with a 12-hour TTL and a pinned cache version, and `notify` is never cached because it produces a side effect. Because the job is cron-triggered, Caesium also injects `logical_date` into each scheduled run, so the April 1 run and April 2 run do not share cache entries by default.

## Git-Based Synchronisation (Phase 2)

- Store job manifests under a repository path (e.g. `jobs/`).
- The importer (`internal/jobdef/git.Source`) clones the repository, walks the directory tree, and applies manifests. Provide `Source.Globs` to filter files (e.g. `**/*.job.yaml`); when omitted, all `.yaml`/`.yml` files are considered.
- Multi-document YAML files are supported—each document must describe a single Job.
- Reapplying a manifest with an existing alias reconciles the existing active job in place so job identity and run history are preserved.
- Reapplying a previously retired definition restores its existing trigger, tasks, atoms, and callbacks instead of minting replacement records, which keeps historical references stable.
- A `Watch` helper reuses a local working clone and performs periodic `fetch/pull` cycles. Configure `WatchOptions{Interval, Once}` to control frequency, optionally providing `Source.LocalDir` when you want to persist the checkout. Provide `Source.SourceID` to tag imported jobs with provenance metadata, and configure either Basic Auth credentials or SSH credentials backed by a secret resolver for private remotes.
- Imported jobs persist provenance information (source ID, repository URL, ref, commit, and manifest path) and Git sync uses `source_id` to prune previously imported jobs that disappear from the source set.
- Pruning retires matching jobs with soft deletes so run history remains queryable, while DAG edge rows are hard-deleted during reconciliation to avoid unbounded edge-table growth.
- Triggers and atoms inherit the same provenance metadata; step-level records append `#step/<name>` and the trigger appends `#trigger` to the manifest path for precise drift tracking.

## Diffing Job Definitions

- Use `caesium job diff --path <dir> --server <url>` to preview creates and updates for every field job apply persists. It is not a byte-for-byte manifest compare: apply fills defaults (step type `task`, engine `docker`, `triggerRule: all_success`, inherited `replaySafe`, and sequential edges when no step declares `next` or `dependsOn`), durations compare as the stored length, and a literal environment value is reported as a key change without the value (a `secret://` reference is shown). Provenance, row identity, the derived HTTP trigger path, step and callback position, and append-only DAG snapshots are excluded. A volume's unused per-engine sources are not stored, so they are not compared. `accessMode` is stored on each step's resolved mount and is compared. `--server` defaults to `http://localhost:8080`, matching apply.
- Jobs present on the server but missing from `--path` are prune candidates. They appear as deletes only with `--prune`; without `--prune` they are listed under "Would delete if --prune" and do not fail the command.
- `--json` writes versioned JSON to stdout (logs stay on stderr). Exit status 0 means no in-scope persisted changes; nonzero means in-scope creates/updates (and deletes only when `--prune` is set), or a parse/validation/request error.
- When there are in-scope changes the preview ends with `Namespaces touched: …` (`namespaces` in `--json`): the namespaces of the creates, both namespaces of a moved job, and with `--prune` those of the deletes.
- With an access policy file loaded, a manifest whose `metadata.namespace` is not declared is rejected by server lint and apply (see [identity-and-access.md](identity-and-access.md#namespaces-on-jobs)). A namespace-confined caller's diff compares only against its own namespaces' jobs.
- Use `caesium job apply --path <dir> --server <url>` to persist definitions.
- Add `--force` to override provenance conflicts when the existing active job was imported from a different source.
- Add `--prune` to retire active jobs that were previously imported from the same source but are no longer present in the manifest set.
- `caesium job apply` preserves task and callback ordering during reconciliation using stable importer positions rather than rewriting creation timestamps.
- Updated jobs include a unified diff showing the fields that will change.
- Run the diff command before applying changes to confirm the preview matches the expected plan.

## Exporting Job Definitions

- `GET /v1/jobs/:id/manifest` reconstructs a deployed job's authoring manifest from the stored job, trigger, steps, atoms, DAG edges, callbacks, and dataset declarations. It is the read-side inverse of `POST /v1/jobdefs/apply` (both field mappings live in `internal/jobdef`: `Exporter` and `Importer`).
  - Responds `Content-Type: application/yaml` by default — the exact bytes `caesium job apply` consumes. Add `?format=json` for the same `pkg/jobdef.Definition` as JSON.
  - `:id` accepts a full job UUID or an unambiguous UUID prefix, like `GET /v1/jobs/:id`, and requires the same `viewer` role.
- `caesium job export <alias|job-id>` writes that manifest to stdout, or to a file with `--output/-o`. Nothing but the manifest is written to stdout (the `--output` confirmation goes to stderr), so `caesium job export nightly-etl > nightly-etl.job.yaml` is byte-exact.
- The output is re-appliable: `caesium job lint` accepts it, `caesium job diff` against the server it came from reports no changes for that alias, and re-applying it is a no-op.
- Two authoring details are not persisted and therefore cannot be recovered:
  - A volume's alternative per-engine `sources`. Only the source each step's own engine resolved is stored, so a volume declared for docker + podman + kubernetes comes back carrying just the engines this job's steps mount it with (as `source` when that is a single engine, `sources` when more than one). Its `accessMode` is stored on the resolved mount and comes back on the volume.
  - Job-level `metadata.serviceAccountName` / `podAnnotations` / `automountServiceAccountToken`. Apply merges them into every Kubernetes step's stored spec, so they come back on each step. Step-level values override job-level ones, which makes the exported manifest semantically identical.
- Redundant defaults are omitted rather than materialised, so an exported manifest never gains a field the author did not write: `type: task`, `triggerRule: all_success`, a per-step `replaySafe` already covered by a job-level one, and `metadata.datasets.skipWhenFresh: true`. A DAG that was auto-linked sequentially (no `next`/`dependsOn` anywhere) is re-emitted with explicit `next` edges, which is the same graph.
- The Console's job-detail **YAML** tab renders this endpoint's response, so it shows exactly what the CLI writes.

## Secret References

- Sensitive values should be referenced using `secret://` URIs rather than inlining credentials inside manifests.
- Environment variables: `secret://env/VAR_NAME` (or `secret://env/path/to/name`, which expands to `path_to_name`). Use the `name` query parameter to override the derived variable name (`secret://env/foo?name=MY_VAR`).
- Kubernetes Secrets: `secret://k8s/<secret>/<key>` uses the default namespace; include the namespace as the first segment to target another namespace (`secret://k8s/infra/git-creds/token`). Query parameters `namespace`, `name`, and `key` override each component when needed.
- Vault KV paths: `secret://vault/<path>?field=<key>` resolves using the configured Vault client. If `field` is omitted, the final path segment is treated as the key (e.g. `secret://vault/secret/legacy/password`). Both KV v1 and v2 responses are supported.
- Secret resolvers are pluggable; Git sync, CLI tooling, and runtime step environment resolution load values via the configured resolver chain so credentials never persist inside job manifests.
- An access policy can restrict which references a namespace's jobs may resolve (`secrets.allow`); a denied reference fails the task before any cache lookup. See [Scoped secrets](identity-and-access.md#scoped-secrets).
- Task logs replace every non-empty resolved `secret://` environment value with `[REDACTED]` before retaining the bounded 1 MiB snapshot. If a resolved value itself occurs in that fixed placeholder, the matched value is removed instead so generated text cannot reproduce it. The live log endpoint and Console tail that sanitized snapshot, including across distributed nodes and client reconnects; they never open the task runtime's raw stream for a secret-bearing step. If a live stream reaches the cap after its response headers were sent, a collision-safe form of the `[caesium: log truncated]` line makes truncation visible when any marker words are themselves resolved values; retained reads also set `X-Caesium-Log-Truncated: true`. Text outside exact resolved-value matches remains unchanged—including a printed `secret://` URI unless the URI text itself contains such a match—and structured `##caesium::` markers are parsed from the original stream before only the display snapshot is scrubbed.
- Log scrubbing is exact-value protection. It also catches a resolved value split across runtime chunks and replaces short, numeric, or common values because their secret provenance is known. It cannot recognize a value that the task transforms, encodes, or encrypts before printing.
- The protection is prospective. Snapshots written before this behavior was deployed cannot be repaired because Caesium intentionally did not retain their historical plaintext secret values. The read endpoint does not re-resolve a reference: doing so could redact a rotated current value while leaving the old leaked value intact. Each new execution attempt uses only the values resolved for that attempt and discards its task-local scrubber afterward.
- Upgrade every API and executor replica together before relying on this protection: drain or stop old executors, stop old API replicas, deploy the new version, and only then admit new executions. A rolling mixed-version cluster cannot provide the guarantee because an old executor can still retain raw output and an old API can still serve a runtime's raw stream. The guarantee begins with executions admitted after every replica has been upgraded; historical snapshots remain unchanged as described above.

## Linting Definitions

- Run `caesium job lint --path <dir>` to validate manifests locally using the same semantic checks as the importer.
- Add `--check-secrets` to resolve every `secret://` reference using the configured resolvers. The command returns a non-zero exit code if any secret cannot be resolved.
- Secret resolution includes environment variables by default. Provide Kubernetes context through `--enable-kubernetes`/`--kubeconfig` (or `KUBECONFIG`) and Vault connectivity using `--vault-address`, `--vault-token`, and related flags or matching environment variables.
- Use the lint command in CI to gate manifest changes before pushing them to Git sync or applying them directly.
- Reference manifests live under `docs/examples/`; conformance tests load these files to ensure the documentation stays in sync with the schema.
- Example scenarios under `docs/examples/` include:
  - Conditional branching examples with single-branch and multi-branch flows (`branching.job.yaml`).
  - Minimal sequential Cron pipeline (`minimal.job.yaml`).
  - Callback-enabled workflow (`callbacks.job.yaml`).
  - Explicit edge wiring (`explicit-links.job.yaml`).
  - Fan-out/fan-in DAG (`fanout-join.job.yaml`).
  - Dynamic fan-out (`dynamic-fanout.job.yaml`).
  - Data contract validation across producer and consumer steps (`data-contracts.job.yaml`).
  - Artifact handoff through shared task volumes (`volume-artifacts.job.yaml`).
  - Kubernetes workload identity with projected credentials and volume mounts (`k8s-workload-identity-volume.job.yaml`).
  - HTTP-triggered debugging workflow (`http-ops-debug.job.yaml`).
  - Incremental execution and cache reuse (`incremental-cache.job.yaml`).
  - HTTP-triggered log streaming showcase with ANSI color and sustained output (`log-streaming.job.yaml`).
  - Multi-document run history samples with success and failure cases (`run-history.job.yaml`).
  - Task output extraction and downstream environment propagation (`task-outputs.job.yaml`).
  - Callback failure handling (`callback-failure.job.yaml`).
  - Event-triggered workflow with content filtering (`event-trigger.job.yaml`).
  - Lifecycle-triggered chaining workflow (`event-chaining.job.yaml`).
  - Run-level concurrency skip policy (`concurrency-skip.job.yaml`).
  - Run-level concurrency queue policy — durable overflow run-queue drained priority-first (`concurrency-queue.job.yaml`).
  - Run-level concurrency replace-oldest policy — cancel the in-flight run and start fresh (`concurrency-replace.job.yaml`).
  - Priority and shared resource rate-limit scheduling (`priority-ratelimit.job.yaml`).
  - Freshness-driven scheduling with an arrival-bound external source and a produced dataset SLO (`freshness-arrival.job.yaml`).
  - Freshness fan-in cascade — two upstreams joined into a mart, then a rollup derived down the lineage (`freshness-fanin-cascade.job.yaml`).
  - Cross-job contract enforcement with a producer `schemaFrom: output` dataset and a consumer `consumes[].schema` requirement (`contract-enforcement.job.yaml`).
  - Agent-in-the-loop remediation policy with tiered autonomy and escalation (`agent-remediation.job.yaml`).
  - Data circuit breaker: a producer with `##caesium::metrics` and assertions that hold its dataset, and a consumer that is skipped while it is held (`data-circuit-breaker.job.yaml`).
  - Dependency-ordered Terraform deployment via the unit-pipeline pattern, with `cache.chain: values` breaking the checkout's identity-hash chain per stack (`infra-deploy.job.yaml`).
  - Mandatory scheduled drift detection over the stacks `infra-deploy.job.yaml` manages (`infra-drift.job.yaml`).

The CLI surfaces both `caesium job apply` and `caesium job lint`; REST automation is available via `POST /v1/jobdefs/apply`, which accepts the same `force` and `prune` controls as the CLI apply workflow.

## Retrying a Run

`caesium run retry --job-id <job-id> --run-id <run-id>` (REST: `POST /v1/jobs/:id/runs/:run_id/retry`) re-opens a terminal run: succeeded and cache-hit tasks are preserved, and failed, skipped, and pending tasks are re-executed.

**A retry preserves the execution fields frozen for tasks that were already registered.** When a run starts, the scheduler copies the fields in the table below onto each task's `task_runs` row. A retry resets scheduling state and the previous attempt's evidence, but it does not rewrite those fields. For an existing step, an apply that changes its image or command therefore does not change what that older run executes. This holds identically in local and distributed execution mode.

Frozen at registration, and therefore replayed as-registered by a retry:

| Frozen | Effect on a retry |
| --- | --- |
| `engine`, `image`, `command` | the retry runs the original container and argv |
| `nodeSelector` | the row retains the original selector; pull-claim workers continue filtering on it during retry |
| attempt budget (`retries` + 1) | the retry gets the original number of attempts |
| `outputSchema` and `metadata.schemaValidation` | the retry is judged against the original contract, in the original `warn`/`fail` mode |
| resolved `cache` config (`enabled`, `ttl`, `version`, `chain`, `pinDigests`, `digestTTL`) | the retry keeps the original cache-policy inputs to identity and the original publish decision; live execution inputs can still produce a different hash |

- To pick up an applied fix coherently, **trigger a new run** (`caesium run start --job-id <job-id>` / `POST /v1/jobs/:id/run`); a new run registers fresh rows from the current definition.
- A retry is not an exact historical replay of the whole definition. Use the frozen-field table and the live-field notes below to determine which changes it can observe.

Receipts, `caesium why`, `run diff`, and cache identity key the registered task's persisted execution fields off its row, so silently swapping one of those fields during a retry would make the run's evidence describe different work.

Not everything is frozen. Task membership and DAG wiring are loaded from the current catalog when the run is re-entered; a newly applied step can be registered onto the older run, while removing a step can leave a failed registered task without a live atom to execute. The step's container **spec** (env, `workDir`, mounts, volume mounts, Kubernetes overrides), its `fanOut` scheduling options (including `fanOut.env`), its `retryDelay`/`retryBackoff`, and its `triggerRule` are also read from the current definition at execution time. An apply that changes any of those is therefore visible to a retry. The `fanOut.matchFrom` data edge stays frozen in the execution descriptor. Do not use retry across a topology change when you need a coherent version of the job; trigger a new run instead.

Two consequences of the frozen fields are worth calling out for operators:

- The `CAESIUM_CACHE_*` environment defaults are folded into each row when the run is registered, so changing them (for example setting `CAESIUM_CACHE_ENABLED=false`) and restarting the scheduler does **not** reach runs that were already registered. Retrying one of those still uses the caching behaviour it was registered with. The live container spec and predecessor inputs still participate in the hash, so changing them can produce a cache miss under that frozen policy. Runs triggered after the restart pick the new defaults up normally.
- A `nodeSelector` change does not rewrite an already-registered row. In pull-claim mode, if its original labels no longer match any worker, trigger a new run after applying the placement fix; retrying the old run remains pinned to its registered selector. Owner-push dispatch currently does not apply the selector predicate, so do not rely on this retry behaviour as a placement guarantee in that mode.

## Operational Controls

- Pause a job without changing its definition via `PUT /v1/jobs/:id/pause`.
- Resume a paused job via `PUT /v1/jobs/:id/unpause`.
- Paused jobs remain visible in the embedded web UI and API, but cron and HTTP triggers skip starting new runs until the job is unpaused.

## Schema Tooling

- Run `caesium job schema --doc` to print the generated schema reference (also stored in `docs/job-schema-reference.md`).
- Append `--summary --path <dir>` to produce a conformance report that aggregates trigger types, engines, and callbacks used in the supplied manifests. Add `--markdown` to emit the report as Markdown for CI artifacts.

## Image Digest Pinning and Private Registries

`cache.pinDigests: true` (job- or step-level; global default `CAESIUM_CACHE_PIN_DIGESTS`) resolves each step's image tag to its content digest and folds the digest — not the mutable tag — into the cache key, so a tag that is re-pushed produces a cache **miss** instead of a stale hit. The resolved digest is recorded as `resolved_image_digest` on the task run and in the reproduce descriptor. The tag→digest mapping is a perf cache reused for `cache.digestTTL` (default `CAESIUM_CACHE_DIGEST_TTL`, `5m`); `digestTTL: 0` re-resolves on every check.

Resolution works on every engine:

| Engine | How the digest is resolved |
|---|---|
| `docker` | The local daemon first (an image that is already present costs no network I/O); if absent, a registry manifest `HEAD`; if that fails too, a pull using the credentials below, then inspect. |
| `podman`, `kubernetes` | Directly against the registry (Docker Registry HTTP API v2 manifest `HEAD` — no layers are pulled). Neither engine exposes a pre-run digest source, so the server asks the registry itself. |

With pinning requested, a resolved digest is also used for container creation, so execution uses the immutable image recorded in the cache key. Resolution failures (registry unreachable, node-local Kubernetes image, tag missing, credentials rejected) execute the tag while bypassing cache reuse **and publication**. The persisted hash includes a fresh execution-specific `unresolvedImageIdentity`, which prevents transitive downstream tasks from reusing results even when upstream outputs are identical. Uncertainty also crosses skipped transitive intermediaries and failed intermediaries whose identity could not be persisted. A skipped step does not count as an unresolved image execution itself. Explicit `chain: values` retains its documented output-only semantics and stops inherited uncertainty. `caesium why` and the Console explanation report that requested identity was unavailable and cache reuse/publication was bypassed. Replay re-executes unresolved pinned baselines; a known frozen descriptor digest remains authoritative. The execution nonce is retained as identity evidence, but `why` reports the bypass note rather than presenting random nonce changes as recipe changes.

### Registry credentials

Private registries are authenticated with `CAESIUM_REGISTRY_AUTH`, a comma-separated map of registry host to the `secret://` reference that holds the pull credentials. The credential itself never appears in the environment; it is resolved through the same secret providers as job `env` values (`env`, `k8s`, `vault`):

```sh
CAESIUM_REGISTRY_AUTH="ghcr.io=secret://env/GHCR_PULL,registry.example.com:5000=secret://vault/kv/data/registry#pull,docker.io=secret://k8s/regcred?key=.dockerconfigjson"
```

- Hosts match case-insensitively. Docker Hub may be written as `docker.io`, `index.docker.io`, or the `config.json` form `https://index.docker.io/v1/`. A host without a port matches that host on any port; a host with a port matches exactly and wins.
- The referenced secret's value may be `username:password` (the password may contain colons), a JSON object `{"username": "...", "password": "..."}`, or a Docker `config.json` / Kubernetes `.dockerconfigjson` document — so an existing `imagePullSecret` can be reused verbatim. Token-based registries fit the same shape (`oauth2accesstoken:<token>` for GCR, `AWS:<token>` for ECR, `<user>:<PAT>` for GHCR).
- Unmapped registries are probed anonymously (public images, including Docker Hub's anonymous token flow, still resolve). A registry that demands credentials none are configured for fails resolution with a message naming the host and this variable; credentials are never logged or echoed in errors.
- The same credentials are sent as `RegistryAuth` when the Docker digest path has to pull an image. They do **not** configure the engines' own runtime pulls: the Docker/Podman daemons keep using their credential stores and Kubernetes its `imagePullSecrets`, exactly as before.
- Loopback registries (`localhost`, `127.0.0.0/8`, `::1`) are addressed over plain HTTP, matching the Docker daemon's default insecure-registry rule; everything else is HTTPS.

## Git Sync Configuration

- Enable continuous Git ingestion by setting `CAESIUM_JOBDEF_GIT_ENABLED=true` in the scheduler environment.
- Describe repositories via `CAESIUM_JOBDEF_GIT_SOURCES`, which accepts a JSON array of objects matching the importer fields (example below). Each entry supports optional per-source `interval` and `once` overrides, path filtering (`globs`), and credential configuration (`auth` for HTTPS, `ssh` for SSH remotes). When unspecified, `CAESIUM_JOBDEF_GIT_INTERVAL` (default `1m`) and `CAESIUM_JOBDEF_GIT_ONCE` provide global defaults.
- Secret providers are configured through dedicated variables: enable environment lookup with `CAESIUM_JOBDEF_SECRETS_ENABLE_ENV` (`true` by default), Kubernetes secrets with `CAESIUM_JOBDEF_SECRETS_ENABLE_KUBERNETES` plus optional `CAESIUM_JOBDEF_SECRETS_KUBECONFIG`/`CAESIUM_JOBDEF_SECRETS_KUBE_NAMESPACE`, and Vault with `CAESIUM_JOBDEF_SECRETS_VAULT_ADDRESS` / `CAESIUM_JOBDEF_SECRETS_VAULT_TOKEN` / `CAESIUM_JOBDEF_SECRETS_VAULT_NAMESPACE` / `CAESIUM_JOBDEF_SECRETS_VAULT_CA_CERT` / `CAESIUM_JOBDEF_SECRETS_VAULT_SKIP_VERIFY`.
- Example `CAESIUM_JOBDEF_GIT_SOURCES` payload:

```json
[
  {
    "url": "https://github.com/yourorg/caesium-jobs.git",
    "ref": "refs/heads/main",
    "path": "jobs",
    "globs": ["**/*.job.yaml"],
    "source_id": "jobs-main",
    "interval": "2m",
    "namespaces": ["marketing"],
    "auth": {
      "username_ref": "secret://env/GIT_USERNAME",
      "password_ref": "secret://vault/secret/data/git?field=password"
    }
  }
]
```

The scheduler now bootstraps the Git watcher automatically using these settings, reusing the same resolver chain as the CLI lint command so secret references remain out of manifests.

### Namespace allowlist

A source with `namespaces` may only apply manifests whose `metadata.namespace` (empty means `default`) is listed. A source without the field is unrestricted, exactly as before.

- **Skipped, not deleted.** A manifest outside the list is skipped and reported per manifest (a warning log line naming its path, alias and namespace); the rest of the sync goes ahead. Its alias still counts as present for pruning, so a forbidden move leaves the existing job active and unchanged instead of retiring it.
- **Stored namespace counts too.** The check runs inside the importer transaction against both the requested namespace and the namespace of the job already stored under that alias (retired jobs included), and `force` does not bypass it. A narrowed source can neither move a job it used to own into its list nor out of it.
- **Each commit applies atomically.** An allowlisted source applies a commit's allowed manifests in one transaction: all of them or none. If a job moved out of the list while the sync was running, its manifest is skipped like any other. The commit still applies only if the stored job graph (trigger chains, dataset producers) stays valid with that job left as it is. Otherwise nothing from the commit is applied and the sync fails, naming the job; fix the repository or move the job back. A commit that conflicts with a job already outside the list fails the same way. Unrestricted sources keep applying manifest by manifest.
- **Prune stays inside the list.** Pruning retires only this source's jobs whose namespace is listed. Its jobs in other namespaces are left untouched and reported.
- **Audit.** Each sync of the source writes one audit row: actor `system:git-sync`, action `jobdef.git_sync`, resource `git_source` / the `source_id`. Its outcome is `success`, `denied` (a manifest was skipped or a job was left unpruned) or `error`, and its metadata holds the source URL (credentials, query and fragment removed), ref, commit, `namespaces`, `applied`, `violations`, `pruned` and `prune_skipped`. Read it with `caesium auth audit --action jobdef.git_sync` (needs an auth mode). Unrestricted sources write no audit row.
- **Startup checks.** With git sync enabled, the server refuses to start (`git sync configuration failure`) when `namespaces` is `[]` or holds `""`, `*` or an entry that is not a DNS label, or when a source with `namespaces` lacks a non-empty `source_id` or shares it with another source (ownership and pruning follow `source_id`). A `namespaces` value of `null`, a singular `namespace` key, or two case variants of `namespaces` in one entry are rejected while the environment is parsed (`environment failure`), so they fail every `caesium` command, even with git sync disabled. Neither error echoes the `CAESIUM_JOBDEF_GIT_SOURCES` value, which can hold inline credentials.
- Entries are checked for syntax only, not against declared namespaces.

### Pull requests for agent patches

`CAESIUM_GIT_WRITE_CREDENTIALS` lets an approved `apply_jobdef_patch` land as a pull request against the repository a job was synced from. It is a separate grant: a source's sync credentials are never used to write. Without a matching entry the approved patch escalates with the rendered diff.

```json
[
  {
    "source_id": "orders",
    "forge": "github",
    "api_base_url": "https://api.github.com",
    "token_ref": "secret://env/ORDERS_FORGE_TOKEN",
    "namespaces": ["marketing"]
  }
]
```

| Key | Meaning |
| --- | --- |
| `source_id`, `repo` | Which jobs the entry serves: a `CAESIUM_JOBDEF_GIT_SOURCES` `source_id`, a repository URL, or both. At least one is required, and each one set must match. |
| `forge` | `github` (GitHub or GitHub Enterprise), `bitbucket-cloud`, or `bitbucket-data-center`. |
| `username` | Optional for Bitbucket Cloud only. Set to the Atlassian account email for Basic authentication with an API token. Omit for bearer authentication. |
| `api_base_url` | The API root, such as `https://ghe.example.com/api/v3`. It must use `https`, or `http` on a loopback host, and its host must serve the repository. The token is sent nowhere else, and redirects are refused. |
| `token`, `token_ref` | The token, or a `secret://` reference resolved each time it is used. Exactly one is required. |
| `namespaces` | The tenancy namespaces whose jobs may use the entry. Required; `*` is not accepted. |

#### Bitbucket write grants

For Git sync, use the ordinary clone URL and read-only credentials. Cloud uses
`https://bitbucket.org/workspace/repo.git` or `git@bitbucket.org:workspace/repo.git`.
Data Center uses, for example, `https://git.example.com/bitbucket/scm/OPS/jobs.git`
or `ssh://git@git.example.com:7999/OPS/jobs.git`. For Data Center personal
repositories, replace `OPS` with the personal project key, such as `~alice`,
in both the clone URL and the grant. Set the source ID to match
the grant. Use the same clone URL in a repository-scoped grant and the sync
source. For Data Center over HTTPS, match the host, port and installation path.
For SSH, use the same hostname as the HTTPS API and the standard HTTPS port.

These example grants use separate secrets with access to read and write
the repository and read and create pull requests. Cloud's API root is fixed.
For a [Cloud API token](https://support.atlassian.com/bitbucket-cloud/docs/using-api-tokens/),
set `username` as below. For a bearer access token omit that field. Data Center
uses a bearer token and accepts either `/rest/api/1.0` or `/rest/api/latest`.

```json
[
  {
    "source_id": "cloud-jobs",
    "forge": "bitbucket-cloud",
    "api_base_url": "https://api.bitbucket.org/2.0",
    "username": "automation@example.com",
    "token_ref": "secret://env/BB_CLOUD_WRITE",
    "namespaces": ["marketing"]
  },
  {
    "source_id": "dc-jobs",
    "forge": "bitbucket-data-center",
    "api_base_url": "https://git.example.com/bitbucket/rest/api/1.0",
    "token_ref": "secret://env/BB_DC_WRITE",
    "namespaces": ["marketing"]
  }
]
```

Caesium compares the manifest bytes at the reviewed and current commits.
It checks the patch branch again before upload and passes that revision as
Cloud's `parents` or Data Center's `sourceCommitId`. Limit write access to
patch branches and inspect the full diff before merging. Verification covers
the selected manifest, so a concurrent edit to another file requires review.

#### Route checks

An entry that breaks these rules fails every `caesium` command while the environment is parsed, and the error never echoes the value. An unknown key is refused too.

A job takes the route only when all of this holds, and otherwise the patch escalates with `degrade` and `reason` on the action result:

- git sync is on, and a configured source has the job's `source_id`, repository and ref, and admits its namespace;
- the job's manifest path is one that source syncs, and the ref is a branch;
- the file declares the job's alias in the job's namespace, exactly once;
- the proposal recorded the commit the job was synced from, and the file is still the blob it was at that commit;
- the patched definition passes the trigger tenancy that the source's sync applies when it imports the merged change: the source's `namespaces` allowlist, or, for an unrestricted source under a policy file, one namespace per trigger and webhook path. Otherwise the patch escalates (`trigger_tenancy`) before any forge call, because sync would refuse the merged job, or fail the whole source's sync. The approver's preview decides the route from configuration alone, so it can show a pull request while execution escalates for this reason.

The commit is the one the job held when the agent proposed the patch. A proposal is a whole document, so if a sync brings in a change to the file before the approval, writing it would revert that change. The patch escalates instead (`manifest_changed`), and someone proposes it again. A sync that leaves the file alone changes nothing. A proposal that recorded no commit escalates (`no_baseline`).

The pull request comes from the branch `caesium/patch-<action id>`. The approver's preview names that branch, so anyone who can push to the repository can open a pull request from it before the approval. Any pull request on that branch, including the one the route has just opened, counts as this patch's only when it targets the source's branch and the manifest at its head is byte for byte the replacement the route would write. Otherwise the patch escalates (`pull_request_mismatch`) and the result names the branch, not the pull request. The route prefers an open pull request into the source branch, then a merged one into that branch. GitHub requests open and closed lists separately. Bitbucket requests all states together. Each lookup reads up to ten pages (50 entries requested per page on Cloud, 100 elsewhere) and escalates (`forge_error`) if it cannot choose within that bound. A merged pull request counts only when the source's branch holds the change now, byte for byte. GitHub also marks a pull request merged when its commits reach the base some other way, such as an `ours` merge that keeps the old manifest. So a merged pull request without the change escalates (`pull_request_merged_without_change`), and one with it is success, with `pr_merged: true` in the result. A pull request closed without being merged was rejected, so the patch escalates (`pull_request_closed`), and the route neither reopens it nor opens another on the branch. The replacement replaces only the job's document: sibling jobs and the comments above the document stay byte for byte, while comments inside the document are lost. Job and data values appear in the description only inside code blocks, so they cannot mention anyone. A job with provenance is never edited on the server, even when the forge is down, because the next sync would revert the edit. The hold stays until the merged change is synced and a clean run releases it.

Every rendered diff is a unified diff of the whole documents, compared as data with keys sorted, so it shows every field a patch changes and no reformatting. The approver's preview and the action's `result` compare the proposal with the server's copy of the job, read as a reader confined to the incident's namespace. The pull request description compares it with the job's document in the file. Nothing read from the repository reaches the incident: its reasons and errors quote no line of the file and no text from the forge, only which call failed and its status or a fixed category such as `transport error` or `timeout`. If the server's copy already matches the proposal, the result of a pull request says the change is there and links it. When no diff can be produced, the surface shows the complete proposal, and "no changes" appears only when the two definitions are identical. A diff stops at 30,000 bytes and says so; the action's `params` hold the whole proposal.

Readers differ by surface. The preview and the action's `result` are for the incident's readers, who can read the job's manifest, and they show values as they stand. The agent that proposed the patch does not receive the preview. The pull request description and the escalation go further, so the value under a credential-named key is masked before the diff is built, all of its lines, unless it is a `secret://` reference. Each mask is a digest under a key that is discarded with the render, so a changed value still reads as a change and a digest cannot confirm a guess. Token-shaped text is then scrubbed. The mask goes by key name, so a credential under an ordinary name goes out unless it looks like a token: keep credentials in `secret://` references.
