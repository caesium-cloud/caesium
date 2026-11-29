package db

import (
	"context"
	"database/sql/driver"
	"fmt"

	"github.com/caesium-cloud/caesium/pkg/dqlite"
	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
)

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
	poisoned bool
}

func (c *writerConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.nativeWriterConn.ExecContext(ctx, query, args)
	if dqlite.IsConnPoolPoisonedError(err) {
		c.poisoned = true
	}
	return result, err
}

func (c *writerConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.nativeWriterConn.QueryContext(ctx, query, args)
	if dqlite.IsConnPoolPoisonedError(err) {
		c.poisoned = true
	}
	return rows, err
}

// database/sql validates the physical connection before handing it to a
// waiter. Keep the original statement error for the bounded contention retry.
func (c *writerConn) IsValid() bool { return !c.poisoned }
