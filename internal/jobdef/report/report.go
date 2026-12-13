package report

import (
	"fmt"
	"slices"
	"strings"

	schema "github.com/caesium-cloud/caesium/pkg/jobdef"
)

// Summary captures aggregate information about a collection of job definitions.
type Summary struct {
	Total          int
	TriggerTypes   map[string]int
	Engines        map[string]int
	CallbackTypes  map[string]int
	MissingAliases []string
}

// Analyze builds a Summary for the provided definitions.
func Analyze(defs []schema.Definition) Summary {
	summary := Summary{
		Total:         len(defs),
		TriggerTypes:  make(map[string]int),
		Engines:       make(map[string]int),
		CallbackTypes: make(map[string]int),
	}

	for i := range defs {
		def := &defs[i]
		alias := strings.TrimSpace(def.Metadata.Alias)
		if alias == "" {
			summary.MissingAliases = append(summary.MissingAliases, fmt.Sprintf("definition[%d]", i))
		}

		summary.TriggerTypes[strings.TrimSpace(def.Trigger.Type)]++

		for _, cb := range def.Callbacks {
			summary.CallbackTypes[strings.TrimSpace(cb.Type)]++
		}

		for _, step := range def.Steps {
			engine := step.Engine
			if engine == "" {
				engine = schema.EngineDocker
			}
			summary.Engines[strings.TrimSpace(engine)]++
		}
	}

	return summary
}

