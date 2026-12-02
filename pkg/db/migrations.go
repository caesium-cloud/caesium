package db

import (
	"context"
	"fmt"
	"strings"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// taskRunJobRunTaskIndexName is the composite index on task_runs that fan-out
// widened. The NAME is unchanged from before fan-out — which is exactly the
// problem this migration exists to solve.
const taskRunJobRunTaskIndexName = "idx_taskrun_jobrun_task"

// MigrateTaskRunUniquePartitionIndex drops a pre-fan-out
// idx_taskrun_jobrun_task so AutoMigrate can recreate it in its fan-out shape:
// UNIQUE over (job_run_id, task_id, partition_index).
//
// Why an explicit migration is required. Stream A1 changed the struct tags on
// models.TaskRun from `index:idx_taskrun_jobrun_task` to
// `uniqueIndex:idx_taskrun_jobrun_task` and added partition_index as a third
// member — but kept the index NAME. GORM's AutoMigrate only ever asks
// "does an index with this name exist?"; when it does, it leaves it completely
// alone. It never compares the existing index's columns or its uniqueness
// against the model. So on a fresh database the new tags produce the right
// index and everything looks correct in CI, while every EXISTING deployment
// silently keeps the old two-column, non-unique index forever. The unique
// (job_run_id, task_id, partition_index) constraint — the core invariant that
// makes a TaskRun row addressable under fan-out, and the DB-level backstop
// against a double expansion inserting duplicate instances — would simply never
// be enforced in production, with no error anywhere.
//
// The fix is idempotent and safe to run on every boot:
//
//  1. Read the existing index definition (nothing to do if there is none —
//     AutoMigrate creates the correct one).
//  2. If it is already UNIQUE and already covers partition_index, leave it.
//  3. Otherwise DROP it; AutoMigrate, which runs immediately after, recreates it
//     from the current struct tags.
//
// Dropping is safe with respect to data: the new index is strictly wider than
// the old one, so any row set the old index permitted (one row per
// (job_run_id, task_id), i.e. partition_index 0) satisfies the new uniqueness,
// and a database that already holds fanned rows has distinct partition_index
// values per group by construction. There is no window in which queries lose
// their index either — both steps run inside the same Migrate() call before the
// server starts serving.
func MigrateTaskRunUniquePartitionIndex(conn *gorm.DB) error {
	if conn == nil {
		return nil
	}
	definition, found, err := taskRunIndexDefinition(conn)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if indexIsUniqueOverPartitionIndex(definition) {
		return nil
	}
	log.Info("migrating task_runs composite index to UNIQUE (job_run_id, task_id, partition_index)",
		"index", taskRunJobRunTaskIndexName)
	if err := conn.Exec(fmt.Sprintf("DROP INDEX IF EXISTS %s", taskRunJobRunTaskIndexName)).Error; err != nil {
		return fmt.Errorf("db: drop stale %s: %w", taskRunJobRunTaskIndexName, err)
	}
	return nil
}

// taskRunIndexDefinition returns the DDL of the existing composite index, and
// whether it exists at all. Dialect-aware: the dqlite/sqlite family keeps index
// DDL in sqlite_master, Postgres in pg_indexes.
func taskRunIndexDefinition(conn *gorm.DB) (string, bool, error) {
	var (
		definition string
		query      string
		args       []any
	)
	switch strings.ToLower(conn.Name()) {
	case "postgres":
		query = "SELECT COALESCE(indexdef, '') FROM pg_indexes WHERE tablename = 'task_runs' AND indexname = ?"
		args = []any{taskRunJobRunTaskIndexName}
	default:
		// dqlite, sqlite, sqlite3 — all sqlite_master-shaped.
		query = "SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'index' AND name = ?"
		args = []any{taskRunJobRunTaskIndexName}
	}

	rows, err := conn.Raw(query, args...).Rows()
	if err != nil {
		// A missing catalog table (sqlite_master always exists; pg_indexes always
		// exists) is not expected, but a brand-new database with no task_runs
		// table simply yields no rows rather than an error.
		return "", false, fmt.Errorf("db: inspect %s: %w", taskRunJobRunTaskIndexName, err)
	}
	defer func() { _ = rows.Close() }()

	if !rows.Next() {
		return "", false, rows.Err()
	}
	if err := rows.Scan(&definition); err != nil {
		return "", false, fmt.Errorf("db: scan %s definition: %w", taskRunJobRunTaskIndexName, err)
	}
	return definition, true, rows.Err()
}

// indexIsUniqueOverPartitionIndex reports whether an index DDL already matches
// the post-fan-out shape. An index row with an EMPTY definition (sqlite reports
// NULL sql for indexes it created implicitly from a table constraint) is treated
// as not matching, so it is dropped and rebuilt from the struct tags — the
// conservative direction.
func indexIsUniqueOverPartitionIndex(definition string) bool {
	lowered := strings.ToLower(definition)
	return strings.Contains(lowered, "unique") && strings.Contains(lowered, "partition_index")
}

// datasetStateIdentityIndexName is the natural key of dataset_states. The name
// is unchanged from the pre-partition (namespace, name) index; AutoMigrate
// will not widen an index whose name already exists, so an existing deployment
// would refuse a second partition of the same dataset forever.
const datasetStateIdentityIndexName = "idx_dataset_state_identity"

// MigrateDatasetStatePartitionIndex adds dataset_states.partition (NOT NULL
// default ”) and drops a pre-partition idx_dataset_state_identity so
// AutoMigrate can recreate it UNIQUE over (namespace, name, partition).
//
// The column is added here, before the drop, so existing rows land on the
// whole-dataset key. Empty string, not NULL: SQLite UNIQUE treats NULLs as
// distinct, which would allow duplicate absent partitions. A named partition
// is then a different key and does not collide with those rows.
//
// A database with no dataset_states table is a no-op; AutoMigrate creates the
// column and the index together. An index that is already UNIQUE and already
// covers partition is left alone.
func MigrateDatasetStatePartitionIndex(conn *gorm.DB) error {
	if conn == nil || !conn.Migrator().HasTable(&models.DatasetState{}) {
		return nil
	}
	if !conn.Migrator().HasColumn(&models.DatasetState{}, "Partition") {
		if err := addDatasetStatePartitionColumn(conn); err != nil {
			return err
		}
	}
	definition, found, err := datasetStateIdentityIndexDefinition(conn)
	if err != nil {
		return err
	}
	if !found || indexCoversDatasetPartition(definition) {
		return nil
	}
	log.Info("migrating dataset_states identity index to UNIQUE (namespace, name, partition)",
		"index", datasetStateIdentityIndexName)
	if err := conn.Exec(fmt.Sprintf("DROP INDEX IF EXISTS %s", datasetStateIdentityIndexName)).Error; err != nil {
		return fmt.Errorf("db: drop stale %s: %w", datasetStateIdentityIndexName, err)
	}
	return nil
}

func addDatasetStatePartitionColumn(conn *gorm.DB) error {
	stmt := "ALTER TABLE dataset_states ADD COLUMN partition text NOT NULL DEFAULT ''"
	if err := conn.Exec(stmt).Error; err != nil {
		return fmt.Errorf("db: add dataset_states.partition: %w", err)
	}
	return nil
}

func datasetStateIdentityIndexDefinition(conn *gorm.DB) (string, bool, error) {
	var (
		definition string
		query      string
		args       []any
	)
	switch strings.ToLower(conn.Name()) {
	case "postgres":
		query = "SELECT COALESCE(indexdef, '') FROM pg_indexes WHERE tablename = 'dataset_states' AND indexname = ?"
		args = []any{datasetStateIdentityIndexName}
	default:
		query = "SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'index' AND name = ?"
		args = []any{datasetStateIdentityIndexName}
	}
	rows, err := conn.Raw(query, args...).Rows()
	if err != nil {
		return "", false, fmt.Errorf("db: inspect %s: %w", datasetStateIdentityIndexName, err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return "", false, rows.Err()
	}
	if err := rows.Scan(&definition); err != nil {
		return "", false, fmt.Errorf("db: scan %s definition: %w", datasetStateIdentityIndexName, err)
	}
	return definition, true, rows.Err()
}

// indexCoversDatasetPartition reports whether the identity index already
// includes the partition column. An empty definition (SQLite reports NULL sql
// for an implicit table constraint) does not match, so it is dropped and
// rebuilt from the struct tags.
func indexCoversDatasetPartition(definition string) bool {
	lowered := strings.ToLower(definition)
	return strings.Contains(lowered, "unique") && strings.Contains(lowered, "partition")
}

// MigrateNamespaceDefaults repairs legacy NULL/empty ownership before
// AutoMigrate tightens the columns. It never derives historical ownership from
// the mutable job: old rows belong to default; explicit namespaces are retained.
// The one exception is the built-in triage-only AgentProfile, which moves to the
// cluster-shared namespace "*" so every job namespace can keep referencing the
// advertised default (design §10.4). Shared objects (notification channels and
// policies, agent profiles) are catalog-only; on a handle without the table or
// column (hot shards, cold, channels and policies before the upgrade) each
// model is skipped. Run this on catalog, hot shards and cold storage because
// JobRun is sharded.
func MigrateNamespaceDefaults(conn *gorm.DB) error {
	if conn == nil {
		return nil
	}
	return conn.Transaction(func(tx *gorm.DB) error {
		if tx.Migrator().HasTable(&models.AgentProfile{}) && tx.Migrator().HasColumn(&models.AgentProfile{}, "Namespace") {
			if err := tx.Unscoped().Model(&models.AgentProfile{}).
				Where("name = ? AND (namespace IS NULL OR namespace = '')", models.DefaultTriageOnlyProfileName).
				UpdateColumn("namespace", models.ClusterNamespace).Error; err != nil {
				return fmt.Errorf("db: move built-in %s profile to the shared namespace: %w", models.DefaultTriageOnlyProfileName, err)
			}
		}
		for _, model := range []any{
			&models.Job{}, &models.JobRun{}, &models.Backfill{}, &models.Incident{},
			&models.NotificationChannel{}, &models.NotificationPolicy{}, &models.AgentProfile{},
		} {
			if !tx.Migrator().HasTable(model) || !tx.Migrator().HasColumn(model, "Namespace") {
				continue
			}
			if err := tx.Unscoped().Model(model).Where("namespace IS NULL OR namespace = ''").UpdateColumn("namespace", models.DefaultNamespace).Error; err != nil {
				return fmt.Errorf("db: normalize namespace on %T: %w", model, err)
			}
		}
		if !tx.Migrator().HasTable(&models.Incident{}) {
			return nil
		}
		var incidents []models.Incident
		if err := tx.Select("id", "job_id", "task_name", "class", "namespace", "dedupe_key", "active_dedupe_key").Find(&incidents).Error; err != nil {
			return err
		}
		// A partially migrated or otherwise invalid catalog can hold both the
		// legacy and namespaced active keys for one incident identity. Do not
		// merge or suppress either history: stop the upgrade with their IDs.
		activeOwners := make(map[string]string, len(incidents))
		for _, inc := range incidents {
			if inc.ActiveDedupeKey == nil {
				continue
			}
			key := *inc.ActiveDedupeKey
			legacy := fmt.Sprintf("%s|%s|%s", inc.JobID, inc.TaskName, inc.Class)
			if inc.DedupeKey == legacy && key == legacy {
				key = fmt.Sprintf("%s|%s", models.NamespaceOrDefault(inc.Namespace), legacy)
			}
			if owner, exists := activeOwners[key]; exists {
				return fmt.Errorf("db: namespace migration active dedupe key collision %q between incidents %s and %s; resolve the conflicting incident records before retrying", key, owner, inc.ID)
			}
			activeOwners[key] = inc.ID.String()
		}
		for _, inc := range incidents {
			legacy := fmt.Sprintf("%s|%s|%s", inc.JobID, inc.TaskName, inc.Class)
			if inc.DedupeKey != legacy {
				continue
			}
			key := fmt.Sprintf("%s|%s", models.NamespaceOrDefault(inc.Namespace), legacy)
			updates := map[string]any{"dedupe_key": key}
			if inc.ActiveDedupeKey != nil && *inc.ActiveDedupeKey == legacy {
				updates["active_dedupe_key"] = key
			}
			if err := tx.Model(&models.Incident{}).Where("id = ?", inc.ID).Updates(updates).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// ensureNamespaceConstraint covers dialects whose AutoMigrate skips tightening
// a nullable column when its other metadata already matches the new model.
func ensureNamespaceConstraint(conn *gorm.DB, model any) error {
	switch model.(type) {
	case *models.Job, *models.JobRun, *models.Backfill, *models.Incident,
		*models.NotificationChannel, *models.NotificationPolicy, *models.AgentProfile:
	default:
		return nil
	}
	columns, err := conn.Migrator().ColumnTypes(model)
	if err != nil {
		return err
	}
	for _, column := range columns {
		if column.Name() != "namespace" {
			continue
		}
		if nullable, known := column.Nullable(); known && nullable {
			return conn.Migrator().AlterColumn(model, "Namespace")
		}
	}
	return nil
}

// MigrateDagSnapshotSequence backfills dag_snapshots.sequence, the per-job
// monotonic insertion ordinal added after the table shipped, for rows written
// before the column existed. It runs after AutoMigrate has added the column.
//
// For every job holding an unassigned row (NULL or 0) it renumbers that job's
// snapshots 1..n in (existing sequence, created_at, id) order: assigned rows
// keep their relative order and sort after unassigned legacy rows, and legacy
// rows are ordered by the only temporal keys they have (created_at, then the
// snapshot id as a stable tiebreak, which cannot be improved for rows written
// before the column existed). A job whose rows are already numbered is not
// touched, so the migration is idempotent and a no-op on a fresh database. It
// runs in one transaction per job, so a crash cannot leave a job half-numbered.
func MigrateDagSnapshotSequence(conn *gorm.DB) error {
	if conn == nil {
		return nil
	}
	if !conn.Migrator().HasTable(&models.DagSnapshot{}) || !conn.Migrator().HasColumn(&models.DagSnapshot{}, "Sequence") {
		return nil
	}
	var jobIDs []uuid.UUID
	if err := conn.Model(&models.DagSnapshot{}).
		Where("sequence IS NULL OR sequence = 0").
		Distinct().
		Pluck("job_id", &jobIDs).Error; err != nil {
		return fmt.Errorf("db: find unsequenced dag snapshots: %w", err)
	}
	for _, jobID := range jobIDs {
		// The whole per-job transaction is retried on transient contention: on
		// native dqlite a read-first transaction cannot upgrade to the writer
		// if another node committed in between (SQLITE_BUSY), and the renumber
		// is idempotent, so re-running it from the top is safe.
		err := TransactionOn(context.Background(), conn, func(tx *gorm.DB) error {
			var rows []models.DagSnapshot
			if err := tx.Select("id", "sequence", "created_at").
				Where("job_id = ?", jobID).
				Order("COALESCE(sequence, 0) asc, created_at asc, id asc").
				Find(&rows).Error; err != nil {
				return err
			}
			for idx := range rows {
				want := int64(idx + 1)
				if rows[idx].Sequence == want {
					continue
				}
				if err := tx.Model(&models.DagSnapshot{}).
					Where("id = ?", rows[idx].ID).
					UpdateColumn("sequence", want).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("db: backfill dag snapshot sequence for job %s: %w", jobID, err)
		}
	}
	return nil
}

// unreapedKubernetesPodIndexName is the partial index that keeps the leader's
// reclaim scan on pods that have not been deleted yet.
const unreapedKubernetesPodIndexName = "idx_taskrun_unreaped_k8s"

// MigrateUnreapedKubernetesPodIndex creates the partial index behind
// Store.abandonedKubernetesPods. The scan is engine = kubernetes, a non-empty
// runtime id, and reaped_runtime_id <> runtime_id. Without the partial index
// that predicate still returns only unreaped rows, but the leader's reclaim
// tick would read every historical Kubernetes task to do it. The index runs
// after AutoMigrate has added reaped_runtime_id. It is idempotent.
func MigrateUnreapedKubernetesPodIndex(conn *gorm.DB) error {
	if conn == nil {
		return nil
	}
	if !conn.Migrator().HasTable(&models.TaskRun{}) || !conn.Migrator().HasColumn(&models.TaskRun{}, "ReapedRuntimeID") {
		return nil
	}
	stmt := `CREATE INDEX IF NOT EXISTS ` + unreapedKubernetesPodIndexName +
		` ON task_runs (id) WHERE engine = 'kubernetes' AND runtime_id <> '' AND reaped_runtime_id <> runtime_id`
	if err := conn.Exec(stmt).Error; err != nil {
		return fmt.Errorf("db: create unreaped kubernetes pod index: %w", err)
	}
	return nil
}

// MigrateRateLimitTokenNamespace widens rate_limit_tokens' primary key from
// (resource, window_key) to (namespace, resource, window_key) so one
// namespace's consumption of a declared resource cannot exhaust another
// namespace's rate-limit budget (issue #395).
//
// Why an explicit migration is required: GORM's AutoMigrate adds a new column
// via ALTER TABLE ADD COLUMN but does NOT rebuild an existing table's PRIMARY
// KEY on SQLite/dqlite or PostgreSQL. Without widening the primary key first,
// the limiter's atomic ON CONFLICT(namespace, resource, window_key) upsert
// fails against an upgraded database.
//
// Existing in-flight windows are preserved under the default namespace. Fresh
// databases (no table yet) and already-migrated databases (column present) are
// no-ops, making the migration idempotent on every boot.
func MigrateRateLimitTokenNamespace(conn *gorm.DB) error {
	if conn == nil || !conn.Migrator().HasTable(&models.RateLimitToken{}) {
		return nil
	}
	if conn.Migrator().HasColumn(&models.RateLimitToken{}, "Namespace") {
		return nil
	}
	log.Info("migrating rate_limit_tokens primary key to (namespace, resource, window_key)")
	return conn.Transaction(func(tx *gorm.DB) error {
		switch strings.ToLower(tx.Name()) {
		case "postgres":
			if err := tx.Exec(`ALTER TABLE rate_limit_tokens ADD COLUMN namespace text NOT NULL DEFAULT 'default'`).Error; err != nil {
				return fmt.Errorf("db: add rate_limit_tokens.namespace: %w", err)
			}
			var pkName string
			if err := tx.Raw(`SELECT conname FROM pg_constraint WHERE conrelid = 'rate_limit_tokens'::regclass AND contype = 'p'`).Scan(&pkName).Error; err != nil {
				return fmt.Errorf("db: inspect rate_limit_tokens primary key: %w", err)
			}
			if pkName != "" {
				quoted := `"` + strings.ReplaceAll(pkName, `"`, `""`) + `"`
				if err := tx.Exec(`ALTER TABLE rate_limit_tokens DROP CONSTRAINT ` + quoted).Error; err != nil {
					return fmt.Errorf("db: drop legacy rate_limit_tokens primary key %q: %w", pkName, err)
				}
			}
			if err := tx.Exec(`ALTER TABLE rate_limit_tokens ADD PRIMARY KEY (namespace, resource, window_key)`).Error; err != nil {
				return fmt.Errorf("db: create namespaced rate_limit_tokens primary key: %w", err)
			}
			return nil
		default:
			// Read existing rows, recreate the table using GORM's own CreateTable
			// DDL (so the subsequent AutoMigrate sees an exact schema match and
			// never triggers a SQLite table rebuild), and restore them under
			// namespace='default'.
			var existing []models.RateLimitToken
			if err := tx.Raw(`
SELECT 'default' AS namespace, resource, window_key, consumed, limit_val, expires_at
FROM rate_limit_tokens`).Scan(&existing).Error; err != nil {
				return fmt.Errorf("db: read legacy rate_limit_tokens rows: %w", err)
			}
			if err := tx.Exec(`DROP TABLE rate_limit_tokens`).Error; err != nil {
				return fmt.Errorf("db: drop legacy rate_limit_tokens: %w", err)
			}
			if err := tx.Migrator().CreateTable(&models.RateLimitToken{}); err != nil {
				return fmt.Errorf("db: create namespaced rate_limit_tokens: %w", err)
			}
			if len(existing) > 0 {
				if err := tx.Create(&existing).Error; err != nil {
					return fmt.Errorf("db: restore rate_limit_tokens rows: %w", err)
				}
			}
			return nil
		}
	})
}
