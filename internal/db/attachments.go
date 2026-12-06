package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Attachment represents a cached uploaded file stored in the attachments table.
type Attachment struct {
	ID          string
	Source      string
	Filename    string
	ContentType string
	SizeBytes   int64
	SHA256      string
	LocalPath   string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// InsertAttachment stores a new cached attachment record.
func (d *DB) InsertAttachment(ctx context.Context, att Attachment) error {
	now := time.Now().UTC()
	if att.CreatedAt.IsZero() {
		att.CreatedAt = now
	}
	if att.ExpiresAt.IsZero() {
		att.ExpiresAt = att.CreatedAt.Add(24 * time.Hour)
	}
	_, err := d.sqlDB.ExecContext(ctx,
		`INSERT INTO attachments (id, source, filename, content_type, size_bytes, sha256, local_path, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		att.ID,
		att.Source,
		att.Filename,
		att.ContentType,
		att.SizeBytes,
		att.SHA256,
		att.LocalPath,
		formatTime(att.CreatedAt),
		formatTime(att.ExpiresAt),
	)
	if err != nil {
		return fmt.Errorf("insert attachment %q: %w", att.ID, err)
	}
	return nil
}

// GetAttachment fetches a single attachment record by ID.
func (d *DB) GetAttachment(ctx context.Context, id string) (Attachment, error) {
	var (
		att       Attachment
		createdAt any
		expiresAt any
	)
	err := d.sqlDB.QueryRowContext(ctx,
		`SELECT id, source, filename, content_type, size_bytes, sha256, local_path, created_at, expires_at
		 FROM attachments
		 WHERE id = ?`,
		id,
	).Scan(&att.ID, &att.Source, &att.Filename, &att.ContentType, &att.SizeBytes, &att.SHA256, &att.LocalPath, &createdAt, &expiresAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Attachment{}, ErrNotFound
		}
		return Attachment{}, fmt.Errorf("get attachment %q: %w", id, err)
	}
	ct, err := scanTime(createdAt)
	if err != nil {
		return Attachment{}, fmt.Errorf("parse attachment created_at: %w", err)
	}
	et, err := scanTime(expiresAt)
	if err != nil {
		return Attachment{}, fmt.Errorf("parse attachment expires_at: %w", err)
	}
	att.CreatedAt = ct
	att.ExpiresAt = et
	return att, nil
}

// ListActiveAttachments returns all attachments with expires_at > now, ordered newest first.
func (d *DB) ListActiveAttachments(ctx context.Context, now time.Time) ([]Attachment, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, source, filename, content_type, size_bytes, sha256, local_path, created_at, expires_at
		 FROM attachments
		 WHERE expires_at > ?
		 ORDER BY created_at DESC, id DESC`,
		formatTime(now),
	)
	if err != nil {
		return nil, fmt.Errorf("list active attachments: %w", err)
	}
	defer rows.Close()
	return scanAttachments(rows)
}

// ListAttachments returns cached attachments ordered newest first (including expired rows until cleaned up).
func (d *DB) ListAttachments(ctx context.Context, limit int) ([]Attachment, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, source, filename, content_type, size_bytes, sha256, local_path, created_at, expires_at
		 FROM attachments
		 ORDER BY created_at DESC, id DESC
		 LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list attachments: %w", err)
	}
	defer rows.Close()
	return scanAttachments(rows)
}

// ListExpiredAttachments returns all attachments with expires_at <= now.
func (d *DB) ListExpiredAttachments(ctx context.Context, now time.Time) ([]Attachment, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, source, filename, content_type, size_bytes, sha256, local_path, created_at, expires_at
		 FROM attachments
		 WHERE expires_at <= ?
		 ORDER BY created_at ASC, id ASC`,
		formatTime(now),
	)
	if err != nil {
		return nil, fmt.Errorf("list expired attachments: %w", err)
	}
	defer rows.Close()
	return scanAttachments(rows)
}

// ListExcessAttachments returns attachments beyond the newest keepCount rows, ordered oldest first.
func (d *DB) ListExcessAttachments(ctx context.Context, keepCount int) ([]Attachment, error) {
	if keepCount < 0 {
		keepCount = 0
	}
	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, source, filename, content_type, size_bytes, sha256, local_path, created_at, expires_at
		 FROM attachments
		 ORDER BY created_at DESC, id DESC
		 LIMIT -1 OFFSET ?`,
		keepCount,
	)
	if err != nil {
		return nil, fmt.Errorf("list excess attachments: %w", err)
	}
	defer rows.Close()
	items, err := scanAttachments(rows)
	if err != nil {
		return nil, err
	}
	// Reverse to oldest-first.
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	return items, nil
}

// DeleteAttachment removes an attachment record by ID.
func (d *DB) DeleteAttachment(ctx context.Context, id string) error {
	res, err := d.sqlDB.ExecContext(ctx, `DELETE FROM attachments WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete attachment %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete attachment %q rows affected: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanAttachments(rows *sql.Rows) ([]Attachment, error) {
	var out []Attachment
	for rows.Next() {
		var (
			att       Attachment
			createdAt any
			expiresAt any
		)
		if err := rows.Scan(&att.ID, &att.Source, &att.Filename, &att.ContentType, &att.SizeBytes, &att.SHA256, &att.LocalPath, &createdAt, &expiresAt); err != nil {
			return nil, fmt.Errorf("scan attachment: %w", err)
		}
		ct, err := scanTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse attachment created_at: %w", err)
		}
		et, err := scanTime(expiresAt)
		if err != nil {
			return nil, fmt.Errorf("parse attachment expires_at: %w", err)
		}
		att.CreatedAt = ct
		att.ExpiresAt = et
		out = append(out, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate attachments: %w", err)
	}
	return out, nil
}
