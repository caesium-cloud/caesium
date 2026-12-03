package start

import (
	"testing"

	"github.com/caesium-cloud/caesium/pkg/dqlite"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

func TestValidateDatabasePlatform(t *testing.T) {
	require.NoError(t, validateDatabasePlatform("", true))
	require.NoError(t, validateDatabasePlatform("internal", true))
	require.NoError(t, validateDatabasePlatform("dqlite", true))
	require.NoError(t, validateDatabasePlatform("postgres", true))

	require.ErrorIs(t, validateDatabasePlatform("", false), dqlite.ErrUnsupportedPlatform)
	require.ErrorIs(t, validateDatabasePlatform("internal", false), dqlite.ErrUnsupportedPlatform)
	require.ErrorIs(t, validateDatabasePlatform("dqlite", false), dqlite.ErrUnsupportedPlatform)
	require.NoError(t, validateDatabasePlatform("postgres", false))
}

func TestStartRefusesEmbeddedDqliteWhenUnsupported(t *testing.T) {
	if dqlite.Supported() {
		t.Skip("embedded dqlite is supported on this platform")
	}
	t.Setenv("CAESIUM_DATABASE_TYPE", "internal")
	cmd := &cobra.Command{Use: "start"}
	err := start(cmd, nil)
	require.ErrorIs(t, err, dqlite.ErrUnsupportedPlatform)
	require.True(t, cmd.SilenceUsage)
}
