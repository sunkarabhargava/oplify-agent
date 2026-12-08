package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
	"unicode"

	_ "modernc.org/sqlite"
)

// Store wraps SQLite persistence for conversations, FTS5 memories, schedules, and run traces.
type Store struct {
	db *sql.DB
}

// MessageRow represents a persisted chat or tool message.
type MessageRow struct {
	ID            int64
	ChatID        int64
	Role          string
	Content       string
	ToolCallsJSON string
	ToolCallID    string
	CreatedAt     int64
}

// MemoryRow represents a saved user profile fact or note.
type MemoryRow struct {
	ID        int64
	ChatID    int64
	Kind      string
	Content   string
	CreatedAt int64
	UpdatedAt int64
}

// Schedule represents a one-off or recurring agent job.
type Schedule struct {
	ID          int64
	ChatID      int64
	Prompt      string
	IntervalSec int64
	NextRunAt   int64
	LastRunAt   int64
	Enabled     bool
	CreatedAt   int64
}

// Open initializes the SQLite database in WAL mode with single-writer pooling and runs migrations.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single connection eliminates SQLITE_BUSY contention on 1 OCPU personal-bot scale.
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	schema := `
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id INTEGER NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL DEFAULT '',
	tool_calls_json TEXT NOT NULL DEFAULT '',
	tool_call_id TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_chat_id ON messages(chat_id, id DESC);

CREATE TABLE IF NOT EXISTS memories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id INTEGER NOT NULL,
	kind TEXT NOT NULL CHECK(kind IN ('profile', 'note')),
	content TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_memories_chat_kind ON memories(chat_id, kind);

CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
	content,
	content='memories',
	content_rowid='id'
);

CREATE TRIGGER IF NOT EXISTS memories_ai AFTER INSERT ON memories BEGIN
	INSERT INTO memories_fts(rowid, content) VALUES (new.id, new.content);
END;
CREATE TRIGGER IF NOT EXISTS memories_ad AFTER DELETE ON memories BEGIN
	INSERT INTO memories_fts(memories_fts, rowid, content) VALUES ('delete', old.id, old.content);
END;
CREATE TRIGGER IF NOT EXISTS memories_au AFTER UPDATE ON memories BEGIN
	INSERT INTO memories_fts(memories_fts, rowid, content) VALUES ('delete', old.id, old.content);
	INSERT INTO memories_fts(rowid, content) VALUES (new.id, new.content);
END;

CREATE TABLE IF NOT EXISTS schedules (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id INTEGER NOT NULL,
	prompt TEXT NOT NULL,
	interval_sec INTEGER NOT NULL DEFAULT 0,
	next_run_at INTEGER NOT NULL,
	last_run_at INTEGER NOT NULL DEFAULT 0,
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_schedules_due ON schedules(enabled, next_run_at);

CREATE TABLE IF NOT EXISTS dedup_keys (
	key TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS runs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id INTEGER NOT NULL,
	trigger_type TEXT NOT NULL,
	model_used TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	steps INTEGER NOT NULL DEFAULT 0,
	error TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	finished_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS kv_state (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`
	_, err := s.db.Exec(schema)
	return err
}

