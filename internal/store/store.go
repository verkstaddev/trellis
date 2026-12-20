// Package store is the SQLite persistence layer: sessions, messages with
// FTS5 search, usage, tool-call logs, memory facts, cron jobs, conversation
// links and small key/value state. It uses modernc.org/sqlite (pure Go, no
// CGO) so the binary stays static and portable.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	_ "modernc.org/sqlite"

	"github.com/verkstaddev/trellis/internal/llm"
)

// Store wraps one SQLite database. All calls are serialized so concurrent
// subagents and gateway adapters never see SQLITE_BUSY.
type Store struct {
	db   *sql.DB
	path string
	mu   sync.Mutex
	now  func() time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT '',
  platform TEXT NOT NULL DEFAULT 'cli',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  summary TEXT NOT NULL DEFAULT '',
  turns INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT NOT NULL,
  role TEXT NOT NULL,
  content TEXT NOT NULL DEFAULT '',
  tool_calls TEXT NOT NULL DEFAULT '',
  tool_call_id TEXT NOT NULL DEFAULT '',
  name TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, id);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(content, session_id UNINDEXED, role UNINDEXED);
CREATE TABLE IF NOT EXISTS usage_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT NOT NULL,
  model TEXT NOT NULL,
  prompt_tokens INTEGER NOT NULL,
  completion_tokens INTEGER NOT NULL,
  total_tokens INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tool_calls (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id TEXT NOT NULL,
  step INTEGER NOT NULL DEFAULT 0,
  name TEXT NOT NULL,
  input TEXT NOT NULL DEFAULT '',
  output TEXT NOT NULL DEFAULT '',
  is_error INTEGER NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_tool_calls_session ON tool_calls(session_id, id);
CREATE TABLE IF NOT EXISTS memories (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,
  key TEXT NOT NULL,
  content TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  UNIQUE(kind, key)
);
CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(content, kind UNINDEXED);
CREATE TABLE IF NOT EXISTS conversation_links (
  platform TEXT NOT NULL,
  chat_id TEXT NOT NULL,
  session_id TEXT NOT NULL,
  PRIMARY KEY (platform, chat_id)
);
CREATE TABLE IF NOT EXISTS cron_jobs (
  id TEXT PRIMARY KEY,
  schedule TEXT NOT NULL,
  prompt TEXT NOT NULL DEFAULT '',
  skill TEXT NOT NULL DEFAULT '',
  deliver TEXT NOT NULL DEFAULT 'local',
  missed TEXT NOT NULL DEFAULT 'inherit',
  enabled INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL,
  last_run INTEGER NOT NULL DEFAULT 0,
  next_run INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS cron_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  job_id TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER NOT NULL,
  ok INTEGER NOT NULL DEFAULT 1,
  output TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS kv (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS skill_usage (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  skill TEXT NOT NULL,
  session_id TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL DEFAULT 'used',
  created_at INTEGER NOT NULL
);
`

// Open opens or creates the database at path.
func Open(path string) (*Store, error) {
	return OpenWithClock(path, time.Now)
}

// OpenWithClock is Open with an injectable clock for tests.
func OpenWithClock(path string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return &Store{db: db, path: path, now: now}, nil
}

// Close closes the database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.db.Close()
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// SetClock replaces the clock (tests only).
func (s *Store) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now == nil {
		now = time.Now
	}
	s.now = now
}

func (s *Store) unix() int64 { return s.now().Unix() }

func fromUnix(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

// Session is one conversation. Platform is cli, telegram, discord, webhook,
// cron or serve.
type Session struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Platform     string    `json:"platform"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	Summary      string    `json:"summary,omitempty"`
	Turns        int       `json:"turns"`
	MessageCount int       `json:"message_count"`
}

// CreateSession inserts a session. Creating an existing id is an error.
func (s *Store) CreateSession(id, title, platform string) (*Session, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("session id is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.unix()
	_, err := s.db.Exec(`INSERT INTO sessions(id,title,platform,created_at,updated_at) VALUES(?,?,?,?,?)`,
		id, title, platform, now, now)
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}
	return &Session{ID: id, Title: title, Platform: platform, CreatedAt: fromUnix(now), UpdatedAt: fromUnix(now)}, nil
}

// EnsureSession returns the session, creating it when missing.
func (s *Store) EnsureSession(id, title, platform string) (*Session, error) {
	sess, err := s.GetSession(id)
	if err == nil {
		return sess, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	created, err := s.CreateSession(id, title, platform)
	if err != nil {
		// A concurrent caller may have created it first.
		if again, e2 := s.GetSession(id); e2 == nil {
			return again, nil
		}
		return nil, err
	}
	return created, nil
}

const sessionCols = `s.id, s.title, s.platform, s.created_at, s.updated_at, s.summary, s.turns,
  (SELECT COUNT(*) FROM messages m WHERE m.session_id = s.id)`

func scanSession(sc interface{ Scan(...any) error }) (*Session, error) {
	var x Session
	var created, updated int64
	if err := sc.Scan(&x.ID, &x.Title, &x.Platform, &created, &updated, &x.Summary, &x.Turns, &x.MessageCount); err != nil {
		return nil, err
	}
	x.CreatedAt, x.UpdatedAt = fromUnix(created), fromUnix(updated)
	return &x, nil
}

// GetSession fetches one session by id.
func (s *Store) GetSession(id string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`SELECT `+sessionCols+` FROM sessions s WHERE s.id = ?`, id)
	sess, err := scanSession(row)
	if err != nil {
		return nil, err
	}
	return sess, nil
}

// ListSessions returns sessions newest first.
func (s *Store) ListSessions(limit int) ([]Session, error) {
	if limit <= 0 {
		limit = 50
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT `+sessionCols+` FROM sessions s ORDER BY s.updated_at DESC, s.created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sess)
	}
	return out, rows.Err()
}

// SetSessionTitle updates the title and bumps updated_at.
func (s *Store) SetSessionTitle(id, title string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE sessions SET title = ?, updated_at = ? WHERE id = ?`, title, s.unix(), id)
	if err != nil {
		return err
	}
	return requireRow(res)
}

// SetSessionSummary stores a running summary (used by /compress and page-out).
func (s *Store) SetSessionSummary(id, summary string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE sessions SET summary = ?, updated_at = ? WHERE id = ?`, summary, s.unix(), id)
	if err != nil {
		return err
	}
	return requireRow(res)
}

