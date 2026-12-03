package worker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/caesium-cloud/caesium/internal/auth/policy"
	"github.com/caesium-cloud/caesium/internal/dbretry"
	"github.com/caesium-cloud/caesium/internal/event"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/internal/ratelimit"
	"github.com/caesium-cloud/caesium/internal/run"
	"github.com/caesium-cloud/caesium/pkg/dqlite"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/caesium-cloud/caesium/pkg/ptr"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const defaultLeaseTTL = 5 * time.Minute

// dbWriteCounts accumulates per-category DB write counts during a single retry
// attempt. Must be reset() at the start of each retry closure and commit()'d
// only after the retry returns nil; otherwise transactions retried due to
// busy/locked errors will over-count. Each category tracks both rows and
// stmts; see internal/run/store.go for the equivalent type with full prose.
type dbWriteCounts struct {
	taskRunStatusRows  int
	taskRunStatusStmts int
	eventInsertRows    int
	eventInsertStmts   int
}

func (c *dbWriteCounts) reset() { *c = dbWriteCounts{} }

func (c *dbWriteCounts) addTaskRunStatus(rows int) {
	if rows <= 0 {
		return
	}
	c.taskRunStatusRows += rows
	c.taskRunStatusStmts++
}

func (c *dbWriteCounts) addEventInsert(rows int) {
	if rows <= 0 {
		return
	}
	c.eventInsertRows += rows
	c.eventInsertStmts++
}

func (c *dbWriteCounts) commit() {
	emit := func(category string, rows, stmts int) {
		if rows > 0 {
			metrics.DBWritesTotal.WithLabelValues(category).Add(float64(rows))
		}
		if stmts > 0 {
			metrics.DBStatementsTotal.WithLabelValues(category).Add(float64(stmts))
		}
	}
	emit(metrics.DBWriteCategoryTaskRunStatus, c.taskRunStatusRows, c.taskRunStatusStmts)
	emit(metrics.DBWriteCategoryEventInsert, c.eventInsertRows, c.eventInsertStmts)
}

type Claimer struct {
	nodeID            string
	nodeLabels        map[string]string
	store             *run.Store
	leaseTTL          time.Duration
	busyRetryBackoffs []time.Duration
	rateLimiter       resourceLimiter
	// fairnessMu guards nsCursor, the last namespace this claimer claimed.
	// Within a priority tier, ClaimNext rotates past nsCursor so a noisy
	// namespace with a deep task queue cannot starve other namespaces.
	fairnessMu sync.Mutex
	nsCursor   string
	// afterExpiredRowsRead is an unexported TEST SEAM, nil in production. It
	// runs between ReclaimExpired's read and its guarded UPDATE, the window a
	// renewal lands in on Postgres and that SQLite cannot interleave.
	afterExpiredRowsRead func(tx *gorm.DB)
}

type resourceLimiter interface {
	Acquire(ctx context.Context, resource string, units, limit int, window time.Duration) (bool, error)
}

type namespaceResourceLimiter interface {
	AcquireInNamespace(ctx context.Context, namespace, resource string, units, limit int, window time.Duration) (bool, error)
}

var errNamespaceTaskQuotaRaced = errors.New("worker: namespace task quota filled concurrently")

func NewClaimer(nodeID string, store *run.Store, leaseTTL time.Duration, nodeLabels ...map[string]string) *Claimer {
	if store == nil {
		panic("worker claimer requires run store")
	}
	if strings.TrimSpace(nodeID) == "" {
		nodeID = "unknown-node"
	}
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}

	labels := map[string]string{}
	if len(nodeLabels) > 0 {
		labels = maps.Clone(nodeLabels[0])
		// The isolation selector is reserved: only isolationClaimLabels may
		// add it, for a worker able to honour the namespace's isolation.
		if _, reserved := labels[run.IsolationSelectorKey]; reserved {
			log.Warn("ignoring reserved node label", "label", run.IsolationSelectorKey)
			delete(labels, run.IsolationSelectorKey)
		}
		if labels == nil {
			labels = map[string]string{}
		}
	}

	return &Claimer{
		nodeID:            nodeID,
		nodeLabels:        labels,
		store:             store,
		leaseTTL:          leaseTTL,
		busyRetryBackoffs: defaultBusyRetryBackoffSchedule(),
	}
}

