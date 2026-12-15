package db

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRestoredLayoutTravelsWithCatalog(t *testing.T) {
	catalog, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	defer catalog.Close()
	catalog.SetMaxOpenConns(1)
	ctx := t.Context()
	require.NoError(t, checkRestoredLayout(ctx, catalog, 1))
	require.NoError(t, RecordRestoredLayout(ctx, catalog, 2))
	require.NoError(t, RecordRestoredLayout(ctx, catalog, 2))
	require.ErrorContains(t, checkRestoredLayout(ctx, catalog, 1), "CAESIUM_DATABASE_SHARDS")
	require.ErrorContains(t, RecordRestoredLayout(ctx, catalog, 3), "CAESIUM_DATABASE_SHARDS")
	require.NoError(t, checkRestoredLayout(ctx, catalog, 2))
}
