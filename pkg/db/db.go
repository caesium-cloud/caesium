package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/caesium-cloud/caesium/internal/dbretry"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/dqlite"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/log"
	_ "github.com/jackc/pgx/v4"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"go.uber.org/zap/zapcore"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	defaultMaxOpenConns = 4
	defaultMaxIdleConns = 2

	catalogDatabaseName = "caesium"
	historyDatabaseName = "caesium_history"
	hotShardNameFormat  = "caesium_hot_%02d"
)

var (
	routerOnce    sync.Once
	defaultRouter *Router
	routerErr     error
)

func gormLogLevel() gormlogger.LogLevel {
	switch log.GetLevel() {
	case zapcore.DebugLevel:
		return gormlogger.Info // log all queries
	case zapcore.InfoLevel, zapcore.WarnLevel:
		return gormlogger.Warn // errors + slow queries
	default:
		return gormlogger.Error // errors only
	}
}

func Connection() *gorm.DB {
	return DefaultRouter().Catalog()
}

// DefaultRouter returns the process-wide database router.
func DefaultRouter() *Router {
	routerOnce.Do(func() {
		defaultRouter, routerErr = openRouterFromEnv()
		if routerErr != nil {
			log.Fatal("failed to connect to database", "error", routerErr)
		}
	})

	return defaultRouter
}

func openRouterFromEnv() (*Router, error) {
	vars := env.Variables()
	dbType := strings.ToLower(strings.TrimSpace(vars.DatabaseType))
	shardCount := vars.DatabaseShards
	if shardCount <= 0 {
		shardCount = 1
	}
	if shardCount > 1 && !isInternalDqlite(dbType) {
		return nil, fmt.Errorf("CAESIUM_DATABASE_SHARDS > 1 requires the internal dqlite database backend")
	}

	catalog, err := openConnection(catalogDatabaseName, true)
	if err != nil {
		return nil, err
	}

	if isInternalDqlite(dbType) {
		pool, err := catalog.DB()
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := retryLayoutCheck(ctx, func() error { return checkRestoredLayout(ctx, pool, shardCount) }); err != nil {
			return nil, fmt.Errorf("check restored layout: %w", err)
		}
	}

	hot := make([]*gorm.DB, shardCount)
	if shardCount == 1 {
		hot[0] = catalog
	} else {
		for idx := range hot {
			conn, err := openConnection(fmt.Sprintf(hotShardNameFormat, idx), false)
			if err != nil {
				return nil, err
			}
			hot[idx] = conn
		}
	}

	cold := catalog
	if shardCount > 1 {
		cold, err = openConnection(historyDatabaseName, false)
		if err != nil {
			return nil, err
		}
	}

	router, err := NewRouter(catalog, hot, cold)
	if err != nil {
		return nil, err
	}

	log.Info(
		"database router initialized",
		"type", vars.DatabaseType,
		"shards", router.ShardCount(),
	)
	return router, nil
}

func openConnection(databaseName string, createForeignKeyConstraints bool) (*gorm.DB, error) {
	vars := env.Variables()
	dbType := strings.ToLower(strings.TrimSpace(vars.DatabaseType))

	log.Info("establishing db connection", "type", vars.DatabaseType, "database", databaseName)

	cfg := &gorm.Config{
		Logger: NewLogger().LogMode(gormLogLevel()),
		// Execute top-level single-row Create/Update/Delete as one autocommit
		// statement instead of wrapping each in an implicit BEGIN/COMMIT. A
		// single INSERT/UPDATE/DELETE is atomic in SQLite/dqlite regardless, so
		// this is safe, and it lets the connection-pool busy-retry (see
		// retryPlugin) cover single writes — the implicit transaction would
		// otherwise route the write onto a *sql.Tx that bypasses pool retry.
		// Explicit db.Transaction(fn) closures are unaffected by this flag.
		SkipDefaultTransaction: true,
	}
	// Shards omit cross-database FK DDL; native connections still enforce FKs.
	if !createForeignKeyConstraints {
		cfg.DisableForeignKeyConstraintWhenMigrating = true
	}

	var (
		conn *gorm.DB
		err  error
	)
	switch dbType {
	case "postgres":
		conn, err = gorm.Open(
			postgres.Open(vars.DatabaseDSN),
			cfg,
		)
	case "internal":
		fallthrough
	case dqlite.DriverName:
		fallthrough
	default:
		conn, err = gorm.Open(
			dqlite.Open(databaseName),
			cfg,
		)
	}
	if err != nil {
		return nil, err
	}

	if isInternalDqlite(dbType) {
		// gorm.Open started the local node, so its listener exists now and has
		// accepted only the connection that just read sqlite_version(). Turn
		// Nagle off on the node's sockets before the pools below open theirs
		// (see disableNagleOnDqliteNode, #588).
		disableNagleOnDqliteNode(vars.NodeAddress)
		// Internal dqlite: split reads and writes across two pools so writes
		// serialize on a single connection — concurrent writers queue at the
		// database/sql layer instead of colliding with SQLITE_BUSY, which dqlite
		// returns immediately (writes serialize through Raft and busy_timeout is
		// a no-op there) — while reads stay concurrent. Contention retry is
		// layered on inside the split for the rare checkpoint/poison cases.
		if err := installDqliteReadWriteSplit(conn, databaseName, vars.DatabaseMaxOpenConns, vars.DatabaseMaxIdleConns); err != nil {
			return nil, err
		}
	} else {
		// Postgres handles concurrent writes natively; wrap the single pool with
		// transparent busy-retry as the global backstop for transient contention.
		if err := conn.Use(retryPlugin{}); err != nil {
			return nil, err
		}
		if sqlDB, err := conn.DB(); err == nil {
			configureConnectionPool(sqlDB, vars.DatabaseMaxOpenConns, vars.DatabaseMaxIdleConns)
			registerDBStatsCollector(sqlDB, databaseName)
		}
	}

	return conn, nil
}