// WithRateLimiter gates claimed tasks before they enter the worker pool.
func (c *Claimer) WithRateLimiter(l resourceLimiter) *Claimer {
	c.rateLimiter = l
	return c
}

func defaultBusyRetryBackoffSchedule() []time.Duration {
	return []time.Duration{
		10 * time.Millisecond,
		20 * time.Millisecond,
		40 * time.Millisecond,
		80 * time.Millisecond,
		160 * time.Millisecond,
	}
}

// ClaimNext claims one ready task, or returns nil when no tasks are available.
func (c *Claimer) ClaimNext(ctx context.Context) (*models.TaskRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if run.NamespacePolicyPending() {
		// Wait until a configured access policy file is installed so workers
		// never claim tasks past a namespace's maxConcurrentTasks quota during
		// startup.
		return nil, nil
	}

	var claimed *models.TaskRun
	var claimedNamespace string
	pendingEvents := make([]event.Event, 0, 1)
	var counts dbWriteCounts
	cursor := c.namespaceCursor()
	var excludedNamespaces []string

	for {
		racedNamespace := ""
		err := withBusyRetry(ctx, c.busyRetryBackoffs, func() error {
			if err := ctx.Err(); err != nil {
				return err
			}

			now := time.Now().UTC()
			leaseExpiry := now.Add(c.leaseTTL)
			claimed = nil
			claimedNamespace = ""
			racedNamespace = ""
			counts.reset()
			attemptEvents := make([]event.Event, 0, 1)

			err := c.store.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
				claimedTask, ns, evt, err := c.claimNextTx(tx, now, leaseExpiry, cursor, excludedNamespaces, &counts)
				if err != nil {
					if errors.Is(err, errNamespaceTaskQuotaRaced) {
						racedNamespace = ns
					}
					return err
				}
				claimed = claimedTask
				claimedNamespace = ns
				if evt != nil {
					attemptEvents = append(attemptEvents, *evt)
				}
				return nil
			})
			if err == nil {
				pendingEvents = attemptEvents
			}
			return err
		}, c.observeBusyRetry)
		if errors.Is(err, errNamespaceTaskQuotaRaced) && racedNamespace != "" {
			if !slices.Contains(excludedNamespaces, racedNamespace) {
				excludedNamespaces = append(excludedNamespaces, racedNamespace)
				slices.Sort(excludedNamespaces)
				continue
			}
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		break
	}

	if claimed != nil {
		c.setNamespaceCursor(claimedNamespace)
		acquired, jobAlias, retryAfter, err := c.acquireRateLimit(ctx, claimed)
		if err != nil {
			return nil, err
		}
		if !acquired {
			counts.commit()
			// claimed.ID, never claimed.TaskID. The park must name the ROW this
			// worker just claimed: for a fanned step the catalog task id matches
			// all N siblings, so RateLimitTask returned ErrAmbiguousTaskRun and
			// ClaimNext bailed out AFTER the claim UPDATE had already flipped the
			// row to running — leaving an instance running, claimed, with no
			// container and no worker that would ever start one. That stalls the
			// whole run, and only for partitions above index 0.
			if err := c.store.RateLimitTask(ctx, claimed.JobRunID, claimed.ID, retryAfter); err != nil {
				return nil, err
			}
			metrics.RunSkippedTotal.WithLabelValues(jobAlias, "rate_limit").Inc()
			return nil, nil
		}
	}
	if claimed != nil {
		if !claimed.Quarantine {
			metrics.WorkerClaimsTotal.WithLabelValues(c.nodeID).Inc()
		}
		metrics.TaskPriorityClaimTotal.WithLabelValues(run.PriorityLabel(claimed.Priority)).Inc()
		metrics.DBWritesTotal.WithLabelValues(metrics.DBWriteCategoryTaskRunStatus).Inc()
		metrics.DBStatementsTotal.WithLabelValues(metrics.DBWriteCategoryTaskRunStatus).Inc()
		counts.commit()
	}
	c.store.PublishEvents(pendingEvents...)

	return claimed, nil
}

func (c *Claimer) namespaceCursor() string {
	c.fairnessMu.Lock()
	defer c.fairnessMu.Unlock()
	return c.nsCursor
}

