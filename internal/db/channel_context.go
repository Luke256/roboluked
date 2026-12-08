package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ChannelContextRecord represents a bounded, TTL-expiring observed channel message
// cached in channel_context_messages (including third-party users and external/other bots).
type ChannelContextRecord struct {
	ID           int64
	Source       string
	ChannelID    string
	ChannelName  string
	MessageID    string
	AuthorID     string
	AuthorName   string
	IsThirdParty bool
	IsBot        bool
	Content      string
	CreatedAt    time.Time
	ExpiresAt    time.Time
}

// RecordChannelContextMessage purges expired cache rows, inserts rec (ignoring duplicate
// non-empty message_id within the same source/channel), and trims the channel to maxPerChannel.
func (d *DB) RecordChannelContextMessage(ctx context.Context, rec ChannelContextRecord, now time.Time, maxPerChannel int) error {
	rec.Source = strings.TrimSpace(rec.Source)
	rec.ChannelID = strings.TrimSpace(rec.ChannelID)
	rec.ChannelName = strings.TrimSpace(rec.ChannelName)
	rec.MessageID = strings.TrimSpace(rec.MessageID)
	rec.AuthorID = strings.TrimSpace(rec.AuthorID)
	rec.AuthorName = strings.TrimSpace(rec.AuthorName)
	rec.Content = strings.TrimSpace(rec.Content)
	if rec.Source == "" || rec.ChannelID == "" || rec.Content == "" {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	} else {
		rec.CreatedAt = rec.CreatedAt.UTC()
	}
	if rec.ExpiresAt.IsZero() {
		rec.ExpiresAt = rec.CreatedAt.Add(24 * time.Hour)
	} else {
		rec.ExpiresAt = rec.ExpiresAt.UTC()
	}

	tx, err := d.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin record channel context: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM channel_context_messages WHERE expires_at <= ?`, formatTime(now)); err != nil {
		return fmt.Errorf("purge expired channel context: %w", err)
	}

	// Only insert if the entry itself is not already expired relative to now.
	if rec.ExpiresAt.After(now) {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO channel_context_messages
			 (source, channel_id, channel_name, message_id, author_id, author_name, is_third_party, is_bot, content, created_at, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.Source,
			rec.ChannelID,
			rec.ChannelName,
			rec.MessageID,
			rec.AuthorID,
			rec.AuthorName,
			rec.IsThirdParty,
			rec.IsBot,
			rec.Content,
			formatTime(rec.CreatedAt),
			formatTime(rec.ExpiresAt),
		); err != nil {
			return fmt.Errorf("insert channel context message: %w", err)
		}
	}

	if maxPerChannel > 0 {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM channel_context_messages
			 WHERE id IN (
				SELECT id FROM channel_context_messages
				WHERE source = ? AND channel_id = ?
				ORDER BY created_at DESC, id DESC
				LIMIT -1 OFFSET ?
			 )`,
			rec.Source,
			rec.ChannelID,
			maxPerChannel,
		); err != nil {
			return fmt.Errorf("trim channel context messages: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit record channel context: %w", err)
	}
	return nil
}

// PurgeExpiredChannelContextMessages deletes all channel context cache rows with expires_at <= now.
func (d *DB) PurgeExpiredChannelContextMessages(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	res, err := d.sqlDB.ExecContext(ctx, `DELETE FROM channel_context_messages WHERE expires_at <= ?`, formatTime(now))
	if err != nil {
		return 0, fmt.Errorf("purge expired channel context messages: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ListChannelContextMessages returns up to limit active cached messages for (source, channelID)
// with expires_at > now and created_at >= since, ordered chronologically (oldest first).
func (d *DB) ListChannelContextMessages(ctx context.Context, source, channelID string, since, now time.Time, limit int) ([]ChannelContextRecord, error) {
	source = strings.TrimSpace(source)
	channelID = strings.TrimSpace(channelID)
	if source == "" || channelID == "" {
		return nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = 20
	}

	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT id, source, channel_id, channel_name, message_id, author_id, author_name, is_third_party, is_bot, content, created_at, expires_at
		FROM channel_context_messages
		WHERE source = ? AND channel_id = ? AND expires_at > ?`)
	args = append(args, source, channelID, formatTime(now))
	if !since.IsZero() {
		sb.WriteString(" AND created_at >= ?")
		args = append(args, formatTime(since))
	}
	sb.WriteString(" ORDER BY created_at DESC, id DESC LIMIT ?")
	args = append(args, limit)

	rows, err := d.sqlDB.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list channel context messages: %w", err)
	}
	defer rows.Close()

	recs, err := scanChannelContextRecords(rows)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(recs)-1; i < j; i, j = i+1, j-1 {
		recs[i], recs[j] = recs[j], recs[i]
	}
	return recs, nil
}

// ListActiveChannelContextMessages returns all active cached channel context messages across all
// channels with expires_at > now and created_at >= since, ordered by (source, channel_id, created_at, id).
func (d *DB) ListActiveChannelContextMessages(ctx context.Context, since, now time.Time) ([]ChannelContextRecord, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT id, source, channel_id, channel_name, message_id, author_id, author_name, is_third_party, is_bot, content, created_at, expires_at
		FROM channel_context_messages
		WHERE expires_at > ?`)
	args = append(args, formatTime(now))
	if !since.IsZero() {
		sb.WriteString(" AND created_at >= ?")
		args = append(args, formatTime(since))
	}
	sb.WriteString(" ORDER BY source ASC, channel_id ASC, created_at ASC, id ASC")

	rows, err := d.sqlDB.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list active channel context messages: %w", err)
	}
	defer rows.Close()
	return scanChannelContextRecords(rows)
}

// LookupChannelContextAuthor returns the cached AuthorID for (source, channelID, messageID)
// if an active record exists, or "" if not found.
func (d *DB) LookupChannelContextAuthor(ctx context.Context, source, channelID, messageID string, now time.Time) (string, error) {
	source = strings.TrimSpace(source)
	channelID = strings.TrimSpace(channelID)
	messageID = strings.TrimSpace(messageID)
	if source == "" || channelID == "" || messageID == "" {
		return "", nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var authorID string
	err := d.sqlDB.QueryRowContext(ctx,
		`SELECT author_id FROM channel_context_messages
		 WHERE source = ? AND channel_id = ? AND message_id = ? AND expires_at > ?
		 ORDER BY id DESC
		 LIMIT 1`,
		source, channelID, messageID, formatTime(now),
	).Scan(&authorID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("lookup channel context author: %w", err)
	}
	return authorID, nil
}

func scanChannelContextRecords(rows *sql.Rows) ([]ChannelContextRecord, error) {
	var out []ChannelContextRecord
	for rows.Next() {
		var (
			r         ChannelContextRecord
			createdAt any
			expiresAt any
		)
		if err := rows.Scan(
			&r.ID,
			&r.Source,
			&r.ChannelID,
			&r.ChannelName,
			&r.MessageID,
			&r.AuthorID,
			&r.AuthorName,
			&r.IsThirdParty,
			&r.IsBot,
			&r.Content,
			&createdAt,
			&expiresAt,
		); err != nil {
			return nil, fmt.Errorf("scan channel context record: %w", err)
		}
		ct, err := scanTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse channel context created_at: %w", err)
		}
		et, err := scanTime(expiresAt)
		if err != nil {
			return nil, fmt.Errorf("parse channel context expires_at: %w", err)
		}
		r.CreatedAt = ct
		r.ExpiresAt = et
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate channel context records: %w", err)
	}
	return out, nil
}
