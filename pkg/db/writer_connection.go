package db

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/pkg/dqlite"
	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
)

// writerStallBound caps how long one write connection may sit on immediate
// "database is locked" replies before it is rolled back and replaced.
// dqlite returns those in milliseconds; busy_timeout does not apply on the
// Raft write path. A session left inside a transaction holds the leader's
// write lock for every other member until that session is reset. Five
// seconds is the configured busy timeout and the cap on the 65s wedge in
// #600. A shorter streak keeps the connection: discarding on every busy
// tick would reconnect for ordinary contention.
const writerStallBound = 5 * time.Second

// writerNow is replaced by tests that cross writerStallBound without sleeping.
var writerNow = time.Now

// Preserve the native driver's context-aware paths when wrapping the writer.
type nativeWriterConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
}

var _ nativeWriterConn = (*dqlitedriver.Conn)(nil)

type writerConnector struct{ driver.Connector }

func (c writerConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	native, ok := conn.(nativeWriterConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected dqlite writer connection %T", conn)
	}
	return &writerConn{nativeWriterConn: native}, nil
}

type writerConn struct {
	nativeWriterConn
	poisoned    bool
	lockedSince time.Time
}

func (c *writerConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.nativeWriterConn.ExecContext(ctx, query, args)
	c.observe(err)
	return result, err
}

func (c *writerConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.nativeWriterConn.QueryContext(ctx, query, args)
	c.observe(err)
	return rows, err
}

func (c *writerConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.nativeWriterConn.BeginTx(ctx, opts)
	c.observe(err)
	return tx, err
}

func (c *writerConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.nativeWriterConn.PrepareContext(ctx, query)
	c.observe(err)
	return stmt, err
}

// observe rolls this connection back and retires it when the session can no
// longer be reused. A nil error ends a lock streak. Ordinary contention under
// writerStallBound keeps the same connection.
func (c *writerConn) observe(err error) {
	if err == nil {
		c.lockedSince = time.Time{}
		return
	}
	if dqlite.IsConnPoolPoisonedError(err) || c.lockStalled(err) {
		c.reset()
		return
	}
	if !isImmediateLock(err) {
		c.lockedSince = time.Time{}
	}
}

// lockStalled reports whether this connection has been failing with an
// immediate lock error since at least writerStallBound ago. The first error
// of a streak only records the time.
func (c *writerConn) lockStalled(err error) bool {
	if !isImmediateLock(err) {
		return false
	}
	now := writerNow()
	if c.lockedSince.IsZero() {
		c.lockedSince = now
		return false
	}
	return now.Sub(c.lockedSince) >= writerStallBound
}

// reset ends a leftover transaction on this connection, then makes
// database/sql close it. ROLLBACK runs here, on the session that failed,
// so the leader drops the write lock before the pool slot is released.
// Close still runs when ROLLBACK itself fails: dropping the gateway aborts
// whatever the explicit rollback could not.
func (c *writerConn) reset() {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = c.nativeWriterConn.ExecContext(ctx, "ROLLBACK", nil)
	c.poisoned = true
	c.lockedSince = time.Time{}
}

func isImmediateLock(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "database schema is locked")
}

// database/sql validates the physical connection before handing it to a
// waiter. Keep the original statement error for the bounded contention retry.
func (c *writerConn) IsValid() bool { return !c.poisoned }
