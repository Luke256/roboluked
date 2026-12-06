package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	ApprovalStatusPending  = "pending"
	ApprovalStatusApproved = "approved"
	ApprovalStatusRejected = "rejected"
	ApprovalStatusRevised  = "revised"
)

// Approval represents a row in the approvals table.
type Approval struct {
	RequestID   string
	JobID       string
	Status      string // "pending", "approved", "rejected", "revised"
	Summary     string
	PayloadJSON string
	ResolvedBy  *string
	CreatedAt   time.Time
	ResolvedAt  *time.Time
}

// CreateApproval inserts a new approval request.
func (d *DB) CreateApproval(ctx context.Context, a Approval) error {
	if a.Status == "" {
		a.Status = ApprovalStatusPending
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}

	_, err := d.sqlDB.ExecContext(ctx,
		`INSERT INTO approvals (request_id, job_id, status, summary, payload_json, resolved_by, created_at, resolved_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		a.RequestID,
		a.JobID,
		a.Status,
		a.Summary,
		a.PayloadJSON,
		a.ResolvedBy,
		formatTime(a.CreatedAt),
		formatTimePtr(a.ResolvedAt),
	)
	if err != nil {
		return fmt.Errorf("create approval %q: %w", a.RequestID, err)
	}
	return nil
}

// GetApproval retrieves a single approval by request_id.
func (d *DB) GetApproval(ctx context.Context, requestID string) (Approval, error) {
	row := d.sqlDB.QueryRowContext(ctx,
		`SELECT request_id, job_id, status, summary, payload_json, resolved_by, created_at, resolved_at
		 FROM approvals
		 WHERE request_id = ?`,
		requestID,
	)
	return scanApprovalRow(row)
}

// ListPendingApprovals returns all pending approval requests ordered oldest first.
func (d *DB) ListPendingApprovals(ctx context.Context) ([]Approval, error) {
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT request_id, job_id, status, summary, payload_json, resolved_by, created_at, resolved_at
		 FROM approvals
		 WHERE status = ?
		 ORDER BY created_at ASC`,
		ApprovalStatusPending,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending approvals: %w", err)
	}
	defer rows.Close()

	var result []Approval
	for rows.Next() {
		a, err := scanApprovalRow(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending approvals: %w", err)
	}
	return result, nil
}

// ListApprovals returns approval requests newest first, optionally filtered by status.
func (d *DB) ListApprovals(ctx context.Context, status string, limit int) ([]Approval, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var (
		rows *sql.Rows
		err  error
	)
	if status != "" && status != "all" {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT request_id, job_id, status, summary, payload_json, resolved_by, created_at, resolved_at
			 FROM approvals
			 WHERE status = ?
			 ORDER BY created_at DESC
			 LIMIT ?`,
			status,
			limit,
		)
	} else {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT request_id, job_id, status, summary, payload_json, resolved_by, created_at, resolved_at
			 FROM approvals
			 ORDER BY CASE WHEN status = 'pending' THEN 0 ELSE 1 END ASC, created_at DESC
			 LIMIT ?`,
			limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list approvals: %w", err)
	}
	defer rows.Close()

	var result []Approval
	for rows.Next() {
		a, err := scanApprovalRow(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate approvals: %w", err)
	}
	return result, nil
}

// ResolveApproval atomically transitions a pending approval to newStatus
// ("approved", "rejected", or "revised"). If the approval does not exist it returns
// ErrNotFound; if it was already resolved it returns ErrApprovalNotPending.
func (d *DB) ResolveApproval(ctx context.Context, requestID, newStatus, resolvedBy string) (Approval, error) {
	switch newStatus {
	case ApprovalStatusApproved, ApprovalStatusRejected, ApprovalStatusRevised:
	default:
		return Approval{}, fmt.Errorf("invalid approval target status %q", newStatus)
	}

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return Approval{}, fmt.Errorf("begin resolve approval tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	res, err := tx.ExecContext(ctx,
		`UPDATE approvals
		 SET status = ?, resolved_by = ?, resolved_at = ?
		 WHERE request_id = ? AND status = ?`,
		newStatus,
		resolvedBy,
		formatTime(now),
		requestID,
		ApprovalStatusPending,
	)
	if err != nil {
		return Approval{}, fmt.Errorf("update approval %q: %w", requestID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Approval{}, fmt.Errorf("approval rows affected: %w", err)
	}
	if n == 0 {
		var existingStatus string
		err := tx.QueryRowContext(ctx, `SELECT status FROM approvals WHERE request_id = ?`, requestID).Scan(&existingStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return Approval{}, ErrNotFound
		}
		if err != nil {
			return Approval{}, fmt.Errorf("check approval %q status: %w", requestID, err)
		}
		return Approval{}, fmt.Errorf("%w: current status is %q", ErrApprovalNotPending, existingStatus)
	}

	row := tx.QueryRowContext(ctx,
		`SELECT request_id, job_id, status, summary, payload_json, resolved_by, created_at, resolved_at
		 FROM approvals
		 WHERE request_id = ?`,
		requestID,
	)
	updated, err := scanApprovalRow(row)
	if err != nil {
		return Approval{}, err
	}
	if err := tx.Commit(); err != nil {
		return Approval{}, fmt.Errorf("commit resolve approval %q: %w", requestID, err)
	}
	return updated, nil
}

// ResetApprovalToPending reverts an approved record back to pending if post-commit
// promotion steps fail and are rolled back.
func (d *DB) ResetApprovalToPending(ctx context.Context, requestID string) error {
	_, err := d.sqlDB.ExecContext(ctx,
		`UPDATE approvals
		 SET status = ?, resolved_by = NULL, resolved_at = NULL
		 WHERE request_id = ? AND status = ?`,
		ApprovalStatusPending,
		requestID,
		ApprovalStatusApproved,
	)
	if err != nil {
		return fmt.Errorf("reset approval %q to pending: %w", requestID, err)
	}
	return nil
}

// MarkPendingApprovalsRevised marks all pending approvals for jobID (excluding exceptRequestID
// when non-empty) as "revised" so superseded approval prompts cannot be promoted later.
func (d *DB) MarkPendingApprovalsRevised(ctx context.Context, jobID, exceptRequestID, resolvedBy string) (int64, error) {
	now := time.Now().UTC()
	var (
		res sql.Result
		err error
	)
	if exceptRequestID != "" {
		res, err = d.sqlDB.ExecContext(ctx,
			`UPDATE approvals
			 SET status = ?, resolved_by = ?, resolved_at = ?
			 WHERE job_id = ? AND status = ? AND request_id != ?`,
			ApprovalStatusRevised,
			resolvedBy,
			formatTime(now),
			jobID,
			ApprovalStatusPending,
			exceptRequestID,
		)
	} else {
		res, err = d.sqlDB.ExecContext(ctx,
			`UPDATE approvals
			 SET status = ?, resolved_by = ?, resolved_at = ?
			 WHERE job_id = ? AND status = ?`,
			ApprovalStatusRevised,
			resolvedBy,
			formatTime(now),
			jobID,
			ApprovalStatusPending,
		)
	}
	if err != nil {
		return 0, fmt.Errorf("mark pending approvals revised for job %q: %w", jobID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("mark pending approvals revised rows affected: %w", err)
	}
	return n, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanApprovalRow(s rowScanner) (Approval, error) {
	var (
		a          Approval
		resolvedBy sql.NullString
		createdAt  any
		resolvedAt any
	)
	if err := s.Scan(&a.RequestID, &a.JobID, &a.Status, &a.Summary, &a.PayloadJSON, &resolvedBy, &createdAt, &resolvedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Approval{}, ErrNotFound
		}
		return Approval{}, fmt.Errorf("scan approval: %w", err)
	}
	if resolvedBy.Valid {
		v := resolvedBy.String
		a.ResolvedBy = &v
	}
	ct, err := scanTime(createdAt)
	if err != nil {
		return Approval{}, fmt.Errorf("parse approval created_at: %w", err)
	}
	a.CreatedAt = ct
	rt, err := scanNullableTime(resolvedAt)
	if err != nil {
		return Approval{}, fmt.Errorf("parse approval resolved_at: %w", err)
	}
	a.ResolvedAt = rt
	return a, nil
}