// requireRow turns an UPDATE or DELETE that matched no rows into sql.ErrNoRows.
func requireRow(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// AddTurn increments the turn counter for a session.
func (s *Store) AddTurn(id string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`UPDATE sessions SET turns = turns + 1, updated_at = ? WHERE id = ?`, s.unix(), id); err != nil {
		return 0, err
	}
	var turns int
	err := s.db.QueryRow(`SELECT turns FROM sessions WHERE id = ?`, id).Scan(&turns)
	return turns, err
}

// DeleteSession removes a session and all of its rows. FTS rows for its
// messages are removed first.
func (s *Store) DeleteSession(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE session_id = ?)`, id); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM messages WHERE session_id = ?`,
		`DELETE FROM tool_calls WHERE session_id = ?`,
		`DELETE FROM usage_log WHERE session_id = ?`,
		`DELETE FROM conversation_links WHERE session_id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if err := requireRow(res); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// Messages
// ---------------------------------------------------------------------------

// MessageRecord is a stored message with its row id and timestamp.
type MessageRecord struct {
	ID        int64
	Message   llm.Message
	CreatedAt time.Time
}

// AddMessage stores one message and indexes its text for search.
func (s *Store) AddMessage(sessionID string, m llm.Message) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.unix()
	var tcJSON string
	if len(m.ToolCalls) > 0 {
		raw, err := json.Marshal(m.ToolCalls)
		if err != nil {
			return 0, err
		}
		tcJSON = string(raw)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("add message: session %q: %w", sessionID, sql.ErrNoRows)
		}
		return 0, err
	}
	res, err := tx.Exec(`INSERT INTO messages(session_id,role,content,tool_calls,tool_call_id,name,created_at) VALUES(?,?,?,?,?,?,?)`,
		sessionID, string(m.Role), m.Content, tcJSON, m.ToolCallID, m.Name, now)
	if err != nil {
		return 0, fmt.Errorf("insert message: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	// Only index human-visible text, not raw tool JSON noise (the tool call is
	// still searchable through its tool message content).
	if strings.TrimSpace(m.Content) != "" {
		if _, err := tx.Exec(`INSERT INTO messages_fts(rowid, content, session_id, role) VALUES(?,?,?,?)`,
			id, m.Content, sessionID, string(m.Role)); err != nil {
			return 0, fmt.Errorf("index message: %w", err)
		}
	}
	if _, err := tx.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, now, sessionID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// ListMessages returns messages in insertion order.
func (s *Store) ListMessages(sessionID string) ([]MessageRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id, role, content, tool_calls, tool_call_id, name, created_at FROM messages WHERE session_id = ? ORDER BY id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MessageRecord
	for rows.Next() {
		var rec MessageRecord
		var role, tcJSON string
		var created int64
		if err := rows.Scan(&rec.ID, &role, &rec.Message.Content, &tcJSON, &rec.Message.ToolCallID, &rec.Message.Name, &created); err != nil {
			return nil, err
		}
		rec.Message.Role = llm.Role(role)
		rec.CreatedAt = fromUnix(created)
		if tcJSON != "" {
			if err := json.Unmarshal([]byte(tcJSON), &rec.Message.ToolCalls); err != nil {
				return nil, fmt.Errorf("decode tool calls: %w", err)
			}
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// DeleteMessagesFrom removes messages with id >= fromID, including their FTS
// rows. It returns how many messages were removed. Used by /retry and /undo.
func (s *Store) DeleteMessagesFrom(sessionID string, fromID int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE session_id = ? AND id >= ?)`, sessionID, fromID); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM messages WHERE session_id = ? AND id >= ?`, sessionID, fromID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.Exec(`UPDATE sessions SET updated_at = ? WHERE id = ?`, s.unix(), sessionID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(n), nil
}

// ClearMessages removes every message of a session.
func (s *Store) ClearMessages(sessionID string) (int, error) {
	return s.DeleteMessagesFrom(sessionID, 0)
}

// TrimMessages keeps only the newest keep messages of a session and returns
// how many were removed. The session summary is left to the caller.
func (s *Store) TrimMessages(sessionID string, keep int) (int, error) {
	if keep <= 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE session_id = ?`, sessionID).Scan(&total); err != nil {
		return 0, err
	}
	if total <= keep {
		return 0, nil
	}
	var cutoff sql.NullInt64
	err := s.db.QueryRow(`SELECT MIN(id) FROM (SELECT id FROM messages WHERE session_id = ? ORDER BY id DESC LIMIT ?)`, sessionID, keep).Scan(&cutoff)
	if err != nil {
		return 0, err
	}
	if !cutoff.Valid {
		return 0, nil
	}
	// Keep everything from the cutoff row onward, but never start on a tool
	// or assistant tool-call message: move the cutoff back to the user turn.
	rows, err := s.db.Query(`SELECT id, role FROM messages WHERE session_id = ? AND id <= ? ORDER BY id DESC`, sessionID, cutoff.Int64)
	if err != nil {
		return 0, err
	}
	var firstKeep int64 = -1
	for rows.Next() {
		var id int64
		var role string
		if err := rows.Scan(&id, &role); err != nil {
			rows.Close()
			return 0, err
		}
		if role == string(llm.RoleUser) {
			firstKeep = id
			break
		}
	}
	rows.Close()
	if firstKeep < 0 {
		return 0, nil
	}
	return s.deleteBeforeLocked(sessionID, firstKeep)
}