func (c *Claimer) setNamespaceCursor(ns string) {
	c.fairnessMu.Lock()
	defer c.fairnessMu.Unlock()
	c.nsCursor = models.NamespaceOrDefault(strings.TrimSpace(ns))
}

func (c *Claimer) acquireRateLimit(ctx context.Context, task *models.TaskRun) (bool, string, time.Time, error) {
	if c.rateLimiter == nil || task == nil {
		return true, "", time.Time{}, nil
	}
	rule, ok, err := ratelimit.RuleForTask(ctx, c.store.DB(), task.JobRunID, task.TaskID)
	if err != nil {
		return false, "", time.Time{}, err
	}
	if !ok {
		return true, "", time.Time{}, nil
	}
	var acquired bool
	if nsLimiter, ok := c.rateLimiter.(namespaceResourceLimiter); ok {
		acquired, err = nsLimiter.AcquireInNamespace(ctx, rule.Namespace, rule.Resource, rule.Units, rule.Limit, rule.Window)
	} else {
		acquired, err = c.rateLimiter.Acquire(ctx, rule.Resource, rule.Units, rule.Limit, rule.Window)
	}
	if err != nil {
		return false, rule.JobAlias, time.Time{}, err
	}
	if acquired {
		return true, rule.JobAlias, time.Time{}, nil
	}
	now := time.Now().UTC()
	return false, rule.JobAlias, now.Add(ratelimit.RetryAfter(now, rule.Window)), nil
}

func (c *Claimer) claimNextTx(tx *gorm.DB, now, leaseExpiry time.Time, nsCursor string, excludedNamespaces []string, counts *dbWriteCounts) (*models.TaskRun, string, *event.Event, error) {
	claimed, jobID, ns, err := c.claimNextSingleStatementTx(tx, now, leaseExpiry, nsCursor, excludedNamespaces)
	if err != nil {
		return nil, ns, nil, err
	}
	if claimed == nil {
		return nil, "", nil, nil
	}
	evt, err := c.recordTaskClaimedEventTx(tx, claimed, jobID, counts)
	return claimed, ns, evt, err
}

