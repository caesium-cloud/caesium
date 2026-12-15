//go:build linux

// Package recovery restores authenticated SQLite images into a new dqlite node.
package recovery

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/caesium-cloud/caesium/pkg/db"
	"github.com/caesium-cloud/caesium/pkg/env"
	godqlite "github.com/canonical/go-dqlite/v3"
	dqliteapp "github.com/canonical/go-dqlite/v3/app"
	"github.com/mattn/go-sqlite3"
	"golang.org/x/sys/unix"
)

// databaseNames derives the same shard layout that the server will open.
// Never pass arbitrary archive entry names to the native driver.
func databaseNames(images map[string][]byte) ([]string, int, error) {
	shards := 1
	if len(images) > 1 {
		shards = len(images) - 2 // Catalog and history are separate databases.
		if shards < 2 {
			return nil, 0, errors.New("incomplete sharded backup")
		}
	}
	names := db.BackupDatabaseNames(shards)
	for _, name := range names {
		if len(images[name]) == 0 {
			return nil, 0, fmt.Errorf("missing or empty %s image", name)
		}
	}
	return names, shards, nil
}

// Restore builds a fresh, single-voter cluster in a private sibling directory.
// Only the completed, closed node is published. The first real startup uses
// Caesium's normal single-member address reconciliation before peers join.
func Restore(ctx context.Context, target string, images map[string][]byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	names, shards, err := databaseNames(images)
	if err != nil {
		return err
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("restore target %q already exists", target)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	stage, err := os.MkdirTemp(filepath.Dir(target), ".caesium-restore-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	node := filepath.Join(stage, "node")
	if err := os.Mkdir(node, 0700); err != nil {
		return err
	}
	if err := populate(ctx, node, names, images, shards); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := syncPath(node); err != nil {
		return err
	}
	// A target created during import must survive too, even if it is empty.
	if err := unix.Renameat2(unix.AT_FDCWD, node, unix.AT_FDCWD, target, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("publish restored node: %w", err)
	}
	return syncPath(filepath.Dir(target))
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func populate(ctx context.Context, node string, names []string, images map[string][]byte, shards int) (err error) {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		return err
	}
	// Import can commit thousands of batches. Use the same on-disk log
	// retention as normal startup so the first restart stays bounded too.
	app, err := dqliteapp.New(node, dqliteapp.WithAddress(address), dqliteapp.WithSnapshotParams(godqlite.SnapshotParams{
		Threshold: env.DefaultDatabaseSnapshotThreshold,
		Trailing:  env.DefaultDatabaseSnapshotTrailing,
		Strategy:  godqlite.TrailingStrategyStatic,
	}))
	if err != nil {
		return fmt.Errorf("create restore node: %w", err)
	}
	defer func() { err = errors.Join(err, app.Close()) }()
	if err := app.Ready(ctx); err != nil {
		return err
	}
	for _, name := range names {
		if err := withImage(ctx, images[name], func(src *sql.DB, schema []schemaEntry) error {
			return importDatabase(ctx, app, src, schema, name)
		}); err != nil {
			return fmt.Errorf("restore %s: %w", name, err)
		}
	}
	// Replicate the shard guard to future members, including fresh joiners.
	catalog, err := app.Open(ctx, names[0])
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, catalog.Close()) }()
	return db.RecordRestoredLayout(ctx, catalog, shards)
}

// Validate runs the restore reader before an export is eligible for retention.
// It does not hold the source cluster's writer reservations.
func Validate(ctx context.Context, images map[string][]byte) error {
	names, _, err := databaseNames(images)
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := withImage(ctx, images[name], nil); err != nil {
			return fmt.Errorf("validate %s: %w", name, err)
		}
	}
	return nil
}

func withImage(ctx context.Context, image []byte, use func(*sql.DB, []schemaEntry) error) (err error) {
	if len(image) < 100 || string(image[:16]) != "SQLite format 3\x00" {
		return errors.New("invalid SQLite header")
	}
	src, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	src.SetMaxOpenConns(1)
	conn, err := src.Conn(ctx)
	if err != nil {
		return err
	}
	err = conn.Raw(func(raw any) error {
		// Dump folded the WAL into the image. SQLite's in-memory VFS only
		// accepts rollback-journal mode. Deserialize copies the input.
		read, write := image[18], image[19]
		defer func() { image[18], image[19] = read, write }()
		image[18], image[19] = 1, 1
		return raw.(*sqlite3.SQLiteConn).Deserialize(image, "main")
	})
	if err = errors.Join(err, conn.Close()); err != nil {
		return err
	}
	if _, err = src.ExecContext(ctx, "PRAGMA query_only=ON"); err != nil {
		return err
	}
	if err = checkDatabase(ctx, src); err != nil {
		return fmt.Errorf("source image: %w", err)
	}
	schema, err := readSchema(ctx, src)
	if err != nil {
		return err
	}
	if use != nil {
		return use(src, schema)
	}
	for _, entry := range schema {
		if entry.kind == "table" {
			if _, err := writableColumns(ctx, src, entry); err != nil {
				return err
			}
		}
	}
	return nil
}

