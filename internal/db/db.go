package db

import (
	"context"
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

const timeFormat = "2006-01-02 15:04:05.000000"

var (
	ErrNotFound           = errors.New("record not found")
	ErrApprovalNotPending = errors.New("approval is not pending")
	ErrReminderNotPending = errors.New("reminder is not pending")
)

// DB wraps the Core SQLite database connection and provides repository methods.
type DB struct {
	sqlDB *sql.DB
}

type migration struct {
	version int
	name    string
	sql     string
}

var migrations = []migration{
	{
		version: 1,
		name:    "initial_schema",
		sql: `
-- 1. 統合タイムライン（短期記憶：会話とジョブ通知を1本化）
CREATE TABLE IF NOT EXISTS messages (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id  TEXT NOT NULL DEFAULT 'global',
    role        TEXT NOT NULL,
    source      TEXT NOT NULL,
    job_id      TEXT,
    content     TEXT NOT NULL,
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_messages_session_time ON messages(session_id, created_at DESC);

-- 2. 相棒の記憶（長期記憶＋有効期限付きの静かな記録）
CREATE TABLE IF NOT EXISTS memories (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    category      TEXT NOT NULL,
    content       TEXT NOT NULL,
    source_job_id TEXT,
    expires_at    DATETIME,
    created_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at    DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_memories_active ON memories(expires_at);

-- 3. 承認リクエスト管理（複数フロント間の冪等性担保）
CREATE TABLE IF NOT EXISTS approvals (
    request_id   TEXT PRIMARY KEY,
    job_id       TEXT NOT NULL,
    status       TEXT NOT NULL,
    summary      TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    resolved_by  TEXT,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    resolved_at  DATETIME
);

-- 4. ジョブ実行履歴（運用監視＋クールダウン判定）
CREATE TABLE IF NOT EXISTS job_runs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id        TEXT NOT NULL,
    trigger_type  TEXT NOT NULL,
    exit_code     INTEGER NOT NULL,
    notified      BOOLEAN NOT NULL DEFAULT 0,
    priority      TEXT,
    duration_ms   INTEGER NOT NULL,
    error_summary TEXT,
    ran_at        DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_job_runs_job_time ON job_runs(job_id, ran_at DESC);
CREATE INDEX IF NOT EXISTS idx_job_runs_notified ON job_runs(notified, priority, ran_at DESC);
`,
	},
	{
		version: 2,
		name:    "attachments_cache",
		sql: `
-- 5. 添付ファイル短期キャッシュ（TTL・件数上限で自動掃除）
CREATE TABLE IF NOT EXISTS attachments (
    id           TEXT PRIMARY KEY,
    source       TEXT NOT NULL,
    filename     TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size_bytes   INTEGER NOT NULL,
    sha256       TEXT NOT NULL,
    local_path   TEXT NOT NULL,
    created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    expires_at   DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_attachments_expires ON attachments(expires_at);
CREATE INDEX IF NOT EXISTS idx_attachments_created ON attachments(created_at DESC);
`,
	},
	{
		version: 3,
		name:    "agent_traces",
		sql: `
-- 6. エージェント実行トレース（プロンプト・ターン数・ツール往復の分析用）
CREATE TABLE IF NOT EXISTS agent_traces (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    mode               TEXT NOT NULL,
    trigger_message_id INTEGER,
    job_id             TEXT,
    model              TEXT NOT NULL,
    system_prompt      TEXT NOT NULL,
    user_input         TEXT NOT NULL,
    steps_json         TEXT NOT NULL,
    llm_calls          INTEGER NOT NULL DEFAULT 0,
    tool_calls         INTEGER NOT NULL DEFAULT 0,
    final_action       TEXT NOT NULL,
    final_text         TEXT NOT NULL DEFAULT '',
    error_text         TEXT,
    prompt_tokens      INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    thought_tokens     INTEGER NOT NULL DEFAULT 0,
    cached_tokens      INTEGER NOT NULL DEFAULT 0,
    total_tokens       INTEGER NOT NULL DEFAULT 0,
    duration_ms        INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_agent_traces_created ON agent_traces(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_agent_traces_mode_created ON agent_traces(mode, created_at DESC);
`,
	},
	{
		version: 4,
		name:    "reminders",
		sql: `
-- 7. コード無し単発リマインダー（承認不要で登録・時刻発火する通知予約）
CREATE TABLE IF NOT EXISTS reminders (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    message    TEXT NOT NULL,
    priority   TEXT NOT NULL DEFAULT 'urgent',
    channel    TEXT NOT NULL DEFAULT 'default',
    remind_at  DATETIME NOT NULL,
    status     TEXT NOT NULL DEFAULT 'pending',
    created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    fired_at   DATETIME
);
CREATE INDEX IF NOT EXISTS idx_reminders_status_time ON reminders(status, remind_at ASC);
`,
	},
	{
		version: 5,
		name:    "messages_channel_column",
		sql: `
ALTER TABLE messages ADD COLUMN channel TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_messages_session_source_time ON messages(session_id, source, created_at DESC);
`,
	},
	{
		version: 6,
		name:    "agent_traces_turn_input",
		sql: `
ALTER TABLE agent_traces ADD COLUMN turn_input TEXT NOT NULL DEFAULT '';
`,
	},
	{
		version: 7,
		name:    "store_metadata",
		sql: `
-- 8. 名前付きデータストアの補助メタデータ（説明文等）
CREATE TABLE IF NOT EXISTS store_metadata (
    name        TEXT PRIMARY KEY,
    description TEXT NOT NULL DEFAULT '',
    created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
`,
	},
	{
		version: 8,
		name:    "channel_context_messages",
		sql: `
-- 9. 短期チャンネルコンテキストキャッシュ（第三者・他ボットを含む直近ログ。TTL・件数上限で自動掃除）
CREATE TABLE IF NOT EXISTS channel_context_messages (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    source         TEXT NOT NULL,
    channel_id     TEXT NOT NULL,
    channel_name   TEXT NOT NULL DEFAULT '',
    message_id     TEXT NOT NULL DEFAULT '',
    author_id      TEXT NOT NULL DEFAULT '',
    author_name    TEXT NOT NULL DEFAULT '',
    is_third_party BOOLEAN NOT NULL DEFAULT 0,
    is_bot         BOOLEAN NOT NULL DEFAULT 0,
    content        TEXT NOT NULL,
    created_at     DATETIME NOT NULL,
    expires_at     DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_channel_context_lookup
    ON channel_context_messages(source, channel_id, created_at ASC, id ASC);
CREATE INDEX IF NOT EXISTS idx_channel_context_expires
    ON channel_context_messages(expires_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_channel_context_msg_dedup
    ON channel_context_messages(source, channel_id, message_id)
    WHERE message_id != '';
`,
	},
}

// Open opens (or creates) the SQLite database at path, applies required PRAGMAs,
// and runs schema migrations.
func Open(ctx context.Context, dbPath string) (*DB, error) {
	if dbPath == "" {
		return nil, errors.New("db path must not be empty")
	}

	isMemory := dbPath == ":memory:" || strings.HasPrefix(dbPath, "file::memory:")
	if !isMemory {
		dir := filepath.Dir(dbPath)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create db directory %q: %w", dir, err)
			}
		}
	}

	dsn := buildDSN(dbPath, isMemory)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", dbPath, err)
	}

	// SQLite allows one writer at a time; keeping a single pooled connection avoids
	// SQLITE_BUSY contention and preserves connection-scoped PRAGMAs.
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)

	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("ping sqlite %q: %w", dbPath, err)
	}

	d := &DB{sqlDB: sqlDB}
	if err := d.applyPragmas(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	if err := d.Migrate(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return d, nil
}

func buildDSN(dbPath string, isMemory bool) string {
	pragmas := "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)"
	if isMemory {
		if strings.Contains(dbPath, "?") {
			return dbPath + "&" + pragmas
		}
		if strings.HasPrefix(dbPath, "file:") {
			return dbPath + "?" + pragmas
		}
		return "file::memory:?" + pragmas
	}
	slashPath := filepath.ToSlash(dbPath)
	u := &url.URL{
		Scheme:   "file",
		Opaque:   slashPath,
		RawQuery: pragmas,
	}
	return u.String()
}

func (d *DB) applyPragmas(ctx context.Context) error {
	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA foreign_keys = ON;",
	}
	for _, p := range pragmas {
		if _, err := d.sqlDB.ExecContext(ctx, p); err != nil {
			return fmt.Errorf("apply %q: %w", p, err)
		}
	}
	return nil
}