func (c *Claimer) claimNextSingleStatementTx(tx *gorm.DB, now, leaseExpiry time.Time, nsCursor string, excludedNamespaces []string) (*models.TaskRun, uuid.UUID, string, error) {
	selectorSQL, selectorArgs, err := c.nodeSelectorPredicateSQL(tx.Name(), "tr")
	if err != nil {
		return nil, uuid.Nil, "", err
	}

	// Memory coordination reserves every existing run lease for owner takeover.
	// SQL coordination reserves only live leases and permits expired-lease
	// recovery. No lease means the pull lane is available in either mode.
	//
	// The job_run_id column is stored as UUID on Postgres but as TEXT on
	// SQLite/dqlite.  run_leases.run_id is always TEXT.  On Postgres we must
	// cast to avoid a type-mismatch error; on SQLite the comparison works
	// without any cast.
	liveLeaseGuard, liveLeaseArgs, err := c.liveLeaseGuardSQL(tx.Name(), "tr", now)
	if err != nil {
		return nil, uuid.Nil, "", err
	}

	maxParallelSQL, err := c.fanOutMaxParallelSQL(tx.Name(), "tr", "t")
	if err != nil {
		return nil, uuid.Nil, "", err
	}

	taskQuotas := run.TaskQuotaNamespaces()
	nsQuotaSQL, nsQuotaArgs := namespaceTaskQuotaSQL(taskQuotas, excludedNamespaces)

	sql := `
UPDATE task_runs
SET claimed_by = ?, claim_expires_at = ?, claim_attempt = claim_attempt + 1, status = ?, updated_at = ?, rate_limit_retry_after = NULL
WHERE id = (
	SELECT tr.id
	FROM task_runs AS tr
	JOIN job_runs AS jr ON jr.id = tr.job_run_id
	LEFT JOIN tasks AS t ON t.id = tr.task_id
	WHERE jr.status = ?
		AND tr.status = ?
		AND tr.outstanding_predecessors = ?
		AND (tr.claimed_by = '' OR tr.claim_expires_at IS NULL OR tr.claim_expires_at < ?)
		AND (tr.rate_limit_retry_after IS NULL OR tr.rate_limit_retry_after <= ?)
		AND ` + selectorSQL + `
		AND ` + liveLeaseGuard + `
		AND ` + maxParallelSQL + nsQuotaSQL + `
	ORDER BY tr.priority DESC,
		CASE WHEN COALESCE(NULLIF(jr.namespace, ''), 'default') > ? THEN 0 ELSE 1 END ASC,
		COALESCE(NULLIF(jr.namespace, ''), 'default') ASC,
		tr.created_at ASC
	LIMIT 1
)
AND status = ?
AND outstanding_predecessors = ?
AND (claimed_by = '' OR claim_expires_at IS NULL OR claim_expires_at < ?)
AND (rate_limit_retry_after IS NULL OR rate_limit_retry_after <= ?)
AND job_run_id IN (SELECT id FROM job_runs WHERE status = ?)
RETURNING *,
	(SELECT job_id FROM job_runs WHERE id = task_runs.job_run_id) AS claim_job_id,
	(SELECT namespace FROM job_runs WHERE id = task_runs.job_run_id) AS claim_namespace`

	args := []any{
		c.nodeID,
		leaseExpiry,
		string(run.TaskStatusRunning),
		now,
		string(run.StatusRunning),
		string(run.TaskStatusPending),
		0,
		now,
		now,
	}
	args = append(args, selectorArgs...)
	args = append(args, liveLeaseArgs...)
	args = append(args, nsQuotaArgs...)
	args = append(args, nsCursor)
	args = append(args, string(run.TaskStatusPending), 0, now, now, string(run.StatusRunning))

	var claimed claimedTaskRunRow
	result := tx.Raw(sql, args...).Scan(&claimed)
	if result.Error != nil {
		return nil, uuid.Nil, "", result.Error
	}
	if result.RowsAffected == 0 || claimed.ID == uuid.Nil {
		return nil, uuid.Nil, "", nil
	}
	ns := models.NamespaceOrDefault(strings.TrimSpace(claimed.ClaimNamespace))
	if limit := taskQuotas[ns]; limit > 0 && tx.Name() == "postgres" {
		// On PostgreSQL (READ COMMITTED), two concurrent workers could read the
		// same running count and both claim the final slot. Lock the namespace
		// inside this transaction and re-verify the post-UPDATE count; roll
		// back and retry excluding this namespace if it overflowed.
		if err := run.LockNamespaceTaskQuotaTx(tx, ns); err != nil {
			return nil, uuid.Nil, "", err
		}
		running, err := run.CountRunningTasksInNamespaceTx(tx, ns)
		if err != nil {
			return nil, uuid.Nil, "", err
		}
		if running > int64(limit) {
			return nil, uuid.Nil, ns, errNamespaceTaskQuotaRaced
		}
	}
	return &claimed.TaskRun, claimed.ClaimJobID, ns, nil
}

// namespaceTaskQuotaSQL builds the optional WHERE fragment enforcing
// namespaces.<ns>.quotas.maxConcurrentTasks inside the claim subquery. When no
// namespace declares a task quota and no namespace is excluded, it returns an
// empty fragment so single-tenant / quota-free queries pay zero overhead.
func namespaceTaskQuotaSQL(quotas map[string]int, excluded []string) (string, []any) {
	var b strings.Builder
	var args []any
	const nsExpr = "COALESCE(NULLIF(jr.namespace, ''), 'default')"

	if len(excluded) > 0 {
		placeholders := make([]string, len(excluded))
		for i, ns := range excluded {
			placeholders[i] = "?"
			args = append(args, ns)
		}
		b.WriteString("\n\t\tAND ")
		b.WriteString(nsExpr)
		b.WriteString(" NOT IN (")
		b.WriteString(strings.Join(placeholders, ","))
		b.WriteString(")")
	}

	if len(quotas) > 0 {
		names := slices.Sorted(maps.Keys(quotas))
		placeholders := make([]string, len(names))
		for i, ns := range names {
			placeholders[i] = "?"
			args = append(args, ns)
		}
		b.WriteString("\n\t\tAND (")
		b.WriteString(nsExpr)
		b.WriteString(" NOT IN (")
		b.WriteString(strings.Join(placeholders, ","))
		b.WriteString(") OR (SELECT COUNT(*) FROM task_runs AS ntr JOIN job_runs AS njr ON njr.id = ntr.job_run_id WHERE ntr.status = ? AND njr.status = ? AND COALESCE(NULLIF(njr.namespace, ''), 'default') = ")
		b.WriteString(nsExpr)
		b.WriteString(") < CASE ")
		b.WriteString(nsExpr)
		args = append(args, string(run.TaskStatusRunning), string(run.StatusRunning))
		for _, ns := range names {
			b.WriteString(" WHEN ? THEN ?")
			args = append(args, ns, quotas[ns])
		}
		b.WriteString(" ELSE 0 END)")
	}

	return b.String(), args
}

