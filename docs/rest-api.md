# REST API

The server listens on port `8080` and serves the REST API, the embedded
console, `/metrics`, and an SSE event stream from one process. This page is
the endpoint map; the route bindings in `api/rest/bind/bind.go` are the
source of truth, and `caesium --help` is the quickest way to discover the CLI
verb that wraps each one. Paths below are under `/v1` unless shown otherwise.

## Authentication

With `CAESIUM_AUTH_MODE=none` (the default) every endpoint is open. With
`CAESIUM_AUTH_MODE=api-key` the REST API, `/metrics`, and the console require a
bearer API key or a browser session; webhook delivery keeps using per-trigger
signature configuration rather than bearer tokens. Native OIDC, SAML, and LDAP
sign-in can be enabled alongside API keys; see
[identity-and-access.md](identity-and-access.md).

When `CAESIUM_AUTH_MODE=api-key`, also set `CAESIUM_AUTH_KEY_HASH_SECRET` to a
long random server-side secret. New and rotated API keys are stored as
HMAC-SHA256 hashes derived from that secret. Legacy unkeyed SHA-256 hashes keep
validating after an upgrade so the change can roll out safely, but rotate those
keys so the database no longer contains them.

For the auth management CLI, supply credentials through `CAESIUM_API_KEY`. The
`--api-key` flag works but is visible in process listings.

