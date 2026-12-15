package stats

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/caesium-cloud/caesium/api/internal/aggregatetime"
	"github.com/caesium-cloud/caesium/internal/authz"
	"github.com/caesium-cloud/caesium/internal/models"
	"github.com/caesium-cloud/caesium/pkg/db"
	"gorm.io/gorm"
)

// StatsResponse is the top-level statistics payload.
type StatsResponse struct {
	Jobs             JobStats      `json:"jobs"`
	TopFailing       []FailingJob  `json:"top_failing"`
	TopFailingAtoms  []FailingAtom `json:"top_failing_atoms"`
	SlowestJobs      []SlowestJob  `json:"slowest_jobs"`
	SuccessRateTrend []DailyStats  `json:"success_rate_trend"`
}

// DailyStats describes success rate for a specific day or hour.
type DailyStats struct {
	Date        string  `json:"date"`
	RunCount    int64   `json:"run_count"`
	SuccessRate float64 `json:"success_rate"`
}

// JobStats contains aggregate job statistics.
type JobStats struct {
	Total              int64   `json:"total"`
	RecentRuns         int64   `json:"recent_runs"`
	SuccessRate        float64 `json:"success_rate"`
	AvgDurationSeconds float64 `json:"avg_duration_seconds"`
}

// FailingJob describes a frequently failing job.
type FailingJob struct {
	JobID        string     `json:"job_id"`
	Alias        string     `json:"alias"`
	FailureCount int64      `json:"failure_count"`
	LastFailure  *time.Time `json:"last_failure"`
}

// FailingAtom describes a frequently failing atom.
type FailingAtom struct {
	JobID        string `json:"job_id"`
	Alias        string `json:"alias"`
	AtomName     string `json:"atom_name"`
	FailureCount int64  `json:"failure_count"`
}

// SlowestJob describes a job with high average duration.
type SlowestJob struct {
	JobID              string  `json:"job_id"`
	Alias              string  `json:"alias"`
	AvgDurationSeconds float64 `json:"avg_duration_seconds"`
}

// Service provides statistics queries.
type Service struct {
	ctx context.Context
	db  *gorm.DB
}

// New creates a Service with the default DB connection.
func New(ctx context.Context) *Service {
	return &Service{ctx: ctx, db: db.Connection()}
}

// NewWithDatabase creates a Service backed by conn; used by tests.
func NewWithDatabase(ctx context.Context, conn *gorm.DB) *Service {
	return &Service{ctx: ctx, db: conn}
}

// durationExpr returns a SQL expression computing the difference in seconds
// between completed_at and started_at.
func (s *Service) durationExpr() string {
	if s.db.Name() == "postgres" {
		return "EXTRACT(EPOCH FROM (completed_at - started_at))"
	}
	return "(JULIANDAY(completed_at) - JULIANDAY(started_at)) * 86400"
}

// Get is a legacy wrapper for Summary("7d").
func (s *Service) Get() (*StatsResponse, error) {
	return s.Summary("7d")
}