func (s *Store) deleteBeforeLocked(sessionID string, firstKeep int64) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM messages_fts WHERE rowid IN (SELECT id FROM messages WHERE session_id = ? AND id < ?)`, sessionID, firstKeep); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`DELETE FROM messages WHERE session_id = ? AND id < ?`, sessionID, firstKeep)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int(n), nil
}

// SearchHit is one FTS5 session search result.
type SearchHit struct {
	SessionID    string    `json:"session_id"`
	SessionTitle string    `json:"session_title"`
	MessageID    int64     `json:"message_id"`
	Role         string    `json:"role"`
	Snippet      string    `json:"snippet"`
	CreatedAt    time.Time `json:"created_at"`
}

// SearchMessages runs an FTS5 query over all stored messages. Each word is
// matched as a prefix and all words must appear.
func (s *Store) SearchMessages(query string, limit int) ([]SearchHit, error) {
	fts := ftsQuery(query)
	if fts == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
		SELECT f.session_id, COALESCE(s.title,''), f.rowid, f.role,
		       snippet(messages_fts, 0, '[', ']', '...', 16), m.created_at
		FROM messages_fts f
		JOIN messages m ON m.id = f.rowid
		LEFT JOIN sessions s ON s.id = f.session_id
		WHERE messages_fts MATCH ?
		ORDER BY bm25(messages_fts), m.id DESC
		LIMIT ?`, fts, limit)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	defer rows.Close()
	var out []SearchHit
	for rows.Next() {
		var h SearchHit
		var created int64
		if err := rows.Scan(&h.SessionID, &h.SessionTitle, &h.MessageID, &h.Role, &h.Snippet, &created); err != nil {
			return nil, err
		}
		h.CreatedAt = fromUnix(created)
		out = append(out, h)
	}
	return out, rows.Err()
}

