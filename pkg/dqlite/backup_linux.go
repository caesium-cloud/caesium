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

// Keep the writer pause plus cleanup below pkg/db.BusyRetryBackoffs
// (2.27s nominal, at least 1.816s with jitter). Connection setup, preflight and contention waits are outside it.
const (
	backupWriteWindow   = 1250 * time.Millisecond
	backupCleanupWindow = 350 * time.Millisecond
)

func backupImages(ctx context.Context, app *dqliteapp.App, names []string, limit int64) (map[string][]byte, time.Time, error) {
	for delay := 10 * time.Millisecond; ; delay = min(2*delay, 200*time.Millisecond) {
		images, captured, retry, err := backupAttempt(ctx, app, names, limit)
		if !retry {
			return images, captured, err
		}
		// Every reservation and connection from this attempt is closed before
		// sleeping. Never retry a failed rollback or an ambiguous dump.
		select {
		case <-ctx.Done():
			return nil, time.Time{}, errors.Join(ctx.Err(), err)
		case <-time.After(delay):
		}
	}
}

func backupSizes(ctx context.Context, names []string, conns []*sql.Conn, limit int64) ([]int64, error) {
	sizes := make([]int64, len(names))
	for i, name := range names {
		if err := conns[i].QueryRowContext(ctx, "SELECT page_count * page_size FROM pragma_page_count, pragma_page_size").Scan(&sizes[i]); err != nil {
			return nil, fmt.Errorf("size %s: %w", name, err)
		}
		if sizes[i] <= 0 || sizes[i] > limit {
			return nil, fmt.Errorf("database %s size %d outside remaining backup budget %d", name, sizes[i], limit)
		}
		limit -= sizes[i]
	}
	return sizes, nil
}

func backupAttempt(ctx context.Context, app *dqliteapp.App, names []string, limit int64) (images map[string][]byte, captured time.Time, retry bool, err error) {
	// Dedicated connections keep a cancelled or ambiguous BEGIN out of the
	// application's pools. Open all of them before pausing writes.
	conns := make([]*sql.Conn, len(names))
	for i, name := range names {
		pool, err := sql.Open(app.Driver(), name)
		if err != nil {
			return nil, time.Time{}, false, err
		}
		defer func() { _ = pool.Close() }()
		conn, err := pool.Conn(ctx)
		if err != nil {
			return nil, time.Time{}, false, fmt.Errorf("connect to %s: %w", name, err)
		}
		defer func() { _ = conn.Close() }()
		conns[i] = conn
	}

	// Reject an oversize cluster before attempting to pause any writers.
	if _, err := backupSizes(ctx, names, conns, limit); err != nil {
		return nil, time.Time{}, IsContentionError(err), err
	}
	leader, err := app.FindLeader(ctx)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	defer func() { _ = leader.Close() }()
	before, err := leader.Leader(ctx)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	if before == nil || before.ID == 0 {
		return nil, time.Time{}, false, errors.New("no dqlite leader for backup")
	}

	retry, err = withBackupReservations(ctx, names, conns, func(ctx context.Context) error {
		captured = time.Now().UTC()
		// The preflight was unlocked. Recheck the entire budget at the cut
		// before requesting the first native dump.
		sizes, err := backupSizes(ctx, names, conns, limit)
		if err != nil {
			return err
		}
		images = make(map[string][]byte, len(names))
		for i, name := range names {
			files, err := leader.Dump(ctx, name)
			if err != nil {
				return fmt.Errorf("dump %s: %w", name, err)
			}
			// The pinned libdqlite folds the WAL into a VFS snapshot. Never
			// silently discard a non-empty WAL from an incompatible server.
			if len(files) != 2 || files[0].Name != name || files[1].Name != name+"-wal" ||
				len(files[1].Data) != 0 || int64(len(files[0].Data)) != sizes[i] {
				return fmt.Errorf("unexpected dqlite snapshot layout for %s", name)
			}
			images[name] = files[0].Data
		}
		after, err := leader.Leader(ctx)
		if err != nil {
			return err
		}
		if after == nil || before.ID != after.ID {
			return errors.New("dqlite leader changed during backup")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, time.Time{}, retry, err
	}
	return images, captured, false, nil
}

func withBackupReservations(ctx context.Context, names []string, conns []*sql.Conn, capture func(context.Context) error) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, backupWriteWindow)
	defer cancel()
	locked := 0
	defer func() {
		// A failed rollback can also signal lost leadership or a broken
		// reservation. Never publish the cut in that case.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), backupCleanupWindow)
		defer cancel()
		for i := locked - 1; i >= 0; i-- {
			if _, releaseErr := conns[i].ExecContext(cleanup, "ROLLBACK"); releaseErr != nil {
				retry = false
				err = errors.Join(err, fmt.Errorf("release %s: %w", names[i], releaseErr))
			}
		}
	}()
	for i, conn := range conns {
		if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			return IsContentionError(err), fmt.Errorf("reserve %s: %w", names[i], err)
		}
		locked++
	}

	return false, capture(ctx)
}
