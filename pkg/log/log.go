package log

import (
	"fmt"
	"os"
	"strings"
	"sync/atomic"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var (
	logLevel             zap.AtomicLevel
	ring                 *RingBuffer
	consoleLevelOverride atomic.Bool
)

const defaultRingSize = 2000

func init() {
	logLevel = zap.NewAtomicLevelAt(zapcore.DebugLevel)
	ring = NewRingBuffer(defaultRingSize, zapcore.DebugLevel)
	// Default the structured logger to STDERR so that machine-readable command
	// output on stdout (e.g. `caesium receipt get` → a JSON receipt piped into
	// `caesium verify`) is never interleaved with log lines — including logs
	// emitted from package init() functions, which run before main(). The
	// server restores stdout in its start command (see ToStdout) before it
	// installs the stderr capture pipe.
	rebuildLogger(os.Stderr)
}

// newEncoder builds the encoder honoring CAESIUM_LOG_FORMAT (text|json).
func newEncoder() zapcore.Encoder {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CAESIUM_LOG_FORMAT"))) {
	case "text":
		return zapcore.NewConsoleEncoder(textConfig())
	default:
		return zapcore.NewJSONEncoder(jsonConfig())
	}
}

// rebuildLogger installs the global logger writing structured logs to ws,
// teed into the in-memory ring buffer. Safe to call repeatedly.
func rebuildLogger(ws *os.File) {
	core := zapcore.NewCore(newEncoder(), zapcore.Lock(ws), logLevel)
	logger := zap.New(
		zapcore.NewTee(core, ring),
		zap.AddCaller(),
		zap.AddCallerSkip(1), // skip the wrapper functions in this package
	)
	zap.ReplaceGlobals(logger)
}

// ToStderr routes structured logs to stderr. CLI commands call this so that
// stdout carries only the command's machine-readable output (e.g. a
// `caesium receipt get` JSON receipt that gets piped into `caesium verify`).
// The server does NOT use this — it logs to stdout and captures C-library
// stderr separately (see CaptureStderr), where routing logs to stderr would
// feed the capture pipe back into the logger.
func ToStderr() { rebuildLogger(os.Stderr) }

// ToStdout routes structured logs to stdout (the server default). Used to
// restore stdout logging before the server installs its stderr capture.
func ToStdout() { rebuildLogger(os.Stdout) }

func jsonConfig() zapcore.EncoderConfig {
	cfg := zap.NewProductionEncoderConfig()
	cfg.TimeKey = "ts"
	cfg.EncodeTime = zapcore.ISO8601TimeEncoder
	return cfg
}

func textConfig() zapcore.EncoderConfig {
	cfg := zap.NewDevelopmentEncoderConfig()
	cfg.EncodeLevel = zapcore.CapitalColorLevelEncoder
	cfg.EncodeTime = zapcore.ISO8601TimeEncoder
	return cfg
}

// Buffer returns the global ring buffer for log streaming.
func Buffer() *RingBuffer {
	return ring
}

// DebugEnabled reports whether any configured sink (primary output or log
// console ring buffer) currently accepts debug-level entries.
func DebugEnabled() bool {
	return zap.L().Core().Enabled(zapcore.DebugLevel)
}

// Debug logs a debug message. Refer to:
// https://godoc.org/go.uber.org/zap
// for more details.
func Debug(msg string, kv ...any) {
	if !DebugEnabled() {
		return
	}
	zap.S().Debugw(msg, kv...)
}

// Info logs an info message. Refer to:
// https://godoc.org/go.uber.org/zap
// for more details.
func Info(msg string, kv ...any) {
	zap.S().Infow(msg, kv...)
}

// Warn logs a warning message. Refer to:
// https://godoc.org/go.uber.org/zap
// for more details.
func Warn(msg string, kv ...any) {
	zap.S().Warnw(msg, kv...)
}

// Error logs an error message. Refer to:
// https://godoc.org/go.uber.org/zap
// for more details.
func Error(msg string, kv ...any) {
	zap.S().Errorw(msg, kv...)
}

// Panic logs a panic message. Refer to:
// https://godoc.org/go.uber.org/zap
// for more details.
func Panic(msg string, kv ...any) {
	zap.S().Panicw(msg, kv...)
}

// Fatal logs a fatal message. Refer to:
// https://godoc.org/go.uber.org/zap
// for more details.
func Fatal(msg string, kv ...any) {
	zap.S().Fatalw(msg, kv...)
}

func parseLevel(level string) (zapcore.Level, error) {
	switch strings.ToUpper(strings.TrimSpace(level)) {
	case "DEBUG":
		return zapcore.DebugLevel, nil
	case "INFO":
		return zapcore.InfoLevel, nil
	case "WARN", "WARNING":
		return zapcore.WarnLevel, nil
	case "ERROR":
		return zapcore.ErrorLevel, nil
	case "PANIC":
		return zapcore.PanicLevel, nil
	case "FATAL":
		return zapcore.FatalLevel, nil
	default:
		return zapcore.InfoLevel, fmt.Errorf("invalid log level string: %v", level)
	}
}

// SetLevel sets the log level by specifying a string which
// can be any of:
// ["DEBUG", "INFO", "WARNING", "ERROR", "PANIC", "FATAL"],
// case-insensitive. Unless SetConsoleLevel has set an explicit override, the
// in-memory log console ring buffer tracks this level too so disabled debug
// logs do not pay ring-buffer encoding overhead.
func SetLevel(level string) error {
	lvl, err := parseLevel(level)
	if err != nil {
		return err
	}
	logLevel.SetLevel(lvl)
	if !consoleLevelOverride.Load() {
		ring.SetLevel(lvl)
	}
	return nil
}

// SetConsoleLevel overrides the minimum level retained by the in-memory log
// console ring buffer (CAESIUM_LOG_CONSOLE_LEVEL). Passing an empty string
// clears the override so the ring buffer follows SetLevel again.
func SetConsoleLevel(level string) error {
	if strings.TrimSpace(level) == "" {
		consoleLevelOverride.Store(false)
		ring.SetLevel(logLevel.Level())
		return nil
	}
	lvl, err := parseLevel(level)
	if err != nil {
		return err
	}
	consoleLevelOverride.Store(true)
	ring.SetLevel(lvl)
	return nil
}

// SetConsoleEnabled toggles whether the in-memory log console ring buffer
// captures log entries (CAESIUM_LOG_CONSOLE_ENABLED).
func SetConsoleEnabled(enabled bool) {
	ring.SetEnabled(enabled)
}

// GetConsoleLevel returns the current minimum level of the log console ring buffer.
func GetConsoleLevel() zapcore.Level {
	return ring.Level()
}

// GetLevel returns the current log level.
func GetLevel() zapcore.Level {
	return logLevel.Level()
}

// Clean sanitizes a log message to be lower case and
// removes newline characters.
func Clean(msg string) string {
	return strings.ToLower(strings.ReplaceAll(msg, "\n", ""))
}
