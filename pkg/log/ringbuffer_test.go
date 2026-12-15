package log

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
)

func TestRingBufferTracksLevelAndOverride(t *testing.T) {
	t.Cleanup(func() {
		_ = SetConsoleLevel("")
		SetConsoleEnabled(true)
		_ = SetLevel("debug")
	})

	require.NoError(t, SetConsoleLevel(""))
	SetConsoleEnabled(true)
	require.NoError(t, SetLevel("info"))
	require.Equal(t, zapcore.InfoLevel, GetConsoleLevel())
	require.False(t, Buffer().Enabled(zapcore.DebugLevel))
	require.False(t, DebugEnabled())

	// Explicit override keeps console at debug even when main level is warn.
	require.NoError(t, SetConsoleLevel("debug"))
	require.NoError(t, SetLevel("warn"))
	require.Equal(t, zapcore.WarnLevel, GetLevel())
	require.Equal(t, zapcore.DebugLevel, GetConsoleLevel())
	require.True(t, DebugEnabled())

	// Disabling console stops accepting entries regardless of level.
	SetConsoleEnabled(false)
	require.False(t, Buffer().Enabled(zapcore.ErrorLevel))
	require.False(t, DebugEnabled())

	// Clearing override resumes following SetLevel.
	SetConsoleEnabled(true)
	require.NoError(t, SetConsoleLevel(""))
	require.Equal(t, zapcore.WarnLevel, GetConsoleLevel())
}

func TestRingBufferEncodesFieldsAndStreams(t *testing.T) {
	rb := NewRingBuffer(4, zapcore.InfoLevel)
	ctx, cancel := context.WithCancel(context.Background())
	ch := rb.Subscribe(ctx)

	entry := zapcore.Entry{
		Level:   zapcore.InfoLevel,
		Time:    time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
		Message: "hello",
	}
	fields := []zapcore.Field{
		{Key: "k", Type: zapcore.StringType, String: "v"},
		{Key: "n", Type: zapcore.Int64Type, Integer: 42},
	}
	require.NoError(t, rb.Write(entry, fields))

	got := <-ch
	require.Equal(t, "hello", got.Message)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(got.Fields, &decoded))
	require.Equal(t, "v", decoded["k"])
	require.Equal(t, float64(42), decoded["n"])

	snap := rb.Snapshot()
	require.Len(t, snap, 1)
	require.JSONEq(t, `{"k":"v","n":42}`, string(snap[0].Fields))

	cancel()
	select {
	case _, ok := <-ch:
		require.False(t, ok, "subscriber channel should close on cancel")
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for subscriber channel close")
	}
}