// ftsQuery converts free text into a safe FTS5 AND-of-prefixes query.
func ftsQuery(q string) string {
	fields := strings.FieldsFunc(q, func(r rune) bool {
		if unicode.IsSpace(r) {
			return true
		}
		switch r {
		case '"', '\'', '(', ')', '*', '^', ':', ',', '.', ';', '!', '?', '\n', '\t', '\r', '[', ']', '{', '}', '-', '+':
			return true
		}
		return false
	})
	var parts []string
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		parts = append(parts, `"`+strings.ReplaceAll(f, `"`, `"`)+`"*`)
		if len(parts) >= 12 {
			break
		}
	}
	return strings.Join(parts, " ")
}

// ---------------------------------------------------------------------------
// Usage and tool calls
// ---------------------------------------------------------------------------

// UsageTotals aggregates token usage.
type UsageTotals struct {
	Calls            int `json:"calls"`
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// AddUsage records token usage for one completion.
func (s *Store) AddUsage(sessionID, model string, u llm.Usage) error {
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO usage_log(session_id,model,prompt_tokens,completion_tokens,total_tokens,created_at) VALUES(?,?,?,?,?,?)`,
		sessionID, model, u.PromptTokens, u.CompletionTokens, u.TotalTokens, s.unix())
	return err
}

// Totals returns usage summed over all sessions.
func (s *Store) Totals() (UsageTotals, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var t UsageTotals
	err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COALESCE(SUM(total_tokens),0) FROM usage_log`).
		Scan(&t.Calls, &t.PromptTokens, &t.CompletionTokens, &t.TotalTokens)
	return t, err
}

