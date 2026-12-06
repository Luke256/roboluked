package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	ReminderStatusPending   = "pending"
	ReminderStatusSent      = "sent"
	ReminderStatusCancelled = "cancelled"
	ReminderStatusExpired   = "expired"
)

// Reminder represents a code-free one-shot notification scheduled in core.db.
type Reminder struct {
	ID        int64
	Message   string
	Priority  string // "urgent" or "casual"
	Channel   string // abstract channel name ("default", "urgent", etc.)
	RemindAt  time.Time
	Status    string // "pending", "sent", "cancelled", "expired"
	CreatedAt time.Time
	FiredAt   *time.Time
}

// InsertReminder stores a new pending reminder.
func (d *DB) InsertReminder(ctx context.Context, r Reminder) (int64, error) {
	if r.Status == "" {
		r.Status = ReminderStatusPending
	}
	if r.Priority == "" {
		r.Priority = "urgent"
	}
	if r.Channel == "" {
		r.Channel = "default"
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}

	res, err := d.sqlDB.ExecContext(ctx,
		`INSERT INTO reminders (message, priority, channel, remind_at, status, created_at, fired_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.Message,
		r.Priority,
		r.Channel,
		formatTime(r.RemindAt),
		r.Status,
		formatTime(r.CreatedAt),
		formatTimePtr(r.FiredAt),
	)
	if err != nil {
		return 0, fmt.Errorf("insert reminder: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("reminder last insert id: %w", err)
	}
	return id, nil
}

// GetReminder retrieves a reminder by ID.
func (d *DB) GetReminder(ctx context.Context, id int64) (Reminder, error) {
	row := d.sqlDB.QueryRowContext(ctx,
		`SELECT id, message, priority, channel, remind_at, status, created_at, fired_at
		 FROM reminders WHERE id = ?`,
		id,
	)
	return scanReminder(row)
}

// ListPendingReminders returns all pending reminders ordered by remind_at ascending.
func (d *DB) ListPendingReminders(ctx context.Context) ([]Reminder, error) {
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, message, priority, channel, remind_at, status, created_at, fired_at
		 FROM reminders
		 WHERE status = ?
		 ORDER BY remind_at ASC, id ASC`,
		ReminderStatusPending,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending reminders: %w", err)
	}
	defer rows.Close()

	var result []Reminder
	for rows.Next() {
		r, err := scanReminder(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending reminders: %w", err)
	}
	return result, nil
}

// ListReminders returns reminders filtered by status ("" or "all" for all statuses).
func (d *DB) ListReminders(ctx context.Context, status string, limit int) ([]Reminder, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 300 {
		limit = 300
	}
	var (
		rows *sql.Rows
		err  error
	)
	if status == ReminderStatusPending {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT id, message, priority, channel, remind_at, status, created_at, fired_at
			 FROM reminders
			 WHERE status = ?
			 ORDER BY remind_at ASC, id ASC
			 LIMIT ?`,
			status,
			limit,
		)
	} else if status != "" && status != "all" {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT id, message, priority, channel, remind_at, status, created_at, fired_at
			 FROM reminders
			 WHERE status = ?
			 ORDER BY created_at DESC, id DESC
			 LIMIT ?`,
			status,
			limit,
		)
	} else {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT id, message, priority, channel, remind_at, status, created_at, fired_at
			 FROM reminders
			 ORDER BY CASE WHEN status = 'pending' THEN 0 ELSE 1 END ASC, remind_at DESC, id DESC
			 LIMIT ?`,
			limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list reminders: %w", err)
	}
	defer rows.Close()

	var result []Reminder
	for rows.Next() {
		r, err := scanReminder(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reminders: %w", err)
	}
	return result, nil
}

// MarkReminderSent atomically transitions a pending reminder to sent.
// Returns true if this call performed the transition, or false if it was already finalized.
func (d *DB) MarkReminderSent(ctx context.Context, id int64, firedAt time.Time) (bool, error) {
	return d.transitionPendingReminder(ctx, id, ReminderStatusSent, firedAt)
}

// MarkReminderExpired atomically transitions a pending reminder to expired.
// Returns true if this call performed the transition, or false if it was already finalized.
func (d *DB) MarkReminderExpired(ctx context.Context, id int64, firedAt time.Time) (bool, error) {
	return d.transitionPendingReminder(ctx, id, ReminderStatusExpired, firedAt)
}

// CancelReminder atomically cancels a pending reminder.
func (d *DB) CancelReminder(ctx context.Context, id int64, cancelledAt time.Time) error {
	if cancelledAt.IsZero() {
		cancelledAt = time.Now().UTC()
	}
	changed, err := d.transitionPendingReminder(ctx, id, ReminderStatusCancelled, cancelledAt)
	if err != nil {
		return err
	}
	if changed {
		return nil
	}
	if _, err := d.GetReminder(ctx, id); err != nil {
		return err
	}
	return ErrReminderNotPending
}

func (d *DB) transitionPendingReminder(ctx context.Context, id int64, nextStatus string, ts time.Time) (bool, error) {
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	res, err := d.sqlDB.ExecContext(ctx,
		`UPDATE reminders SET status = ?, fired_at = ? WHERE id = ? AND status = ?`,
		nextStatus,
		formatTime(ts),
		id,
		ReminderStatusPending,
	)
	if err != nil {
		return false, fmt.Errorf("transition reminder %d to %s: %w", id, nextStatus, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("reminder %d rows affected: %w", id, err)
	}
	return n > 0, nil
}

type reminderScanner interface {
	Scan(dest ...any) error
}

func scanReminder(s reminderScanner) (Reminder, error) {
	var (
		r         Reminder
		remindAt  any
		createdAt any
		firedAt   any
	)
	if err := s.Scan(&r.ID, &r.Message, &r.Priority, &r.Channel, &remindAt, &r.Status, &createdAt, &firedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Reminder{}, ErrNotFound
		}
		return Reminder{}, fmt.Errorf("scan reminder: %w", err)
	}
	rt, err := scanTime(remindAt)
	if err != nil {
		return Reminder{}, fmt.Errorf("parse reminder remind_at: %w", err)
	}
	r.RemindAt = rt
	ct, err := scanTime(createdAt)
	if err != nil {
		return Reminder{}, fmt.Errorf("parse reminder created_at: %w", err)
	}
	r.CreatedAt = ct
	ft, err := scanNullableTime(firedAt)
	if err != nil {
		return Reminder{}, fmt.Errorf("parse reminder fired_at: %w", err)
	}
	r.FiredAt = ft
	return r, nil
}