// GetKV retrieves a string value by key from kv_state. Returns ("", false, nil) if missing.
func (s *Store) GetKV(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv_state WHERE key = ?`, key).Scan(&val)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

// SetKV inserts or updates a key in kv_state.
func (s *Store) SetKV(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO kv_state(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		key, value,
	)
	return err
}

// CheckAndRecordDedup returns true if key was newly recorded, or false if already present.
func (s *Store) CheckAndRecordDedup(ctx context.Context, key string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT OR IGNORE INTO dedup_keys(key, created_at) VALUES(?, ?)`,
		key, time.Now().Unix(),
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// PruneDedup deletes dedup keys older than the given age.
func (s *Store) PruneDedup(ctx context.Context, olderThan time.Duration) error {
	cutoff := time.Now().Add(-olderThan).Unix()
	_, err := s.db.ExecContext(ctx, `DELETE FROM dedup_keys WHERE created_at < ?`, cutoff)
	return err
}

// SaveMessage appends a message to the conversation history.
func (s *Store) SaveMessage(ctx context.Context, msg MessageRow) error {
	ts := msg.CreatedAt
	if ts == 0 {
		ts = time.Now().Unix()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO messages(chat_id, role, content, tool_calls_json, tool_call_id, created_at) VALUES(?, ?, ?, ?, ?, ?)`,
		msg.ChatID, msg.Role, msg.Content, msg.ToolCallsJSON, msg.ToolCallID, ts,
	)
	return err
}

// RecentMessages returns the most recent limit messages for chatID in chronological order.
func (s *Store) RecentMessages(ctx context.Context, chatID int64, limit int) ([]MessageRow, error) {
	if limit <= 0 {
		limit = 12
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, chat_id, role, content, tool_calls_json, tool_call_id, created_at
		 FROM messages WHERE chat_id = ? ORDER BY id DESC LIMIT ?`,
		chatID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rev []MessageRow
	for rows.Next() {
		var m MessageRow
		if err := rows.Scan(&m.ID, &m.ChatID, &m.Role, &m.Content, &m.ToolCallsJSON, &m.ToolCallID, &m.CreatedAt); err != nil {
			return nil, err
		}
		rev = append(rev, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Reverse into chronological order.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, nil
}

// ClearMessages deletes conversation history for chatID while keeping memories and schedules intact.
func (s *Store) ClearMessages(ctx context.Context, chatID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE chat_id = ?`, chatID)
	return err
}

// SaveMemory inserts a durable memory ('profile' or 'note') for chatID.
func (s *Store) SaveMemory(ctx context.Context, chatID int64, kind, content string) (int64, error) {
	if kind != "profile" && kind != "note" {
		kind = "note"
	}
	now := time.Now().Unix()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO memories(chat_id, kind, content, created_at, updated_at) VALUES(?, ?, ?, ?, ?)`,
		chatID, kind, strings.TrimSpace(content), now, now,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetProfileMemories returns all 'profile' memories for chatID (capped to limit).
func (s *Store) GetProfileMemories(ctx context.Context, chatID int64, limit int) ([]MemoryRow, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, chat_id, kind, content, created_at, updated_at
		 FROM memories WHERE chat_id = ? AND kind = 'profile' ORDER BY id ASC LIMIT ?`,
		chatID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemories(rows)
}

// SearchMemories searches FTS5 memories for chatID using sanitized OR-joined query tokens.
func (s *Store) SearchMemories(ctx context.Context, chatID int64, query string, limit int) ([]MemoryRow, error) {
	if limit <= 0 {
		limit = 10
	}
	ftsQuery := buildFTSQuery(query)
	if ftsQuery == "" {
		rows, err := s.db.QueryContext(ctx,
			`SELECT id, chat_id, kind, content, created_at, updated_at
			 FROM memories WHERE chat_id = ? ORDER BY id DESC LIMIT ?`,
			chatID, limit,
		)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanMemories(rows)
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT m.id, m.chat_id, m.kind, m.content, m.created_at, m.updated_at
		 FROM memories m
		 JOIN memories_fts f ON m.id = f.rowid
		 WHERE m.chat_id = ? AND memories_fts MATCH ?
		 ORDER BY bm25(memories_fts), m.id DESC
		 LIMIT ?`,
		chatID, ftsQuery, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMemories(rows)
}

func scanMemories(rows *sql.Rows) ([]MemoryRow, error) {
	var out []MemoryRow
	for rows.Next() {
		var m MemoryRow
		if err := rows.Scan(&m.ID, &m.ChatID, &m.Kind, &m.Content, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func buildFTSQuery(raw string) string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, `"`+cur.String()+`"`)
			cur.Reset()
		}
	}
	for _, r := range raw {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	if len(tokens) == 0 {
		return ""
	}
	return strings.Join(tokens, " OR ")
}

// CreateSchedule inserts a new one-off or recurring scheduled job.
func (s *Store) CreateSchedule(ctx context.Context, chatID int64, prompt string, nextRunAt time.Time, intervalSec int64) (int64, error) {
	now := time.Now().Unix()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO schedules(chat_id, prompt, interval_sec, next_run_at, last_run_at, enabled, created_at)
		 VALUES(?, ?, ?, ?, 0, 1, ?)`,
		chatID, strings.TrimSpace(prompt), intervalSec, nextRunAt.Unix(), now,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListSchedules lists active schedules for chatID.
func (s *Store) ListSchedules(ctx context.Context, chatID int64) ([]Schedule, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, chat_id, prompt, interval_sec, next_run_at, last_run_at, enabled, created_at
		 FROM schedules WHERE chat_id = ? AND enabled = 1 ORDER BY next_run_at ASC`,
		chatID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Schedule
	for rows.Next() {
		var sc Schedule
		var en int
		if err := rows.Scan(&sc.ID, &sc.ChatID, &sc.Prompt, &sc.IntervalSec, &sc.NextRunAt, &sc.LastRunAt, &en, &sc.CreatedAt); err != nil {
			return nil, err
		}
		sc.Enabled = en == 1
		out = append(out, sc)
	}
	return out, rows.Err()
}

// DeleteSchedule disables/deletes a schedule belonging to chatID.
func (s *Store) DeleteSchedule(ctx context.Context, chatID, scheduleID int64) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM schedules WHERE id = ? AND chat_id = ?`,
		scheduleID, chatID,
	)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ClaimDueSchedules atomically claims schedules due at or before now.
// Schedules delayed beyond misfireWindow are skipped (one-off disabled, recurring advanced to next future slot).
func (s *Store) ClaimDueSchedules(ctx context.Context, now time.Time, misfireWindow time.Duration) (due []Schedule, skipped int, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	nowUnix := now.Unix()
	rows, err := tx.QueryContext(ctx,
		`SELECT id, chat_id, prompt, interval_sec, next_run_at, last_run_at, enabled, created_at
		 FROM schedules WHERE enabled = 1 AND next_run_at <= ? ORDER BY next_run_at ASC`,
		nowUnix,
	)
	if err != nil {
		return nil, 0, err
	}

	var candidates []Schedule
	for rows.Next() {
		var sc Schedule
		var en int
		if scanErr := rows.Scan(&sc.ID, &sc.ChatID, &sc.Prompt, &sc.IntervalSec, &sc.NextRunAt, &sc.LastRunAt, &en, &sc.CreatedAt); scanErr != nil {
			_ = rows.Close()
			err = scanErr
			return nil, 0, err
		}
		sc.Enabled = en == 1
		candidates = append(candidates, sc)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, 0, err
	}
	_ = rows.Close()

	misfireSec := int64(misfireWindow.Seconds())
	for _, sc := range candidates {
		delay := nowUnix - sc.NextRunAt
		misfired := misfireSec > 0 && delay > misfireSec

		if sc.IntervalSec > 0 {
			nextRun := sc.NextRunAt
			for nextRun <= nowUnix {
				nextRun += sc.IntervalSec
			}
			lastRun := sc.LastRunAt
			if !misfired {
				lastRun = nowUnix
			}
			if _, err = tx.ExecContext(ctx,
				`UPDATE schedules SET next_run_at = ?, last_run_at = ? WHERE id = ?`,
				nextRun, lastRun, sc.ID,
			); err != nil {
				return nil, 0, err
			}
		} else {
			lastRun := sc.LastRunAt
			if !misfired {
				lastRun = nowUnix
			}
			if _, err = tx.ExecContext(ctx,
				`UPDATE schedules SET enabled = 0, last_run_at = ? WHERE id = ?`,
				lastRun, sc.ID,
			); err != nil {
				return nil, 0, err
			}
		}

		if misfired {
			skipped++
			continue
		}
		due = append(due, sc)
	}

	if err = tx.Commit(); err != nil {
		return nil, 0, err
	}
	return due, skipped, nil
}

// CreateRun records the start of an agent execution run.
func (s *Store) CreateRun(ctx context.Context, chatID int64, triggerType string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO runs(chat_id, trigger_type, status, created_at) VALUES(?, ?, 'running', ?)`,
		chatID, triggerType, time.Now().Unix(),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishRun updates a run record upon completion or failure.
func (s *Store) FinishRun(ctx context.Context, runID int64, modelUsed, status string, steps int, runErr string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET model_used = ?, status = ?, steps = ?, error = ?, finished_at = ? WHERE id = ?`,
		modelUsed, status, steps, runErr, time.Now().Unix(), runID,
	)
	return err
}

// BackupTo writes a consistent snapshot of the SQLite database to destPath.
func (s *Store) BackupTo(ctx context.Context, destPath string) error {
	_, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, destPath)
	return err
}