// Use the pool that opened the native node for reads. Only the serialized
// writer needs to invalidate poisoned physical connections before reuse.
func installDqliteReadWriteSplit(conn *gorm.DB, databaseName string, readMaxOpen, readMaxIdle int) error {
	readDB, err := conn.DB()
	if err != nil {
		return err
	}
	native, ok := readDB.Driver().(driver.DriverContext)
	if !ok {
		return fmt.Errorf("dqlite driver %T cannot open a writer connector", readDB.Driver())
	}
	connector, err := native.OpenConnector(databaseName)
	if err != nil {
		return err
	}
	writeDB := sql.OpenDB(writerConnector{connector})
	installReadWriteSplit(conn, writeDB, readDB, readMaxOpen, readMaxIdle)
	registerDBStatsCollector(readDB, databaseName+"_read")
	registerDBStatsCollector(writeDB, databaseName+"_write")
	return nil
}

func registerDBStatsCollector(sqlDB *sql.DB, name string) {
	if sqlDB == nil || name == "" {
		return
	}
	if err := prometheus.Register(collectors.NewDBStatsCollector(sqlDB, name)); err != nil {
		if _, ok := errors.AsType[prometheus.AlreadyRegisteredError](err); !ok {
			log.Warn("failed to register db stats collector", "db_name", name, "error", err)
		}
	}
}

func installReadWriteSplit(conn *gorm.DB, writeDB, readDB *sql.DB, readMaxOpen, readMaxIdle int) {
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	configureConnectionPool(readDB, readMaxOpen, readMaxIdle)

	installConnPool(conn, newRWSplitConnPool(writeDB, readDB))
}

func isInternalDqlite(dbType string) bool {
	switch strings.ToLower(strings.TrimSpace(dbType)) {
	case "", "internal", dqlite.DriverName:
		return true
	default:
		return false
	}
}

func configureConnectionPool(sqlDB *sql.DB, maxOpen, maxIdle int) {
	if sqlDB == nil {
		return
	}
	if maxOpen <= 0 {
		maxOpen = defaultMaxOpenConns
	}
	if maxIdle <= 0 {
		maxIdle = defaultMaxIdleConns
	}
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}

	sqlDB.SetMaxOpenConns(maxOpen)
	sqlDB.SetMaxIdleConns(maxIdle)
}

func Migrate() error {
	return migrateRouter(context.Background(), DefaultRouter(), migrateRetryBackoffs, sleepRetry)
}

// migrateRouter runs the startup migration against router under the bounded
// transient-error retry. A persistent failure is returned after the final
// attempt, wrapped so the log shows how many attempts were made.
func migrateRouter(ctx context.Context, router *Router, backoffs []time.Duration, wait func(context.Context, time.Duration) error) error {
	attempts := 0
	err := migrateWithRetry(ctx, func() error {
		attempts++
		return migrateOnce(router)
	}, backoffs, wait)
	if err != nil && isTransientMigrationError(err) {
		return fmt.Errorf("db: migration still failing after %d attempts: %w", attempts, err)
	}
	return err
}

// migrateRetryBackoffs bounds startup-migration retries (~31s total). Members
// restarted or replaced under load race the leader's writes: AutoMigrate can
// hit "database is locked", or lose a check-then-create race on a GORM index
// and see "already exists". Both are transient because the migration is
// idempotent and the re-run observes the other node's work.
var migrateRetryBackoffs = []time.Duration{
	250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second,
	4 * time.Second, 8 * time.Second, 15 * time.Second,
}