// Markdown renders a high-level schema reference in Markdown format.
func Markdown() string {
	var b strings.Builder

	b.WriteString("# Job Definition Schema\n\n")
	b.WriteString("This document is generated from the job definition Go structs (`pkg/jobdef`). It highlights the required sections and key fields.\n\n")

	b.WriteString("## Top-Level Fields\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `$schema` | string | optional | JSON schema reference for tooling. |\n")
	b.WriteString("| `apiVersion` | string | required | Must be `v1`. |\n")
	b.WriteString("| `kind` | string | required | Must be `Job`. |\n")
	b.WriteString("| `metadata` | object | required | Includes alias, labels, annotations. |\n")
	b.WriteString("| `trigger` | object | required | Defines how the job is invoked. |\n")
	b.WriteString("| `callbacks` | array | optional | Notification hooks executed when approval opens and after runs. |\n")
	b.WriteString("| `volumes` | array | optional | Named BYO storage sources mounted by steps. |\n")
	b.WriteString("| `steps` | array | required | Ordered list of atoms/tasks forming the DAG. |\n\n")

	b.WriteString("## Metadata\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `alias` | string | required | Unique identifier used across APIs and web UI. Case-sensitive; must not have leading or trailing whitespace. |\n")
	b.WriteString("| `namespace` | string | optional | Tenancy namespace. Defaults to `default`; DNS label (1-63 lowercase letters, digits or hyphens). New runs inherit it; moving a job preserves history and invalidates cached outputs. |\n")
	b.WriteString("| `labels` | map[string]string | optional | Attach metadata for filtering. |\n")
	b.WriteString("| `annotations` | map[string]string | optional | Free-form metadata surfaced to clients. |\n")
	b.WriteString("| `maxParallelTasks` | integer | optional | Caps concurrent runnable steps for a single job run. |\n")
	b.WriteString("| `taskTimeout` | duration | optional | Default timeout applied to each step unless overridden by runtime configuration. |\n")
	b.WriteString("| `runTimeout` | duration | optional | Maximum total wall-clock time for the job run. |\n")
	b.WriteString("| `priority` | string | optional | Run and task scheduling priority: `high`, `normal`, or `low`. Scheduling metadata excluded from the cache identity hash. |\n")
	b.WriteString("| `concurrency` | object | optional | Run-level concurrency control with `maxRuns` and `strategy` (`queue`, `replace`, `skip`, or `fail`); `strategy` defaults to `queue`. Scheduling metadata excluded from the cache identity hash. |\n")
	b.WriteString("| `rateLimits` | array[object] | optional | Shared resource budgets declared as `{resource, limit, window}`. `window` is a duration string. Scheduling metadata excluded from the cache identity hash. |\n")
	b.WriteString("| `schemaValidation` | string | optional | Runtime output validation mode: `warn` or `fail`. Empty disables validation. |\n")
	b.WriteString("| `replaySafe` | boolean | optional | Marks every step in this job as eligible for quarantined what-if replay. Recorded on each baseline task run; excluded from the cache identity hash. |\n")
	b.WriteString("| `cache` | boolean or object | optional | Job-level cache defaults; accepts `true`, `{ttl: \"24h\"}`, `{ttl: \"never\"}`, `{pinDigests: true}`, or `{chain: \"values\"}`. Step-level `cache` overrides these defaults. |\n")
	b.WriteString("| `serviceAccountName` | string | optional | Default Kubernetes ServiceAccount for Kubernetes steps. |\n")
	b.WriteString("| `podAnnotations` | map[string]string | optional | Default annotations applied to Kubernetes step pods. |\n")
	b.WriteString("| `automountServiceAccountToken` | boolean | optional | Default Kubernetes pod service-account token setting. |\n")
	b.WriteString("| `datasets` | object | optional | Freshness-driven scheduling surface: external `sources` the job's steps consume plus the `skipWhenFresh` control. See [Datasets & Freshness](#datasets--freshness). Feature-gated behind `CAESIUM_FRESHNESS_ENABLED`; scheduling metadata excluded from the cache identity hash. |\n")
	b.WriteString("| `onUpstreamHold` | string | optional | What a run does when it is admitted while a dataset one of its steps consumes is held by the data circuit breaker: `skip` (default) admits the run straight to terminal `skipped` with reason `dataset_hold:<namespace>/<name>`; `run` proceeds on the held data; `park` parks a durable `run_queue` row (`held_reason=dataset_hold`) drained by the leader-gated release drainer once blocking holds release, or force-started near `metadata.sla.completedBy` (`deadline - p95 - buffer`). See [Data Assertions & the Circuit Breaker](#data-assertions--the-circuit-breaker). Requires `CAESIUM_DATA_ASSERTIONS_ENABLED=true`; admission metadata excluded from the cache identity hash. |\n")
	b.WriteString("| `remediation` | object | optional | Opt-in to agent-in-the-loop incident remediation: `profile`, `classes`, `maxAttempts`, `autonomy`, `escalation`. See [Remediation](#remediation). Feature-gated behind `CAESIUM_AGENT_REMEDIATION_ENABLED`; policy metadata excluded from the cache identity hash. |\n\n")

	b.WriteString("## Trigger\n\n")
	b.WriteString("Supported trigger types: `cron`, `http`, `event`, `freshness`. Each type accepts a `configuration` map that is persisted verbatim, with type-specific validation. The `freshness` type is feature-gated behind `CAESIUM_FRESHNESS_ENABLED` and derives its cadence from the job's declared datasets; see [Freshness Trigger](#freshness-trigger).\n\n")
	b.WriteString("### Common Trigger Fields\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `defaultParams` | map[string]string | optional | Seeds run parameters when a trigger fires. |\n\n")
	b.WriteString("### Cron Trigger\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `cron` | string | required | POSIX cron spec (5 field). |\n")
	b.WriteString("| `timezone` | string | optional | Defaults to `UTC`. |\n\n")
	b.WriteString("### HTTP Trigger\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `path` | string | required | Webhook route suffix. Caesium serves it at `POST /v1/hooks/<path>` and normalizes legacy `/hooks/<path>` forms. |\n")
	b.WriteString("| `secret` | string | optional | Shared secret used to validate incoming webhook requests. |\n")
	b.WriteString("| `signatureScheme` | string | optional | One of `hmac-sha256`, `hmac-sha1`, `bearer`, `basic`. Defaults to `hmac-sha256` when `secret` is set. |\n")
	b.WriteString("| `signatureHeader` | string | optional | Header containing the signature or token. Default varies by scheme. |\n")
	b.WriteString("| `bitbucketPush` | object | optional | Require a signed Bitbucket push for one `edition` (`cloud` or `data-center`), `repository` and `branch`. Requires `secret`. Sets `SHA`, `BRANCH` and `REPOSITORY`. |\n")
	b.WriteString("| `paramMapping` | map[string]string | optional | Extracts JSON request-body fields into run params using simple JSONPath expressions such as `$.ref`. |\n\n")

	b.WriteString("### Event Trigger\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `events` | array[object] | required | One or more event patterns. A pattern matches when its `type`, optional `source`, and optional `filter` all match the ingested event. |\n")
	b.WriteString("| `events[].type` | string | required | Event type to match. Exact strings and glob patterns such as `webhook.*` are supported. |\n")
	b.WriteString("| `events[].source` | string | optional | Exact event source filter, such as `github` or `caesium`. |\n")
	b.WriteString("| `events[].filter` | map[string]string | optional | Content filter over event `data`. Keys are dot paths like `repository.full_name`; values are string comparisons. |\n")
	b.WriteString("| `paramMapping` | map[string]string | optional | Extracts JSON event-data fields into run params using simple JSONPath expressions such as `$.run_id`. |\n")
	b.WriteString("| `defaultParams` | map[string]string | optional | Seeds run parameters for event-triggered executions before extracted event params are merged. Values must be strings. |\n\n")
	b.WriteString("For trigger chaining, Caesium routes lifecycle events with `source: caesium` through the same event router. The scheduler-owned `_trigger_depth` run parameter tracks chain depth and is rejected when it reaches `CAESIUM_MAX_TRIGGER_DEPTH`; authors should not set or depend on `_trigger_depth` for business logic.\n\n")

	b.WriteString("### Freshness Trigger\n")
	b.WriteString("A `freshness` trigger (feature-gated behind `CAESIUM_FRESHNESS_ENABLED=true`) carries no cadence of its own — the freshness evaluator derives runs from the job's declared dataset graph. A freshness-triggered job must declare at least one consumed dataset (a step-level `datasets.consumes` entry or a `metadata.datasets.sources` entry) and at least one produced dataset with a `freshness` SLO. Because the requirement lives on the job's datasets rather than the trigger, a `freshness` trigger cannot be created through the trigger-create/update API; declare it on a job definition. See [Datasets & Freshness](#datasets--freshness).\n\n")

	b.WriteString("## Callbacks\n\n")
	b.WriteString("Currently the `notification` callback is supported. Custom handlers consume the JSON payload via the callbacks table.\n\n")

	b.WriteString("## Volumes\n\n")
	b.WriteString("Volumes are declared once at the job level and mounted by steps with `volumeMounts`.\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `name` | string | required | Unique volume name referenced by steps. |\n")
	b.WriteString("| `source` | object | optional | Single-engine shorthand. Exactly one of `source` or `sources` is required. |\n")
	b.WriteString("| `sources` | map[string]object | optional | Engine-keyed sources for portable manifests. Keys are `docker`, `podman`, or `kubernetes`. |\n")
	b.WriteString("| `accessMode` | string | optional | Kubernetes access mode (`ReadWriteOnce`, `ReadOnlyMany`, `ReadWriteMany`, `ReadWriteOncePod`). Distributed dispatch places steps that share one `ReadWriteOnce` volume on the same worker and fails the task if that worker has left the cluster. |\n\n")
	b.WriteString("Docker/Podman source kinds: `bind`, `volume`, `tmpfs`.\n")
	b.WriteString("Kubernetes source kinds: `pvc`, `claimTemplate`, `volumeSource`.\n\n")

	b.WriteString("## Steps\n\n")
	b.WriteString("Each step represents a DAG node backed by a task/atom pair. Steps default to the Docker engine when the `engine` field is omitted. When neither `next` nor `dependsOn` is provided, the importer links steps sequentially.\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `name` | string | required | Unique within the job; used for DAG references. |\n")
	b.WriteString("| `type` | string | optional | Step kind. Defaults to `task`; `branch` enables conditional fan-out. |\n")
	b.WriteString("| `engine` | string | optional | One of `docker`, `podman`, `kubernetes`. Defaults to `docker`. |\n")
	b.WriteString("| `image` | string | required | Container image reference. |\n")
	b.WriteString("| `command` | array[string] | optional | Executed command; defaults to entrypoint. |\n")
	b.WriteString("| `env` | map[string]string | optional | Environment variables passed to the runtime. `${CAESIUM_PARAM_<NAME>}` is interpolated from run parameters before hashing and container start; a missing param fails the task. |\n")
	b.WriteString("| `workdir` | string | optional | Working directory inside the container runtime. |\n")
	b.WriteString("| `mounts` | array[object] | optional | Bind mounts with `source`, `target`, and optional `readOnly`. |\n")
	b.WriteString("| `volumeMounts` | array[object] | optional | Declared volume mounts with `volume`, `path`, optional `readOnly`, and optional `subPath`. |\n")
	b.WriteString("| `nodeSelector` | map[string]string | optional | Node labels required for claiming this step in distributed mode. |\n")
	b.WriteString("| `serviceAccountName` | string | optional | Kubernetes ServiceAccount for this step's pod. |\n")
	b.WriteString("| `podAnnotations` | map[string]string | optional | Kubernetes pod annotations for this step. |\n")
	b.WriteString("| `automountServiceAccountToken` | boolean | optional | Kubernetes pod service-account token setting for this step. |\n")
	b.WriteString("| `kueue` | object | optional | Delegate this step's admission to a Kueue LocalQueue (kubernetes engine only). See [Kueue](#kueue) below. Excluded from the cache identity hash — it is scheduling metadata, not an execution input. |\n")
	b.WriteString("| `gate` | object | optional | Wait before execution for one authorized approval. Requires `type: approval`, a nonempty `approvers` list and a positive `timeout`. Optional `on_timeout` is `fail` (default) or `skip`. See [Approval gates](job-definitions.md#approval-gates). |\n")
	b.WriteString("| `rateLimit` | object | optional | Consume units from a job-level `metadata.rateLimits` resource: `{resource, units}`. Scheduling metadata excluded from the cache identity hash. |\n")
	b.WriteString("| `fanOut` | object | optional | Materialize N parallel task instances from a predecessor's `##caesium::partitions` marker. See [Fan-Out](#fan-out) below. Scheduling metadata excluded from the cache identity hash. |\n")
	b.WriteString("| `replaySafe` | boolean | optional | Marks this step as eligible for quarantined what-if replay. The effective value (`metadata.replaySafe` or this field) is recorded on the baseline task run and excluded from the cache identity hash. |\n")
	b.WriteString("| `next` | array[string] | optional | Successor steps triggered when this step completes. Accepts either a string or list in manifests. |\n")
	b.WriteString("| `dependsOn` | array[string] | optional | Predecessor steps that must complete before this step can run. |\n")
	b.WriteString("| `retries` | integer | optional | Number of retry attempts after the initial failure. |\n")
	b.WriteString("| `retryDelay` | duration | optional | Base delay between retry attempts. |\n")
	b.WriteString("| `retryBackoff` | boolean | optional | Doubles `retryDelay` for each retry attempt when enabled. |\n")
	b.WriteString("| `triggerRule` | string | optional | Upstream completion policy such as `all_success`, `all_done`, or `one_success`. |\n")
	b.WriteString("| `outputSchema` | object | optional | JSON Schema fragment describing this step's emitted outputs. |\n")
	b.WriteString("| `inputSchema` | map[string]object | optional | Required output keys per predecessor step for contract validation. |\n")
	b.WriteString("| `datasets` | object | optional | Per-step dataset surface: `consumes` (legacy dataset names or objects with `name`/`schema`) and `produces` (datasets with freshness SLOs, optional contract schemas, and optional `assertions` / `onViolation` / `release` for the data circuit breaker). See [Datasets & Freshness](#datasets--freshness). Scheduling and apply-time contract metadata are excluded from the cache identity hash. |\n")
	b.WriteString("| `cache` | boolean or object | optional | Enable task caching; accepts `true`, `false`, `{ttl: \"12h\"}`, `{ttl: \"12h\", version: 2}`, `{ttl: \"never\"}`, `{chain: \"values\"}`, `{pinDigests: true}`, or `{pinDigests: true, digestTTL: 0}`. |\n\n")

	b.WriteString("### Cache\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `ttl` | duration string or `never` | optional | Cache entry lifetime (e.g. \"24h\", \"7d\"). Defaults to CAESIUM_CACHE_TTL. The literal `never` suppresses expiry entirely (a null expiry) and overrides any inherited default — use it for a step keyed on a content fingerprint, which should not be re-executed because a wall clock moved. |\n")
	b.WriteString("| `chain` | string | optional | How predecessor identity enters this step's cache key: `transitive` (default) or `values`. See [Cache Chain](#cache-chain) below. |\n")
	b.WriteString("| `version` | integer | optional | Bump to invalidate existing cache entries without changing task definition. |\n")
	b.WriteString("| `pinDigests` | boolean | optional | Resolve each step's image tag to its content digest (`sha256:…`) and fold the digest, not the mutable tag, into the cache key. A tag that moves to new content (e.g. a re-pushed `:latest`) then produces a cache **miss** instead of serving a stale hit. Defaults to `CAESIUM_CACHE_PIN_DIGESTS`. Set at job (`metadata.cache`) or step level; a step value overrides the job default. Resolution is opt-in because it costs a registry round-trip on first sight; the resolved tag→digest mapping is cached for `digestTTL` so steady-state runs pay no network cost. |\n")
	b.WriteString("| `digestTTL` | duration string or 0 | optional | How long a resolved tag→digest mapping is reused before re-resolution (a **perf cache**). Within the window a moved tag is **not** re-detected — the prior digest is served. `0` re-resolves on every check, so a moved tag is detected immediately at the cost of a registry round-trip per check. Defaults to `CAESIUM_CACHE_DIGEST_TTL` (5m). Only meaningful with `pinDigests`. |\n\n")

	b.WriteString("### Cache Chain\n\n")
	b.WriteString("`cache.chain` selects whether a step's identity hash folds in its predecessors' identity hashes. It layers job (`metadata.cache.chain`) → step exactly like `pinDigests`, so a job-level value is the default for every step that omits it.\n\n")
	b.WriteString("| | `transitive` (default) | `values` |\n")
	b.WriteString("|---|---|---|\n")
	b.WriteString("| Predecessor identity hashes | hashed | **excluded** |\n")
	b.WriteString("| Predecessor outputs | hashed | hashed |\n")
	b.WriteString("| Everything else (image, command, env, mounts, params, partition, `version`) | hashed | hashed |\n\n")
	b.WriteString("`transitive` is byte-identical to the historical behaviour: any upstream change cascades to every downstream step. `values` means *\"my key is what I consume, not my predecessors' internal churn\"* — an upstream step whose own inputs moved (a git ref, a timestamp) no longer invalidates this step, but a changed upstream **output** still does.\n\n")
	b.WriteString("Use it when a shared upstream step's identity churns for reasons that do not change what it produces. The canonical case is a source-checkout step: its hash contains the git ref, which moves on every commit, so under `transitive` a one-line edit anywhere invalidates every downstream stack in the repo.\n\n")
	b.WriteString("**Sharp edge.** `values` is a sharper knife than the default: an upstream change that alters behaviour *without* altering its declared outputs will leave consumers cached. That is exactly the point, and exactly what will surprise someone eventually — so make the upstream step's outputs a faithful summary of what it produced (a content digest or fingerprint, not a timestamp), and prefer setting `chain` on the specific steps that need it over `metadata.cache.chain`, which hides the sharp edge behind a job-wide default. `caesium why` always names the exclusion (`predecessor hashes excluded (chain: values)`) so a skip is never unexplainable.\n\n")

	b.WriteString("### Replay Safety\n\n")
	b.WriteString("`replaySafe` is the durable operator mark required before quarantined what-if replay can re-execute a task. Set `metadata.replaySafe: true` to mark every step in the job, or `steps[].replaySafe: true` to mark a single step. Caesium records the effective value on the baseline `TaskRun` when the task runs; later applies cannot retroactively authorize an older unsafe baseline. This flag is control-plane metadata, not an execution input, so it is excluded from the cache identity hash.\n\n")

	b.WriteString("### Kueue\n\n")
	b.WriteString("`kueue` delegates a step's scheduling to [Kueue](https://kueue.sigs.k8s.io/), the Kubernetes-native job-queueing controller. Caesium does not bin-pack, prioritize, or gang-schedule — when `kueue` is set on a `kubernetes` step, Caesium stamps the `kueue.x-k8s.io/queue-name` label on the created pod and Kueue gates admission against the named LocalQueue's quota, holding the pod (via the `kueue.x-k8s.io/admission` scheduling gate its webhook injects) until capacity is available. This is only valid on the `kubernetes` engine; `docker`/`podman` reject it.\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `queueName` | string | required | The Kueue LocalQueue (in the pod's namespace) to admit through. Becomes the value of the `kueue.x-k8s.io/queue-name` label. |\n\n")
	b.WriteString("The queue is **scheduling metadata, not an execution input**, so it is excluded from the cache identity hash exactly like secrets and workload identity: two otherwise-identical tasks that differ only in queue share one cache identity, and re-queuing a task never busts its cache. Your cluster must have Kueue installed with the LocalQueue (and a backing ClusterQueue) provisioned; see [`kubernetes-deployment.md`](kubernetes-deployment.md#delegating-scheduling-to-kueue).\n\n")

	b.WriteString("### Fan-Out\n\n")
	b.WriteString("`fanOut` materializes N parallel `TaskRun` instances of this step from a predecessor's partition list. The DAG shape stays one catalog task; only the run-scoped instance count is dynamic. The partition *key*, optional `fingerprint`, and scalar attributes enter the instance cache identity; `dependsOn` and the `fanOut` block itself do not.\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `from` | string | required | Predecessor step whose `##caesium::partitions` / `##caesium::partition` markers drive expansion. |\n")
	b.WriteString("| `env` | string | optional | Injected env-var name for the partition key. Defaults to `CAESIUM_PARTITION`. May not be `CAESIUM_PARTITION_JSON` or live in the `CAESIUM_PARAM_*` / `CAESIUM_OUTPUT_*` namespaces. |\n")
	b.WriteString("| `matchFrom` | string | optional | Read scalar outputs and cache identity from the matching partition key of one direct fan-out predecessor sharing the same `from`. The whole group must finish first. Other edges still aggregate. |\n")
	b.WriteString("| `maxPartitions` | integer | required | Cap on emitted partitions (`> 0`, `<=` `CAESIUM_FANOUT_MAX_PARTITIONS`, default 1024). Overflow fails the producer; the list is never truncated. |\n")
	b.WriteString("| `maxParallel` | integer | optional | In-flight cap for this group. Orthogonal to job-level `maxParallelTasks`. |\n")
	b.WriteString("| `onEmpty` | string | optional | `skip` (default) or `fail` when the producer emits no partitions. |\n")
	b.WriteString("| `failurePolicy` | string | optional | `fail_fast` (default) or `continue` when an instance exhausts retries. |\n\n")
	b.WriteString("Each instance also receives `CAESIUM_PARTITION_JSON` carrying the normalized partition object (`{key, fingerprint, dependsOn, …scalar attributes}`). `dependsOn` is a scheduling instruction — a container must not derive data behavior from it. An array element may be a bare string (the key) or that object form.\n\n")

	b.WriteString("## Datasets & Freshness\n\n")
	b.WriteString("Freshness-driven scheduling lets a job declare the datasets its steps produce and consume, plus a freshness SLO on each output, so Caesium can derive execution from data arrival and staleness instead of a cron guess: run when upstream data has arrived and my output is stale against its SLO, don't run when nothing changed, and surface `stale-upstream` (an observable state with a reason) rather than a failed run when upstream is late. Dataset entries may also carry apply-time contract schemas for cross-job checks. The whole surface is scheduling or apply-time metadata and never enters the cache identity hash. Freshness evaluation is feature-gated behind `CAESIUM_FRESHNESS_ENABLED=true`; dataset state is exposed through the `GET /v1/datasets` REST surface and the Console freshness view.\n\n")

	b.WriteString("### Step Datasets (`steps[].datasets`)\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `consumes` | array[string or object] | optional | Dataset names this step reads. The legacy scalar form (`consumes: [orders]`) remains valid; the object form can carry the consumer's required schema. A consumed name may resolve to a dataset produced by another job; cross-job resolution is a lint/registry concern, not a single-definition error. |\n")
	b.WriteString("| `consumes[].name` | string | required with object form | Dataset identity this step reads. |\n")
	b.WriteString("| `consumes[].schema` | object | optional | JSON Schema describing what this consumer requires from the dataset, as a subset rather than a copy of the producer schema. Schemas compile under `santhosh-tekuri/jsonschema/v6`. A consumer without a declared schema participates in name-level contract edges only. |\n")
	b.WriteString("| `produces` | array[object] | optional | Datasets this step produces, each carrying freshness SLOs and optional contract schema metadata. |\n")
	b.WriteString("| `produces[].name` | string | required | Dataset identity (keyed on name in v1; namespace is reserved). |\n")
	b.WriteString("| `produces[].schema` | object | optional | Inline JSON Schema for the produced dataset. Mutually exclusive with `schemaFrom`; schemas compile under `santhosh-tekuri/jsonschema/v6`. |\n")
	b.WriteString("| `produces[].schemaFrom` | string | optional | `output` reuses this step's `outputSchema` as the dataset schema. Requires a non-empty `outputSchema` and is mutually exclusive with `schema`. |\n")
	b.WriteString("| `produces[].version` | integer | optional | Bump when an intentional dataset contract break is introduced. |\n")
	b.WriteString("| `produces[].freshness` | duration | optional | Target staleness SLO as a Go duration (e.g. `6h`) — how stale consumers tolerate this dataset being. |\n")
	b.WriteString("| `produces[].maxStaleness` | duration | optional | Hard bound; a breach emits `freshness_violated`. |\n")
	b.WriteString("| `produces[].watermark` | object | optional | `{key: <output-key>}` names the `##caesium::output` key this step emits to advance the dataset's watermark. It is an output key on the existing zero-SDK output contract, not a JSONPath. |\n")
	b.WriteString("| `produces[].assertions` | object | optional | Data-quality checks on the metrics this step self-reports with `##caesium::metrics`: `rowCount`, `nullRate`, `freshness`, and `custom[]`. See [Data Assertions & the Circuit Breaker](#data-assertions--the-circuit-breaker). Requires `CAESIUM_DATA_ASSERTIONS_ENABLED=true`. |\n")
	b.WriteString("| `produces[].onViolation` | string | optional | What a violated assertion does: `warn` (default; record it), `fail` (fail the task), or `hold` (let the task succeed and hold the dataset). Rejected unless `assertions` is declared. |\n")
	b.WriteString("| `produces[].release` | string | optional | How an active hold on this dataset ends: `auto` (default; the next clean run of the holding job releases it) or `manual` (only a human or an approved `release_hold` action does). |\n\n")

	b.WriteString("### Data Assertions & the Circuit Breaker\n")
	b.WriteString("Caesium cannot count rows: a step reports what it observed by printing one `##caesium::metrics` line on stdout, a flat JSON object, and the post-task evaluator checks it against the assertions declared on the produced dataset. The reserved key `dataset` selects the declared dataset the other keys describe; omit it when the step declares exactly one produced dataset. Every other key is a metric, and its value must be a JSON number or an RFC3339 timestamp (stored as epoch seconds); other values are dropped. Several lines merge, the last write winning per dataset and metric, and a malformed line is skipped. Samples are capped at 16 KiB per task, separately from `##caesium::output`.\n\n")
	b.WriteString("```sh\n")
	b.WriteString("echo '##caesium::metrics {\"dataset\":\"warehouse/orders\",\"rowCount\":10400,\"null_rate_customer_id\":0.001,\"max_event_time\":\"2026-07-03T01:12:00Z\"}'\n")
	b.WriteString("```\n\n")
	b.WriteString("| Assertion | Reads | Fields |\n")
	b.WriteString("|-----------|-------|--------|\n")
	b.WriteString("| `assertions.rowCount` | The metric `rowCount`, or `metric` when set. | `metric`, `min`, `max`, `deltaFromBaseline` |\n")
	b.WriteString("| `assertions.nullRate` | The metric `nullRate`, or `metric` when set. | `metric`, `min`, `max`, `deltaFromBaseline` |\n")
	b.WriteString("| `assertions.freshness` | An RFC3339 metric named by `watermark`; the lag is the evaluation time minus that value. | `watermark` (required), `maxLag` (required, a positive Go duration) |\n")
	b.WriteString("| `assertions.custom[]` | Any scalar metric the step emits. | `metric` (required), `min`, `max`, `deltaFromBaseline` |\n\n")
	b.WriteString("Each `rowCount`, `nullRate`, and `custom[]` entry needs at least one of `min`, `max`, `deltaFromBaseline`; `min` may not exceed `max`. `min` and `max` are absolute bounds and enforce from the first run. `deltaFromBaseline` is a percentage string such as `\"50%\"`: the value may differ from the median of the last `CAESIUM_BASELINE_WINDOW` (default 20) clean samples by at most that share of the median. Below `CAESIUM_BASELINE_MIN_SAMPLES` (default 5) clean samples it is recorded as `seeding` and never fails or holds. Two assertions on one dataset may not read the same metric. A declared metric the step does not emit is itself a violation (`missing`); when the marker stream was lost (unreadable log, or more than 16 KiB of samples) the result is the warn-only `unavailable` instead.\n\n")
	b.WriteString("`onViolation` chooses what a violation does. `warn` records it on the task and emits `data_violation_recorded`. `fail` fails the task, as `metadata.schemaValidation: fail` does. `hold` lets the task succeed and opens a hold on the dataset: one active hold per dataset, one `dataset_held` event and one alert for the whole hold, with later violations adding to its occurrence count. While a dataset is held, a run of any job that consumes it (`steps[].datasets.consumes`) is admitted straight to terminal `skipped` with reason `dataset_hold:<namespace>/<name>`, unless that job sets `metadata.onUpstreamHold: run` (proceed immediately) or `metadata.onUpstreamHold: park` (park a durable `run_queue` row that drains on release or force-starts near `metadata.sla.completedBy`). The hold also reports the dataset as `held` (not fresh) to freshness scheduling, and opens a `data_quality_hold` incident when `CAESIUM_AGENT_REMEDIATION_ENABLED` is on.\n\n")
	b.WriteString("A hold ends in one of three ways. With `release: auto` (the default) the next run of the holding job whose assertions all pass releases it. A human releases it with `caesium dataset release <name> --reason ...` or `POST /v1/datasets/holds/:id/release`, which are refused under `CAESIUM_AUTH_MODE=none`. An approved `release_hold` remediation action does the same through the incident pipeline. `release: manual` removes the first. Release is level-triggered: runs already skipped are not re-run.\n\n")
	b.WriteString("Replay-quarantined runs never record metrics, open a hold, or release one. A fanned step is evaluated per partition, and the partitions' verdicts collapse into the one hold. The whole surface is inert, and a manifest that declares it is refused with a message naming the variable, unless `CAESIUM_DATA_ASSERTIONS_ENABLED=true` is set in the server's environment and in the shell of `caesium job lint` and `caesium job apply`. It is post-task metadata and never enters the cache identity hash; a task served from cache evaluates nothing.\n\n")
	b.WriteString("Operator reads: `caesium dataset holds`, `caesium dataset metrics <name> --metric <metric>`, `caesium dataset release`, `caesium why <run-id> --job-id <id> --task <name>` (names the hold behind a skipped run), `GET /v1/datasets/holds`, `GET /v1/datasets/:ns/:name/metrics`, and `GET /v1/jobs/:id/runs/:run_id/assertions` (every check's outcome, passes included). A runnable example is `docs/examples/data-circuit-breaker.job.yaml`; the walkthrough is `docs/tour-data-loop.md`.\n\n")

	b.WriteString("### Source Datasets (`metadata.datasets.sources`)\n")
	b.WriteString("External datasets nobody in Caesium produces — the upstreams a consuming step depends on. A late arrival surfaces as stale-upstream rather than a failed run.\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `name` | string | required | Source dataset identity, referenced by a step's `datasets.consumes`. |\n")
	b.WriteString("| `expectedEvery` | duration | optional | Cadence expectation as a Go duration; a missed arrival surfaces as stale-upstream. |\n")
	b.WriteString("| `external` | boolean | optional | Marks the dataset as intentionally produced outside Caesium so the cross-job lint does not demand a producing job. |\n")
	b.WriteString("| `arrival` | object | optional | Binds an ingested event to a source-dataset watermark advance. |\n")
	b.WriteString("| `arrival.event.type` | string | required with `arrival.event` | Event type to match (mirrors the shipped event-trigger matcher). |\n")
	b.WriteString("| `arrival.event.filter` | map[string]string | optional | Content filter over event data. |\n")
	b.WriteString("| `arrival.watermark` | string (JSONPath) | optional | JSONPath into the event payload extracted as the new watermark value. |\n")
	b.WriteString("| `arrival.partition` | string (JSONPath) | optional | JSONPath into the event payload naming the partition this event advances. Omit it to advance the whole-dataset watermark. A resolved partition is its own watermark row and does not move the dataset-level row. |\n\n")
	b.WriteString("`metadata.datasets.skipWhenFresh` (boolean) controls P1 cron skipping: when a cron-triggered job's outputs are already fresh and its consumed watermarks are unchanged, the scheduled run is recorded as `skipped_fresh` instead of executing. It defaults to `true` whenever a job declares datasets. For a purely data-derived job, drop cron and declare `trigger: {type: freshness}` (see [Freshness Trigger](#freshness-trigger)); the evaluator owns the cadence.\n\n")

	b.WriteString("### Contract Enforcement (`CAESIUM_CONTRACT_*`)\n")
	b.WriteString("Contract enforcement is server-side apply-time metadata over the same dataset declarations. Enable it with `CAESIUM_CONTRACT_ENFORCEMENT=warn` or `fail` (`\"\"` disables graph derivation and unregisters `GET /v1/contracts/graph`). `CAESIUM_CONTRACT_DEPRECATION_WINDOW` defaults to `336h` and controls how long an acknowledged breaking digest stays in warning mode.\n\n")
	b.WriteString("Contract schemas live on `steps[].datasets`: producers use `produces[].schema` for an inline JSON Schema or `produces[].schemaFrom: output` to reuse the step `outputSchema`; consumers may use the object form `consumes: [{name, schema}]` for the subset they require. Scalar consumes remain valid and create name-level edges only.\n\n")
	b.WriteString("In `fail` mode, `POST /v1/jobdefs/apply` returns HTTP 409 for breaking findings scoped to the incoming apply. A pre-existing break between other jobs does not block an unrelated apply, and producer plus consumer migrations applied in the same batch pass without an acknowledgement. To declare an intentional break, run `caesium job apply --allow-breaking dataset=<name> --reason ...`; the server records a digest-scoped acknowledgement, warns during the deprecation window, and re-blocks after expiry because every check evaluates the window at check time.\n\n")
	b.WriteString("Operator reads: `caesium contract graph [--dataset ns/name] [--json]`, `caesium contract check --path jobs/ [--json]`, `caesium job lint --server`, and `GET /v1/contracts/graph`. The Console `/contracts` view renders the graph, and JobDefs diff surfaces `contractFindings` as badges with ack-reason gating before apply.\n\n")

	b.WriteString("## Remediation\n\n")
	b.WriteString("`metadata.remediation` opts a job into agent-in-the-loop incident remediation: when a run fails, Caesium opens an incident, classifies the failure, and lets a bounded, server-enforced policy retry, snooze, patch, or escalate — with tier-3 actions always gated behind a human approval. The block is policy metadata enforced server-side by the incident manager and executor; it never participates in step-execution cache identity. It requires `CAESIUM_AGENT_REMEDIATION_ENABLED=true` and an active auth mode on the server.\n\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `profile` | string | required | Names a server-side `AgentProfile` (managed via `/v1/agentprofiles`). Offline `caesium job lint` cannot verify the reference and emits a scope note; server-side lint (`POST /v1/jobdefs/lint`) and the apply transaction verify it. |\n")
	b.WriteString("| `classes` | array[string] | required | Failure classes this policy applies to (at least one). One or more of `transient_infra`, `schema_violation`, `sla_risk`, `data_unavailable`, `auth_failure`, `oom`, `quota`, `data_quality_hold`, `unknown`. |\n")
	b.WriteString("| `maxAttempts` | integer | optional | Bounds remediation attempts before an incident force-escalates. Must be `>= 0`. |\n")
	b.WriteString("| `autonomy` | object | optional | Tiered-autonomy policy (below). |\n")
	b.WriteString("| `escalation` | object | optional | Forced hand-off when remediation does not resolve the incident in time. |\n\n")

	b.WriteString("### Autonomy (`metadata.remediation.autonomy`)\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `allow` | array[string] | optional | Actions permitted to run without a human, subject to each action's own tier — a tier-3 action always creates an ApprovalRequest regardless of `allow`. |\n")
	b.WriteString("| `paramOverrides` | map[string]array[string] | optional | Whitelists `rerun_with_params` values per key; every key must name an existing `trigger.defaultParams` entry. |\n")
	b.WriteString("| `perClass` | map[string]object | optional | Narrows this policy for one failure class. Keys are failure-class names; each value takes `allow`, `paramOverrides`, and `requireApproval`. |\n")
	b.WriteString("| `requireApproval` | array[string] | optional | Actions that must create an ApprovalRequest for this job even when their default tier would otherwise permit autonomous execution. |\n\n")
	b.WriteString("Remediation action names accepted in `allow`, `perClass[].allow`, `perClass[].requireApproval`, and `requireApproval`: `auto_retry_backoff`, `snooze_until_cron`, `snooze_retry`, `retry_from_failure`, `retry_callbacks`, `notify`, `quarantine_replay`, `rerun_with_params`, `pause_job`, `unpause_job`, `clear_cache_entry`, `suppress_downstream_alerts`, `extend_sla_once`, `release_hold`, `skip_task`, `override_schema_gate`, `apply_jobdef_patch`, `escalate`.\n\n")

	b.WriteString("### Per-class narrowing (`metadata.remediation.autonomy.perClass.<class>`)\n")
	b.WriteString("A per-class block is a CONSTRAINT, never a grant: the server merges it over the resolved policy (the job block over its AgentProfile playbook) before deciding an action's tier, and it may only remove permissions relative to both. Merge rule:\n\n")
	b.WriteString("| Field | Merge |\n")
	b.WriteString("|-------|-------|\n")
	b.WriteString("| `allow` | Intersection. An action must be permitted by the surrounding policy AND named here. When the surrounding `allow` is absent (tier defaults apply), only tier 0/1 actions survive the intersection, so a class block can never grant a tier-2 action. |\n")
	b.WriteString("| `requireApproval` | Union. Gates are additive; a class block can force more actions through a human, never fewer. |\n")
	b.WriteString("| `paramOverrides` | Most restrictive. Only keys present in both survive, and only the values both permit; an absent surrounding whitelist still denies every key. |\n\n")
	b.WriteString("Anything a class block does not mention is inherited unchanged, and a failure class with no entry uses the surrounding policy as-is. Unknown class keys are rejected by `caesium job lint`.\n\n")
	b.WriteString("An omitted list and an explicitly empty one are DIFFERENT policies, at both levels. Omitting `allow` leaves autonomy unconfigured, so each action's own tier decides; writing `allow: []` configures an allow-list that grants nothing. Both survive `caesium job apply` intact, so `perClass.<class>.allow: []` is the way to say \"this failure class gets no autonomous action at all\".\n\n")

	b.WriteString("### Escalation (`metadata.remediation.escalation`)\n")
	b.WriteString("| Field | Type | Required | Notes |\n")
	b.WriteString("|-------|------|----------|-------|\n")
	b.WriteString("| `channel` | string | optional | Names a server-side NotificationChannel to force-escalate to. |\n")
	b.WriteString("| `after` | duration | optional | Wall-clock cap as a Go duration before the incident is force-escalated. At least one of `channel`/`after` is required when `escalation` is set. |\n\n")

	b.WriteString("## Secret References\n\n")
	b.WriteString("Use `secret://` URIs for sensitive values. Supported providers: `env`, `k8s`, `vault`. See `docs/job-definitions.md` for details.\n")

	return b.String()
}

