package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// JobRun represents a row in the job_runs table.
type JobRun struct {
	ID           int64
	JobID        string
	TriggerType  string // "schedule", "once", "event", "manual", "next_run"
	ExitCode     int
	Notified     bool
	Priority     *string // "urgent", "casual"
	DurationMS   int64
	ErrorSummary *string
	RanAt        time.Time
}

// InsertJobRun records a single job execution.
func (d *DB) InsertJobRun(ctx context.Context, run JobRun) (int64, error) {
	if run.RanAt.IsZero() {
		run.RanAt = time.Now().UTC()
	}

	res, err := d.sqlDB.ExecContext(ctx,
		`INSERT INTO job_runs (job_id, trigger_type, exit_code, notified, priority, duration_ms, error_summary, ran_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		run.JobID,
		run.TriggerType,
		run.ExitCode,
		run.Notified,
		run.Priority,
		run.DurationMS,
		run.ErrorSummary,
		formatTime(run.RanAt),
	)
	if err != nil {
		return 0, fmt.Errorf("insert job_run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("job_run last insert id: %w", err)
	}
	return id, nil
}

// ListJobRuns returns the most recent executions for jobID (newest first).
func (d *DB) ListJobRuns(ctx context.Context, jobID string, limit int) ([]JobRun, error) {
	if limit <= 0 {
		limit = 20
	}

	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, job_id, trigger_type, exit_code, notified, priority, duration_ms, error_summary, ran_at
		 FROM job_runs
		 WHERE job_id = ?
		 ORDER BY ran_at DESC, id DESC
		 LIMIT ?`,
		jobID,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list job_runs: %w", err)
	}
	defer rows.Close()

	return scanJobRuns(rows)
}

// JobRunSearchFilter defines criteria for browsing job execution history across jobs.
type JobRunSearchFilter struct {
	JobID       string     // Optional: filter to a single job ID
	TriggerType string     // Optional: "schedule", "once", "event", "manual", "next_run"
	FailedOnly  bool       // If true, return only runs with exit_code != 0
	Notified    *bool      // Optional: filter by notified flag
	Since       *time.Time // Optional lower ran_at bound (inclusive)
	Until       *time.Time // Optional upper ran_at bound (inclusive)
	BeforeID    int64      // Optional pagination cursor: return runs with id < BeforeID
	Limit       int        // Max runs to return (default 30, capped at 100)
}

// JobRunSearchResult holds newest-first job run search results and pagination metadata.
type JobRunSearchResult struct {
	Runs    []JobRun
	HasMore bool
}

const (
	defaultSearchJobRunsLimit = 30
	maxSearchJobRunsLimit     = 100
)