func importDatabase(ctx context.Context, app *dqliteapp.App, src *sql.DB, schema []schemaEntry, name string) (err error) {
	dst, err := app.Open(ctx, name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dst.Close()) }()
	// Foreign key enforcement is connection-local. Cyclic references and
	// arbitrary table order require deferring validation until all rows exist.
	dst.SetMaxOpenConns(1)
	if _, err := dst.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return err
	}
	for _, entry := range schema {
		if entry.kind == "table" && entry.name != "sqlite_sequence" {
			if _, err := dst.ExecContext(ctx, entry.ddl); err != nil {
				return fmt.Errorf("create table %q: %w", entry.name, err)
			}
		}
	}
	for _, entry := range schema {
		if entry.kind != "table" {
			continue
		}
		if entry.name == "sqlite_sequence" {
			// Explicit IDs advance the target's sequence. Restore the original
			// high water marks, including IDs that were deleted before backup.
			if _, err := dst.ExecContext(ctx, "DELETE FROM sqlite_sequence"); err != nil {
				return err
			}
		}
		if err := copyTable(ctx, src, dst, entry); err != nil {
			return fmt.Errorf("copy table %q: %w", entry.name, err)
		}
	}
	// Do not fire application triggers during import.
	for _, entry := range schema {
		if entry.kind != "table" {
			if _, err := dst.ExecContext(ctx, entry.ddl); err != nil {
				return fmt.Errorf("create %s %q: %w", entry.kind, entry.name, err)
			}
		}
	}
	if _, err := dst.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return err
	}
	return checkDatabase(ctx, dst)
}

func checkDatabase(ctx context.Context, db *sql.DB) error {
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errors.New("SQLite integrity check failed")
	}
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("SQLite foreign key check failed")
	}
	return rows.Err()
}

type schemaEntry struct {
	kind, name, ddl string
	withoutRowID    bool
}

func readSchema(ctx context.Context, src *sql.DB) ([]schemaEntry, error) {
	// sqlite_sequence is populated last. Automatic indexes come from the table
	// definitions. SQLite can regenerate its internal query planner statistics.
	rows, err := src.QueryContext(ctx, `SELECT s.type, s.name, s.sql, coalesce(t.wr, 0), coalesce(t.type, '')
		FROM sqlite_schema s LEFT JOIN pragma_table_list t ON t.schema='main' AND t.name=s.name
		WHERE s.sql IS NOT NULL AND (s.name NOT GLOB 'sqlite_*' OR s.name='sqlite_sequence')
		ORDER BY s.name='sqlite_sequence', s.rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var schema []schemaEntry
	for rows.Next() {
		var entry schemaEntry
		var tableType string
		if err := rows.Scan(&entry.kind, &entry.name, &entry.ddl, &entry.withoutRowID, &tableType); err != nil {
			return nil, err
		}
		if entry.kind == "table" && tableType != "table" {
			return nil, fmt.Errorf("unsupported table %q of type %q", entry.name, tableType)
		}
		schema = append(schema, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(schema) == 0 {
		return nil, errors.New("database has no schema")
	}
	return schema, nil
}

func quote(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func writableColumns(ctx context.Context, src *sql.DB, table schemaEntry) ([]string, error) {
	rows, err := src.QueryContext(ctx, "SELECT name, hidden FROM pragma_table_xinfo(?) ORDER BY cid", table.name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var columns []string
	aliases := []string{"rowid", "_rowid_", "oid"}
	for rows.Next() {
		var name string
		var hidden int
		if err := rows.Scan(&name, &hidden); err != nil {
			return nil, err
		}
		aliases = slices.DeleteFunc(aliases, func(alias string) bool { return strings.EqualFold(alias, name) })
		if hidden == 0 {
			columns = append(columns, quote(name))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if !table.withoutRowID {
		if len(aliases) == 0 {
			return nil, errors.New("all rowid aliases are shadowed")
		}
		columns = append(columns, aliases[0])
	}
	return columns, nil
}

func copyTable(ctx context.Context, src, dst *sql.DB, table schemaEntry) error {
	columns, err := writableColumns(ctx, src, table)
	if err != nil {
		return err
	}
	// Unary + preserves the stored value but removes the declared type from
	// the expression, avoiding go-sqlite3's automatic DATETIME/BOOL conversion.
	rows, err := src.QueryContext(ctx, "SELECT +"+strings.Join(columns, ",+")+" FROM "+quote(table.name))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	prefix := "INSERT OR ABORT INTO " + quote(table.name) + " (" + strings.Join(columns, ",") + ") VALUES ("
	values := make([]any, len(columns))
	ptrs := make([]any, len(columns))
	params := make([]string, len(columns))
	for i := range values {
		ptrs[i] = &values[i]
	}
	for rows.Next() {
		err := func() error {
			tx, err := dst.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			for count, size := 0, 0; ; count++ {
				if err := rows.Scan(ptrs...); err != nil {
					return err
				}
				for i, value := range values {
					params[i] = "?"
					switch v := value.(type) {
					case string:
						// dqlite text parameters are NUL-terminated.
						values[i] = []byte(v)
						params[i] = "CAST(? AS TEXT)"
						size += len(v)
					case []byte:
						size += len(v)
					}
				}
				if _, err := tx.ExecContext(ctx, prefix+strings.Join(params, ",")+")", values...); err != nil {
					return err
				}
				if count+1 >= 128 || size >= 1<<20 || !rows.Next() {
					break
				}
			}
			return tx.Commit()
		}()
		if err != nil {
			return err
		}
	}
	return rows.Err()
}