// SessionTotals returns usage for one session.
func (s *Store) SessionTotals(sessionID string) (UsageTotals, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var t UsageTotals
	err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(prompt_tokens),0), COALESCE(SUM(completion_tokens),0), COALESCE(SUM(total_tokens),0) FROM usage_log WHERE session_id = ?`, sessionID).
		Scan(&t.Calls, &t.PromptTokens, &t.CompletionTokens, &t.TotalTokens)
	return t, err
}

// NameCount is a label with a count, used in stats.
type NameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// UsageByModel returns token totals per model.
func (s *Store) UsageByModel() ([]NameCount, error) {
	return s.groupCount(`SELECT model, SUM(total_tokens) FROM usage_log GROUP BY model ORDER BY SUM(total_tokens) DESC`)
}

// ToolUsage returns how often each tool ran.
func (s *Store) ToolUsage() ([]NameCount, error) {
	return s.groupCount(`SELECT name, COUNT(*) FROM tool_calls GROUP BY name ORDER BY COUNT(*) DESC, name`)
}

// ToolErrors returns how often each tool failed.
func (s *Store) ToolErrors() ([]NameCount, error) {
	return s.groupCount(`SELECT name, COUNT(*) FROM tool_calls WHERE is_error = 1 GROUP BY name ORDER BY COUNT(*) DESC, name`)
}

func (s *Store) groupCount(q string) ([]NameCount, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NameCount
	for rows.Next() {
		var nc NameCount
		if err := rows.Scan(&nc.Name, &nc.Count); err != nil {
			return nil, err
		}
		out = append(out, nc)
	}
	return out, rows.Err()
}

// ToolCallRecord is one logged tool invocation.
type ToolCallRecord struct {
	ID         int64     `json:"id"`
	SessionID  string    `json:"session_id"`
	Step       int       `json:"step"`
	Name       string    `json:"name"`
	Input      string    `json:"input"`
	Output     string    `json:"output"`
	IsError    bool      `json:"is_error"`
	DurationMS int64     `json:"duration_ms"`
	CreatedAt  time.Time `json:"created_at"`
}

// AddToolCall logs a tool call with its redacted input and output.
func (s *Store) AddToolCall(rec ToolCallRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	errFlag := 0
	if rec.IsError {
		errFlag = 1
	}
	res, err := s.db.Exec(`INSERT INTO tool_calls(session_id,step,name,input,output,is_error,duration_ms,created_at) VALUES(?,?,?,?,?,?,?,?)`,
		rec.SessionID, rec.Step, rec.Name, rec.Input, rec.Output, errFlag, rec.DurationMS, s.unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListToolCalls returns tool calls for a session (or all when sessionID is
// empty), oldest first.
func (s *Store) ListToolCalls(sessionID string, limit int) ([]ToolCallRecord, error) {
	if limit <= 0 {
		limit = 200
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows *sql.Rows
	var err error
	if sessionID == "" {
		rows, err = s.db.Query(`SELECT id, session_id, step, name, input, output, is_error, duration_ms, created_at FROM tool_calls ORDER BY id LIMIT ?`, limit)
	} else {
		rows, err = s.db.Query(`SELECT id, session_id, step, name, input, output, is_error, duration_ms, created_at FROM tool_calls WHERE session_id = ? ORDER BY id LIMIT ?`, sessionID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ToolCallRecord
	for rows.Next() {
		var r ToolCallRecord
		var isErr int
		var created int64
		if err := rows.Scan(&r.ID, &r.SessionID, &r.Step, &r.Name, &r.Input, &r.Output, &isErr, &r.DurationMS, &created); err != nil {
			return nil, err
		}
		r.IsError = isErr != 0
		r.CreatedAt = fromUnix(created)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Memories
// ---------------------------------------------------------------------------

// Memory is one fact. Kind is "user" or "work".
type Memory struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"`
	Key       string    `json:"key"`
	Content   string    `json:"content"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// UpsertMemory adds or replaces the fact for kind+key and re-indexes it.
func (s *Store) UpsertMemory(kind, key, content string) (Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.unix()
	tx, err := s.db.Begin()
	if err != nil {
		return Memory{}, err
	}
	defer tx.Rollback()
	var id int64
	var created int64
	err = tx.QueryRow(`SELECT id, created_at FROM memories WHERE kind = ? AND key = ?`, kind, key).Scan(&id, &created)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		res, ierr := tx.Exec(`INSERT INTO memories(kind,key,content,created_at,updated_at) VALUES(?,?,?,?,?)`, kind, key, content, now, now)
		if ierr != nil {
			return Memory{}, ierr
		}
		id, _ = res.LastInsertId()
		created = now
	case err != nil:
		return Memory{}, err
	default:
		if _, err := tx.Exec(`UPDATE memories SET content = ?, updated_at = ? WHERE id = ?`, content, now, id); err != nil {
			return Memory{}, err
		}
	}
	if _, err := tx.Exec(`DELETE FROM memories_fts WHERE rowid = ?`, id); err != nil {
		return Memory{}, err
	}
	if _, err := tx.Exec(`INSERT INTO memories_fts(rowid, content, kind) VALUES(?,?,?)`, id, content+" "+key, kind); err != nil {
		return Memory{}, err
	}
	if err := tx.Commit(); err != nil {
		return Memory{}, err
	}
	return Memory{ID: id, Kind: kind, Key: key, Content: content, CreatedAt: fromUnix(created), UpdatedAt: fromUnix(now)}, nil
}

// ForgetMemory deletes a fact and its index row.
func (s *Store) ForgetMemory(kind, key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT id FROM memories WHERE kind = ? AND key = ?`, kind, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM memories_fts WHERE rowid = ?`, id); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM memories WHERE id = ?`, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// ListMemories returns facts for a kind (or all kinds when kind is empty).
func (s *Store) ListMemories(kind string) ([]Memory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows *sql.Rows
	var err error
	if kind == "" {
		rows, err = s.db.Query(`SELECT id, kind, key, content, created_at, updated_at FROM memories ORDER BY kind, key`)
	} else {
		rows, err = s.db.Query(`SELECT id, kind, key, content, created_at, updated_at FROM memories WHERE kind = ? ORDER BY key`, kind)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		var m Memory
		var created, updated int64
		if err := rows.Scan(&m.ID, &m.Kind, &m.Key, &m.Content, &created, &updated); err != nil {
			return nil, err
		}
		m.CreatedAt, m.UpdatedAt = fromUnix(created), fromUnix(updated)
		out = append(out, m)
	}
	return out, rows.Err()
}

