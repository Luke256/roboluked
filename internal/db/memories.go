package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// Memory represents a row in the memories table (long-term memory and TTL job notes).
type Memory struct {
	ID          int64
	Category    string // "preference", "fact", "job_note"
	Content     string
	SourceJobID *string
	ExpiresAt   *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// InsertMemory stores a new memory entry.
func (d *DB) InsertMemory(ctx context.Context, mem Memory) (int64, error) {
	now := time.Now().UTC()
	if mem.CreatedAt.IsZero() {
		mem.CreatedAt = now
	}
	if mem.UpdatedAt.IsZero() {
		mem.UpdatedAt = mem.CreatedAt
	}

	res, err := d.sqlDB.ExecContext(ctx,
		`INSERT INTO memories (category, content, source_job_id, expires_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		mem.Category,
		mem.Content,
		mem.SourceJobID,
		formatTimePtr(mem.ExpiresAt),
		formatTime(mem.CreatedAt),
		formatTime(mem.UpdatedAt),
	)
	if err != nil {
		return 0, fmt.Errorf("insert memory: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("memory last insert id: %w", err)
	}
	return id, nil
}

// ListActiveMemories returns all memories that have no expiration or expire after now.
func (d *DB) ListActiveMemories(ctx context.Context, now time.Time) ([]Memory, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}

	rows, err := d.sqlDB.QueryContext(ctx,
		`SELECT id, category, content, source_job_id, expires_at, created_at, updated_at
		 FROM memories
		 WHERE expires_at IS NULL OR expires_at > ?
		 ORDER BY id ASC`,
		formatTime(now),
	)
	if err != nil {
		return nil, fmt.Errorf("list active memories: %w", err)
	}
	defer rows.Close()

	var result []Memory
	for rows.Next() {
		var (
			m           Memory
			sourceJobID sql.NullString
			expiresAt   any
			createdAt   any
			updatedAt   any
		)
		if err := rows.Scan(&m.ID, &m.Category, &m.Content, &sourceJobID, &expiresAt, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		if sourceJobID.Valid {
			v := sourceJobID.String
			m.SourceJobID = &v
		}
		exp, err := scanNullableTime(expiresAt)
		if err != nil {
			return nil, fmt.Errorf("parse memory expires_at: %w", err)
		}
		m.ExpiresAt = exp
		ct, err := scanTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse memory created_at: %w", err)
		}
		m.CreatedAt = ct
		ut, err := scanTime(updatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse memory updated_at: %w", err)
		}
		m.UpdatedAt = ut
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memories: %w", err)
	}
	return result, nil
}

// UpdateMemory updates content and expires_at for an existing memory.
func (d *DB) UpdateMemory(ctx context.Context, id int64, content string, expiresAt *time.Time) error {
	res, err := d.sqlDB.ExecContext(ctx,
		`UPDATE memories SET content = ?, expires_at = ?, updated_at = ? WHERE id = ?`,
		content,
		formatTimePtr(expiresAt),
		formatTime(time.Now().UTC()),
		id,
	)
	if err != nil {
		return fmt.Errorf("update memory %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update memory %d rows affected: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteMemory deletes a memory by ID.
func (d *DB) DeleteMemory(ctx context.Context, id int64) error {
	res, err := d.sqlDB.ExecContext(ctx, `DELETE FROM memories WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete memory %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete memory %d rows affected: %w", id, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// PurgeExpiredMemories removes all memories with expires_at <= now.
func (d *DB) PurgeExpiredMemories(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res, err := d.sqlDB.ExecContext(ctx,
		`DELETE FROM memories WHERE expires_at IS NOT NULL AND expires_at <= ?`,
		formatTime(now),
	)
	if err != nil {
		return 0, fmt.Errorf("purge expired memories: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("purge expired memories rows affected: %w", err)
	}
	return n, nil
}

// GetMemory fetches a single memory entry by ID.
func (d *DB) GetMemory(ctx context.Context, id int64) (Memory, error) {
	var (
		m           Memory
		sourceJobID sql.NullString
		expiresAt   any
		createdAt   any
		updatedAt   any
	)
	err := d.sqlDB.QueryRowContext(ctx,
		`SELECT id, category, content, source_job_id, expires_at, created_at, updated_at
		 FROM memories
		 WHERE id = ?`,
		id,
	).Scan(&m.ID, &m.Category, &m.Content, &sourceJobID, &expiresAt, &createdAt, &updatedAt)
	if err != nil {
		if err == sql.ErrNoRows {
			return Memory{}, ErrNotFound
		}
		return Memory{}, fmt.Errorf("get memory %d: %w", id, err)
	}
	if sourceJobID.Valid {
		v := sourceJobID.String
		m.SourceJobID = &v
	}
	exp, err := scanNullableTime(expiresAt)
	if err != nil {
		return Memory{}, fmt.Errorf("parse memory expires_at: %w", err)
	}
	m.ExpiresAt = exp
	ct, err := scanTime(createdAt)
	if err != nil {
		return Memory{}, fmt.Errorf("parse memory created_at: %w", err)
	}
	m.CreatedAt = ct
	ut, err := scanTime(updatedAt)
	if err != nil {
		return Memory{}, fmt.Errorf("parse memory updated_at: %w", err)
	}
	m.UpdatedAt = ut
	return m, nil
}

// ListMemories returns memories ordered newest first, optionally including expired entries.
func (d *DB) ListMemories(ctx context.Context, includeExpired bool, now time.Time) ([]Memory, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var (
		rows *sql.Rows
		err  error
	)
	if includeExpired {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT id, category, content, source_job_id, expires_at, created_at, updated_at
			 FROM memories
			 ORDER BY updated_at DESC, id DESC`,
		)
	} else {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT id, category, content, source_job_id, expires_at, created_at, updated_at
			 FROM memories
			 WHERE expires_at IS NULL OR expires_at > ?
			 ORDER BY updated_at DESC, id DESC`,
			formatTime(now),
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list memories: %w", err)
	}
	defer rows.Close()

	var result []Memory
	for rows.Next() {
		var (
			m           Memory
			sourceJobID sql.NullString
			expiresAt   any
			createdAt   any
			updatedAt   any
		)
		if err := rows.Scan(&m.ID, &m.Category, &m.Content, &sourceJobID, &expiresAt, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan memory: %w", err)
		}
		if sourceJobID.Valid {
			v := sourceJobID.String
			m.SourceJobID = &v
		}
		exp, err := scanNullableTime(expiresAt)
		if err != nil {
			return nil, fmt.Errorf("parse memory expires_at: %w", err)
		}
		m.ExpiresAt = exp
		ct, err := scanTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse memory created_at: %w", err)
		}
		m.CreatedAt = ct
		ut, err := scanTime(updatedAt)
		if err != nil {
			return nil, fmt.Errorf("parse memory updated_at: %w", err)
		}
		m.UpdatedAt = ut
		result = append(result, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memories: %w", err)
	}
	return result, nil
}
