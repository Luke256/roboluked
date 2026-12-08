package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// StoreMetadata holds optional human-readable metadata for a named SQLite store.
type StoreMetadata struct {
	Name        string
	Description string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// UpsertStoreMetadata creates or updates a store_metadata record.
// When description is empty on an existing record, the existing description is preserved
// unless forceOverwrite is true.
func (d *DB) UpsertStoreMetadata(ctx context.Context, name, description string, forceOverwrite bool, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ts := formatTime(now)
	if forceOverwrite {
		_, err := d.sqlDB.ExecContext(ctx, `
INSERT INTO store_metadata (name, description, created_at, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
    description = excluded.description,
    updated_at = excluded.updated_at
`, name, description, ts, ts)
		if err != nil {
			return fmt.Errorf("upsert store metadata %q: %w", name, err)
		}
		return nil
	}
	_, err := d.sqlDB.ExecContext(ctx, `
INSERT INTO store_metadata (name, description, created_at, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
    description = CASE WHEN excluded.description <> '' THEN excluded.description ELSE store_metadata.description END,
    updated_at = excluded.updated_at
`, name, description, ts, ts)
	if err != nil {
		return fmt.Errorf("upsert store metadata %q: %w", name, err)
	}
	return nil
}

// GetStoreMetadata loads metadata for one store, returning ErrNotFound when absent.
func (d *DB) GetStoreMetadata(ctx context.Context, name string) (StoreMetadata, error) {
	var (
		m          StoreMetadata
		createdRaw any
		updatedRaw any
	)
	err := d.sqlDB.QueryRowContext(ctx, `
SELECT name, description, created_at, updated_at
FROM store_metadata
WHERE name = ?
`, name).Scan(&m.Name, &m.Description, &createdRaw, &updatedRaw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StoreMetadata{}, ErrNotFound
		}
		return StoreMetadata{}, fmt.Errorf("get store metadata %q: %w", name, err)
	}
	if m.CreatedAt, err = scanTime(createdRaw); err != nil {
		return StoreMetadata{}, err
	}
	if m.UpdatedAt, err = scanTime(updatedRaw); err != nil {
		return StoreMetadata{}, err
	}
	return m, nil
}

// ListStoreMetadata returns all store_metadata rows keyed by store name.
func (d *DB) ListStoreMetadata(ctx context.Context) (map[string]StoreMetadata, error) {
	rows, err := d.sqlDB.QueryContext(ctx, `
SELECT name, description, created_at, updated_at
FROM store_metadata
ORDER BY name ASC
`)
	if err != nil {
		return nil, fmt.Errorf("list store metadata: %w", err)
	}
	defer rows.Close()

	out := make(map[string]StoreMetadata)
	for rows.Next() {
		var (
			m          StoreMetadata
			createdRaw any
			updatedRaw any
		)
		if err := rows.Scan(&m.Name, &m.Description, &createdRaw, &updatedRaw); err != nil {
			return nil, fmt.Errorf("scan store metadata: %w", err)
		}
		if m.CreatedAt, err = scanTime(createdRaw); err != nil {
			return nil, err
		}
		if m.UpdatedAt, err = scanTime(updatedRaw); err != nil {
			return nil, err
		}
		out[m.Name] = m
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate store metadata: %w", err)
	}
	return out, nil
}

// DeleteStoreMetadata removes metadata for a deleted store. Missing rows are ignored.
func (d *DB) DeleteStoreMetadata(ctx context.Context, name string) error {
	if _, err := d.sqlDB.ExecContext(ctx, `DELETE FROM store_metadata WHERE name = ?`, name); err != nil {
		return fmt.Errorf("delete store metadata %q: %w", name, err)
	}
	return nil
}
