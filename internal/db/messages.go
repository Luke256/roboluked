package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const DefaultSessionID = "global"

// Message represents a row in the messages table (unified conversation & job notification timeline).
type Message struct {
	ID        int64
	SessionID string
	Role      string // "user", "assistant", "job_notification"
	Source    string // "discord", "traq", "web", "job", "reminder"
	Channel   string // logical channel name (optional, e.g. "discord_main", "traq_times")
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
		`INSERT INTO messages (session_id, role, source, channel, job_id, content, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		msg.SessionID,
		msg.Role,
		msg.Source,
		strings.TrimSpace(msg.Channel),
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
	return d.listRecentMessagesWithSources(ctx, sessionID, nil, false, limit, since)
}

// ListRecentMessagesForSources returns up to limit recent messages whose source is in sources.
func (d *DB) ListRecentMessagesForSources(ctx context.Context, sessionID string, sources []string, limit int, since *time.Time) ([]Message, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	return d.listRecentMessagesWithSources(ctx, sessionID, sources, false, limit, since)
}

// ListRecentMessagesExcludingSources returns up to limit recent messages whose source is NOT in excludeSources.
func (d *DB) ListRecentMessagesExcludingSources(ctx context.Context, sessionID string, excludeSources []string, limit int, since *time.Time) ([]Message, error) {
	return d.listRecentMessagesWithSources(ctx, sessionID, excludeSources, true, limit, since)
}

func (d *DB) listRecentMessagesWithSources(ctx context.Context, sessionID string, sources []string, exclude bool, limit int, since *time.Time) ([]Message, error) {
	if sessionID == "" {
		sessionID = DefaultSessionID
	}
	if limit <= 0 {
		limit = 30
	}

	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT id, session_id, role, source, channel, job_id, content, created_at FROM messages WHERE session_id = ?`)
	args = append(args, sessionID)

	if len(sources) > 0 {
		placeholders := make([]string, len(sources))
		for i, s := range sources {
			placeholders[i] = "?"
			args = append(args, s)
		}
		if exclude {
			sb.WriteString(" AND source NOT IN (" + strings.Join(placeholders, ",") + ")")
		} else {
			sb.WriteString(" AND source IN (" + strings.Join(placeholders, ",") + ")")
		}
	}
	if since != nil {
		sb.WriteString(" AND created_at >= ?")
		args = append(args, formatTime(*since))
	}
	sb.WriteString(" ORDER BY created_at DESC, id DESC LIMIT ?")
	args = append(args, limit)

	rows, err := d.sqlDB.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list recent messages: %w", err)
	}
	defer rows.Close()

	msgs, err := scanMessages(rows)
	if err != nil {
		return nil, err
	}

	// Reverse to chronological order (oldest first).
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// MessageSearchFilter defines criteria for searching or browsing historical messages.
type MessageSearchFilter struct {
	SessionID string
	Query     string     // Space-separated AND substring terms (case-insensitive for ASCII)
	Source    string     // Optional source filter ("discord", "traq", "job", "reminder")
	Channel   string     // Optional logical channel filter
	Role      string     // Optional role filter ("user", "assistant", "job_notification")
	Since     *time.Time // Optional lower bound (inclusive)
	Until     *time.Time // Optional upper bound (inclusive)
	BeforeID  int64      // Optional cursor: return messages with id < BeforeID
	AfterID   int64      // Optional cursor: return messages with id > AfterID
	Limit     int        // Max messages to return (default 30, capped at 100)
}

// MessageSearchResult holds chronological search results and pagination metadata.
type MessageSearchResult struct {
	Messages []Message
	HasMore  bool
}

const (
	defaultSearchMessagesLimit = 30
	maxSearchMessagesLimit     = 100
)

