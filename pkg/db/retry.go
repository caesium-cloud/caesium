package db

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/internal/dbretry"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/pkg/dqlite"
	"gorm.io/gorm"
)

// BusyRetryBackoffs is the shared retry schedule for transient dqlite/SQLite
// contention. Total max wait ~2.27s across 8 retries: the budget must outlast
// worst-case transient write-lock windows, which under burst catalog contention
// exceed a few hundred ms. It is the single source of truth for the autocommit
// pool retry here and the per-transaction busy-retry helpers in internal/run and
// internal/backfill, so the layers compose predictably and cannot drift.
var BusyRetryBackoffs = []time.Duration{
	10 * time.Millisecond,
	20 * time.Millisecond,
	40 * time.Millisecond,
	80 * time.Millisecond,
	160 * time.Millisecond,
	320 * time.Millisecond,
	640 * time.Millisecond,
	1000 * time.Millisecond,
}

// Transaction runs fn inside a single transaction against the default
// connection, retrying the whole transaction on transient dqlite contention.
//
// Use this for multi-statement units that must commit atomically. Statements
// issued inside a transaction bypass the connection pool's per-statement retry
// (re-running one statement of a partially-applied transaction would be
// unsafe), so the entire BEGIN..COMMIT is retried here on the shared
// BusyRetryBackoffs budget. A rolled-back transaction leaves no state, so
// re-running fn from the top is safe for the database. COMMIT can fail after fn
// returned nil, so anything fn left in memory is fn's to reset on the next run.
func Transaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return transaction(ctx, Connection(), fn)
}

// TransactionOn is Transaction against conn: the whole transaction is retried
// on transient contention. Services that hold their own connection (and tests
// that hand them one) use it for multi-statement writes. opts reach every
// attempt's BEGIN, which is how a read-only snapshot stays one across retries.
func TransactionOn(ctx context.Context, conn *gorm.DB, fn func(tx *gorm.DB) error, opts ...*sql.TxOptions) error {
	return transaction(ctx, conn, fn, opts...)
}

func transaction(ctx context.Context, conn *gorm.DB, fn func(tx *gorm.DB) error, opts ...*sql.TxOptions) error {
	return transactionWithPolicy(ctx, conn, busyRetryPolicy(BusyRetryBackoffs, sleepRetry), fn, opts...)
}

func transactionWithPolicy(ctx context.Context, conn *gorm.DB, policy dbretry.Policy, fn func(tx *gorm.DB) error, opts ...*sql.TxOptions) error {
	conn = conn.WithContext(ctx)
	return dbretry.Retry(ctx, policy, func() error { return conn.Transaction(fn, opts...) })
}

func busyRetryPolicy(backoffs []time.Duration, wait func(context.Context, time.Duration) error) dbretry.Policy {
	return dbretry.Policy{
		Backoffs:  backoffs,
		Retryable: dqlite.IsContentionError,
		Wait:      wait,
		OnRetry:   func(error) { metrics.DBBusyRetriesTotal.Inc() },
	}
}

// retryConnPool is a gorm.ConnPool decorator that transparently retries a
// single autocommit statement when it fails with a transient contention error
// (e.g. "database is locked", "checkpoint in progress").
//
// SAFETY: this only ever wraps the connection POOL, never a transaction. GORM
// runs an explicit transaction (db.Transaction(fn) / db.Begin()) by calling
// BeginTx and then issuing every statement against a raw *sql.Tx. The returned
// transaction guards its connection at completion, while statement methods
// delegate directly to that *sql.Tx and are NEVER retried individually — re-running one
// statement against a transaction the DB may have already rolled back would
// corrupt state. Whole-transaction retry remains owned by the existing
// withStoreBusyRetry / withBusyRetry closures, which re-run the entire
// BEGIN..COMMIT unit.
//
// Because the catalog/dqlite connections are opened with
// SkipDefaultTransaction=true, top-level single-row Create/Update/Delete also
// execute as one autocommit ExecContext through this decorator (a single
// INSERT/UPDATE/DELETE is atomic in SQLite/dqlite regardless of an enclosing
// BEGIN/COMMIT), so they are retried safely too.
type retryConnPool struct {
	pool      gorm.ConnPool
	poolLabel string
	backoffs  []time.Duration
	wait      func(context.Context, time.Duration) error
}

