package markov

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// StoredMessage represents a row in traQRoboLuke's message_records table.
type StoredMessage struct {
	ID      string
	Content string
}

// SQLiteStore accesses traQRoboLuke's messages.db directly using database/sql + modernc.org/sqlite
// with full schema compatibility (message_records and message_time_samples tables).
type SQLiteStore struct {
	sqlDB *sql.DB
}

// OpenSQLiteStore opens (or creates) the separate traQ messages.db file and ensures schema exists.
func OpenSQLiteStore(dbPath string) (*SQLiteStore, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return nil, errors.New("markov messages db path must not be empty")
	}

	isMemory := dbPath == ":memory:" || strings.HasPrefix(dbPath, "file::memory:")
	if !isMemory {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create markov db dir %q: %w", dir, err)
			}
		}
	}

	dsn := buildSQLiteDSN(dbPath, isMemory)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open markov sqlite %q: %w", dbPath, err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping markov sqlite %q: %w", dbPath, err)
	}

	s := &SQLiteStore{sqlDB: sqlDB}
	if err := s.ensureSchema(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return s, nil
}

func buildSQLiteDSN(dbPath string, isMemory bool) string {
	pragmas := "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	if isMemory {
		if strings.Contains(dbPath, "?") {
			return dbPath + "&" + pragmas
		}
		if strings.HasPrefix(dbPath, "file:") {
			return dbPath + "?" + pragmas
		}
		return "file::memory:?" + pragmas
	}
	u := &url.URL{
		Scheme:   "file",
		Opaque:   filepath.ToSlash(dbPath),
		RawQuery: pragmas,
	}
	return u.String()
}

func (s *SQLiteStore) ensureSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS message_records (
			id TEXT PRIMARY KEY,
			message TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS message_time_samples (
			message_id TEXT PRIMARY KEY,
			channel_id TEXT NOT NULL,
			sent_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_message_time_channel_sent
			ON message_time_samples(channel_id, sent_at DESC)`,
	}
	for _, stmt := range stmts {
		if _, err := s.sqlDB.Exec(stmt); err != nil {
			return fmt.Errorf("ensure markov schema: %w", err)
		}
	}
	return nil
}

// Close closes the underlying SQLite connection.
func (s *SQLiteStore) Close() error {
	if s == nil || s.sqlDB == nil {
		return nil
	}
	return s.sqlDB.Close()
}

// AddMessage inserts a message into message_records (ignoring duplicate IDs).
func (s *SQLiteStore) AddMessage(id, content string) error {
	_, err := s.sqlDB.Exec(`INSERT OR IGNORE INTO message_records (id, message) VALUES (?, ?)`, id, content)
	if err != nil {
		return fmt.Errorf("insert message_record %s: %w", id, err)
	}
	return nil
}

// UpdateMessage updates an existing message's text in message_records.
func (s *SQLiteStore) UpdateMessage(id, content string) error {
	res, err := s.sqlDB.Exec(`UPDATE message_records SET message = ? WHERE id = ?`, content, id)
	if err != nil {
		return fmt.Errorf("update message_record %s: %w", id, err)
	}
	rows, err := res.RowsAffected()
	if err == nil && rows == 0 {
		return fmt.Errorf("message with ID %s not found", id)
	}
	return nil
}

// GetAllMessages loads all stored messages from message_records.
func (s *SQLiteStore) GetAllMessages() ([]StoredMessage, error) {
	rows, err := s.sqlDB.Query(`SELECT id, COALESCE(message, '') FROM message_records`)
	if err != nil {
		return nil, fmt.Errorf("query message_records: %w", err)
	}
	defer rows.Close()

	var msgs []StoredMessage
	for rows.Next() {
		var m StoredMessage
		if err := rows.Scan(&m.ID, &m.Content); err != nil {
			return nil, fmt.Errorf("scan message_record: %w", err)
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate message_records: %w", err)
	}
	return msgs, nil
}

// AddObservation records a message timestamp sample and trims older samples per channel.
func (s *SQLiteStore) AddObservation(messageID, channelID string, createdAt time.Time) error {
	tx, err := s.sqlDB.Begin()
	if err != nil {
		return fmt.Errorf("begin observation tx: %w", err)
	}
	res, err := tx.Exec(
		`INSERT OR IGNORE INTO message_time_samples (message_id, channel_id, sent_at) VALUES (?, ?, ?)`,
		messageID, channelID, createdAt.UTC().UnixNano(),
	)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("insert message_time_sample %s: %w", messageID, err)
	}
	affected, _ := res.RowsAffected()
	if affected > 0 {
		if _, err := tx.Exec(`
			DELETE FROM message_time_samples
			WHERE message_id IN (
				SELECT message_id FROM message_time_samples
				WHERE channel_id = ?
				ORDER BY sent_at DESC, message_id DESC
				LIMIT -1 OFFSET ?
			)
		`, channelID, SamplesPerChannel); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("prune message_time_samples for %s: %w", channelID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit observation tx: %w", err)
	}
	return nil
}

// GetAllObservations loads all timestamp samples ordered by channel and time.
func (s *SQLiteStore) GetAllObservations() ([]Observation, error) {
	rows, err := s.sqlDB.Query(`SELECT channel_id, sent_at FROM message_time_samples ORDER BY channel_id, sent_at, message_id`)
	if err != nil {
		return nil, fmt.Errorf("query message_time_samples: %w", err)
	}
	defer rows.Close()

	var out []Observation
	for rows.Next() {
		var (
			chID   string
			sentAt int64
		)
		if err := rows.Scan(&chID, &sentAt); err != nil {
			return nil, fmt.Errorf("scan message_time_sample: %w", err)
		}
		out = append(out, Observation{
			ChannelID: chID,
			CreatedAt: time.Unix(0, sentAt).UTC(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate message_time_samples: %w", err)
	}
	return out, nil
}
