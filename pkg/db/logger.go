package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/caesium-cloud/caesium/pkg/dbtrace"
	"github.com/caesium-cloud/caesium/pkg/log"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const slowQueryThreshold = 200 * time.Millisecond

// zapLogger implements gorm's logger.Interface, routing all database
// logging through the application's structured Zap logger.
type zapLogger struct {
	level gormlogger.LogLevel
}

// NewLogger creates a GORM logger that delegates to pkg/log.
func NewLogger() gormlogger.Interface {
	return &zapLogger{level: gormlogger.Warn}
}

func (l *zapLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return &zapLogger{level: level}
}

func (l *zapLogger) Info(_ context.Context, msg string, data ...any) {
	if l.level >= gormlogger.Info {
		log.Info(fmt.Sprintf(msg, data...), "source", "gorm")
	}
}

func (l *zapLogger) Warn(_ context.Context, msg string, data ...any) {
	if l.level >= gormlogger.Warn {
		log.Warn(fmt.Sprintf(msg, data...), "source", "gorm")
	}
}

func (l *zapLogger) Error(_ context.Context, msg string, data ...any) {
	if l.level >= gormlogger.Error {
		log.Error(fmt.Sprintf(msg, data...), "source", "gorm")
	}
}

func (l *zapLogger) Trace(_ context.Context, begin time.Time, fc func() (sql string, rowsAffected int64), err error) {
	if l.level <= gormlogger.Silent {
		return
	}

	elapsed := time.Since(begin)
	traceOn := dbtrace.Enabled()
	isNotFound := err != nil && errors.Is(err, gorm.ErrRecordNotFound)
	isErr := err != nil && !isNotFound
	isSlow := elapsed > slowQueryThreshold
	logDebug := (isNotFound || l.level >= gormlogger.Info) && log.DebugEnabled()

	if !traceOn && !isErr && !isSlow && !logDebug {
		return
	}

	sql, rows := fc()
	if traceOn {
		dbtrace.Record(sql, rows, elapsed, err)
	}
	if !isErr && !isSlow && !logDebug {
		return
	}

	fields := []any{
		"source", "gorm",
		"duration", elapsed.String(),
		"rows", rows,
		"sql", sql,
	}

	switch {
	case isNotFound:
		log.Debug("record not found", fields...)
	case isErr:
		log.Error("database error", append(fields, "error", err)...)
	case isSlow:
		log.Warn("slow query", fields...)
	default:
		if l.level >= gormlogger.Info {
			log.Debug("query", fields...)
		}
	}
}