// Compile-time assertions that the decorator satisfies the interfaces GORM
// type-asserts on the connection pool.
var (
	_ gorm.ConnPool         = (*retryConnPool)(nil)
	_ gorm.ConnPoolBeginner = (*retryConnPool)(nil)
	_ gorm.GetDBConnector   = (*retryConnPool)(nil)
)

func newRetryConnPool(pool gorm.ConnPool) *retryConnPool {
	return newLabeledRetryConnPool(pool, "default")
}

func newLabeledRetryConnPool(pool gorm.ConnPool, label string) *retryConnPool {
	if label == "" {
		label = "default"
	}
	return &retryConnPool{pool: pool, poolLabel: label, backoffs: BusyRetryBackoffs, wait: sleepRetry}
}

func (p *retryConnPool) label() string {
	if p.poolLabel == "" {
		return "default"
	}
	return p.poolLabel
}

func observeDBOp(pool, op string, elapsed time.Duration) {
	metrics.DBPoolStatementsTotal.WithLabelValues(pool, op).Inc()
	metrics.DBQueryDurationSeconds.WithLabelValues(pool, op).Observe(elapsed.Seconds())
}

func classifySQLOp(query string) string {
	q := strings.TrimSpace(query)
	switch {
	case hasSQLKeyword(q, "SELECT"):
		return "select"
	case hasSQLKeyword(q, "INSERT"):
		return "insert"
	case hasSQLKeyword(q, "UPDATE"):
		return "update"
	case hasSQLKeyword(q, "DELETE"):
		return "delete"
	case hasSQLKeyword(q, "BEGIN"):
		return "begin"
	default:
		return "other"
	}
}

func hasSQLKeyword(query, keyword string) bool {
	if len(query) < len(keyword) || !strings.EqualFold(query[:len(keyword)], keyword) {
		return false
	}
	if len(query) == len(keyword) {
		return true
	}
	switch query[len(keyword)] {
	case ' ', '\t', '\n', '\r', '\f', '\v', '(', ';':
		return true
	default:
		return false
	}
}

// retry runs fn, retrying on transient contention with bounded backoff+jitter.
// Non-contention errors (including sql.ErrNoRows / gorm.ErrRecordNotFound,
// which are not contention) return immediately.
func (p *retryConnPool) retry(ctx context.Context, fn func() error) error {
	var lastContention error
	err := dbretry.Retry(ctx, busyRetryPolicy(p.backoffs, p.wait), func() error {
		err := fn()
		if dqlite.IsContentionError(err) {
			lastContention = err
		}
		return err
	})
	// A canceled backoff must remain classifiable both as cancellation and as
	// the contention that exhausted this operation's progress. Otherwise callers
	// lose their retryable/503 classification precisely when their budget ends.
	if lastContention != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return errors.Join(lastContention, err)
	}
	return err
}

func (p *retryConnPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	// Prepared statements are not used on the contention-prone hot paths;
	// delegate without retry to avoid double-preparing on a retry.
	return p.pool.PrepareContext(ctx, query)
}

func (p *retryConnPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	var (
		res sql.Result
		err error
	)
	start := time.Now()
	err = p.retry(ctx, func() error {
		res, err = p.pool.ExecContext(ctx, query, args...)
		return err
	})
	observeDBOp(p.label(), classifySQLOp(query), time.Since(start))
	return res, err
}

func (p *retryConnPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	var (
		rows *sql.Rows
		err  error
	)
	start := time.Now()
	err = p.retry(ctx, func() error {
		rows, err = p.pool.QueryContext(ctx, query, args...)
		return err
	})
	observeDBOp(p.label(), classifySQLOp(query), time.Since(start))
	return rows, err
}