// Summary computes aggregate statistics for the given window.
func (s *Service) Summary(window string) (*StatsResponse, error) {
	resp := &StatsResponse{}
	durExpr := s.durationExpr()

	now := time.Now().UTC()
	var since time.Time
	var days int
	var hourly bool

	switch window {
	case "24h":
		since = now.Add(-24 * time.Hour)
		days = 24
		hourly = true
	case "30d":
		since = now.Add(-30 * 24 * time.Hour)
		days = 30
	default: // 7d
		since = now.Add(-7 * 24 * time.Hour)
		days = 7
	}

	// Total distinct jobs (not windowed)
	if err := s.jobs().Count(&resp.Jobs.Total).Error; err != nil {
		return nil, err
	}

	// All supported windows span at least 24 hours. Count recent starts
	// regardless of status, but only successes and failures vote on rate.
	// AVG ignores unfinished runs because their duration is NULL.
	var metrics struct {
		RecentRuns, Completed, Succeeded int64
		Avg                              float64
	}
	if err := s.runs().
		Select(`COUNT(CASE WHEN started_at >= ? THEN 1 END) AS recent_runs,
			COUNT(CASE WHEN status IN ('succeeded', 'failed') THEN 1 END) AS completed,
			COUNT(CASE WHEN status = 'succeeded' THEN 1 END) AS succeeded,
			AVG(`+durExpr+`) AS avg`, now.Add(-24*time.Hour)).
		Where("started_at >= ? AND quarantine IS NOT TRUE", since).
		Scan(&metrics).Error; err != nil {
		return nil, err
	}
	resp.Jobs.RecentRuns = metrics.RecentRuns
	resp.Jobs.AvgDurationSeconds = metrics.Avg
	if metrics.Completed > 0 {
		resp.Jobs.SuccessRate = float64(metrics.Succeeded) / float64(metrics.Completed)
	}

	// Top failing jobs (up to 5) in window
	type failRow struct {
		JobID        string
		FailureCount int64
		LastFailure  sql.NullString
	}
	var failRows []failRow
	if err := s.runs().
		Select("job_id, COUNT(*) as failure_count, MAX(completed_at) as last_failure").
		Where("status = ? AND started_at >= ? AND quarantine IS NOT TRUE", "failed", since).
		Group("job_id").
		Order("failure_count DESC").
		Limit(5).
		Scan(&failRows).Error; err != nil {
		return nil, err
	}

	var jobIDs []string
	resp.TopFailing = make([]FailingJob, 0, len(failRows))
	for _, row := range failRows {
		lastFailure, err := parseAggregateTime(row.LastFailure)
		if err != nil {
			return nil, fmt.Errorf("parse latest failure timestamp for job %s: %w", row.JobID, err)
		}
		jobIDs = append(jobIDs, row.JobID)
		resp.TopFailing = append(resp.TopFailing, FailingJob{
			JobID:        row.JobID,
			FailureCount: row.FailureCount,
			LastFailure:  lastFailure,
		})
	}

	// Top failing atoms (up to 5) in window
	resp.TopFailingAtoms = []FailingAtom{}
	if err := s.taskRuns().
		Select("job_runs.job_id, tasks.name as atom_name, COUNT(*) as failure_count").
		Joins("JOIN job_runs ON job_runs.id = task_runs.job_run_id").
		Joins("JOIN tasks ON tasks.id = task_runs.task_id").
		Where("task_runs.status = ? AND job_runs.started_at >= ? AND task_runs.quarantine IS NOT TRUE AND job_runs.quarantine IS NOT TRUE", "failed", since).
		Group("job_runs.job_id, tasks.name").
		Order("failure_count DESC").
		Limit(5).
		Scan(&resp.TopFailingAtoms).Error; err != nil {
		return nil, err
	}

	for _, row := range resp.TopFailingAtoms {
		jobIDs = append(jobIDs, row.JobID)
	}

	// Slowest jobs (up to 5) in window
	resp.SlowestJobs = []SlowestJob{}
	if err := s.runs().
		Select("job_id, AVG("+durExpr+") as avg_duration_seconds").
		Where("completed_at IS NOT NULL AND started_at >= ? AND quarantine IS NOT TRUE", since).
		Group("job_id").
		Order("avg_duration_seconds DESC").
		Limit(5).
		Scan(&resp.SlowestJobs).Error; err != nil {
		return nil, err
	}

	for _, row := range resp.SlowestJobs {
		jobIDs = append(jobIDs, row.JobID)
	}

	aliases, err := s.lookupAliases(jobIDs)
	if err != nil {
		return nil, err
	}
	for i, row := range resp.TopFailing {
		resp.TopFailing[i].Alias = aliases[row.JobID]
	}
	for i, row := range resp.TopFailingAtoms {
		resp.TopFailingAtoms[i].Alias = aliases[row.JobID]
	}
	for i, row := range resp.SlowestJobs {
		resp.SlowestJobs[i].Alias = aliases[row.JobID]
	}

	// Trend data
	var trendData []struct {
		Point    string
		Succ     int64
		RunCount int64
	}

	pointExpr := "strftime('%Y-%m-%d', started_at, 'utc')"
	if hourly {
		pointExpr = "strftime('%Y-%m-%dT%H:00:00Z', started_at, 'utc')"
	}

	if s.db.Name() == "postgres" {
		if hourly {
			pointExpr = "TO_CHAR(started_at AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:00:00\"Z\"')"
		} else {
			pointExpr = "TO_CHAR(started_at AT TIME ZONE 'UTC', 'YYYY-MM-DD')"
		}
	}

	if err := s.runs().
		Select(pointExpr+" as point, COUNT(*) as run_count, SUM(CASE WHEN status = 'succeeded' THEN 1 ELSE 0 END) as succ").
		Where("started_at >= ? AND status IN ? AND quarantine IS NOT TRUE", since, []string{"succeeded", "failed"}).
		Group("point").
		Order("point ASC").
		Scan(&trendData).Error; err != nil {
		return nil, err
	}

	trendMap := make(map[string]DailyStats, len(trendData))
	for _, d := range trendData {
		rate := 0.0
		if d.RunCount > 0 {
			rate = float64(d.Succ) / float64(d.RunCount)
		}
		trendMap[d.Point] = DailyStats{
			Date:        d.Point,
			RunCount:    d.RunCount,
			SuccessRate: rate,
		}
	}

	resp.SuccessRateTrend = make([]DailyStats, 0, days)
	if hourly {
		startHour := now.Add(-23 * time.Hour).Truncate(time.Hour)
		for i := range 24 {
			hour := startHour.Add(time.Duration(i) * time.Hour)
			hourStr := hour.Format("2006-01-02T15:04:05Z")
			point := trendMap[hourStr]
			if point.Date == "" {
				point.Date = hourStr
			}
			resp.SuccessRateTrend = append(resp.SuccessRateTrend, point)
		}
	} else {
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		startDay := today.Add(time.Duration(-(days - 1)) * 24 * time.Hour)
		for i := 0; i < days; i++ {
			day := startDay.Add(time.Duration(i) * 24 * time.Hour)
			dayStr := day.Format("2006-01-02")
			point := trendMap[dayStr]
			if point.Date == "" {
				point.Date = dayStr
			}
			resp.SuccessRateTrend = append(resp.SuccessRateTrend, point)
		}
	}

	return resp, nil
}

