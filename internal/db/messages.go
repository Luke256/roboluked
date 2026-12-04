package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const DefaultSessionID = "global"

// Message represents a row in the messages table (unified conversation & job notification timeline).
type Message struct {
	ID        int64
	SessionID string
	Role      string // "user", "assistant", "job_notification"
	Source    string // "discord", "web", "job"
	JobID     *string
	Content   string
	CreatedAt time.Time
}

// InsertMessage appends a message to the timeline.
func (d *DB) InsertMessage(ctx context.Context, msg Message) (int64, error) {
	if msg.SessionID == "" {
		msg.SessionID = DefaultSessionID
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = time.Now().UTC()
	}

	res, err := d.sqlDB.ExecContext(ctx,
		`INSERT INTO messages (session_id, role, source, job_id, content, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		msg.SessionID,
		msg.Role,
		msg.Source,
		msg.JobID,
		msg.Content,
		formatTime(msg.CreatedAt),
	)
	if err != nil {
		return 0, fmt.Errorf("insert message: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("message last insert id: %w", err)
	}
	return id, nil
}

// ListRecentMessages returns up to limit recent messages for sessionID (default "global"),
// optionally filtered to messages at or after since. Results are returned in chronological order
// (oldest first) so they can be fed directly into prompt history.
func (d *DB) ListRecentMessages(ctx context.Context, sessionID string, limit int, since *time.Time) ([]Message, error) {
	if sessionID == "" {
		sessionID = DefaultSessionID
	}
	if limit <= 0 {
		limit = 30
	}

	var (
		rows *sql.Rows
		err  error
	)
	if since != nil {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT id, session_id, role, source, job_id, content, created_at
			 FROM messages
			 WHERE session_id = ? AND created_at >= ?
			 ORDER BY created_at DESC, id DESC
			 LIMIT ?`,
			sessionID,
			formatTime(*since),
			limit,
		)
	} else {
		rows, err = d.sqlDB.QueryContext(ctx,
			`SELECT id, session_id, role, source, job_id, content, created_at
			 FROM messages
			 WHERE session_id = ?
			 ORDER BY created_at DESC, id DESC
			 LIMIT ?`,
			sessionID,
			limit,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("list recent messages: %w", err)
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		var (
			m         Message
			jobID     sql.NullString
			createdAt any
		)
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Source, &jobID, &m.Content, &createdAt); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if jobID.Valid {
			v := jobID.String
			m.JobID = &v
		}
		ts, err := scanTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("parse message created_at: %w", err)
		}
		m.CreatedAt = ts
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}

	// Reverse to chronological order (oldest first).
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}
