package runqueue

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/google/uuid"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type dequeuerCountingPool struct {
	base   gorm.ConnPool
	stmts  atomic.Int64
	writes atomic.Int64
}

func (p *dequeuerCountingPool) record(query string, isExec bool) {
	p.stmts.Add(1)
	if isExec {
		p.writes.Add(1)
		return
	}
	q := strings.TrimSpace(query)
	if len(q) >= 6 && (strings.EqualFold(q[:6], "INSERT") || strings.EqualFold(q[:6], "UPDATE") || strings.EqualFold(q[:6], "DELETE")) {
		p.writes.Add(1)
	}
}

func (p *dequeuerCountingPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return p.base.PrepareContext(ctx, query)
}

func (p *dequeuerCountingPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	p.record(query, true)
	return p.base.ExecContext(ctx, query, args...)
}

func (p *dequeuerCountingPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p.record(query, false)
	return p.base.QueryContext(ctx, query, args...)
}

func (p *dequeuerCountingPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	p.record(query, false)
	return p.base.QueryRowContext(ctx, query, args...)
}

func BenchmarkDequeuerIdleDrainOnce(b *testing.B) {
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_busy_timeout=5000"
	conn, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:                 gormlogger.Default.LogMode(gormlogger.Silent),
		SkipDefaultTransaction: true,
	})
	if err != nil {
		b.Fatal(err)
	}
	sqlDB, err := conn.DB()
	if err != nil {
		b.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	b.Cleanup(func() { _ = sqlDB.Close() })
	if err := conn.AutoMigrate(&models.Trigger{}, &models.Job{}, &models.RunQueue{}, &models.JobRun{}); err != nil {
		b.Fatal(err)
	}

	counter := &dequeuerCountingPool{base: conn.ConnPool}
	conn.ConnPool = counter
	if conn.Statement != nil {
		conn.Statement.ConnPool = counter
	}

	d := NewDequeuer(Config{
		DB:                  conn,
		NodeID:              "bench-node",
		Interval:            time.Second,
		StaleClaimThreshold: 2 * time.Minute,
	})
	ctx := context.Background()

	b.ReportAllocs()
	counter.stmts.Store(0)
	counter.writes.Store(0)
	b.ResetTimer()
	for b.Loop() {
		if err := d.DrainOnce(ctx); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(counter.stmts.Load())/float64(b.N), "sql_stmts/op")
	b.ReportMetric(float64(counter.writes.Load())/float64(b.N), "sql_writes/op")
}