func (c *Claimer) fanOutMaxParallelSQL(dialect, trAlias, taskAlias string) (string, error) {
	var extract string
	switch dialect {
	case "dqlite", "sqlite":
		extract = "CAST(json_extract(" + taskAlias + ".fan_out_config, '$.maxParallel') AS INTEGER)"
	case "postgres":
		extract = "CAST((" + taskAlias + ".fan_out_config->>'maxParallel') AS INTEGER)"
	default:
		return "", fmt.Errorf("worker claimer: unsupported dialect %q for fan-out maxParallel", dialect)
	}
	return "(" + taskAlias + ".fan_out_config IS NULL OR " + extract + " IS NULL OR " + extract + " <= 0 OR (" +
		"SELECT COUNT(*) FROM task_runs mp WHERE mp.job_run_id = " + trAlias + ".job_run_id " +
		"AND mp.task_id = " + trAlias + ".task_id AND mp.status = '" + string(run.TaskStatusRunning) + "'" +
		") < " + extract + ")", nil
}

// liveLeaseGuardSQL reserves any existing lease for owner-memory takeover.
// SQL coordination instead permits expired leases; only that mode binds now.
func (c *Claimer) liveLeaseGuardSQL(dialect, tableAlias string, now time.Time) (string, []any, error) {
	// job_run_id is a native UUID column on Postgres; a text column on
	// SQLite/dqlite.  run_leases.run_id is always TEXT.  Cast only on Postgres.
	// Mirror nodeSelectorPredicateSQL: reject unknown dialects rather than
	// silently defaulting, so a future backend that needs different casting
	// surfaces the misconfiguration at claim time instead of producing wrong SQL.
	var jobRunIDExpr string
	switch dialect {
	case "dqlite", "sqlite":
		jobRunIDExpr = tableAlias + ".job_run_id"
	case "postgres":
		jobRunIDExpr = "CAST(" + tableAlias + ".job_run_id AS TEXT)"
	default:
		return "", nil, fmt.Errorf("worker claimer: unsupported dialect %q for live-lease guard", dialect)
	}
	if c.store.OwnerMemoryAdvancementEnabled() {
		return "NOT EXISTS (SELECT 1 FROM run_leases rl WHERE rl.run_id = " + jobRunIDExpr + ")", nil, nil
	}
	return "NOT EXISTS (" +
		"SELECT 1 FROM run_leases rl " +
		"WHERE rl.run_id = " + jobRunIDExpr + " " +
		"AND rl.lease_expires_at > ?" +
		")", []any{now}, nil
}

type claimedTaskRunRow struct {
	models.TaskRun
	ClaimJobID     uuid.UUID `gorm:"column:claim_job_id"`
	ClaimNamespace string    `gorm:"column:claim_namespace"`
}

func (c *Claimer) recordTaskClaimedEventTx(tx *gorm.DB, claimed *models.TaskRun, jobID uuid.UUID, counts *dbWriteCounts) (*event.Event, error) {
	if claimed == nil {
		return nil, nil
	}

	evt := event.Event{
		Type:      event.TypeTaskClaimed,
		JobID:     jobID,
		RunID:     claimed.JobRunID,
		TaskID:    claimed.TaskID,
		Timestamp: time.Now().UTC(),
	}
	if err := c.store.RecordEventTx(tx, &evt); err != nil {
		return nil, err
	}
	counts.addEventInsert(1)
	return &evt, nil
}

