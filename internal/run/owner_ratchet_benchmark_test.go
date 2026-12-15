package run

import (
	"context"
	"database/sql"
	"fmt"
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

type benchCountingPool struct {
	base   gorm.ConnPool
	stmts  atomic.Int64
	writes atomic.Int64
}

func (p *benchCountingPool) record(query string, isExec bool) {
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

func (p *benchCountingPool) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return p.base.PrepareContext(ctx, query)
}

func (p *benchCountingPool) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	p.record(query, true)
	return p.base.ExecContext(ctx, query, args...)
}

func (p *benchCountingPool) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	p.record(query, false)
	return p.base.QueryContext(ctx, query, args...)
}

func (p *benchCountingPool) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	p.record(query, false)
	return p.base.QueryRowContext(ctx, query, args...)
}

func openBenchStoreDB(b *testing.B) (*gorm.DB, *benchCountingPool) {
	b.Helper()
	dsn := "file:" + uuid.NewString() + "?mode=memory&cache=shared&_busy_timeout=5000"
	conn, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger:                 gormlogger.Default.LogMode(gormlogger.Silent),
		SkipDefaultTransaction: true,
	})
	if err != nil {
		b.Fatalf("open sqlite: %v", err)
	}
	sqlDB, err := conn.DB()
	if err != nil {
		b.Fatalf("sql.DB: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	b.Cleanup(func() { _ = sqlDB.Close() })
	if err := conn.AutoMigrate(
		&models.Trigger{},
		&models.Atom{},
		&models.Job{},
		&models.Task{},
		&models.TaskEdge{},
		&models.JobRun{},
		&models.TaskRun{},
		&models.Callback{},
		&models.CallbackRun{},
	); err != nil {
		b.Fatalf("migrate: %v", err)
	}
	counter := &benchCountingPool{base: conn.ConnPool}
	conn.ConnPool = counter
	if conn.Statement != nil {
		conn.Statement.ConnPool = counter
	}
	return conn, counter
}

func BenchmarkOwnerCloneLinear64(b *testing.B) {
	topo, _ := linearTopo(64)
	rs := NewRunState(topo, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cloned := rs.Clone()
		if cloned.total != 64 {
			b.Fatalf("total=%d", cloned.total)
		}
	}
}

func BenchmarkOwnerCloneLinear256(b *testing.B) {
	topo, _ := linearTopo(256)
	rs := NewRunState(topo, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cloned := rs.Clone()
		if cloned.total != 256 {
			b.Fatalf("total=%d", cloned.total)
		}
	}
}

func BenchmarkLoadRunTopologySequential32(b *testing.B) {
	conn, counter := openBenchStoreDB(b)
	now := time.Now().UTC()
	trigID := uuid.New()
	jobID := uuid.New()
	atomID := uuid.New()
	runID := uuid.New()
	if err := conn.Create(&models.Trigger{ID: trigID, Alias: "t", Type: models.TriggerTypeCron, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		b.Fatal(err)
	}
	if err := conn.Create(&models.Atom{ID: atomID, Engine: models.AtomEngineDocker, Image: "alpine:3.25", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		b.Fatal(err)
	}
	if err := conn.Create(&models.Job{ID: jobID, TriggerID: trigID, Alias: "seq32", Namespace: models.DefaultNamespace, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		b.Fatal(err)
	}
	for i := range 32 {
		if err := conn.Create(&models.Task{
			ID:        uuid.New(),
			JobID:     jobID,
			AtomID:    atomID,
			Name:      fmt.Sprintf("step-%02d", i),
			Position:  i,
			CreatedAt: now.Add(time.Duration(i) * time.Millisecond),
			UpdatedAt: now,
		}).Error; err != nil {
			b.Fatal(err)
		}
	}
	if err := conn.Create(&models.JobRun{
		ID:        runID,
		JobID:     jobID,
		Namespace: models.DefaultNamespace,
		Status:    string(StatusRunning),
		StartedAt: now,
		CreatedAt: now,
		UpdatedAt: now,
	}).Error; err != nil {
		b.Fatal(err)
	}

	store := NewStore(conn)
	b.ReportAllocs()
	counter.stmts.Store(0)
	b.ResetTimer()
	for b.Loop() {
		topo, err := store.LoadRunTopology(runID)
		if err != nil {
			b.Fatal(err)
		}
		if len(topo.Order) != 32 {
			b.Fatalf("len=%d", len(topo.Order))
		}
	}
	b.ReportMetric(float64(counter.stmts.Load())/float64(b.N), "sql_stmts/op")
}

func BenchmarkListRuns20(b *testing.B) {
	conn, counter := openBenchStoreDB(b)
	now := time.Now().UTC()
	trigID := uuid.New()
	jobID := uuid.New()
	atomID := uuid.New()
	taskID := uuid.New()
	if err := conn.Create(&models.Trigger{ID: trigID, Alias: "t", Type: models.TriggerTypeCron, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		b.Fatal(err)
	}
	if err := conn.Create(&models.Atom{ID: atomID, Engine: models.AtomEngineDocker, Image: "alpine:3.25", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		b.Fatal(err)
	}
	if err := conn.Create(&models.Job{ID: jobID, TriggerID: trigID, Alias: "list20", Namespace: models.DefaultNamespace, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		b.Fatal(err)
	}
	if err := conn.Create(&models.Task{ID: taskID, JobID: jobID, AtomID: atomID, Name: "step-0", Position: 0, CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		b.Fatal(err)
	}
	for i := range 20 {
		rid := uuid.New()
		ts := now.Add(time.Duration(i) * time.Second)
		if err := conn.Create(&models.JobRun{
			ID:        rid,
			JobID:     jobID,
			TriggerID: trigID,
			Namespace: models.DefaultNamespace,
			Status:    string(StatusSucceeded),
			StartedAt: ts,
			CreatedAt: ts,
			UpdatedAt: ts,
		}).Error; err != nil {
			b.Fatal(err)
		}
		if err := conn.Create(&models.TaskRun{
			ID:        uuid.New(),
			JobRunID:  rid,
			TaskID:    taskID,
			AtomID:    atomID,
			Engine:    models.AtomEngineDocker,
			Status:    string(TaskStatusSucceeded),
			CreatedAt: ts,
			UpdatedAt: ts,
		}).Error; err != nil {
			b.Fatal(err)
		}
	}

	store := NewStore(conn)
	b.ReportAllocs()
	counter.stmts.Store(0)
	b.ResetTimer()
	for b.Loop() {
		runs, total, _, err := store.List(jobID, 20, 0)
		if err != nil {
			b.Fatal(err)
		}
		if len(runs) != 20 || total != 20 {
			b.Fatalf("len=%d total=%d", len(runs), total)
		}
	}
	b.ReportMetric(float64(counter.stmts.Load())/float64(b.N), "sql_stmts/op")
}
