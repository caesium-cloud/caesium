package db

import (
	"context"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/pkg/dbtrace"
	"github.com/caesium-cloud/caesium/pkg/log"
	gormlogger "gorm.io/gorm/logger"
)

func BenchmarkDBLoggerTraceWarnFast(b *testing.B) {
	prevTrace := dbtrace.Enabled()
	prevLevel := log.GetLevel()
	b.Cleanup(func() {
		dbtrace.SetEnabled(prevTrace)
		_ = log.SetConsoleLevel("")
		_ = log.SetLevel(prevLevel.String())
	})
	_ = log.SetConsoleLevel("")
	_ = log.SetLevel("info")
	dbtrace.SetEnabled(false)

	l := NewLogger().LogMode(gormlogger.Warn)
	ctx := context.Background()
	fc := func() (string, int64) {
		return "SELECT * FROM job_runs WHERE job_id = '00000000-0000-0000-0000-000000000001' ORDER BY created_at DESC LIMIT 20", 20
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		l.Trace(ctx, time.Now(), fc, nil)
	}
}