// MemoryHit is a memory search result.
type MemoryHit struct {
	Memory
	Snippet string `json:"snippet"`
}

// SearchMemories runs an FTS5 search over facts.
func (s *Store) SearchMemories(query string, limit int) ([]MemoryHit, error) {
	fts := ftsQuery(query)
	if fts == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`
		SELECT m.id, m.kind, m.key, m.content, m.created_at, m.updated_at,
		       snippet(memories_fts, 0, '[', ']', '...', 12)
		FROM memories_fts f JOIN memories m ON m.id = f.rowid
		WHERE memories_fts MATCH ? ORDER BY bm25(memories_fts) LIMIT ?`, fts, limit)
	if err != nil {
		return nil, fmt.Errorf("search memories: %w", err)
	}
	defer rows.Close()
	var out []MemoryHit
	for rows.Next() {
		var h MemoryHit
		var created, updated int64
		if err := rows.Scan(&h.ID, &h.Kind, &h.Key, &h.Content, &created, &updated, &h.Snippet); err != nil {
			return nil, err
		}
		h.CreatedAt, h.UpdatedAt = fromUnix(created), fromUnix(updated)
		out = append(out, h)
	}
	return out, rows.Err()
}

// MemoryCount returns the number of stored facts.
func (s *Store) MemoryCount() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM memories`).Scan(&n)
	return n, err
}

// ---------------------------------------------------------------------------
// Conversation links (gateway continuity)
// ---------------------------------------------------------------------------

// LinkConversation maps a platform chat to a session.
func (s *Store) LinkConversation(platform, chatID, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO conversation_links(platform,chat_id,session_id) VALUES(?,?,?)
		ON CONFLICT(platform,chat_id) DO UPDATE SET session_id = excluded.session_id`, platform, chatID, sessionID)
	return err
}