// RenderSummaryMarkdown converts a Summary into Markdown output.
func RenderSummaryMarkdown(summary Summary) string {
	var b strings.Builder

	b.WriteString("# Job Definition Conformance Report\n\n")
	fmt.Fprintf(&b, "Total definitions: **%d**\n\n", summary.Total)

	if len(summary.MissingAliases) > 0 {
		sorted := slices.Clone(summary.MissingAliases)
		slices.Sort(sorted)
		b.WriteString("## Missing Aliases\n\n")
		for _, entry := range sorted {
			fmt.Fprintf(&b, "- %s\n", entry)
		}
		b.WriteString("\n")
	}

	if len(summary.TriggerTypes) > 0 {
		b.WriteString("## Trigger Types\n\n")
		writeCountTable(&b, summary.TriggerTypes)
	}

	if len(summary.Engines) > 0 {
		b.WriteString("## Step Engines\n\n")
		writeCountTable(&b, summary.Engines)
	}

	if len(summary.CallbackTypes) > 0 {
		b.WriteString("## Callback Types\n\n")
		writeCountTable(&b, summary.CallbackTypes)
	}

	return b.String()
}

func writeCountTable(b *strings.Builder, counts map[string]int) {
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	b.WriteString("| Value | Count |\n")
	b.WriteString("|-------|-------|\n")
	for _, key := range keys {
		fmt.Fprintf(b, "| %s | %d |\n", key, counts[key])
	}
	b.WriteString("\n")
}
