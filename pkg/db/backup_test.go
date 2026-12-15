package db

import (
	"database/sql"
	"database/sql/driver"
	"errors"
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

func TestRestoredLayoutRetriesOnlyTransientFailures(t *testing.T) {
	for _, transient := range []error{errors.New("database is locked"), errors.New("leadership lost"), driver.ErrBadConn} {
		calls := 0
		err := retryLayoutCheck(t.Context(), func() error {
			calls++
			if calls == 1 {
				return transient
			}
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 2, calls)
	}
	mismatch := errors.New("CAESIUM_DATABASE_SHARDS does not match")
	calls := 0
	require.ErrorIs(t, retryLayoutCheck(t.Context(), func() error { calls++; return mismatch }), mismatch)
	require.Equal(t, 1, calls)
}