func (p *retryConnPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	// database/sql defers all errors from QueryRowContext to (*sql.Row).Scan,
	// and *sql.Row has no exported constructor, so the decorator cannot inspect
	// the result or re-run across the caller's Scan boundary. We therefore
	// delegate plainly rather than probe-then-call (the previous approach issued
	// two round-trips on every call and still left the real call unretried).
	//
	// This is an acceptable gap: GORM only routes through QueryRowContext for
	// the explicit `.Row()` API, whose sole users in this codebase are the
	// schema migrator's sqlite_master / PRAGMA reads in pkg/dqlite/migrator.go.
	// Those run at startup against low-contention metadata, before the server
	// takes traffic. Every hot-path read goes through QueryContext (First/Take/
	// Find/Scan all use it), which IS retried above.
	start := time.Now()
	row := p.pool.QueryRowContext(ctx, query, args...)
	observeDBOp(p.label(), classifySQLOp(query), time.Since(start))
	return row
}

// BeginTx retries acquisition/BEGIN only. A pinned connection keeps failed
// transaction cleanup from returning an active SQLite snapshot to the pool.
// The guard delegates statements directly and never retries COMMIT/ROLLBACK.
func (p *retryConnPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	pool, err := p.GetDBConn()
	if err != nil {
		return nil, err
	}
	var tx gorm.ConnPool
	start := time.Now()
	err = p.retry(ctx, func() error {
		var beginErr error
		tx, beginErr = beginGuardedTransaction(ctx, pool, opts)
		return beginErr
	})
	label := p.label()
	if guard, ok := tx.(*guardedTx); ok {
		guard.poolLabel = label
	}
	observeDBOp(label, "begin", time.Since(start))
	return tx, err
}

// GetDBConn lets gorm's db.DB() reach the underlying *sql.DB for pool
// configuration (SetMaxOpenConns, etc.).
func (p *retryConnPool) GetDBConn() (*sql.DB, error) {
	if sqlDB, ok := p.pool.(*sql.DB); ok {
		return sqlDB, nil
	}
	if connector, ok := p.pool.(gorm.GetDBConnector); ok {
		return connector.GetDBConn()
	}
	return nil, gorm.ErrInvalidDB
}

// Ping is consulted by gorm.Open via an interface assertion on the pool.
func (p *retryConnPool) Ping() error {
	if pinger, ok := p.pool.(interface{ Ping() error }); ok {
		return pinger.Ping()
	}
	return nil
}