// LookupConversation returns the session linked to a platform chat, or "".
func (s *Store) LookupConversation(platform, chatID string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var sid string
	err := s.db.QueryRow(`SELECT session_id FROM conversation_links WHERE platform = ? AND chat_id = ?`, platform, chatID).Scan(&sid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return sid, err
}

// ---------------------------------------------------------------------------
// Cron jobs
// ---------------------------------------------------------------------------

// CronJob is one scheduled prompt or skill run.
type CronJob struct {
	ID        string    `json:"id"`
	Schedule  string    `json:"schedule"`
	Prompt    string    `json:"prompt"`
	Skill     string    `json:"skill,omitempty"`
	Deliver   string    `json:"deliver"`
	Missed    string    `json:"missed"` // inherit, run or skip
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	LastRun   time.Time `json:"last_run,omitempty"`
	NextRun   time.Time `json:"next_run,omitempty"`
}

// CronRun is one execution record.
type CronRun struct {
	ID         int64     `json:"id"`
	JobID      string    `json:"job_id"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	OK         bool      `json:"ok"`
	Output     string    `json:"output"`
}

// AddCronJob inserts a job.
func (s *Store) AddCronJob(j CronJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	enabled := 0
	if j.Enabled {
		enabled = 1
	}
	if j.Deliver == "" {
		j.Deliver = "local"
	}
	if j.Missed == "" {
		j.Missed = "inherit"
	}
	created := j.CreatedAt
	if created.IsZero() {
		created = s.now()
	}
	_, err := s.db.Exec(`INSERT INTO cron_jobs(id,schedule,prompt,skill,deliver,missed,enabled,created_at,last_run,next_run) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		j.ID, j.Schedule, j.Prompt, j.Skill, j.Deliver, j.Missed, enabled, created.Unix(), unixOrZero(j.LastRun), unixOrZero(j.NextRun))
	return err
}

// UpdateCronJob replaces a job's mutable fields and schedule.
func (s *Store) UpdateCronJob(j CronJob) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	enabled := 0
	if j.Enabled {
		enabled = 1
	}
	res, err := s.db.Exec(`UPDATE cron_jobs SET schedule=?, prompt=?, skill=?, deliver=?, missed=?, enabled=?, next_run=? WHERE id=?`,
		j.Schedule, j.Prompt, j.Skill, j.Deliver, j.Missed, enabled, unixOrZero(j.NextRun), j.ID)
	if err != nil {
		return err
	}
	return requireRow(res)
}

