//go:build linux

package dqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	dqliteapp "github.com/canonical/go-dqlite/v3/app"
)

// BackupImages takes one consistent cut across the supplied databases. A Dump
// by itself is atomic for only one database. Reserve every writer in a stable
// order before reading any image. Readers continue to use their own snapshots.
func BackupImages(ctx context.Context, names []string, limit int64) (map[string][]byte, time.Time, error) {
	app := currentApp.Load()
	if app == nil {
		return nil, time.Time{}, ErrNoNativeApp
	}
	return backupImages(ctx, app, names, limit)
}

func backupImages(ctx context.Context, app *dqliteapp.App, names []string, limit int64) (images map[string][]byte, captured time.Time, err error) {
	// Dedicated connections keep a cancelled or ambiguous BEGIN out of the
	// application's pools. Open all of them before pausing writes.
	conns := make([]*sql.Conn, len(names))
	for i, name := range names {
		pool, err := sql.Open(app.Driver(), name)
		if err != nil {
			return nil, time.Time{}, err
		}
		defer func() { _ = pool.Close() }()
		conn, err := pool.Conn(ctx)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("connect to %s: %w", name, err)
		}
		defer func() { _ = conn.Close() }()
		conns[i] = conn
	}

	locked := 0
	defer func() {
		// A failed rollback can also signal lost leadership or a broken
		// reservation. Never publish the cut in that case.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		for i := locked - 1; i >= 0; i-- {
			if _, releaseErr := conns[i].ExecContext(cleanup, "ROLLBACK"); releaseErr != nil {
				images = nil
				err = errors.Join(err, fmt.Errorf("release %s: %w", names[i], releaseErr))
			}
		}
	}()
	for i, conn := range conns {
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return nil, time.Time{}, fmt.Errorf("reserve %s: %w", names[i], err)
		}
		locked++
	}

	captured = time.Now().UTC()
	leader, err := app.FindLeader(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer func() { _ = leader.Close() }()
	before, err := leader.Leader(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	if before == nil {
		return nil, time.Time{}, errors.New("no dqlite leader for backup")
	}
	images = make(map[string][]byte, len(names))
	for i, name := range names {
		// Dump allocates the whole response. Check the size under the same
		// writer reservation before asking the server to materialize it.
		var size int64
		if err := conns[i].QueryRowContext(ctx, "SELECT page_count * page_size FROM pragma_page_count, pragma_page_size").Scan(&size); err != nil {
			return nil, time.Time{}, fmt.Errorf("size %s: %w", name, err)
		}
		if size <= 0 || size > limit {
			return nil, time.Time{}, fmt.Errorf("database %s size %d outside remaining backup budget %d", name, size, limit)
		}
		files, err := leader.Dump(ctx, name)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("dump %s: %w", name, err)
		}
		// The pinned libdqlite folds the WAL into a VFS snapshot. Never
		// silently discard a non-empty WAL from an incompatible server.
		if len(files) != 2 || files[0].Name != name || files[1].Name != name+"-wal" ||
			len(files[1].Data) != 0 || int64(len(files[0].Data)) != size {
			return nil, time.Time{}, fmt.Errorf("unexpected dqlite snapshot layout for %s", name)
		}
		images[name] = files[0].Data
		limit -= size
	}
	after, err := leader.Leader(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	if after == nil || before.ID != after.ID {
		return nil, time.Time{}, errors.New("dqlite leader changed during backup")
	}
	return images, captured, nil
}