func sleepRetry(ctx context.Context, base time.Duration) error {
	timer := time.NewTimer(jitterRetryBackoff(base))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func jitterRetryBackoff(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	maxJitter := int64(base / 5)
	if maxJitter <= 0 {
		return base
	}
	return base - time.Duration(rand.Int64N(maxJitter+1))
}

// retryPlugin is a gorm.Plugin that wraps the connection pool with
// retryConnPool so every autocommit statement issued through the *gorm.DB is
// covered by contention retry, regardless of which call site issues it.
type retryPlugin struct{}

func (retryPlugin) Name() string { return "caesium:busy_retry" }

func (retryPlugin) Initialize(db *gorm.DB) error {
	if db.ConnPool == nil {
		return nil
	}
	pool := db.ConnPool
	if _, already := pool.(*retryConnPool); !already {
		pool = newRetryConnPool(pool)
	}
	installConnPool(db, pool)
	return nil
}

// installConnPool updates both GORM's configured pool and the active statement
// pool. GORM clones Statement.ConnPool for queries and transactions after Open;
// changing Config.ConnPool alone leaves real SQL using the previous pool.
func installConnPool(db *gorm.DB, pool gorm.ConnPool) {
	db.ConnPool = pool
	if db.Statement != nil {
		db.Statement.ConnPool = pool
	}
}

// rwSplitConnPool routes reads and writes to separate underlying pools, each
// wrapped in contention retry. For internal dqlite this keeps reads concurrent
// (multi-connection read pool) while serializing writes on a single-connection
// write pool: concurrent writers QUEUE for the one write connection at the
// database/sql layer instead of colliding with SQLITE_BUSY. dqlite serializes
// writes through Raft and its busy_timeout is effectively a no-op, so a
// multi-connection pool turns transient write collisions into immediate
// "database is locked" errors; one writer makes them wait instead.
//
// Plain autocommit SELECTs go to the read pool; QueryContext and QueryRowContext
// also carry mutations (including INSERT ... RETURNING), which use the writer.
// ReadOnly transactions also use the read pool. ExecContext, writable
// transactions, and prepared statements use the write pool. Reads issued on a
// transaction handle use its own connection; plain SELECTs on the outer handle
// use the read pool. Writer-routed reads on the outer handle inside a writable
// transaction can deadlock waiting for that transaction's single connection.
// An open cursor from a writer-routed query also blocks subsequent writes until
// it is drained or closed.
type rwSplitConnPool struct {
	write *retryConnPool
	read  *retryConnPool
}

var (
	_ gorm.ConnPool         = (*rwSplitConnPool)(nil)
	_ gorm.ConnPoolBeginner = (*rwSplitConnPool)(nil)
	_ gorm.GetDBConnector   = (*rwSplitConnPool)(nil)
	_ io.Closer             = (*rwSplitConnPool)(nil)
)

func newRWSplitConnPool(writePool, readPool gorm.ConnPool) *rwSplitConnPool {
	return &rwSplitConnPool{
		write: newLabeledRetryConnPool(writePool, "write"),
		read:  newLabeledRetryConnPool(readPool, "read"),
	}
}

func (p *rwSplitConnPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return p.write.ExecContext(ctx, query, args...)
}

func (p *rwSplitConnPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return p.queryPool(query).QueryContext(ctx, query, args...)
}

func (p *rwSplitConnPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return p.queryPool(query).QueryRowContext(ctx, query, args...)
}

func (p *rwSplitConnPool) queryPool(query string) *retryConnPool {
	// Only an unambiguous single SELECT is eligible for the read pool. WITH
	// can introduce a mutation, PRAGMA can change settings, and multi-statement
	// strings can append a write after a SELECT. Unrecognised/comment-prefixed
	// SQL is conservatively sent to the serialized writer. This intentionally
	// avoids a partial SQL parser whose mistakes could admit concurrent writes.
	query = strings.TrimSpace(query)
	if len(query) > len("SELECT") && strings.EqualFold(query[:len("SELECT")], "SELECT") && !strings.ContainsRune(query, ';') {
		switch query[len("SELECT")] {
		case ' ', '\t', '\n', '\r', '\f', '\v', '(':
			return p.read
		}
	}
	return p.write
}

func (p *rwSplitConnPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return p.write.PrepareContext(ctx, query)
}

func (p *rwSplitConnPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	if opts != nil && opts.ReadOnly {
		// Keep snapshot reads away from the single serialized writer. Returning
		// guarded transaction still bypasses per-statement retry in either pool.
		return p.read.BeginTx(ctx, opts)
	}
	return p.write.BeginTx(ctx, opts)
}

func (p *rwSplitConnPool) GetDBConn() (*sql.DB, error) {
	return p.write.GetDBConn()
}

// ReadConnectionPool provides the physical pool for callers that need to pin a
// connection for read-only work. The caller remains responsible for enforcing
// read-only access and restoring any session state before returning the connection.
func ReadConnectionPool(db *gorm.DB) (*sql.DB, error) {
	if pool, ok := db.ConnPool.(*rwSplitConnPool); ok {
		return pool.read.GetDBConn()
	}
	return db.DB()
}

func (p *rwSplitConnPool) Ping() error {
	if err := p.write.Ping(); err != nil {
		return err
	}
	return p.read.Ping()
}

// Close closes both underlying pools. The read pool is otherwise unreachable
// via GetDBConn (which returns the write pool for gorm's db.DB()), so a
// shutdown path must go through here to release it.
func (p *rwSplitConnPool) Close() error {
	writeErr := closeRetryPool(p.write)
	readErr := closeRetryPool(p.read)
	if writeErr != nil {
		return writeErr
	}
	return readErr
}

func closeRetryPool(p *retryConnPool) error {
	sqlDB, err := p.GetDBConn()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}