// SearchMessages searches or browses persisted messages according to filter.
// Results are always returned in chronological order (oldest first).
func (d *DB) SearchMessages(ctx context.Context, filter MessageSearchFilter) (MessageSearchResult, error) {
	sessionID := filter.SessionID
	if sessionID == "" {
		sessionID = DefaultSessionID
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultSearchMessagesLimit
	}
	if limit > maxSearchMessagesLimit {
		limit = maxSearchMessagesLimit
	}

	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT id, session_id, role, source, channel, job_id, content, created_at FROM messages WHERE session_id = ?`)
	args = append(args, sessionID)

	if src := strings.TrimSpace(filter.Source); src != "" {
		sb.WriteString(" AND source = ?")
		args = append(args, src)
	}
	if ch := strings.TrimSpace(filter.Channel); ch != "" {
		sb.WriteString(" AND channel = ?")
		args = append(args, ch)
	}
	if role := strings.TrimSpace(filter.Role); role != "" {
		sb.WriteString(" AND role = ?")
		args = append(args, role)
	}
	if filter.Since != nil {
		sb.WriteString(" AND created_at >= ?")
		args = append(args, formatTime(*filter.Since))
	}
	if filter.Until != nil {
		sb.WriteString(" AND created_at <= ?")
		args = append(args, formatTime(*filter.Until))
	}
	if filter.BeforeID > 0 {
		sb.WriteString(" AND id < ?")
		args = append(args, filter.BeforeID)
	}
	if filter.AfterID > 0 {
		sb.WriteString(" AND id > ?")
		args = append(args, filter.AfterID)
	}
	for _, term := range strings.Fields(filter.Query) {
		sb.WriteString(` AND LOWER(content) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLikePattern(strings.ToLower(term))+"%")
	}

	forwardScan := filter.AfterID > 0 && filter.BeforeID == 0
	if forwardScan {
		sb.WriteString(" ORDER BY created_at ASC, id ASC LIMIT ?")
	} else {
		sb.WriteString(" ORDER BY created_at DESC, id DESC LIMIT ?")
	}
	args = append(args, limit+1)

	rows, err := d.sqlDB.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return MessageSearchResult{}, fmt.Errorf("search messages: %w", err)
	}
	defer rows.Close()

	msgs, err := scanMessages(rows)
	if err != nil {
		return MessageSearchResult{}, err
	}

	hasMore := false
	if len(msgs) > limit {
		hasMore = true
		msgs = msgs[:limit]
	}
	if !forwardScan {
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}
	return MessageSearchResult{
		Messages: msgs,
		HasMore:  hasMore,
	}, nil
}

// ListMessagesAround returns the anchor message identified by aroundID along with
// surrounding messages before and after it in chronological order.
func (d *DB) ListMessagesAround(ctx context.Context, sessionID string, aroundID int64, source, channel string, limit int) (MessageSearchResult, error) {
	if aroundID <= 0 {
		return MessageSearchResult{}, fmt.Errorf("around_id must be positive")
	}
	if sessionID == "" {
		sessionID = DefaultSessionID
	}
	if limit <= 0 {
		limit = 11
	}
	if limit > maxSearchMessagesLimit {
		limit = maxSearchMessagesLimit
	}

	row := d.sqlDB.QueryRowContext(ctx,
		`SELECT id, session_id, role, source, channel, job_id, content, created_at
		 FROM messages WHERE session_id = ? AND id = ?`,
		sessionID, aroundID,
	)
	anchor, err := scanMessageRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return MessageSearchResult{}, fmt.Errorf("%w: message %d", ErrNotFound, aroundID)
		}
		return MessageSearchResult{}, fmt.Errorf("load anchor message %d: %w", aroundID, err)
	}

	beforeLimit := (limit - 1) / 2
	afterLimit := limit - 1 - beforeLimit

	querySide := func(older bool, sideLimit int) ([]Message, bool, error) {
		if sideLimit <= 0 {
			return nil, false, nil
		}
		var (
			sb   strings.Builder
			args []any
		)
		sb.WriteString(`SELECT id, session_id, role, source, channel, job_id, content, created_at FROM messages WHERE session_id = ?`)
		args = append(args, sessionID)
		if older {
			sb.WriteString(" AND id < ?")
		} else {
			sb.WriteString(" AND id > ?")
		}
		args = append(args, aroundID)
		if src := strings.TrimSpace(source); src != "" {
			sb.WriteString(" AND source = ?")
			args = append(args, src)
		}
		if ch := strings.TrimSpace(channel); ch != "" {
			sb.WriteString(" AND channel = ?")
			args = append(args, ch)
		}
		if older {
			sb.WriteString(" ORDER BY id DESC LIMIT ?")
		} else {
			sb.WriteString(" ORDER BY id ASC LIMIT ?")
		}
		args = append(args, sideLimit+1)

		rows, err := d.sqlDB.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return nil, false, fmt.Errorf("list surrounding messages: %w", err)
		}
		defer rows.Close()

		items, err := scanMessages(rows)
		if err != nil {
			return nil, false, err
		}
		more := false
		if len(items) > sideLimit {
			more = true
			items = items[:sideLimit]
		}
		if older {
			for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
				items[i], items[j] = items[j], items[i]
			}
		}
		return items, more, nil
	}

	beforeMsgs, hasOlder, err := querySide(true, beforeLimit)
	if err != nil {
		return MessageSearchResult{}, err
	}
	afterMsgs, hasNewer, err := querySide(false, afterLimit)
	if err != nil {
		return MessageSearchResult{}, err
	}

	combined := make([]Message, 0, len(beforeMsgs)+1+len(afterMsgs))
	combined = append(combined, beforeMsgs...)
	combined = append(combined, anchor)
	combined = append(combined, afterMsgs...)

	return MessageSearchResult{
		Messages: combined,
		HasMore:  hasOlder || hasNewer,
	}, nil
}