func (c *Claimer) nodeSelectorPredicateSQL(dialect, tableAlias string) (string, []any, error) {
	column := tableAlias + ".node_selector"
	jsonExpr, valueExpr, keyExpr := sqliteNodeSelectorJSONExprs(column)
	switch dialect {
	case "dqlite", "sqlite":
	case "postgres":
		jsonExpr = "COALESCE(" + column + ", '{}'::json)"
		valueExpr = "BTRIM(ns.value)"
		keyExpr = "ns.key"
	default:
		return "", nil, errors.New("worker: unsupported claim database dialect: " + dialect)
	}

	iteratorSQL := nodeSelectorIteratorSQL(dialect, jsonExpr)
	isolationSQL, isolationArgs := c.isolationSelectorPredicateSQL(iteratorSQL, keyExpr, valueExpr)
	// The reserved isolation entry is matched by isolationSQL, never as an
	// ordinary label.
	if len(c.nodeLabels) == 0 {
		args := append([]any{run.IsolationSelectorKey}, isolationArgs...)
		return "NOT EXISTS (SELECT 1 FROM " + iteratorSQL + " WHERE " + valueExpr + " <> '' AND " + keyExpr + " <> ?) AND " + isolationSQL, args, nil
	}

	keys := slices.Sorted(maps.Keys(c.nodeLabels))

	args := make([]any, 0, len(keys)*3+1+len(isolationArgs))
	args = append(args, run.IsolationSelectorKey)
	inPlaceholders := make([]string, 0, len(keys))
	caseParts := make([]string, 0, len(keys))
	for _, key := range keys {
		inPlaceholders = append(inPlaceholders, "?")
		args = append(args, key)
	}
	for _, key := range keys {
		caseParts = append(caseParts, "WHEN ? THEN ?")
		args = append(args, key, c.nodeLabels[key])
	}
	args = append(args, isolationArgs...)

	sql := "NOT EXISTS (SELECT 1 FROM " + iteratorSQL + " WHERE " + valueExpr + " <> '' AND " + keyExpr + " <> ? AND (" + keyExpr + " NOT IN (" +
		strings.Join(inPlaceholders, ",") + ") OR " + valueExpr + " <> CASE " + keyExpr + " " +
		strings.Join(caseParts, " ") + " ELSE NULL END)) AND " + isolationSQL
	return sql, args, nil
}

// isolationSelectorPredicateSQL decides rows carrying the reserved isolation
// selector (run.IsolationSelectorKey). A worker that cannot honour a
// namespace's isolation context — it withdrew isolation_v1 or serves no policy
// file — never pulls one. A capable worker pulls one only when its policy
// gives the row's namespace the same isolation settings the row was stamped
// with (run.IsolationClaimValues), so a stale or diverging file never runs it,
// whatever this node's own run-owner setting; an owner restamps rows when its
// policy changes their namespace's settings.
func (c *Claimer) isolationSelectorPredicateSQL(iteratorSQL, keyExpr, valueExpr string) (string, []any) {
	values := isolationClaimValues()
	args := []any{run.IsolationSelectorKey}
	sql := "NOT EXISTS (SELECT 1 FROM " + iteratorSQL + " WHERE " + keyExpr + " = ? AND " + valueExpr + " <> ''"
	if len(values) > 0 {
		placeholders := make([]string, 0, len(values))
		for _, value := range values {
			placeholders = append(placeholders, "?")
			args = append(args, value)
		}
		sql += " AND " + valueExpr + " NOT IN (" + strings.Join(placeholders, ",") + ")"
	}
	return sql + ")", args
}

// isolationClaimValues returns the isolation selector values this worker may
// pull, read from its policy now (none without the capability or a file).
func isolationClaimValues() []string {
	holder := policy.ProcessHolder()
	if !isolationCapable() || !holder.FileBacked() {
		return nil
	}
	return run.IsolationClaimValues(holder.Current())
}

func sqliteNodeSelectorJSONExprs(column string) (jsonExpr, valueExpr, keyExpr string) {
	jsonExpr = "CASE WHEN " + column + " IS NULL OR " + column + " = '' THEN '{}' ELSE " + column + " END"
	valueExpr = "TRIM(CAST(ns.value AS TEXT))"
	keyExpr = "CAST(ns.key AS TEXT)"
	return jsonExpr, valueExpr, keyExpr
}

func nodeSelectorIteratorSQL(dialect, jsonExpr string) string {
	if dialect == "postgres" {
		return "json_each_text(" + jsonExpr + ") AS ns(key, value)"
	}
	return "json_each(" + jsonExpr + ") AS ns"
}

