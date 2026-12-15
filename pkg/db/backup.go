package db

import (
	"context"
	"database/sql"
	"fmt"
)

// BackupDatabaseNames lists each physical database exactly once, in the
// router's opening order. In single-shard mode all routes share the catalog.
func BackupDatabaseNames(shards int) []string {
	names := []string{catalogDatabaseName}
	if shards > 1 {
		for i := range shards {
			names = append(names, fmt.Sprintf(hotShardNameFormat, i))
		}
		names = append(names, historyDatabaseName)
	}
	return names
}

// RecordRestoredLayout persists the recovery point's routing contract on the
// isolated seed before publication. Future voters use the replicated value.
func RecordRestoredLayout(ctx context.Context, catalog *sql.DB, shards int) error {
	if _, err := catalog.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS caesium_restore_layout (id INTEGER PRIMARY KEY CHECK (id=1), shards INTEGER NOT NULL)"); err != nil {
		return err
	}
	if _, err := catalog.ExecContext(ctx, "INSERT OR IGNORE INTO caesium_restore_layout(id,shards) VALUES(1,?)", shards); err != nil {
		return err
	}
	return checkRestoredLayout(ctx, catalog, shards)
}

func checkRestoredLayout(ctx context.Context, catalog *sql.DB, shards int) error {
	var present int
	if err := catalog.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='caesium_restore_layout'").Scan(&present); err != nil {
		return err
	}
	if present == 0 {
		return nil
	}
	var restored int
	if err := catalog.QueryRowContext(ctx, "SELECT shards FROM caesium_restore_layout WHERE id=1").Scan(&restored); err != nil {
		return err
	}
	if restored != shards {
		return fmt.Errorf("CAESIUM_DATABASE_SHARDS=%d does not match restored database (%d)", shards, restored)
	}
	return nil
}