A refused credential gets `401` with a plain message, except one refusal that
explains itself: a session or user-bound key whose user's SSO groups are past
`CAESIUM_AUTH_GROUP_MAX_STALENESS` and could not be refreshed answers
`401 {"message": "...", "reason": "stale_groups"}` until the user signs in
again (see [group refresh](identity-and-access.md#group-refresh)).

| Endpoint | Purpose |
| --- | --- |
| `GET /auth/status` | Report the API-key and SSO methods available, so the console knows whether to show a login. |
| `GET /auth/whoami` | Return the current API-key or session principal: `role` and `cluster_role` (the role at `*`), `grants` (namespace → role) and `namespaces` (`["*"]` with a cluster grant), plus the CSRF token cookie sessions must send on unsafe requests. |
| `POST /auth/logout` | Revoke the credential that authenticated the request: the browser session, or a user-bound key (`csk_user_…`) presented as the bearer (any cookie sent alongside is left alone). A plain API key is never revoked (an audited no-op). |
| `GET /auth/cli/start`, `GET /auth/cli/finish`, `POST /auth/cli/authorize`, `POST /auth/cli/exchange` | `caesium login`. `start` (public: `state`, S256 `challenge`, `port` 1024-65535 or `mode=manual`, optional `hostname`) stores a five-minute transaction and redirects to `finish`, the signed-in browser's confirmation page, which mints nothing. `authorize {state}` (cookie session + CSRF only; `409` when repeated) issues a 60-second one-time code. `exchange {code, code_verifier}` (public, IP-limited, `401` for every refusal) mints the user-bound key and returns it once. See [identity-and-access.md](identity-and-access.md#cli-login). |
| `GET /v1/auth/keys`, `POST /v1/auth/keys` | List and create API keys. The create body's `namespaces` confines the key (omitted: cluster-wide); the caller needs admin in every one. A `scope.jobs` that names no job (`[]`, or only blank aliases) is `400` for every caller, cluster admins included: such a key used to be minted unscoped. A `scope.agent` without an `incident_id` is `400` too. A namespace admin's list holds only keys confined to its namespaces; a cluster admin's also holds user-bound keys (with `user_id`). See [identity-and-access.md](identity-and-access.md#api-keys-and-cli-login). |
| `POST /v1/auth/keys/:id/revoke`, `POST /v1/auth/keys/:id/rotate` | Revoke or rotate a key; needs admin in every namespace the key is confined to (admin at `*` for a user-bound key). A rotation keeps the key's role, scope, namespaces and expiry; a user-bound key is never rotated (`409`). See [identity-and-access.md](identity-and-access.md#user-bound-keys). |
| `GET /v1/auth/audit` | Query the audit log. `?namespace=` filters on the row's namespace (a namespace or `*`) and is what the request is authorised on; omitted means all rows (cluster admin). |
| `GET /v1/auth/policy` | Cluster admin. The effective access policy with `revision`, `source`, `loaded_at`, `default_role`, `last_reload` and `warnings`. See [identity-and-access.md](identity-and-access.md#rest-api). |
| `GET /v1/auth/namespaces` | Cluster viewer. The declared namespaces with their Kubernetes target, secret allow-list and quota, plus the policy `source`, `revision` and `last_reload`; never bindings, groups or emails. A namespace-confined or job-scoped key gets `403`. See [identity-and-access.md](identity-and-access.md#rest-api). |
| `POST /v1/auth/policy/reload` | Cluster admin. Reload the access policy file on the serving node: `200` (swapped or unchanged), `422` (invalid file, last good revision retained), `409` (no policy file configured). |
| `GET /v1/auth/users`, `GET /v1/auth/users/:id` | Cluster admin. List users (`?issuer=`, `?email=`, `?disabled=`, `?limit=`, `?offset=`; total and next offset in `X-Caesium-Total-Count` / `X-Caesium-Next-Offset`) or show one with its active sessions and user-bound keys. See [identity-and-access.md](identity-and-access.md#user-administration). |
| `POST /v1/auth/users/:id/disable`, `POST /v1/auth/users/:id/enable` | Cluster admin. Disable a user (revokes all its sessions and user-bound keys in the same transaction; `409` for the caller's own user) or enable it (revoked sessions and keys stay revoked). Repeats answer `200` with `"changed": false`. |
| `POST /v1/auth/users/:id/sessions/revoke` | Cluster admin. Revoke every session and user-bound key of a user ("log out everywhere"). |
| `GET /v1/auth/sessions` | Cluster admin. Active sessions, newest first; `?user_id=` narrows to one user. Paged like `GET /v1/auth/users`. |

## Jobs, runs, and definitions

| Endpoint | Purpose |
| --- | --- |
| `GET /health` | Health check (no prefix). |
| `GET /metrics` | Prometheus metrics (no prefix; viewer role required when API-key auth is on). |
| `GET /jobs`, `POST /jobs`, `GET /jobs/:id`, `DELETE /jobs/:id` | List, create, read, delete jobs. The list includes each job's recent runs. `GET /jobs?namespace=<ns>` narrows the list to one namespace within the caller's own: a namespace the caller cannot read is an empty `200` (never `403`), `*` or an omitted value does not narrow, and a malformed value is `400`. |
| `GET /jobs/:id/manifest` | The job's YAML as the server holds it. For a namespace-confined or job-scoped reader, a trigger the job shares with a job it cannot read has its configuration replaced by a `redacted` marker ([identity-and-access.md](identity-and-access.md#confined-job-writes-and-trigger-tenancy)). |
| `GET /jobs/:id/tasks`, `GET /jobs/:id/dag` | Persisted task definitions and the DAG's nodes and edges. |
| `GET /jobs/:id/topology`, `GET /jobs/:id/topology/history` | The current DAG snapshot and its append-only history. A namespace-confined reader sees only snapshots written in namespaces it may read ([identity-and-access.md](identity-and-access.md#collections-and-history-under-a-job)). |
| `POST /jobs/:id/run` | Start a run. The `202` body's `outcome` is `created`, `queued`, or `skipped`; an `Idempotency-Key` header makes retries safe. A start parked by its namespace's run quota is `queued` with `reason: namespace_quota`. See [job-definitions.md](job-definitions.md#starting-runs-from-other-systems-outcomes-and-idempotency) and [identity-and-access.md](identity-and-access.md#run-quotas). |
| `PUT /jobs/:id/pause`, `PUT /jobs/:id/unpause` | Suspend or resume scheduling without deleting the job. |
| `GET /jobs/:id/queue`, `DELETE /jobs/:id/queue/:queue_id` | Inspect or drop queued runs: under a `queue` concurrency strategy, or parked by the namespace run quota (`held_reason: namespace_quota`). A confined caller sees only rows queued in namespaces it may read, and drops one only with `operator` in the namespace it was queued in. |
| `GET /jobs/:id/runs`, `GET /jobs/:id/runs/:run_id` | List runs; read one run with its tasks. |
| `GET /jobs/:id/runs/:run_id/logs?task_id=<task-id>` | Stream or fetch task logs. |
| `POST /jobs/:id/runs/:run_id/retry` | Retry a failed run, preserving succeeded and cached tasks. A run left in a namespace its job has since moved out of answers `409` with `error: namespace_moved`, `run_namespace` and `job_namespace`; replay it instead. At the namespace's run quota it answers `409 namespace_quota` with `Retry-After`. |
| `POST /jobs/:id/runs/:run_id/cancel` | Cancel one running run (`caesium run cancel`). Needs `operator` in the job's current namespace and the run's persisted namespace. `200` returns the run, now `cancelled`. A run that is not running answers `409` with `error: run_not_running` and is left unchanged. A run that is not this job's is `404`. Finished tasks keep their logs and outcomes; unfinished tasks, including cleanup steps a tolerant trigger rule would run after a failure, are cancelled with the run. `CAESIUM_TASK_FAILURE_POLICY` is unchanged. |
| `POST /jobs/:id/runs/:run_id/tasks/:task_id/partitions/:index/retry` | Retry one partition of a fanned-out task. Refused with the same `409 namespace_moved` and `409 namespace_quota` as a run retry. |
| `GET /jobs/:id/runs/:run_id/tasks/:task_id/partitions` | List a fanned-out task's partitions. |
| `POST /jobs/:id/runs/:run_id/callbacks/retry` | Retry failed callbacks. |
| `POST /jobdefs/apply`, `POST /jobdefs/diff`, `POST /jobdefs/lint` | Apply, diff, or lint manifests against the server's catalog. With a policy file loaded, lint and apply reject undeclared namespaces. The diff response lists the `namespaces` an apply would touch. Lint and diff answer a namespace-confined caller from its own namespaces only ([identity-and-access.md](identity-and-access.md#route-classes-and-enforcement)). Lint reports, and diff rejects with 400, each `secret://` reference its namespace's `secrets.allow` rules deny, redacted ([Scoped secrets](identity-and-access.md#scoped-secrets)); apply does not check them. A confined writer's apply is one transaction (definitions and prune), prunes only its own namespaces, and gets contract findings about other namespaces' jobs only as `withheld_findings` / `withheld_contract_warnings` counts. Apply, `POST /jobs` and `PATCH /triggers/:id` enforce trigger tenancy: 403 for a confined writer whose trigger or webhook path also serves a job outside its reach, and, with a policy file, 409 when a webhook path would be subscribed from a second namespace ([identity-and-access.md](identity-and-access.md#confined-job-writes-and-trigger-tenancy)); server lint reports both. |
| `GET /triggers`, `POST /triggers`, `GET /triggers/:id`, `PATCH /triggers/:id` | Manage triggers. `GET /triggers?namespace=<ns>` lists the triggers that serve a live job in that namespace, with the same narrowing rules as `GET /jobs`. |
| `POST /triggers/:id/fire` | Fire a trigger manually with optional params. Needs runner in every namespace of the trigger's jobs; a confined caller fires only the jobs still in its scope, re-checked at each run's admission ([identity-and-access.md](identity-and-access.md#event-ingest-manual-fire-and-the-shared-secrets)). |
| `GET /triggers/:id/events` | Events matched by an event trigger. |
| `GET /atoms`, `POST /atoms`, `GET /atoms/:id`, `DELETE /atoms/:id` | The container specs steps resolve to. |

## Backfills, cache, and events

| Endpoint | Purpose |
| --- | --- |
| `POST /jobs/:id/backfill`, `GET /jobs/:id/backfills`, `GET /jobs/:id/backfills/:backfill_id` | Start, list, and read backfills. See [backfill.md](backfill.md). |
| `PUT /jobs/:id/backfills/:backfill_id/cancel` | Cancel a backfill. |
| `GET /jobs/:id/cache`, `DELETE /jobs/:id/cache`, `DELETE /jobs/:id/cache/:task_name` | Inspect or invalidate a job's task cache. See [job-definitions.md](job-definitions.md#caching). |
| `POST /cache/prune` | Prune expired cache entries. |
| `GET /events` | Subscribe to lifecycle events over SSE. A namespace-confined caller receives only run and task events of its namespaces' runs (see [identity-and-access.md](identity-and-access.md#collections-and-history-under-a-job)). |
| `POST /events`, `GET /events/ingested` | Ingest an external event for event triggers; list ingested events. Ingest delivers only to jobs inside the caller's runner scope and reports `delivered`, `skipped` and `skipped_namespaces` ([identity-and-access.md](identity-and-access.md#event-ingest-manual-fire-and-the-shared-secrets)). |
| `POST /hooks/*` | Webhook receiver for HTTP triggers. |

## Task approvals

`GET /v1/task-approvals` returns an array ordered by expiry. Each item has
`gate_id`, `job_id`, `run_id`, `task_id`, `task_name`, `namespace`,
`approvers`, `expires_at` (RFC 3339) and `can_decide`. The authenticated
viewer must be able to see both the job and the run. A job-scoped key sees
only matching aliases.

Send `{"gate_id":"<UUID from the feed>"}` as JSON to either
`POST /v1/jobs/:id/runs/:run_id/tasks/:task_id/approve` or
`POST /v1/jobs/:id/runs/:run_id/tasks/:task_id/reject`. The task ID is the
catalog task ID. A successful decision returns `204`. A stale, expired or
already decided gate returns `409`. An operator outside the
[approver list](job-definitions.md#approval-gates) receives `403`.
The executor observes the decision on its next poll. Run detail records
`gate_expires_at`, `gate_decision`, `gate_decided_at` and, for an explicit
decision, `gate_actor` (the deciding user or key ID).

## Run queries and receipts

These back the investigation verbs described in
[design/data-plane-memory.md](design/data-plane-memory.md).

| Endpoint | Purpose |
| --- | --- |
| `GET /jobs/:id/runs/:run_id/why` | Why a task ran, was skipped, or failed (`caesium why`). A failed task carries `failureClass` (`config`, `oom`, `schema_violation`, …, from the incident classifier; omitted for the unknown class), as does a fanned group's `firstFailure`; the field is part of the stable response contract, and new classes may be added. A task that did not run has verdict `SKIPPED` and a `skipReason`. When a dataset hold gated its run (or `metadata.onUpstreamHold: run` admitted it past one) `trigger.hold` lists every hold as `{holdId, datasetNamespace, dataset, openedAt, heldSinceRunId, violations[{metric, assertion, observed, bound, boundWithheld}], detail}` and the summary reads `SKIPPED — dataset <ns>/<name> held since run <id> (assertion <metric>.<kind>: observed <v> vs bound <b>; hold <id>)`. It is recorded when the run is skipped, so a later repeat breach or release does not change it. A namespace-confined caller gets `heldSinceRunId` and `violations` only for runs in namespaces it may read; otherwise `detail` is `withheld` ([job-definitions.md](job-definitions.md#explaining-a-skipped-task)). |
| `GET /jobs/:id/blame` | Which change broke the job (`caesium blame`), computed over the DAG snapshots the caller may read. The result's `coverage` is `topology+image+command+step-spec`; each task and edge row carries the introducing snapshot's `snapshot_id`, `introducing_commit`, `author` and `ref` (the last two omitted for snapshots written before they were captured), and each task's `element.behavior` holds its step-level spec (`env` values are digests or `secret://` references). |
| `GET /jobs/:id/runs/diff` | Compare two runs (`caesium run diff`). |
| `POST /jobs/:id/runs/:run_id/replay` | Start a quarantined replay (`caesium run replay`). Local Docker or Podman and distributed execution both re-execute changed steps from the baseline descriptor. Quarantine still suppresses cache publication, callbacks, lineage, and production metrics. Refused with 422 when the job namespace's `secrets.allow` rules deny a step's `secret://` reference, and with `409 namespace_quota` (`Retry-After`) when a replay that would execute finds its namespace at its run quota. |
| `GET /jobs/:id/runs/:run_id/tasks/:task/descriptor` | The recorded execution descriptor `caesium reproduce` rebuilds from. |
| `GET /jobs/:id/runs/:run_id/receipt`, `POST /jobs/:id/runs/:run_id/receipt/verify` | Fetch and verify a receipt (`caesium receipt get`, `caesium verify`). Verify compares the committed receipt with the run's current task rows. Drift kinds include `image_changed` and `command_changed` (the literal image reference and command on the task row; distinct from `image_digest_mismatch`), plus `manifest_changed`, `git_commit_changed`, and the digest and identity kinds. Each task of a newly built receipt records `command`. That field is not part of the receipt digest, so an older receipt that omits it does not report a false command drift. A definition re-apply does not mutate a completed run's task rows. |
| `GET /lineage/impact` | Cross-job lineage impact. See [open-lineage.md](open-lineage.md). Redacted for a namespace-confined caller ([identity-and-access.md](identity-and-access.md#cross-namespace-aggregates)). |
| `GET /contracts/graph` | The cross-job contract graph (`caesium contract graph`). Redacted for a namespace-confined caller ([identity-and-access.md](identity-and-access.md#cross-namespace-aggregates)). |

## Datasets, incidents, and the agent runtime

| Endpoint | Purpose |
| --- | --- |
| `GET /datasets`, `GET /datasets/:ns/:name`, `GET /datasets/:ns/:name/derivations`, `POST /datasets/:ns/:name/advance` | Dataset freshness state, derivation history, and watermark advance. Always registered; the freshness evaluator that populates them runs when `CAESIUM_FRESHNESS_ENABLED=true`. A namespace-confined caller sees a dataset through its declared producers' namespaces ([Datasets](identity-and-access.md#datasets)). |
| `GET /datasets/:ns/:name/metrics`, `GET /datasets/holds`, `POST /datasets/holds/:id/release` | Recorded `##caesium::metrics` samples and the holds raised by the data circuit breaker. Registered only when `CAESIUM_DATA_ASSERTIONS_ENABLED=true`; otherwise these paths return 404. The same producer-namespace rules apply. A hold's `impact` is left out for a namespace-confined caller; each of its nodes names its owners in `job_namespace` and `run_namespace`. |
| `GET /jobs/:id/runs/:run_id/assertions` | The outcome of every declared data-assertion check of every task instance of a run, passes included, as the evaluator decided at the time: per instance `verdict`, `cache_hit`, and `results[]` (`outcome`, `disposition`, `observed`, `bound`, baseline evidence). Registered only when `CAESIUM_DATA_ASSERTIONS_ENABLED=true`. A namespace-confined caller receives baseline evidence only for baselines computed over the run's own namespace ([job-definitions.md](job-definitions.md#reading-a-runs-assertion-results)). |
| `GET /incidents`, `GET /incidents/:id` | Incidents opened by the remediation runtime. Gated by `CAESIUM_AGENT_REMEDIATION_ENABLED`. `GET /incidents?namespace=<ns>` narrows the feed and its `total` with the same rules as `GET /jobs`. With `CAESIUM_DATA_ASSERTIONS_ENABLED` too, each dataset hold opens one `data_quality_hold` incident in the producing job's namespace. A green run does not close it; the hold's release does, and the leader also converges these incidents on hold state every `CAESIUM_AGENT_HOLD_RECONCILE_INTERVAL` (default 30s), so a lost event cannot strand one. Its `evidence` carries the hold id, the dataset, the violations with their baseline, and the impact cone, in which a node owned by another namespace appears only as `{id, kind: "external", depth}`. |
| `POST /incidents/:id/approvals/:approval_id/approve`, `…/reject` | Decide a tier-3 approval. An approved `release_hold` releases the dataset through the service behind `POST /datasets/holds/:id/release`, recording the decider as `released_by`. The action does not close the incident; the release does. An approved `apply_jobdef_patch` records its outcome on the action's `result`: `route` is `direct` (applied), `git_pr` (`pr_url`, `pr_number`, `pr_branch`, `repo`, `base`, `path`, `baseline`), or `escalate` (`degrade` and `reason` say why, and `pr_branch` names a branch a failed route left behind). Each carries `diff`, an object whose `diff` is a unified diff of the server's copy of the job against the proposal, and whose `empty` says the two are identical. On `git_pr` it says so in the pull request instead when they match, and `empty` is false. Until the decision, a proposed patch's `result` is a preview with `preview: true`, the expected `route`, `diff` as text, and, for a job with git provenance, the `baseline` the route holds the manifest to. `POST /agent/incidents/:id/actions` does not return the preview to the agent. See [Pull requests for agent patches](job-definitions.md#pull-requests-for-agent-patches). |
| `GET /agent/incidents/:id/bundle`, `GET /agent/incidents/:id/context/*`, `POST /agent/incidents/:id/actions`, `POST /agent/incidents/:id/notes`, `POST /agent/incidents/:id/mcp` | The scoped surface the agent runtime uses, confined to the incident's namespace (see [identity-and-access.md](identity-and-access.md#incidents-and-agent-sessions)). See [design/agent-in-the-loop.md](design/agent-in-the-loop.md). For a `data_quality_hold` incident the bundle gains `data_quality`, and `GET …/context/metrics[?metric=<name>]` returns `{"series": [{"metric", "samples": [{"value", "violated", "run_id", "recorded_at"}]}]}` for the incident's own dataset, oldest first, with the last 200 samples of the named metric or of each violated one. It answers 404 for an incident of any other class. MCP `get_context` takes `kind: "metrics"` and `metric`. |
| `GET /agentprofiles`, `POST /agentprofiles`, `GET /agentprofiles/:id`, `PATCH /agentprofiles/:id`, `DELETE /agentprofiles/:id` | Agent profiles referenced by `metadata.remediation`. Carries a tenancy `namespace` (see below). |
| `GET /notifications/channels`, `GET /notifications/policies` (plus create, read, patch, delete) | Notification channels and policies. Both carry a tenancy `namespace` (see below); a policy may reference only a channel in its own namespace or `*`, on create and on a `channel_id` patch (400 otherwise). |

Agent profiles, notification channels, and notification policies are shared
objects with a tenancy `namespace`, returned on every read. A create body may
set it: omitted or blank means `default`, `*` makes the object cluster-shared,
and anything else must be a DNS label (400 otherwise). The namespace is
create-only: a `PATCH` may omit it or echo the stored value, but a `PATCH` that
changes it returns 400 with `namespace is create-only; delete and recreate the
object to move it`, and nothing in that patch is written. Moving an object is
delete + create. With a policy file loaded, a create in a namespace the file
does not declare returns 400 `namespace "<name>" is not declared in the access
policy`. For a namespace-confined caller the lists return its namespaces'
objects plus the `*` ones, and writes need operator in the object's namespace
(at `*` for a `*` object). Names are unique across namespaces: a create or
rename onto a taken name returns 409 `conflict`, and a delete releases the
name (a name may not contain `~deleted~`, which marks deleted objects).
While a policy file is loaded, a policy delivers only events its own namespace
owns (a `*` policy delivers all); with none, routing is unchanged. See the
identity-and-access guide's Shared objects section.

## System and operator surfaces

| Endpoint | Purpose |
| --- | --- |
| `GET /stats`, `GET /stats/summary` | Aggregated job and run statistics. |
| `GET /system/features` | Which feature gates are enabled on this server. |
| `GET /system/nodes`, `DELETE /system/nodes/:id` | Cluster membership; remove a stale dqlite member. |
| `GET /nodes/:address/workers` | Worker state for one node. |

Two debugging surfaces in the console are gated behind environment variables
because they expose the server's internals and are not default public APIs.

| Surface | Enable with | Endpoints |
| --- | --- | --- |
| Server log console | `CAESIUM_LOG_CONSOLE_ENABLED=true` | `GET /logs/stream`, `GET /logs/level`, `PUT /logs/level` |
| Database console | `CAESIUM_DATABASE_CONSOLE_ENABLED=true` | `GET /database/schema`, `POST /database/query` |