func (c *Claimer) ReclaimExpired(ctx context.Context) error {
	start := time.Now()
	defer func() {
		// Control-plane node-load series: intentionally includes replay work and
		// is not a run-health input.
		metrics.ReclaimDurationSeconds.Observe(time.Since(start).Seconds())
	}()

	pendingEvents := make([]event.Event, 0, 8)
	var productionReclaimedCount int64
	var recovered []run.RecoveredRuntime
	var counts dbWriteCounts
	err := withBusyRetry(ctx, c.busyRetryBackoffs, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}

		now := time.Now().UTC()
		counts.reset()
		attemptEvents := make([]event.Event, 0, 8)
		var attemptProductionReclaimedCount int64
		var attemptRecovered []run.RecoveredRuntime

		err := c.store.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			runningRunIDs := tx.Model(&models.JobRun{}).
				Select("id").
				Where("status = ?", string(run.StatusRunning))

			// Owner-memory leases, including expired ones, reserve recovery for
			// takeover. SQL mode defers only while the lease remains live.
			liveLeaseGuard, liveLeaseArgs, err := c.liveLeaseGuardSQL(tx.Name(), "task_runs", now)
			if err != nil {
				return err
			}

			// Shared between the Find (to collect events) and the Updates (to
			// reset claims) so the expiry criteria can't drift between them.
			// Only SQL mode appends a live-lease expiry cutoff.
			expiredWhere := "job_run_id IN (?) AND status = ? AND claim_expires_at IS NOT NULL AND claim_expires_at < ? AND " + liveLeaseGuard
			expiredArgs := []any{runningRunIDs, string(run.TaskStatusRunning), now}
			expiredArgs = append(expiredArgs, liveLeaseArgs...)

			// The read locks the rows it returns (FOR UPDATE on PostgreSQL; the
			// SQLite and dqlite dialects drop the clause, their write
			// transactions being serialised), in id order so two reclaiming
			// nodes take them in the same order. Off dqlite a renewal, a
			// completion or another node's reclaim could otherwise commit
			// between this read and the UPDATE, which then skips the row while
			// the events below still reported it reclaimed. Locked, the UPDATE
			// matches exactly the rows read.
			var expired []models.TaskRun
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where(expiredWhere, expiredArgs...).Order("id").Find(&expired).Error; err != nil {
				return err
			}
			if c.afterExpiredRowsRead != nil {
				c.afterExpiredRowsRead(tx)
			}

			updates := run.TaskResourceResetColumns()
			maps.Copy(updates, map[string]any{
				"status":           string(run.TaskStatusPending),
				"claimed_by":       "",
				"claim_expires_at": nil,
				"runtime_id":       "",
				"started_at":       nil,
			})
			result := tx.Model(&models.TaskRun{}).
				Where(expiredWhere, expiredArgs...).
				Updates(run.WithInvalidatedSecretLogSnapshot(updates))
			if result.Error != nil {
				return result.Error
			}
			counts.addTaskRunStatus(int(result.RowsAffected))
			// The previous attempts' pods, read before the reset cleared their
			// runtime ids. The stop list follows what the UPDATE actually
			// matched, not what the Find returned: the shared predicate is not
			// enough off dqlite (Postgres: READ COMMITTED), where a renewal
			// between the two leaves a live attempt's row in expired.
			attemptRecovered, err = run.RecoveredRuntimesAfterReset(tx, expired)
			if err != nil {
				return err
			}

			// Batch all lease-expired + task-ready events into a single INSERT.
			if len(expired) > 0 {
				// Collect unique job IDs we need.
				jobRunByID := make(map[uuid.UUID]models.JobRun, len(expired))
				for _, taskRun := range expired {
					if _, ok := jobRunByID[taskRun.JobRunID]; ok {
						continue
					}
					var jobRun models.JobRun
					if err := tx.Select("job_id", "quarantine").First(&jobRun, "id = ?", taskRun.JobRunID).Error; err != nil {
						return err
					}
					jobRunByID[taskRun.JobRunID] = jobRun
				}

				now := time.Now().UTC()
				eventRecords := make([]models.ExecutionEvent, 0, len(expired)*2)
				for _, taskRun := range expired {
					jobRun := jobRunByID[taskRun.JobRunID]
					quarantined := taskRun.Quarantine || jobRun.Quarantine
					if !quarantined {
						attemptProductionReclaimedCount++
					}
					jobIDPtr := &jobRun.JobID
					runIDCopy := taskRun.JobRunID
					taskIDCopy := taskRun.TaskID
					eventRecords = append(eventRecords,
						models.ExecutionEvent{
							Type:               string(event.TypeTaskLeaseExpired),
							JobID:              jobIDPtr,
							RunID:              &runIDCopy,
							TaskID:             &taskIDCopy,
							Quarantine:         quarantined,
							BusDispatchPending: true,
							CreatedAt:          now,
						},
						models.ExecutionEvent{
							Type:               string(event.TypeTaskReady),
							JobID:              jobIDPtr,
							RunID:              &runIDCopy,
							TaskID:             &taskIDCopy,
							Quarantine:         quarantined,
							BusDispatchPending: true,
							CreatedAt:          now,
						},
					)
				}
				if err := tx.Create(&eventRecords).Error; err != nil {
					return err
				}
				counts.addEventInsert(len(eventRecords))

				// Build bus-dispatch events from the inserted records.
				for i := range eventRecords {
					rec := &eventRecords[i]
					attemptEvents = append(attemptEvents, event.Event{
						Sequence:   rec.Sequence,
						Type:       event.Type(rec.Type),
						JobID:      derefUUID(rec.JobID),
						RunID:      derefUUID(rec.RunID),
						TaskID:     derefUUID(rec.TaskID),
						Quarantine: rec.Quarantine,
						Timestamp:  rec.CreatedAt,
					})
				}
			}
			return nil
		})
		if err == nil {
			pendingEvents = attemptEvents
			productionReclaimedCount = attemptProductionReclaimedCount
			recovered = attemptRecovered
		}
		return err
	}, c.observeBusyRetry)
	if err == nil {
		counts.commit()
		run.StopRecoveredRuntimes("worker_lease_expired", recovered)
		// Finished runs are outside the reset above. A terminal pod whose
		// worker died before deleting it is still named by its row.
		c.store.ReapAbandonedKubernetesPods(uuid.Nil)
		if productionReclaimedCount > 0 {
			metrics.WorkerLeaseExpirationsTotal.WithLabelValues(c.nodeID).Add(float64(productionReclaimedCount))
		}
		c.store.PublishEvents(pendingEvents...)
	}
	return err
}