// GetMessage fetches a single message by ID.
func (d *DB) GetMessage(ctx context.Context, id int64) (Message, error) {
	row := d.sqlDB.QueryRowContext(ctx,
		`SELECT id, session_id, role, source, channel, job_id, content, created_at
		 FROM messages
		 WHERE id = ?`,
		id,
	)
	m, err := scanMessageRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, fmt.Errorf("get message %d: %w", id, err)
	}
	return m, nil
}

// ListMessageFacets returns distinct non-empty sources and channels stored in messages.
func (d *DB) ListMessageFacets(ctx context.Context, sessionID string) (sources []string, channels []string, err error) {
	if sessionID == "" {
		sessionID = DefaultSessionID
	}
	srcRows, err := d.sqlDB.QueryContext(ctx,
		`SELECT DISTINCT source FROM messages WHERE session_id = ? AND source != '' ORDER BY source ASC`,
		sessionID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("list message sources: %w", err)
	}
	defer srcRows.Close()
	for srcRows.Next() {
		var s string
		if err := srcRows.Scan(&s); err != nil {
			return nil, nil, err
		}
		sources = append(sources, s)
	}
	if err := srcRows.Err(); err != nil {
		return nil, nil, err
	}

	chRows, err := d.sqlDB.QueryContext(ctx,
		`SELECT DISTINCT channel FROM messages WHERE session_id = ? AND channel != '' ORDER BY channel ASC`,
		sessionID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("list message channels: %w", err)
	}
	defer chRows.Close()
	for chRows.Next() {
		var c string
		if err := chRows.Scan(&c); err != nil {
			return nil, nil, err
		}
		channels = append(channels, c)
	}
	if err := chRows.Err(); err != nil {
		return nil, nil, err
	}
	return sources, channels, nil
}

func escapeLikePattern(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	var msgs []Message
	for rows.Next() {
		var (
			m         Message
			jobID     sql.NullString
			createdAt any
		)
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Role, &m.Source, &m.Channel, &jobID, &m.Content, &createdAt); err != nil {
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
	return msgs, nil
}

func scanMessageRow(row *sql.Row) (Message, error) {
	var (
		m         Message
		jobID     sql.NullString
		createdAt any
	)
	if err := row.Scan(&m.ID, &m.SessionID, &m.Role, &m.Source, &m.Channel, &jobID, &m.Content, &createdAt); err != nil {
		return Message{}, err
	}
	if jobID.Valid {
		v := jobID.String
		m.JobID = &v
	}
	ts, err := scanTime(createdAt)
	if err != nil {
		return Message{}, fmt.Errorf("parse message created_at: %w", err)
	}
	m.CreatedAt = ts
	return m, nil
}