// RemoveCronJob deletes a job and its run history. It reports whether the job
// existed.
func (s *Store) RemoveCronJob(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM cron_jobs WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	if _, err := tx.Exec(`DELETE FROM cron_runs WHERE job_id = ?`, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// GetCronJob fetches one job.
func (s *Store) GetCronJob(id string) (*CronJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row := s.db.QueryRow(`SELECT id,schedule,prompt,skill,deliver,missed,enabled,created_at,last_run,next_run FROM cron_jobs WHERE id = ?`, id)
	j, err := scanCronJob(row)
	if err != nil {
		return nil, err
	}
	return &j, nil
}

func scanCronJob(sc interface{ Scan(...any) error }) (CronJob, error) {
	var j CronJob
	var enabled int
	var created, last, next int64
	if err := sc.Scan(&j.ID, &j.Schedule, &j.Prompt, &j.Skill, &j.Deliver, &j.Missed, &enabled, &created, &last, &next); err != nil {
		return j, err
	}
	j.Enabled = enabled != 0
	j.CreatedAt = fromUnix(created)
	j.LastRun = fromUnix(last)
	j.NextRun = fromUnix(next)
	return j, nil
}

// ListCronJobs returns jobs ordered by creation time.
func (s *Store) ListCronJobs() ([]CronJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT id,schedule,prompt,skill,deliver,missed,enabled,created_at,last_run,next_run FROM cron_jobs ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CronJob
	for rows.Next() {
		j, err := scanCronJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// SetCronRun updates last_run/next_run after an attempt.
func (s *Store) SetCronRun(id string, lastRun, nextRun time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`UPDATE cron_jobs SET last_run = ?, next_run = ? WHERE id = ?`, lastRun.Unix(), unixOrZero(nextRun), id)
	if err != nil {
		return err
	}
	return requireRow(res)
}

// RecordCronRun stores one execution record.
func (s *Store) RecordCronRun(jobID string, started, finished time.Time, ok bool, output string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	okFlag := 0
	if ok {
		okFlag = 1
	}
	_, err := s.db.Exec(`INSERT INTO cron_runs(job_id,started_at,finished_at,ok,output) VALUES(?,?,?,?,?)`,
		jobID, started.Unix(), finished.Unix(), okFlag, output)
	return err
}

// ListCronRuns returns recent runs for a job (or all jobs when jobID is empty).
func (s *Store) ListCronRuns(jobID string, limit int) ([]CronRun, error) {
	if limit <= 0 {
		limit = 20
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows *sql.Rows
	var err error
	if jobID == "" {
		rows, err = s.db.Query(`SELECT id,job_id,started_at,finished_at,ok,output FROM cron_runs ORDER BY id DESC LIMIT ?`, limit)
	} else {
		rows, err = s.db.Query(`SELECT id,job_id,started_at,finished_at,ok,output FROM cron_runs WHERE job_id = ? ORDER BY id DESC LIMIT ?`, jobID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CronRun
	for rows.Next() {
		var r CronRun
		var ok int
		var started, finished int64
		if err := rows.Scan(&r.ID, &r.JobID, &started, &finished, &ok, &r.Output); err != nil {
			return nil, err
		}
		r.OK = ok != 0
		r.StartedAt, r.FinishedAt = fromUnix(started), fromUnix(finished)
		out = append(out, r)
	}
	return out, rows.Err()
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// ---------------------------------------------------------------------------
// Skill usage and key/value state
// ---------------------------------------------------------------------------

// RecordSkillUse logs that a skill was matched/used with an outcome.
func (s *Store) RecordSkillUse(skill, sessionID, outcome string) error {
	if outcome == "" {
		outcome = "used"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO skill_usage(skill,session_id,outcome,created_at) VALUES(?,?,?,?)`, skill, sessionID, outcome, s.unix())
	return err
}

// SkillUsageOutcomes counts outcomes per skill, e.g. {"deploy": {"used": 3, "failed": 1}}.
func (s *Store) SkillUsageOutcomes() (map[string]map[string]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT skill, outcome, COUNT(*) FROM skill_usage GROUP BY skill, outcome ORDER BY skill`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]int{}
	for rows.Next() {
		var skill, outcome string
		var n int
		if err := rows.Scan(&skill, &outcome, &n); err != nil {
			return nil, err
		}
		if out[skill] == nil {
			out[skill] = map[string]int{}
		}
		out[skill][outcome] = n
	}
	return out, rows.Err()
}

// SetKV stores a small string value.
func (s *Store) SetKV(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// GetKV reads a value; missing keys return "".
func (s *Store) GetKV(key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var v string
	err := s.db.QueryRow(`SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// DeleteKV removes a key.
func (s *Store) DeleteKV(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM kv WHERE key = ?`, key)
	return err
}

// Counts summarizes table sizes for the insights view.
type Counts struct {
	Sessions  int `json:"sessions"`
	Messages  int `json:"messages"`
	ToolCalls int `json:"tool_calls"`
	Memories  int `json:"memories"`
	CronJobs  int `json:"cron_jobs"`
}

// Counts returns table row counts.
func (s *Store) Counts() (Counts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c Counts
	for _, q := range []struct {
		dst *int
		sql string
	}{
		{&c.Sessions, `SELECT COUNT(*) FROM sessions`},
		{&c.Messages, `SELECT COUNT(*) FROM messages`},
		{&c.ToolCalls, `SELECT COUNT(*) FROM tool_calls`},
		{&c.Memories, `SELECT COUNT(*) FROM memories`},
		{&c.CronJobs, `SELECT COUNT(*) FROM cron_jobs`},
	} {
		if err := s.db.QueryRow(q.sql).Scan(q.dst); err != nil {
			return c, err
		}
	}
	return c, nil
}