func (c *Claimer) observeBusyRetry(error) {
	// Control-plane node-load series: intentionally includes replay work and is
	// not a run-health input.
	metrics.WorkerClaimContentionTotal.WithLabelValues(c.nodeID).Inc()
}

func withBusyRetry(ctx context.Context, backoffs []time.Duration, fn func() error, onRetry func(error)) error {
	return dbretry.Retry(ctx, dbretry.Policy{
		Backoffs: backoffs, Retryable: isClaimContentionErr, Wait: sleepBusyRetry,
		OnRetry: func(err error) {
			metrics.DBBusyRetriesTotal.Inc()
			if onRetry != nil {
				onRetry(err)
			}
		},
	}, fn)
}

func sleepBusyRetry(ctx context.Context, base time.Duration) error {
	timer := time.NewTimer(jitterBusyRetryBackoff(base))
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func jitterBusyRetryBackoff(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}

	maxJitter := int64(base / 5)
	if maxJitter <= 0 {
		return base
	}
	return base - time.Duration(rand.Int64N(maxJitter+1))
}

func isClaimContentionErr(err error) bool {
	// Delegate to the single shared classifier so the matched error strings
	// live in exactly one place (pkg/dqlite). This helper retries whole
	// transaction closures; the pkg/db connection-pool retry covers single
	// autocommit statements.
	return dqlite.IsContentionError(err)
}

func derefUUID(id *uuid.UUID) uuid.UUID {
	return ptr.Deref(id)
}

func ParseNodeLabels(raw string) map[string]string {
	values := map[string]string{}
	for entry := range strings.SplitSeq(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}

		parts := strings.SplitN(entry, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if key == "" || value == "" {
			continue
		}
		values[key] = value
	}
	return values
}