// isTransientMigrationError reports whether a migration failure is safe to
// retry: lock/busy contention, or an object another node created concurrently.
func isTransientMigrationError(err error) bool {
	if err == nil {
		return false
	}
	if dqlite.IsContentionError(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return (strings.Contains(msg, "index") || strings.Contains(msg, "table")) &&
		strings.Contains(msg, "already exists")
}

func migrateWithRetry(ctx context.Context, fn func() error, backoffs []time.Duration, wait func(context.Context, time.Duration) error) error {
	attempt := 0
	return dbretry.Retry(ctx, dbretry.Policy{
		Backoffs:  backoffs,
		Retryable: isTransientMigrationError,
		Wait:      wait,
		OnRetry: func(err error) {
			attempt++
			log.Warn("database migration hit a transient error; retrying",
				"attempt", attempt, "max_retries", len(backoffs), "error", err)
		},
	}, fn)
}

func migrateOnce(router *Router) (err error) {
	if err = MigrateNamespaceDefaults(router.Catalog()); err != nil {
		return err
	}
	if router.ShardCount() > 1 {
		for _, shard := range router.HotShards() {
			if err = MigrateNamespaceDefaults(shard); err != nil {
				return err
			}
		}
		if err = MigrateNamespaceDefaults(router.Cold()); err != nil {
			return err
		}
	}
	// Explicit index migrations run BEFORE AutoMigrate: AutoMigrate skips any
	// index whose NAME already exists, so a re-shaped index (same name, now
	// UNIQUE and covering a new column) has to be dropped first or the old one
	// survives forever on existing deployments. task_runs is a hot-path model, so
	// this runs on every connection that carries the table.
	if err = MigrateTaskRunUniquePartitionIndex(router.Catalog()); err != nil {
		return err
	}
	if router.ShardCount() > 1 {
		for _, shard := range router.HotShards() {
			if err = MigrateTaskRunUniquePartitionIndex(shard); err != nil {
				return err
			}
		}
		if err = MigrateTaskRunUniquePartitionIndex(router.Cold()); err != nil {
			return err
		}
	}

	// dataset_states is catalog-only. Drop a pre-partition identity index before
	// AutoMigrate so the recreated unique key is (namespace, name, partition);
	// an index whose name already exists is otherwise left unchanged.
	if err = MigrateDatasetStatePartitionIndex(router.Catalog()); err != nil {
		return err
	}
	if err = migrateModels(router.Catalog(), models.All...); err != nil {
		return err
	}
	// AutoMigrate has just added task_runs.reaped_runtime_id. The partial
	// index that keeps the reclaim scan off already-deleted pods needs that
	// column, so it runs after the model migration on every connection that
	// carries task_runs.
	if err = MigrateUnreapedKubernetesPodIndex(router.Catalog()); err != nil {
		return err
	}
	// AutoMigrate has just added dag_snapshots.sequence; number the rows that
	// predate it (idempotent, no-op once every row is sequenced).
	if err = MigrateDagSnapshotSequence(router.Catalog()); err != nil {
		return err
	}
	if router.ShardCount() > 1 {
		for _, shard := range router.HotShards() {
			if err = migrateModels(shard, hotPathModels()...); err != nil {
				return err
			}
			if err = MigrateUnreapedKubernetesPodIndex(shard); err != nil {
				return err
			}
		}
		if err = migrateModels(router.Cold(), hotPathModels()...); err != nil {
			return err
		}
		if err = MigrateUnreapedKubernetesPodIndex(router.Cold()); err != nil {
			return err
		}
	}

	var triggers []models.Trigger
	if err = router.Catalog().Where("type = ?", models.TriggerTypeHTTP).Find(&triggers).Error; err != nil {
		return err
	}
	for idx := range triggers {
		trigger := &triggers[idx]
		if err = trigger.ApplyDerivedFields(); err != nil {
			return err
		}
		if err = router.Catalog().
			Model(&models.Trigger{}).
			Where("id = ?", trigger.ID).
			Update("normalized_path", trigger.NormalizedPath).
			Error; err != nil {
			return err
		}
	}
	return nil
}

func migrateModels(conn *gorm.DB, models ...any) error {
	for _, model := range models {
		if err := conn.AutoMigrate(model); err != nil {
			return err
		}
		if err := ensureNamespaceConstraint(conn, model); err != nil {
			return err
		}
	}
	return nil
}

func hotPathModels() []any {
	return []any{
		&models.JobRun{},
		&models.TaskRun{},
		&models.DescriptorTombstone{},
		&models.CallbackRun{},
		&models.ExecutionEvent{},
		// run_checkpoints is per-run and transactionally local to task_runs, so
		// when sharding is enabled it must be migrated onto every hot shard.
		&models.RunCheckpoint{},
	}
}
