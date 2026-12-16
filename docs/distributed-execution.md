# Distributed Execution

This guide covers runtime configuration, rollout, and troubleshooting for parallel job execution in Caesium.

## Execution Modes

- `local`: leader node builds the run DAG and executes tasks locally.
- `distributed`: leader node builds/enqueues the run DAG; worker loops on all nodes claim and execute tasks.

`CAESIUM_EXECUTION_MODE` defaults to `local`. Use `distributed` only after all nodes are on a build that supports distributed claims.

## Configuration Reference

| Variable | Default | Purpose |
| --- | --- | --- |
| `CAESIUM_MAX_PARALLEL_TASKS` | `runtime.NumCPU()` | Max local task concurrency within a job run (`local` mode). |
| `CAESIUM_TASK_FAILURE_POLICY` | `halt` | What a task failure does to the rest of the run. `halt` stops admitting new work: every not-yet-started step with the default `all_success` trigger rule is skipped (`run halted after task "<name>" failed`); started work finishes; steps with a failure-tolerant rule (`all_done`, `always`, `one_success`, `all_failed`) still run when their rule is satisfied. `continue` admits everything and skips only the failed step's `all_success` descendants. Identical on both executors; the run ends `failed` either way. See `job-definitions.md`. |
| `CAESIUM_TASK_TIMEOUT` | `0` | Per-task timeout (`0` disables timeout). |
| `CAESIUM_EXECUTION_MODE` | `local` | `local` or `distributed` execution model. |
| `CAESIUM_CANCEL_RECONCILE_INTERVAL` | `15s` | How often a node re-checks its in-flight local runs against their stored status and stops the containers of any that are already `cancelled`. `0` disables the sweep. |
| `CAESIUM_WORKER_ENABLED` | `true` | Enables distributed worker loop on this node. |
| `CAESIUM_WORKER_POOL_SIZE` | `4` | Max concurrent claimed tasks per node. |
| `CAESIUM_WORKER_POLL_INTERVAL` | `15s` | Fallback poll cadence for new claimable tasks. Distributed wakeups should handle normal claim latency. |
| `CAESIUM_WORKER_RECLAIM_INTERVAL` | `30s` | Minimum interval between expired-lease reclaim attempts. |
| `CAESIUM_WORKER_LEASE_TTL` | `5m` | Lease duration for claimed tasks before reclaim; also caps each finished completion report during owner recovery (default `5m`). |
| `CAESIUM_DATABASE_MAX_OPEN_CONNS` | `4` | Max SQL connections per node for dqlite/PostgreSQL. |
| `CAESIUM_DATABASE_MAX_IDLE_CONNS` | `2` | Max idle SQL connections per node for dqlite/PostgreSQL. |
| `CAESIUM_DATABASE_SHARDS` | `1` | Number of dqlite hot write shards. Values greater than `1` are Phase 4 horizontal-scaling mode and require the internal dqlite backend. |
| `CAESIUM_DATABASE_VOTERS` | `3` | Target dqlite voter count. Must be odd and at least 3. |
| `CAESIUM_DATABASE_STANDBYS` | `3` | Target dqlite standby count for failover headroom. Extra nodes settle as spares. |
| `CAESIUM_DATABASE_BOOTSTRAP_PEERS` | `""` | Other members this node would have (`host:port,...`). Only read when the data directory is empty and `CAESIUM_DATABASE_NODES` is empty: the node probes these addresses for up to 10 s and joins their cluster as a new member if any answers, instead of bootstrapping a new cluster. The Helm chart sets it for ordinal 0. See [Kubernetes deployment](kubernetes-deployment.md#replacing-a-member-whose-volume-was-lost). |
| `CAESIUM_DATABASE_SNAPSHOT_THRESHOLD` | `1024` | Raft log entries between dqlite snapshots. Each snapshot writes a full copy of the database to disk. See [Raft log retention](#raft-log-retention). |
| `CAESIUM_DATABASE_SNAPSHOT_TRAILING` | `2048` | Raft log entries each node keeps, in memory and on disk, behind its latest snapshot. Must be at least 4 and at least `CAESIUM_DATABASE_SNAPSHOT_THRESHOLD`. See [Raft log retention](#raft-log-retention). |
| `CAESIUM_INTERNAL_WAKEUP_TOKEN` | `""` | Shared bearer token required for cross-node wakeups via `POST /internal/wakeup`. |
| `CAESIUM_WAKEUP_FANOUT_MODE` | `full` | Wakeup fanout strategy: `full` for every peer, or `gossip` for large clusters. |
| `CAESIUM_NODE_ADDRESS` | `127.0.0.1:9001` | Logical node identity written to `task_runs.claimed_by`. |
| `CAESIUM_NODE_LABELS` | `""` | Optional node labels (`k=v,k2=v2`) for task `nodeSelector` affinity. The key `caesium.io/isolation` is reserved and ignored here (see [Isolation context](#isolation-context)). |
| `CAESIUM_WORKER_ISOLATION_V1_DISABLED` | `false` | When `true`, this worker withdraws the `isolation_v1` capability: owners never dispatch it a task whose isolation context is non-default and it never pulls one. It can only narrow where isolated tasks run. See [Isolation context](#isolation-context). |
| `CAESIUM_RUN_OWNER_ENABLED` | `false` | Enables Phase 2 run-owner coordination mode (experimental). When `false` (default), the system behaves identically to Phase 1. |
| `CAESIUM_RUN_LEASE_TTL` | `30s` | How long a run-owner lease is valid before another node may take over, and in every execution mode how long a run's driver heartbeat may go unrenewed before the run is recovered. See [When a server stops](#when-a-server-stops). A non-positive value disables recovery. |
| `CAESIUM_RUN_OWNER_DISPATCH_INTERVAL` | `1s` | Fallback poll interval and cadence for expired-lease takeover in memory mode. |
| `CAESIUM_RUN_OWNER_DISPATCH_BATCH` | `64` | Maximum tasks per owned run in one dispatch sweep. |
| `CAESIUM_RUN_OWNER_DISPATCH_PROGRESS_DEADLINE` | `10m` | How long a ready task may keep being refused for worker capacity before the owner surfaces it as a stall (warn log + `caesium_dispatch_stalled_total`). Never cancels or fails the task. |

Job metadata can override the server task timeout with `taskTimeout` and set a
whole-run deadline with `runTimeout`. These values are frozen when task rows are
registered. A worker or run-owner takeover therefore uses the original absolute
deadline rather than granting fresh time, while explicitly reopening a terminal
run starts a new execution window under the same recorded limits. A run timeout
atomically fails every unfinished task before late worker, owner, or cache-hit
completion can publish successors.
Kubernetes cleanup requests a one-second termination grace period. The pod
remains visible while kubelet terminates it; Caesium does not use zero-grace API
deletion as evidence that a container has stopped.

## When a Server Stops

Whatever drives a run lives in a server process, so a run can outlive its driver. Every process driving a run rewrites a heartbeat on it, three times per `CAESIUM_RUN_LEASE_TTL`. Every server watches those values, and recovers a run whose value has not changed for that TTL by its own clock. It never recovers a run it is driving itself. The first write only marks the run, and a live driver's next renewal overwrites the mark. Two-thirds of a TTL later a compare-and-swap on the mark picks one server to finish recovery, so recovery takes about two TTLs. Recovery needs no trigger: a job with no cron or webhook recovers the same way, its queue drains, and `caesium job apply` works again.

- **Local mode, with unfinished tasks.** The run fails, with its unfinished tasks, and the error says so. Nothing is re-executed: a local task holds no claim, so its row cannot say whether its container is still running or has already succeeded, and running it again could run the step twice. Docker and Podman containers from a crash are left on their host. To run the work again, remove any such container and use `caesium run retry`. A retry beside one fails with a Docker name conflict, running or exited, which is what stops two copies running.
- **Local mode, with every task recorded.** The server stopped before finalizing the run. It is adopted, executes nothing, and ends with the outcome its tasks recorded.
- **Adoption that does not finish.** A server adopts a run at most three times. If the run lapses again it fails, so a run that cannot be adopted still frees its slot. A run whose job was deleted is adopted from the retained job record.
- **Distributed mode.** The run is adopted and finishes normally. Workers own its tasks through claims, and only the process waiting to finalize it was lost.

In local mode a trigger that fires while its job has a run in flight, with no `metadata.concurrency` policy, starts nothing. It used to re-execute the run's in-flight tasks.

A write stall does not fail a healthy run, because a commit of any age counts as a renewal and a mark has to get through the same stall. A live node cut off from the leader for longer than the TTL while a peer can still write looks exactly like a dead one, so its run fails. Nothing is executed twice, and the node stops that run's engine when it can read again. Raise `CAESIUM_RUN_LEASE_TTL` to tolerate longer partitions, at the price of slower recovery.

A node in a mixed-version local-mode cluster that predates the heartbeat renews nothing, so a newer node fails that node's runs after one TTL. Finish a rolling upgrade before relying on local-mode runs that span it.

## Cancelling a Run Reaches the Container

Cancelling a run — `POST /v1/jobs/:id/runs/:run_id/cancel` (an operator cancelling one running run; `caesium run cancel` calls that route), `POST /v1/jobs/:id/run` under a `replace` concurrency policy, or any other path through `cancelRunTx` — writes every non-terminal task row `cancelled` and publishes a `run_cancelled` event. Each execution mode turns that into a stopped container the same way: the local executor and a distributed worker both call `engine.Stop` with force. On Kubernetes that stop is a pod delete with a one-second grace, not a separate pod killer.

- **local** — an in-process subscriber cancels the run's registered execution context and the executor force-stops the atom.
- **distributed** — the cancel blanks `claimed_by`, the owning worker sees the claim disappear on its next liveness check, and force-stops the atom.

The local path depends on one message on an in-process bus that **does not queue**: a subscriber whose buffer is momentarily full loses the event (`caesium_event_bus_dropped_total` increments and a `event bus subscriber buffer full; dropping event` warning is logged). A lost `run_cancelled` used to orphan that run's container permanently — the row read `cancelled` while the container ran to completion, holding a pool slot, a rate-limit token, and whatever the step does to the outside world.

`CAESIUM_CANCEL_RECONCILE_INTERVAL` (default `15s`) closes that: every tick, a node asks the catalog in one indexed statement which of the runs it is currently executing are already `cancelled`, and cancels their contexts directly. The event stays the fast path; the sweep bounds the cost of losing one to a single interval. Only `cancelled` is acted on — `succeeded`/`failed` are written by the engine's own completion path (cancelling there would abort a correct completion) and `skipped` runs never start an engine. The sweep is per-node and not leader-gated: it only ever looks at the runs the node itself is executing.

Two counters make the loop observable:

- `caesium_run_cancel_reconcile_sweeps_total` — sweeps performed. Flat means the loop is not running (interval set to `0`, or the process is wedged).
- `caesium_run_cancel_reconciled_total` — contexts cancelled by reconciliation rather than by the event. **Any** increment means a `run_cancelled` was lost or arrived too late; correlate with `caesium_event_bus_dropped_total{event_type="run_cancelled"}` and treat sustained growth as bus backpressure worth investigating, not routine bookkeeping.

Setting the interval to `0` disables the sweep and returns to trusting the event alone.

## Worker Capacity

`CAESIUM_WORKER_POOL_SIZE` is an admission limit, not merely an execution limit: a node never marks a task `running` unless it already holds a free pool slot for it. A node therefore reports at most `CAESIUM_WORKER_POOL_SIZE` tasks in `running`.

- **Pull path** — the worker reserves a slot before it calls the claimer, so a saturated node issues no claim at all. Ready tasks stay `pending` (and claimable by another node) instead of being parked `running` behind a busy pool.
- **Push path (run-owner mode)** — a dispatch that reaches a saturated node is rejected with `409 worker busy; task returned to dispatch pool` under the reason code `no_capacity`. The owner rolls the claim back to `pending` and retries later, here or on another peer.

Expect `caesium_dispatch_rejected_total{reason="no_capacity"}` to be non-zero whenever workers are the bottleneck; that is normal backpressure, not an error. Sustained growth alongside a flat `caesium_dispatch_sent_total` means the cluster is under-provisioned — raise `CAESIUM_WORKER_POOL_SIZE` or add worker nodes. The `reason` label carries the worker's own rejection code, so saturation (`no_capacity`) reads apart from a dispatch that was wrong (`task_not_running`, `wrong_worker`, `ambiguous_task`); a peer too old to send a code still counts under the historical `worker_rejected`.

When an idle worker receives a push it starts the task on its reserved slot. It keeps its existing pull deadline, leaving the remaining slots available for the rest of the burst. Pull wakeups and freed capacity still resume claiming. When a pulled partition finishes, the worker also checks for newly eligible siblings. This covers dependencies within a fan-out group and per-group parallelism limits, even if the group has yet to finish. Quarantined replay events can wake the local worker. The peer broadcaster still excludes them.

In distributed mode with SQL task advancement, the run driver listens for local task completions. When enough events arrive to account for the outstanding tasks, the driver groups notifications for 10 ms before checking the stored task states. Run-level events are handled immediately. A duplicate can cause an extra read. Remote or missed events still rely on the worker poll interval. The in-memory owner finalizes its own runs.

For a SQL owner, dispatch also checks the available `fanOut.maxParallel` slots for each group in the pending batch. The worker rechecks the limit atomically when it claims the task.

### Capacity backoff and the progress deadline

A `no_capacity` rejection starts a per-task cooldown of 250 ms, doubling on each scheduled refusal up to 5 s. The regular poll can retry the task once its cooldown expires. A worker accepting the task clears its cooldown. Sibling tasks keep their own schedules. Other rejection codes do not trigger capacity backoff.

On a single-node cluster, a task finishing on the local worker can wake the owner to retry waiting tasks from **any owned run** before their cooldowns expire. These notifications share the 25 ms window with task events. The owner limits early retries to the observed free slots. Within a namespace it gives waiting runs turns, starting with the least recently served. Tasks blocked by placement, quotas, fan-out or rate limits leave the slot available for another run. The worker still checks admission. If an early retry loses a race for the slot, the original retry time, delay and stall timer stay in effect.

If the pull worker has reserved the last slot to look for work, returning that unused reservation resumes the pending notification. An empty worker poll on its own cannot trigger a retry. With multiple members, the owner keeps the normal cooldown because a local slot says nothing about capacity on the selected peer.

If a task is still being refused for capacity `CAESIUM_RUN_OWNER_DISPATCH_PROGRESS_DEADLINE` (default 10 m) after its first rejection, the owner logs `dispatch loop: task has not been accepted by any worker within the progress deadline` and increments `caesium_dispatch_stalled_total{reason="no_capacity"}`, re-arming once per deadline window. The task is not cancelled or failed — dispatch keeps retrying, because capacity usually does return. Unlike `caesium_dispatch_rejected_total`, any increment of `caesium_dispatch_stalled_total` is worth alerting on: it means a ready task has been unable to start for the whole window.

Backoff state is per-owner and in-memory only; it is dropped when the run finishes or its lease moves to another node, so a new owner starts a task with a clean schedule.

## Shared ReadWriteOnce volumes

Run-owner dispatch places a task on the worker that already holds a `ReadWriteOnce` volume an earlier step of the same run mounted. The match is the volume name, and only when at least one other step mounts it. A volume only one step mounts, `ReadWriteMany`, `ReadOnlyMany`, `ReadWriteOncePod`, and an empty access mode stay on the round-robin. Per-step scratch (`tmpfs`, `claimTemplate`, `emptyDir`, `ephemeral`) is not treated as shared.

The first ready step that mounts the volume takes the next round-robin peer and later steps follow that worker, including steps selected later in the same tick. If that worker is no longer a cluster member, the task fails with `worker <id> is not in the cluster; refusing to place the task elsewhere`. A benched peer is still a member, so the task waits for it instead of moving. One local daemon never reaches this placement. The pin is the Caesium worker: it does not set a Kubernetes pod `nodeAffinity`.

With run-owner mode off, workers pull tasks themselves and this placement does not apply.

## Run-Owner Mode (Phase 2 Phase A, experimental)

Run-owner mode assigns each in-flight job run to a single owner node. The owner writes a `run_leases` row in the catalog DB on run creation and pushes ready tasks to worker nodes via `POST /internal/dispatch` instead of relying on workers to poll via `ClaimNext`. Workers POST results back to the owner via `POST /internal/complete`.

**Enable with:** `CAESIUM_RUN_OWNER_ENABLED=true` (default: `false`).

A local `task_ready` event wakes the owner. With `CAESIUM_RUN_OWNER_IN_MEMORY=true`, task completions also wake it because the owner can release successors in memory. The first event starts a 25 ms window. Events in that window share one sweep, even if they come from different runs. The owner checks leases for the affected runs only. A burst can include up to 500 distinct run IDs. The owner skips discovery when it owns none of them, and can reuse membership for 250 ms between event sweeps. Placement, quotas and capacity backoff still apply.

The regular poll refreshes membership and checks every owned run, including remote changes, missed events and overflow. Only the regular poll attempts expired-lease takeover. If the poll interval is 25 ms or less, the owner uses just that poll. Dispatch sweeps run one at a time, so the window does not guarantee a start time.

**Backwards compatibility:** When disabled (the default), the system behaves byte-identically to Phase 1. No `run_leases` rows are written and the `/internal/dispatch` and `/internal/complete` endpoints are not registered.

**Security note:** mTLS on `/internal/dispatch` and `/internal/complete` is **recommended** for Phase A. The `CAESIUM_INTERNAL_WAKEUP_TOKEN` bearer-token is used for Phase A authentication. A startup warning is emitted if owner mode is on without mTLS material configured. Phase B will enforce mTLS as a hard requirement. Both endpoints require the same `CAESIUM_INTERNAL_WAKEUP_TOKEN` as the existing wakeup endpoint.

After creating a task container, the worker retries transient contention while persisting its runtime ID, keeping the same container for up to five minutes. Every write checks the original worker name and claim attempt, so reacquiring the task on the same node cannot authorize the old container. Task/run deadlines and claim cancellation end that wait earlier. If persistence cannot finish, the worker force-stops the container. Expiring the persistence window leaves the task for claim recovery instead of reporting the database lock as a task failure.

Finished completion reports keep their worker claim registered for renewal and claim-loss checks. Owner recovery retries retain the same result for at most one `CAESIUM_WORKER_LEASE_TTL` from the start of reporting, or until the run deadline or claim context ends earlier. If this window expires, the worker logs `completion retention expired`, releases its slot, and leaves recovery to the owner after lease expiry. It does not retry the finished atom or publish a task failure for a delivery timeout. Alternating recovery and contention replies do not reset the contention retry budget.

**Recovery fallback:** If the owner node crashes, its run lease expires after `CAESIUM_RUN_LEASE_TTL` (default 30s). Tasks left with `claimed_by=""` are recovered by the existing `ClaimNext` path on any node. The `owner_generation=0` on legacy and flag-off rows ensures they remain mutable by any node.

**New metrics:**
- `caesium_complete_rejected_total{reason}` — counts `/internal/complete` rejections by fence violation type.
  `reason="terminal_run"` is a permanent refusal after a run reaches a terminal state, including a cancellation that beats a completion. It is distinct from `task_not_running`, which the worker treats as a completion application error. An unreadable lease or run status returns retryable `503 owner_not_ready` and increments `caesium_complete_retryable_total{reason="owner_not_ready"}` instead of a fence-rejection counter.
- `caesium_dispatch_stalled_total{reason}` — counts tasks that passed the dispatch progress deadline without any worker ever accepting them.
- `caesium_dispatch_incompatible_worker_total` — counts peers an owner skipped for a task whose isolation context is non-default because they do not advertise `isolation_v1` (quarantined replays are not counted). A steady increase means isolated tasks are waiting for a capable worker.
- `caesium_run_lease_renewals_total` — counts batched run-lease renewal statements.
- `caesium_run_leases_owned` — current number of run leases held by this node.

### Isolation context

An owner that serves an access policy file (`CAESIUM_AUTH_POLICY_FILE`, see
[Identity and access](identity-and-access.md#kubernetes-target-per-namespace))
resolves each run namespace's **isolation context** — its Kubernetes target,
its secret rules, the policy revision, and the owner's effective defaults (pod
namespace, relative `secret://k8s` read namespace) — and carries it in every
`POST /internal/dispatch`. A worker that receives a context never reads its own
policy file: the pod target, the cache identity, the recorded descriptor and
the first secret allow-check come from the context, and the re-checks right
before the cache lookup, before secret resolution and during replay
verification ask the owner for its current rules (`POST /internal/isolation`,
same token and mTLS as dispatch). An owner that cannot be asked denies every
secret reference. An owner with no policy file sends no context: its dispatch
is byte-identical to before.

A context is **non-default** when the namespace maps a Kubernetes target, has
any secret rule, or is not declared by the file. Such a task is dispatched
only to a peer whose `GET /internal/capabilities` lists `isolation_v1` (every
current worker unless `CAESIUM_WORKER_ISOLATION_V1_DISABLED=true`), with a
tagged `worker_node` that a worker built before the context refuses before
claiming anything; other peers are skipped and counted in
`caesium_dispatch_incompatible_worker_total`, and with no capable peer the task
waits. Its `task_runs` rows carry the reserved node selector
`caesium.io/isolation: v1-<digest of the namespace's isolation settings>`, so
the `ClaimNext` pull lane never hands them to an older worker, one without a
policy file, or one with the capability withdrawn, and a capable worker pulls
one (recovery after an owner's lease lapses, or a cluster without run owners)
only when its file gives the namespace the same isolation settings (an edit
elsewhere in the file does not matter). Every node serving the file, with or
without a run owner, marks the unmarked unfinished rows of the namespaces it
isolates at startup, after each reload that changes the file, and every
`CAESIUM_AUTH_POLICY_RELOAD_INTERVAL`, so a reload that isolates a namespace
fences rows registered before it; a registration, replay or retry also fences
its run's rows right after it commits, and any other row made schedulable
under the previous revision is fenced within one interval. That sweep only
adds marks (a node with a stale file never rebinds or removes one); an owner
rebinds the rows of the runs it dispatches when its policy changes their
settings, and a row whose settings changed while it had no owner waits for an
operator to retry or cancel the run. A retry or a replay reconciles the rows
it resets with the retrying node's file: it marks them, rebinds them, or (when
the file declares the namespace without a mapping or secret rules) drops the
mark so the pull lane can run them again; a node serving no file keeps a mark
it cannot judge. The re-check endpoint answers only while the owner serves a
policy file: an owner restarted without one refuses it
(`409 no_isolation_policy`) and the worker denies. A node serving no policy
file that owns such a run (owner-memory lease takeover, or a run another
node's sweep marked later; it reads the marks again every 2 s while it finds
none) holds it rather than dispatch it unisolated. An owner node does not need a
worker: with `CAESIUM_WORKER_ENABLED=false` it renews the leases of the runs it
owns on its own and dispatches their tasks to its peers' workers.

**Upgrade order:** upgrade workers first, then owners. An older owner sends no
context and a new worker then runs its tasks exactly as before (reading its own
policy file). Nodes that create runs (API, triggers) must serve the policy file;
workers need not.

## Dqlite Topology

Use three stable control-plane nodes as voters. Add up to three standby nodes when you want fast failover without increasing quorum size. All remaining worker nodes can join the same dqlite cluster as spares; spares do not replicate the Raft log or vote, but they still open the Caesium database and claim work through the dqlite leader.

Set the same `CAESIUM_DATABASE_VOTERS` and `CAESIUM_DATABASE_STANDBYS` values on every node. For a 10-node deployment, the recommended shape is 3 voters, 3 standbys, and 4 spares.

Distributed wakeups use the dqlite cluster membership list, not `CAESIUM_DATABASE_NODES`, so spare workers receive wakeup hints after they join. Set the same `CAESIUM_INTERNAL_WAKEUP_TOKEN` on every node. The sender uses `Authorization: Bearer <token>` and receivers reject missing or incorrect tokens.

`CAESIUM_DATABASE_SHARDS=1` keeps every table in the catalog database. Higher shard counts open `caesium_hot_XX` databases on the same dqlite cluster and route run lifecycle rows by job run ID. See [distributed-execution.md](distributed-execution.md#database-sharding) for the table map and router contract.

### Raft log retention

For recovery after losing the cluster, configure [encrypted dqlite backups](database-backups.md).

Every node that replicates the Raft log (voters and standbys) keeps each retained log entry in memory as well as in segment files under `CAESIUM_DATABASE_PATH`. An entry is one committed transaction's changed database pages, so a catalog write can be well over 100 KB. A node takes a snapshot every `CAESIUM_DATABASE_SNAPSHOT_THRESHOLD` entries and then releases every entry more than `CAESIUM_DATABASE_SNAPSHOT_TRAILING` entries behind it. Between snapshots a node therefore holds between `TRAILING` and `TRAILING + THRESHOLD` entries. When a node restarts it loads everything retained on disk back into memory.

Caesium sets these explicitly. dqlite's built-in trailing of 8192 bounds the log at 9,216 entries. The F2 lifecycle qualification measured 77–137 KB catalog entries, which puts that bound near 1.26 GB. At that size the retained log alone pushed a voter to its 1 GiB memory limit. The defaults of `1024`/`2048` bound the log at 3,072 entries (about 421 MB at 137 KB per entry) and keep dqlite's default snapshot frequency.

The trade-offs:

- **Lower `TRAILING`** means less memory and disk per node. A follower that falls more than `TRAILING` entries behind the leader's latest snapshot, for example during a long restart, is then caught up by a full snapshot install, which sends the whole database, instead of by log replication.
- **Lower `THRESHOLD`** also lowers the bound, but the node snapshots more often, and each snapshot writes the whole database to disk.
- **Raising either** increases the worst-case memory and disk by the entry size of your write mix times the added entries. Size the pod memory limit for `(TRAILING + THRESHOLD) × largest typical transaction` on top of the process base.

**Budget for a stalled voter.** A leader may hold replication buffers for
a peer even before the retained log rolls past that peer's last index. In
Caesium's bundled dqlite, a disconnected peer can have up to three sends
pending. For a connected peer that stops reading, the transport refuses
further sends once libuv already has at least one segment's worth of data
queued. Raft can retry later. A single catch-up send can exceed that
threshold, so the threshold does not cap process memory.

If a voter can stay down while writes continue, keep conservative headroom
of about `2 × (TRAILING + THRESHOLD) × largest typical transaction` above
the process base on any potential leader. Measure peak usage through
rejoin as well as during the outage. In particular, the 8,192-entry
trailing setting is **unqualified for recovery at 1 GiB** even with send
backpressure. Prefer the defaults unless you have measured recovery under
your own write mix and memory limit.

Both values are per node and do not need to match across the cluster. A changed value takes effect when the node starts. After you lower `TRAILING`, the first start still loads what the previous setting retained, and the log shrinks at the next snapshot.

## Rollout Procedure (Distributed Mode)

1. Deploy the target version to all nodes with `CAESIUM_EXECUTION_MODE=local`.
2. Verify all nodes are healthy and on the same binary revision.
3. Enable distributed mode on all nodes (`CAESIUM_EXECUTION_MODE=distributed`) and restart/redeploy them.
4. Validate claims and execution ownership using the checks below.

Avoid mixed-mode operation (some old local-only schedulers + some distributed claimers), which can lead to duplicate execution windows.

Schema-changing upgrades also depend on the native dqlite library in the
current leader. Caesium's builder patches dqlite to refresh query column
metadata after SQLite recompiles a statement following a schema change
([#613](https://github.com/caesium-cloud/caesium/issues/613)). Without that fix,
an older leader can return shifted joined fields during migration, including
an alias in `job_labels`, and a run can fail with a JSON scan error. Upgrading
a follower does not patch an older leader. When upgrading from an affected
release such as v0.1.0, drain active work and use a maintenance window to stop
the old servers before starting the new version and admitting more work.

## Runtime Verification

Use startup logs:

- `execution configuration` should include `execution_mode`, worker settings, and `node_labels`.
- In distributed mode, each node should log `launching distributed worker`.

Use worker status API:

- `GET /v1/nodes/:address/workers`
- Confirms claimed-task counts, running claims, attempt totals, lease expiry visibility, and last activity.

Use the embedded web UI:

- The Job and Run DAG views show worker attribution when `claimed_by` is present.
- Task detail panels surface `Claimed By`, claim attempts, and other task metadata for the selected node.

Use metrics:

- `caesium_worker_claims_total{node_id}`
- `caesium_worker_claim_contention_total{node_id}`
- `caesium_worker_lease_expirations_total{node_id}`
- `caesium_db_busy_retries_total`
- `caesium_reclaim_duration_seconds`
- `caesium_task_register_batch_size`

The database counters `caesium_db_pool_statements_total{pool,op}` and
`caesium_db_query_duration_seconds` distinguish read and write traffic.
When caching is enabled, `caesium_task_cache_entries` samples persisted rows
on startup and every 15 seconds. It includes expired rows until pruning.

Startup migrations read column names and declared types from SQLite's
`pragma_table_xinfo` metadata. This avoids the `unknown data type: 0` warnings
that dqlite emitted when earlier versions sampled empty tables with
`SELECT * … LIMIT 1`.

For temporary diagnostics, set `CAESIUM_DB_TRACE_ENABLED=true` to record
recent GORM statements in memory. Sampled dqlite warnings containing
`unknown data type: 0` include up to eight statements in `recent_db_statements`.
Rendered SQL can include bound values. Tracing defaults to off.
The in-memory log console follows `CAESIUM_LOG_LEVEL` unless you set
`CAESIUM_LOG_CONSOLE_LEVEL`. Set `CAESIUM_LOG_CONSOLE_ENABLED=false` to
disable the console buffer.

Set `CAESIUM_PPROF_ADDR=127.0.0.1:6060` to serve Go profiles at
`/debug/pprof/` on a separate, unauthenticated listener. It is disabled
by default. Profiles can contain sensitive process data. Keep the listener
on loopback. Other bind addresses require `CAESIUM_PPROF_ALLOW_NON_LOOPBACK=true`.
For contention analysis, `CAESIUM_MUTEX_PROFILE_FRACTION` samples one in
every N mutex contention events on average and `CAESIUM_BLOCK_PROFILE_RATE`
specifies the average nanoseconds of blocking per sample. Both default to zero.

Execution events are marked with `bus_dispatch_pending=true` before commit. Normal in-process dispatch clears the flag and records `bus_dispatched_at`; after a restart, the event bus dispatcher replays any still-pending rows so wakeups, notifications, lineage, and SSE live delivery recover from a crash between commit and dispatch. Delivery is at-least-once, so downstream consumers should continue to treat event `sequence` as the dedupe key.

## Tuning Guidance

- Increase `CAESIUM_WORKER_POOL_SIZE` to raise per-node throughput.
- Increase `CAESIUM_MAX_PARALLEL_TASKS` for better local mode utilization.
- Increase `CAESIUM_WORKER_LEASE_TTL` for long-running tasks to reduce reclaim churn.
- Increase `CAESIUM_WORKER_RECLAIM_INTERVAL` to reduce reclaim write pressure.
- Keep `CAESIUM_DATABASE_MAX_IDLE_CONNS` less than or equal to `CAESIUM_DATABASE_MAX_OPEN_CONNS`. Raise open connections cautiously and watch `caesium_db_busy_retries_total`; a higher pool can improve read/write overlap but can also add leader-side contention.
- Keep `CAESIUM_WORKER_POLL_INTERVAL` high enough to act as a fallback, not the primary coordination path. Lower it only when distributed wakeups are disabled or unhealthy.
- Use `CAESIUM_NODE_LABELS` + task `nodeSelector` to place specialized workloads.
- Prefer larger `RegisterTasks` batches. `caesium_task_register_batch_size` should normally show one sample per job run near that run's DAG width; a distribution pinned at `1` means callers are bypassing the batched path.

### Sizing for parallel work

Size the **worker slots**, **task containers** and **Caesium server** separately.
A job with four independent branches can occupy four slots. Its root and join
each use just one. Two such jobs can fill an eight-slot worker during their
parallel stages. A job concurrency limit counts runs, while
`CAESIUM_WORKER_POOL_SIZE` counts tasks across all runs on one worker. In local
mode `CAESIUM_MAX_PARALLEL_TASKS` is a per-run default. It does not cap the sum
across jobs.

1. Estimate average busy slots as the target task starts per second multiplied
   by mean slot occupancy in seconds. Include setup, image pulls, execution and
   completion reporting. For example, 4 tasks/s at 3 seconds per slot requires
   12 busy slots on average. At a planning target of 75% utilization, start
   with 16 eligible slots. Also check peak DAG width, placement constraints,
   namespace quotas, retries and overlapping schedules.
2. For each worker, add up the CPU and memory of the tasks that can run
   together. Eight simultaneous tasks using 0.25 vCPU and 256 MiB apiece need
   2 vCPU and 2 GiB for the tasks alone. Budget separately for the runtime,
   OS, filesystem cache and any co-located Caesium process. Use representative
   peaks for memory and leave room for bursts. Account for task pods on the
   nodes that actually run them.
3. Size Caesium against the **completion rate** as well as concurrency.
   Eight slots turning over every second create roughly sixty times as much
   scheduling work as eight slots occupied for a minute. Measure server CPU
   seconds per completed task on a representative workload, multiply by
   target tasks/s, then allow headroom for bursts, API traffic and recovery.
   Check peak server memory separately with realistic logs, outputs and
   history retention.

For a first **single-node load test**, these server budgets are useful
starting points for lightweight tasks. Each row assumes the distributed
in-memory owner and a worker in the same process. Add the task and host costs
above separately.

| Target concurrent tasks | Worker pool size | Server vCPU | Server memory |
|---:|---:|---:|---:|
| 4 | 4 | 1 | 512 MiB |
| 8 | 8 | 1 | 512 MiB |
| 16 | 16 | 1 | 512 MiB |
| 32 | 32 | 2 | 512 MiB |

These are short-test budgets for warm Docker images, one- to two-second
sleep tasks, small outputs and a fresh database on Linux arm64. Production
retention, bursts of subsecond tasks, large logs or artifacts, and replicated
writes can change the requirements substantially. Measure the busiest mix
you expect and leave capacity for failure recovery.

To measure your deployment, use a dedicated server and the
[load harness](ci.md#load-harness-reports-and-failure-handling-distributed-testing-w1e1).
This example creates two ten-task jobs, each with a root, two layers of four
tasks and a join. Set the server's pool size independently of these driver
settings.

```sh
mkdir -p .tmp/load
CAESIUM_LOAD_JOBS=2 CAESIUM_LOAD_CONCURRENCY=2 \
CAESIUM_LOAD_FAN_OUT=4 CAESIUM_LOAD_DEPTH=3 \
CAESIUM_LOAD_IMAGE=alpine:3.25 CAESIUM_LOAD_TASK_DURATION=1s \
CAESIUM_LOAD_SAMPLE_RATE=1s CAESIUM_LOAD_JSON_OUTPUT=.tmp/load/parallel.json \
just load-test
```

Check the report for two successful runs. Verify all 20 tasks ran without
cache hits or retries. Divide completed tasks by the time from the earliest
run start to the last run finish. To measure overlap, match each task's
`runtime_id` to Docker start and die events. A task marked running may still
be starting its container. On cgroup v2, sample the server's `cpu.stat`
(`usage_usec` and `throttled_usec`) before and after the load and read
`memory.peak` in a fresh server cgroup. Keep the driver and task containers
outside it. Repeat at increasing widths and stop increasing the pool when
throughput plateaus, queue delay grows or resource limits bind.

Also test a burst with more ready tasks than slots. For example, run the
same two jobs with four slots and compare throughput, job latency and
`caesium_dispatch_rejected_total{reason="no_capacity"}` against eight slots.
A short burst can fill the worker even when average server CPU is low.
Use the observed container overlap and task resource peaks to decide
whether the host has room for more slots.

## Troubleshooting

### Tasks remain pending

- Confirm `CAESIUM_EXECUTION_MODE=distributed` and `CAESIUM_WORKER_ENABLED=true`.
- Confirm workers are running on nodes (`launching distributed worker` log line).
- Check `GET /v1/nodes/:address/workers` for active claims.
- Verify pending tasks have `outstanding_predecessors=0`.
- A pending row whose `node_selector` carries `caesium.io/isolation` is pulled
  only by a worker that advertises `isolation_v1`, serves a policy file, and
  gives the namespace the settings the mark was made under (see
  [Isolation context](#isolation-context)). The isolation fence only adds marks
  and never removes one. So while nodes serve different policy revisions, a
  node still serving the stricter file re-marks rows that a retry on an updated
  node unmarked, and those rows stay marked after the file reaches every node.
  The run then waits; it never runs without isolation. Run owners still
  dispatch the rows of runs they own. In a cluster without run owners there is
  no way yet to clear the marks of a run that is still running:
  `caesium run retry` refuses a run that is not terminal, and enabling a run
  owner later does not adopt the run (owners take over only runs whose lease
  expired, and a run started without an owner has no lease). Roll the file out
  to every node first. A job with `metadata.runTimeout` then fails the waiting
  run at its deadline (its unfinished tasks fail with it), and
  `caesium run retry` resets those tasks and reconciles their marks under the
  current file. Otherwise start a new run, which registers its rows under the
  current file. The waiting run stays `running` and still counts toward the
  job's concurrency limit and the namespace's run quota. Clearing stale marks
  on a running run is a tracked follow-up.

### High claim contention

- Watch `caesium_worker_claim_contention_total`.
- Watch `caesium_db_busy_retries_total` for lock retries that are being absorbed before surfacing to workers.
- Increase `CAESIUM_WORKER_POOL_SIZE` judiciously and consider a higher poll interval.
- Ensure task affinity rules are not over-constraining claims.

### Frequent lease expirations or reclaimed tasks

- Increase `CAESIUM_WORKER_LEASE_TTL`.
- Confirm node stability and container runtime responsiveness.
- Watch `caesium_worker_lease_expirations_total`.

### Node affinity not being honored

- Validate `CAESIUM_NODE_LABELS` format (`k=v,k2=v2`) and exact value matching.
- Confirm job definitions use `nodeSelector` on steps.

## Database sharding

Caesium keeps dqlite as the built-in storage layer. Horizontal write scaling is
implemented by opening multiple databases on the same dqlite cluster and routing
run-scoped writes by job run ID.

`CAESIUM_DATABASE_SHARDS` defaults to `1`. At that value, the hot and cold
routes alias the catalog database and runtime behavior is unchanged. Values
greater than `1` are the Phase 4 sharding path and require
`CAESIUM_DATABASE_TYPE=internal`.

### Database Layout

| Database | Tables | Routing |
| --- | --- | --- |
| `caesium` | `atoms`, `triggers`, `jobs`, `tasks`, `task_edges`, `callbacks`, `backfills`, `task_cache`, `api_keys`, `audit_logs`, `notification_channels`, `notification_policies` | Catalog tables stay in the catalog database. |
| `caesium_hot_00` ... `caesium_hot_NN` | `job_runs`, `task_runs`, `callback_runs`, `execution_events` | Hot lifecycle tables route by `hash(job_run_id) % CAESIUM_DATABASE_SHARDS`. |
| `caesium_history` | Terminal `job_runs`, child `task_runs`, `callback_runs`, and `execution_events` after archival | Cold-history route. The archiver moves terminal runs here once implemented. |

All rows for a single job run must live on one hot shard. That keeps task
registration, claim, completion, retry, callback, and event writes
transactionally local without dqlite `ATTACH`, which is intentionally not
available.

### Router Contract

The data-layer router in `pkg/db` exposes:

- `Catalog()` for write-light definitions, auth, notifications, and operator
  tables.
- `HotShardForRun(runID)` for run lifecycle rows.
- `Cold()` for archived terminal run history.
- `RouteTable(table, runID)` for table-aware dispatch.

The shard hash is stable for a fixed shard count. Increasing
`CAESIUM_DATABASE_SHARDS` does not rebalance existing hot rows; run-scoped
lookups must use the shard count that was active when the run was created until
a rebalancer is designed.

### Constraints

Hot and cold shard migrations disable GORM foreign-key constraint creation for
cross-database relationships. Catalog records such as jobs and tasks remain the
source of truth, while hot shard rows reference them by ID and application code
performs the consistency checks that cannot be enforced across dqlite
databases.

Event sequence values are shard-local once `execution_events` moves to hot
shards. APIs that expose global event streams must merge by timestamp or add a
global cursor before sharded event storage is enabled for production traffic.