// jobs, runs and taskRuns start every aggregate query. For a namespace-confined
// caller they keep only rows in its namespaces (B4): jobs by their namespace,
// runs and their task runs by the run's persisted namespace, so no total,
// rate, top list or trend point counts another namespace's history.
func (s *Service) jobs() *gorm.DB {
	return authz.NamespaceFilter(s.db.WithContext(s.ctx).Model(&models.Job{}), "jobs.namespace")
}

func (s *Service) runs() *gorm.DB {
	return authz.NamespaceFilter(s.db.WithContext(s.ctx).Model(&models.JobRun{}), "job_runs.namespace")
}

func (s *Service) taskRuns() *gorm.DB {
	// The caller's query joins job_runs (task_runs.job_run_id) itself.
	return authz.NamespaceFilter(s.db.WithContext(s.ctx).Model(&models.TaskRun{}), "job_runs.namespace")
}

type jobAlias struct {
	ID    string
	Alias string
}

// Only look up IDs returned by the scoped rankings. Historical runs keep
// their alias after soft deletion. Missing jobs retain the empty alias.
func (s *Service) lookupAliases(ids []string) (map[string]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var jobs []jobAlias
	if err := s.db.WithContext(s.ctx).Unscoped().Model(&models.Job{}).
		Select("id", "alias").Where("id IN ?", ids).Find(&jobs).Error; err != nil {
		return nil, err
	}
	aliases := make(map[string]string, len(jobs))
	for _, job := range jobs {
		aliases[job.ID] = job.Alias
	}
	return aliases, nil
}

func parseAggregateTime(value sql.NullString) (*time.Time, error) {
	if !value.Valid {
		return nil, nil
	}

	if parsed, ok := aggregatetime.Parse(strings.TrimSpace(value.String)); ok {
		return parsed, nil
	}
	return nil, fmt.Errorf("invalid timestamp %q", value.String)
}