// Migrate applies all pending schema migrations in order.
func (d *DB) Migrate(ctx context.Context) error {
	_, err := d.sqlDB.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    INTEGER PRIMARY KEY,
    name       TEXT NOT NULL,
    applied_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);`)
	if err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}

	for _, m := range migrations {
		var count int
		if err := d.sqlDB.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, m.version).Scan(&count); err != nil {
			return fmt.Errorf("check migration %d: %w", m.version, err)
		}
		if count > 0 {
			continue
		}

		tx, err := d.sqlDB.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", m.version, err)
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("exec migration %d (%s): %w", m.version, m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`, m.version, m.name, formatTime(time.Now().UTC())); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", m.version, err)
		}
	}
	return nil
}

// Close closes the underlying SQLite connection.
func (d *DB) Close() error {
	if d == nil || d.sqlDB == nil {
		return nil
	}
	return d.sqlDB.Close()
}

// SQL returns the underlying *sql.DB for advanced queries or tests.
func (d *DB) SQL() *sql.DB {
	return d.sqlDB
}

func formatTime(t time.Time) string {
	return t.UTC().Format(timeFormat)
}

func formatTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return formatTime(*t)
}

func parseTime(raw string) (time.Time, error) {
	layouts := []string{
		timeFormat,
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported timestamp format %q", raw)
}

func scanTime(v any) (time.Time, error) {
	switch tv := v.(type) {
	case time.Time:
		return tv.UTC(), nil
	case string:
		return parseTime(tv)
	case []byte:
		return parseTime(string(tv))
	default:
		return time.Time{}, fmt.Errorf("unexpected time type %T", v)
	}
}

func scanNullableTime(v any) (*time.Time, error) {
	if v == nil {
		return nil, nil
	}
	t, err := scanTime(v)
	if err != nil {
		return nil, err
	}
	return &t, nil
}
