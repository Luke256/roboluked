package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
