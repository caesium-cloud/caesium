//go:build linux

package recovery

import (
	"context"
	"database/sql"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	dqliteapp "github.com/canonical/go-dqlite/v3/app"
	"github.com/stretchr/testify/require"
)

func TestRestoreDqliteDump(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	images := make(map[string][]byte)
	// Stop the original node before recovery. Only the dump survives.
	func() {
		listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		addr := listener.Addr().String()
		require.NoError(t, listener.Close())
		app, err := dqliteapp.New(t.TempDir(), dqliteapp.WithAddress(addr))
		require.NoError(t, err)
		defer func() { require.NoError(t, app.Close()) }()
		require.NoError(t, app.Ready(ctx))
		leader, err := app.Leader(ctx)
		require.NoError(t, err)
		defer func() { require.NoError(t, leader.Close()) }()
		for _, name := range []string{"caesium", "caesium_history", "caesium_hot_00", "caesium_hot_01"} {
			db, err := app.Open(ctx, name)
			require.NoError(t, err)
			exec(t, ctx, db, "CREATE TABLE marker (name TEXT PRIMARY KEY) WITHOUT ROWID")
			exec(t, ctx, db, "INSERT INTO marker VALUES (?)", name)
			if name == "caesium" {
				exec(t, ctx, db, `CREATE TABLE items (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					name TEXT REFERENCES marker(name),
					stamp DATETIME, flag BOOLEAN, data BLOB, extra TEXT,
					calculated INT GENERATED ALWAYS AS (id + 1) STORED)`)
				exec(t, ctx, db, `INSERT INTO items VALUES (7, 'caesium', '2025-01-02 03:04:05.123456789+03:00', 7, X'0001FF', NULL)`)
				exec(t, ctx, db, "INSERT INTO items(id) VALUES (50)")
				exec(t, ctx, db, "DELETE FROM items WHERE id = 50")
				exec(t, ctx, db, "CREATE UNIQUE INDEX filtered ON items(stamp) WHERE stamp IS NOT NULL")
				exec(t, ctx, db, `CREATE TABLE "odd""table" ("select" TEXT, value BLOB)`)
				exec(t, ctx, db, `INSERT INTO "odd""table" VALUES (CAST(X'610062' AS TEXT), X'')`)
				exec(t, ctx, db, `INSERT INTO "odd""table"(rowid, "select") VALUES (1500, '')`)
				exec(t, ctx, db, "CREATE TABLE audit (event INTEGER)")
				exec(t, ctx, db, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<257)
					INSERT INTO audit SELECT i FROM n`)
				exec(t, ctx, db, "CREATE VIEW latest AS SELECT max(event) AS last FROM audit")
				exec(t, ctx, db, "CREATE TRIGGER track AFTER INSERT ON items BEGIN INSERT INTO audit VALUES (1000+new.id); END")
			}
			require.NoError(t, db.Close())
			files, err := leader.Dump(ctx, name)
			require.NoError(t, err)
			require.Len(t, files, 2)
			require.Equal(t, name, files[0].Name)
			require.Empty(t, files[1].Data)
			images[name] = files[0].Data
		}
	}()
	target := filepath.Join(t.TempDir(), "restored")
	require.NoError(t, Restore(ctx, target, images))
	require.NoError(t, Validate(ctx, images))
	app, err := dqliteapp.New(target)
	require.NoError(t, err)
	defer func() { require.NoError(t, app.Close()) }()
	require.NoError(t, app.Ready(ctx))
	for name := range images {
		db, err := app.Open(ctx, name)
		require.NoError(t, err)
		defer func() { require.NoError(t, db.Close()) }()
		check := func(query, want string) {
			t.Helper()
			var got string
			require.NoError(t, db.QueryRowContext(ctx, query).Scan(&got))
			require.Equal(t, want, got, query)
		}
		check("SELECT name FROM marker", name)
		if name == "caesium" {
			check("SELECT shards FROM caesium_restore_layout", "2")
			check("SELECT stamp || '/' || flag || '/' || hex(data) || '/' || typeof(extra) || '/' || calculated FROM items",
				"2025-01-02 03:04:05.123456789+03:00/7/0001FF/null/8")
			check(`SELECT hex("select") || '/' || typeof(value) FROM "odd""table" WHERE rowid=1`, "610062/blob")
			check(`SELECT typeof("select") FROM "odd""table" WHERE rowid=1500`, "text")
			check("SELECT count(*) FROM audit", "257")
			check("SELECT count(*) FROM sqlite_schema WHERE type='index' AND name='filtered'", "1")
			exec(t, ctx, db, "INSERT INTO items(name) VALUES ('caesium')")
			check("SELECT last FROM latest", "1051")
		}
	}
}

func exec(t *testing.T, ctx context.Context, db *sql.DB, query string, args ...any) {
	t.Helper()
	_, err := db.ExecContext(ctx, query, args...)
	require.NoError(t, err, query)
}

func TestRestoreFailureLeavesNoState(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root := t.TempDir()
	target := filepath.Join(root, "recovery")
	image := func(invalid bool) []byte {
		path := filepath.Join(t.TempDir(), "image.db")
		db, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		exec(t, ctx, db, "CREATE TABLE parent(id INTEGER PRIMARY KEY)")
		exec(t, ctx, db, "CREATE TABLE child(id INTEGER REFERENCES parent(id))")
		if invalid {
			exec(t, ctx, db, "PRAGMA foreign_keys=OFF")
			exec(t, ctx, db, "INSERT INTO child VALUES (123)")
		}
		require.NoError(t, db.Close())
		raw, err := os.ReadFile(path)
		require.NoError(t, err)
		return raw
	}
	images := map[string][]byte{"caesium": image(false)}
	require.ErrorContains(t, Restore(ctx, target, map[string][]byte{"caesium": image(true)}), "foreign key")
	invalid := map[string][]byte{"caesium": images["caesium"], "caesium_history": []byte("corrupt")}
	require.ErrorContains(t, Restore(ctx, target, invalid), "incomplete")
	invalid["caesium_hot_00"] = images["caesium"]
	invalid["caesium_hot_01"] = images["caesium"]
	require.ErrorContains(t, Restore(ctx, target, invalid), "caesium_history")
	cancelled, stop := context.WithCancel(ctx)
	stop()
	require.ErrorIs(t, Restore(cancelled, target, images), context.Canceled)
	files, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Empty(t, files)
	require.NoError(t, os.Mkdir(target, 0700))
	require.ErrorContains(t, Restore(ctx, target, images), "already exists")
	existing := filepath.Join(target, "existing")
	require.NoError(t, os.WriteFile(existing, []byte("keep"), 0600))
	require.ErrorContains(t, Restore(ctx, target, images), "already exists")
	content, err := os.ReadFile(existing)
	require.NoError(t, err)
	require.Equal(t, "keep", string(content))

	single := filepath.Join(root, "single")
	require.NoError(t, Restore(ctx, single, images))
	require.ErrorContains(t, Validate(ctx, map[string][]byte{"caesium": image(true)}), "foreign key")
}
