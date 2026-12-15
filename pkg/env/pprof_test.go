package env

import (
	"testing"

	"github.com/caesium-cloud/caesium/pkg/dbtrace"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
)

func TestTelemetryAndPprofEnvValidation(t *testing.T) {
	t.Cleanup(func() {
		_ = log.SetConsoleLevel("")
		log.SetConsoleEnabled(true)
		_ = log.SetLevel("info")
		dbtrace.SetEnabled(false)
		_ = Process()
	})

	require.NoError(t, Process())
	vars := Variables()
	require.Empty(t, vars.PprofAddr)
	require.False(t, vars.PprofAllowNonLoopback)
	require.Zero(t, vars.MutexProfileFraction)
	require.Zero(t, vars.BlockProfileRate)
	require.False(t, vars.DBTraceEnabled)
	require.False(t, dbtrace.Enabled())
	require.Equal(t, zapcore.InfoLevel, log.GetConsoleLevel())
	require.True(t, log.Buffer().IsEnabled())

	for _, addr := range []string{"127.0.0.1:6060", "localhost:6060", "[::1]:6060"} {
		t.Setenv("CAESIUM_PPROF_ADDR", addr)
		t.Setenv("CAESIUM_PPROF_ALLOW_NON_LOOPBACK", "false")
		require.NoError(t, Process(), "loopback addr %q should be allowed", addr)
	}

	for _, addr := range []string{":6060", "0.0.0.0:6060", "10.0.0.1:6060", "example.com:6060"} {
		t.Setenv("CAESIUM_PPROF_ADDR", addr)
		t.Setenv("CAESIUM_PPROF_ALLOW_NON_LOOPBACK", "false")
		err := Process()
		require.Error(t, err, "non-loopback addr %q should be rejected by default", addr)
		require.Contains(t, err.Error(), "CAESIUM_PPROF_ALLOW_NON_LOOPBACK")
	}

	t.Setenv("CAESIUM_PPROF_ADDR", "0.0.0.0:6060")
	t.Setenv("CAESIUM_PPROF_ALLOW_NON_LOOPBACK", "true")
	require.NoError(t, Process())

	t.Setenv("CAESIUM_PPROF_ADDR", "not-a-hostport")
	require.Error(t, Process())

	t.Setenv("CAESIUM_PPROF_ADDR", "")
	t.Setenv("CAESIUM_MUTEX_PROFILE_FRACTION", "-1")
	require.Error(t, Process())
	t.Setenv("CAESIUM_MUTEX_PROFILE_FRACTION", "0")

	t.Setenv("CAESIUM_BLOCK_PROFILE_RATE", "-1")
	require.Error(t, Process())
	t.Setenv("CAESIUM_BLOCK_PROFILE_RATE", "1000")
	t.Setenv("CAESIUM_DB_TRACE_ENABLED", "true")
	t.Setenv("CAESIUM_LOG_LEVEL", "warn")
	t.Setenv("CAESIUM_LOG_CONSOLE_LEVEL", "debug")
	t.Setenv("CAESIUM_LOG_CONSOLE_ENABLED", "false")
	require.NoError(t, Process())
	require.True(t, dbtrace.Enabled())
	require.Equal(t, zapcore.WarnLevel, log.GetLevel())
	require.Equal(t, zapcore.DebugLevel, log.GetConsoleLevel())
	require.False(t, log.Buffer().IsEnabled())

	t.Setenv("CAESIUM_LOG_CONSOLE_LEVEL", "invalid")
	require.Error(t, Process())
}
