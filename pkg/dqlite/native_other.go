//go:build !linux

package dqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
)

// Supported reports whether this binary links the native embedded dqlite engine.
// Canonical's libdqlite is Linux-only, so non-Linux builds (such as the native
// macOS CLI) disable the embedded engine while keeping all client and local-dev
// commands operational.
func Supported() bool {
	return false
}

// OpenSQLDB is unavailable when the native embedded dqlite engine is not built.
func OpenSQLDB(context.Context, string) (*sql.DB, error) {
	return nil, fmt.Errorf("%w: %w", ErrNoNativeApp, ErrUnsupportedPlatform)
}

func openNativeConn(context.Context, string) (*sql.DB, error) {
	return nil, ErrUnsupportedPlatform
}

// Cluster is unavailable when the native embedded dqlite engine is not built.
func Cluster(context.Context) ([]ClusterNode, error) {
	return nil, fmt.Errorf("%w: %w", ErrNoNativeApp, ErrUnsupportedPlatform)
}

func localNodeAddress(node client.NodeInfo) string {
	return node.Address
}

// IsLocalLeader is unavailable when the native embedded dqlite engine is not built.
func IsLocalLeader(context.Context) (bool, error) {
	return false, fmt.Errorf("%w: %w", ErrNoNativeApp, ErrUnsupportedPlatform)
}

// BackupImages requires a running native dqlite node.
func BackupImages(context.Context, []string, int64) (map[string][]byte, time.Time, error) {
	return nil, time.Time{}, ErrUnsupportedPlatform
}
