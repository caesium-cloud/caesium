package dbbackup

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/caesium-cloud/caesium/internal/dbbackup/recovery"
	"github.com/caesium-cloud/caesium/internal/dbbackup/store"
	"github.com/caesium-cloud/caesium/internal/metrics"
	"github.com/caesium-cloud/caesium/pkg/db"
	"github.com/caesium-cloud/caesium/pkg/dqlite"
	"github.com/caesium-cloud/caesium/pkg/env"
	"github.com/caesium-cloud/caesium/pkg/log"
	"github.com/robfig/cron"
)

// Align intervals across restarts and leadership changes. Each member
// chooses the first boundary strictly after now, relative to the Unix epoch.
type alignedInterval time.Duration

func (interval alignedInterval) Next(now time.Time) time.Time {
	d := time.Duration(interval)
	return now.Add(d - time.Duration(now.UnixNano())%d)
}

type Service struct {
	socket, keyFile, destination string
	shards, keep                 int
	schedule                     cron.Schedule
	busy                         atomic.Bool
}

func New(v env.Environment) (*Service, error) {
	switch strings.ToLower(strings.TrimSpace(v.DatabaseType)) {
	case "", "internal", "dqlite":
	default:
		if v.BackupSocket != "" || v.BackupSchedule != "" || v.BackupDestination != "" {
			return nil, errors.New("database backups require internal dqlite")
		}
	}
	s := &Service{socket: v.BackupSocket, keyFile: v.BackupKeyFile, destination: v.BackupDestination, shards: v.DatabaseShards, keep: v.BackupKeep}
	if (s.destination == "") != (v.BackupSchedule == "") {
		return nil, errors.New("configure CAESIUM_BACKUP_SCHEDULE and CAESIUM_BACKUP_DESTINATION together")
	}
	if s.socket == "" && s.destination == "" {
		return s, nil
	}
	if !validShards(s.shards) {
		return nil, errors.New("unsupported backup shard count")
	}
	if s.socket != "" && !filepath.IsAbs(s.socket) {
		return nil, errors.New("CAESIUM_BACKUP_SOCKET must be absolute")
	}
	if s.keyFile == "" {
		return nil, errors.New("CAESIUM_BACKUP_KEY_FILE is required")
	}
	if _, err := readKey(s.keyFile); err != nil {
		return nil, err
	}
	if s.destination != "" {
		if s.keep < 1 {
			return nil, errors.New("CAESIUM_BACKUP_KEEP must be positive")
		}
		if err := store.ValidatePrefix(s.destination); err != nil {
			return nil, err
		}
		if interval, ok := strings.CutPrefix(v.BackupSchedule, "@every "); ok {
			d, err := time.ParseDuration(interval)
			if err != nil || d < time.Second {
				return nil, errors.New("backup interval must be at least one second")
			}
			s.schedule = alignedInterval(d)
			return s, nil
		}
		schedule, err := cron.ParseStandard(v.BackupSchedule)
		if err != nil {
			return nil, err
		}
		if schedule.Next(time.Now().UTC()).IsZero() {
			return nil, errors.New("backup schedule has no next occurrence")
		}
		s.schedule = schedule
	}
	return s, nil
}

func (s *Service) Start(ctx context.Context, runAsync func(func()), reportErr func(error)) error {
	if s.socket != "" {
		if err := s.listen(ctx, runAsync, reportErr); err != nil {
			return err
		}
	}
	if s.schedule != nil {
		runAsync(func() { s.run(ctx) })
	}
	return nil
}

func (s *Service) run(ctx context.Context) {
	metrics.DBBackupLastSuccess.WithLabelValues("scheduled").Set(0)
	for {
		next := s.schedule.Next(time.Now().UTC())
		if next.IsZero() {
			log.Error("no future backup scheduled")
			return
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := s.scheduled(ctx); err != nil && ctx.Err() == nil {
			log.Error("scheduled database backup failed", "error", err)
		}
	}
}

func (s *Service) scheduled(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	check, done := context.WithTimeout(ctx, 5*time.Second)
	leader, err := dqlite.IsLocalLeader(check)
	done()
	if err != nil {
		metrics.DBBackups.WithLabelValues("scheduled", "failure").Inc()
		return err
	}
	if !leader {
		return nil
	}
	return s.export(ctx, "scheduled", func(info Summary, data []byte) error {
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		leader, err := dqlite.IsLocalLeader(check)
		if err != nil {
			return err
		}
		if !leader {
			return errors.New("leadership changed before backup publication")
		}
		_, err = store.Save(ctx, s.destination, data, s.keep, info.CreatedAt)
		if err == nil {
			log.Info("scheduled database backup completed", "bytes", info.Bytes, "sha256", info.SHA256)
		}
		return err
	})
}

func (s *Service) export(ctx context.Context, mode string, publish func(Summary, []byte) error) (err error) {
	start := time.Now()
	defer func() {
		metrics.DBBackupDuration.WithLabelValues(mode).Observe(time.Since(start).Seconds())
		if err != nil {
			metrics.DBBackups.WithLabelValues(mode, "failure").Inc()
		}
	}()
	if !s.busy.CompareAndSwap(false, true) {
		return errors.New("a database backup is already in progress")
	}
	defer s.busy.Store(false)
	key, err := readKey(s.keyFile)
	if err != nil {
		return err
	}
	// Limit writer reservation time independently of network/storage latency.
	capture, cancel := context.WithTimeout(ctx, 30*time.Second)
	images, captured, err := dqlite.BackupImages(capture, db.BackupDatabaseNames(s.shards), maxImages)
	cancel()
	if err != nil {
		return fmt.Errorf("capture database backup: %w", err)
	}
	if err := recovery.Validate(ctx, images); err != nil {
		return err
	}
	info, data, err := seal(key, captured, s.shards, images)
	if err != nil {
		return err
	}
	if err := publish(info, data); err != nil {
		return err
	}
	metrics.DBBackups.WithLabelValues(mode, "success").Inc()
	metrics.DBBackupLastSuccess.WithLabelValues(mode).SetToCurrentTime()
	metrics.DBBackupBytes.WithLabelValues(mode).Set(float64(info.Bytes))
	return nil
}