// SearchJobRuns queries job_runs across all jobs (or one job) matching filter, newest first.
func (d *DB) SearchJobRuns(ctx context.Context, filter JobRunSearchFilter) (JobRunSearchResult, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultSearchJobRunsLimit
	}
	if limit > maxSearchJobRunsLimit {
		limit = maxSearchJobRunsLimit
	}

	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT id, job_id, trigger_type, exit_code, notified, priority, duration_ms, error_summary, ran_at
		 FROM job_runs
		 WHERE 1=1`)

	if jobID := strings.TrimSpace(filter.JobID); jobID != "" {
		sb.WriteString(" AND job_id = ?")
		args = append(args, jobID)
	}
	if triggerType := strings.TrimSpace(filter.TriggerType); triggerType != "" {
		sb.WriteString(" AND trigger_type = ?")
		args = append(args, triggerType)
	}
	if filter.FailedOnly {
		sb.WriteString(" AND exit_code != 0")
	}
	if filter.Notified != nil {
		if *filter.Notified {
			sb.WriteString(" AND notified = 1")
		} else {
			sb.WriteString(" AND notified = 0")
		}
	}
	if filter.Since != nil {
		sb.WriteString(" AND ran_at >= ?")
		args = append(args, formatTime(*filter.Since))
	}
	if filter.Until != nil {
		sb.WriteString(" AND ran_at <= ?")
		args = append(args, formatTime(*filter.Until))
	}
	if filter.BeforeID > 0 {
		sb.WriteString(" AND id < ?")
		args = append(args, filter.BeforeID)
	}
	sb.WriteString(" ORDER BY ran_at DESC, id DESC LIMIT ?")
	args = append(args, limit+1)

	rows, err := d.sqlDB.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return JobRunSearchResult{}, fmt.Errorf("search job_runs: %w", err)
	}
	defer rows.Close()

	runs, err := scanJobRuns(rows)
	if err != nil {
		return JobRunSearchResult{}, err
	}
	hasMore := len(runs) > limit
	if hasMore {
		runs = runs[:limit]
	}
	return JobRunSearchResult{
		Runs:    runs,
		HasMore: hasMore,
	}, nil
}

func scanJobRuns(rows *sql.Rows) ([]JobRun, error) {
	var result []JobRun
	for rows.Next() {
		var (
			r            JobRun
			priority     sql.NullString
			errorSummary sql.NullString
			ranAt        any
		)
		if err := rows.Scan(&r.ID, &r.JobID, &r.TriggerType, &r.ExitCode, &r.Notified, &priority, &r.DurationMS, &errorSummary, &ranAt); err != nil {
			return nil, fmt.Errorf("scan job_run: %w", err)
		}
		if priority.Valid {
			v := priority.String
			r.Priority = &v
		}
		if errorSummary.Valid {
			v := errorSummary.String
			r.ErrorSummary = &v
		}
		ts, err := scanTime(ranAt)
		if err != nil {
			return nil, fmt.Errorf("parse job_run ran_at: %w", err)
		}
		r.RanAt = ts
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate job_runs: %w", err)
	}
	return result, nil
}

// LastCasualNotificationTime returns the timestamp of the most recent notified casual job run.
// Returns (nil, nil) if none exists.
func (d *DB) LastCasualNotificationTime(ctx context.Context) (*time.Time, error) {
	var ranAt any
	err := d.sqlDB.QueryRowContext(ctx,
		`SELECT ran_at
		 FROM job_runs
		 WHERE notified = 1 AND priority = 'casual'
		 ORDER BY ran_at DESC, id DESC
		 LIMIT 1`,
	).Scan(&ranAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("last casual notification time: %w", err)
	}
	ts, err := scanTime(ranAt)
	if err != nil {
		return nil, fmt.Errorf("parse last casual notification time: %w", err)
	}
	return &ts, nil
}

// CountCasualNotificationsSince returns the number of notified casual job runs at or after since.
func (d *DB) CountCasualNotificationsSince(ctx context.Context, since time.Time) (int, error) {
	var count int
	err := d.sqlDB.QueryRowContext(ctx,
		`SELECT COUNT(1)
		 FROM job_runs
		 WHERE notified = 1 AND priority = 'casual' AND ran_at >= ?`,
		formatTime(since),
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count casual notifications: %w", err)
	}
	return count, nil
}

// ListJobRunsSince returns all job runs at or after since ordered oldest first for dashboard metrics.
func (d *DB) ListJobRunsSince(ctx context.Context, since time.Time) ([]JobRun, error) {
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, job_id, trigger_type, exit_code, notified, priority, duration_ms, error_summary, ran_at
		 FROM job_runs
		 WHERE ran_at >= ?
		 ORDER BY ran_at ASC, id ASC`,
		formatTime(since),
	)
	if err != nil {
		return nil, fmt.Errorf("list job_runs since: %w", err)
	}
	defer rows.Close()
	return scanJobRuns(rows)
}

// LatestJobRunsByJob returns the single most recent JobRun for each job_id present in job_runs.
func (d *DB) LatestJobRunsByJob(ctx context.Context) (map[string]JobRun, error) {
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT jr.id, jr.job_id, jr.trigger_type, jr.exit_code, jr.notified, jr.priority, jr.duration_ms, jr.error_summary, jr.ran_at
		 FROM job_runs jr
		 INNER JOIN (
			SELECT job_id, MAX(id) AS max_id
			FROM job_runs
			GROUP BY job_id
		 ) latest ON jr.id = latest.max_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("latest job_runs by job: %w", err)
	}
	defer rows.Close()
	runs, err := scanJobRuns(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[string]JobRun, len(runs))
	for _, r := range runs {
		out[r.JobID] = r
	}
	return out, nil
}
