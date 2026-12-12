package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

var ErrNotFound = errors.New("not found")

type Notification struct {
	ID            string `json:"id"`
	Source        string `json:"source"`
	Level         string `json:"level"`
	Title         string `json:"title"`
	Body          string `json:"body"`
	SessionID     string `json:"session_id"`
	Channel       string `json:"channel"`
	ExternalMsgID string `json:"external_msg_id"`
	Status        string `json:"status"`
	Error         string `json:"error"`
	CreatedAt     int64  `json:"created_at"`
}

type Ask struct {
	ID            string   `json:"id"`
	Source        string   `json:"source"`
	Prompt        string   `json:"prompt"`
	Options       []string `json:"options"`
	TimeoutSec    int64    `json:"timeout_sec"`
	Channel       string   `json:"channel"`
	ExternalMsgID string   `json:"external_msg_id"`
	Status        string   `json:"status"`
	ReplyChoice   string   `json:"reply_choice"`
	ReplyText     string   `json:"reply_text"`
	RepliedBy     string   `json:"replied_by"`
	CreatedAt     int64    `json:"created_at"`
	AnsweredAt    int64    `json:"answered_at"`
}

type Session struct {
	ID           string `json:"id"`
	Agent        string `json:"agent"`
	ExternalID   string `json:"external_id"`
	Project      string `json:"project"`
	Workdir      string `json:"workdir"`
	Title        string `json:"title"`
	CreatedAt    int64  `json:"created_at"`
	LastActiveAt int64  `json:"last_active_at"`
}

type Run struct {
	ID            string `json:"id"`
	SessionID     string `json:"session_id"`
	Prompt        string `json:"prompt"`
	Sandbox       string `json:"sandbox"`
	Status        string `json:"status"`
	OutputSummary string `json:"output_summary"`
	Error         string `json:"error"`
	StartedAt     int64  `json:"started_at"`
	FinishedAt    int64  `json:"finished_at"`
}

type ChatState struct {
	ChatID          string `json:"chat_id"`
	ActiveProject   string `json:"active_project"`
	ActiveSessionID string `json:"active_session_id"`
	DefaultSandbox  string `json:"default_sandbox"`
	UpdatedAt       int64  `json:"updated_at"`
	Profile         string `json:"profile"`
	Model           string `json:"model"`
	Effort          string `json:"effort"`
	FastMode        string `json:"fast_mode"`
}

type MessageLink struct {
	Channel       string `json:"channel"`
	ExternalMsgID string `json:"external_msg_id"`
	Kind          string `json:"kind"`
	TargetID      string `json:"target_id"`
	CreatedAt     int64  `json:"created_at"`
}

type InboxMessage struct {
	ID           string `json:"id"`
	Agent        string `json:"agent"`
	Channel      string `json:"channel"`
	ChatID       string `json:"chat_id"`
	Sender       string `json:"sender"`
	Text         string `json:"text"`
	ReplyToMsgID string `json:"reply_to_msg_id"`
	Status       string `json:"status"`
	CreatedAt    int64  `json:"created_at"`
	AckedAt      int64  `json:"acked_at"`
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
PRAGMA journal_mode=WAL;
PRAGMA busy_timeout=5000;
PRAGMA foreign_keys=ON;
CREATE TABLE IF NOT EXISTS notifications (
 id TEXT PRIMARY KEY, source TEXT NOT NULL, level TEXT NOT NULL,
 title TEXT NOT NULL, body TEXT NOT NULL, session_id TEXT NOT NULL,
 channel TEXT NOT NULL, external_msg_id TEXT NOT NULL, status TEXT NOT NULL,
 error TEXT NOT NULL, created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS asks (
 id TEXT PRIMARY KEY, source TEXT NOT NULL, prompt TEXT NOT NULL,
 options_json TEXT NOT NULL, timeout_sec INTEGER NOT NULL, channel TEXT NOT NULL,
 external_msg_id TEXT NOT NULL, status TEXT NOT NULL, reply_choice TEXT NOT NULL,
 reply_text TEXT NOT NULL, replied_by TEXT NOT NULL, created_at INTEGER NOT NULL,
 answered_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
 id TEXT PRIMARY KEY, agent TEXT NOT NULL, external_id TEXT NOT NULL,
 project TEXT NOT NULL, workdir TEXT NOT NULL, title TEXT NOT NULL,
 created_at INTEGER NOT NULL, last_active_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS runs (
 id TEXT PRIMARY KEY, session_id TEXT NOT NULL, prompt TEXT NOT NULL,
 sandbox TEXT NOT NULL, status TEXT NOT NULL, output_summary TEXT NOT NULL,
 error TEXT NOT NULL, started_at INTEGER NOT NULL, finished_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS chat_state (
 chat_id TEXT PRIMARY KEY, active_project TEXT NOT NULL, active_session_id TEXT NOT NULL,
 default_sandbox TEXT NOT NULL, updated_at INTEGER NOT NULL,
 profile TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '', effort TEXT NOT NULL DEFAULT '', fast_mode TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS message_links (
 channel TEXT NOT NULL, external_msg_id TEXT NOT NULL, kind TEXT NOT NULL,
 target_id TEXT NOT NULL, created_at INTEGER NOT NULL,
 PRIMARY KEY (channel, external_msg_id)
);
CREATE TABLE IF NOT EXISTS inbox_messages (
 id TEXT PRIMARY KEY, agent TEXT NOT NULL, channel TEXT NOT NULL,
 chat_id TEXT NOT NULL, sender TEXT NOT NULL, text TEXT NOT NULL,
 reply_to_msg_id TEXT NOT NULL, status TEXT NOT NULL,
 created_at INTEGER NOT NULL, acked_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbox_agent_status ON inbox_messages(agent, status, created_at);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	rows, err := db.Query(`PRAGMA table_info(chat_state)`)
	if err != nil {
		db.Close()
		return nil, err
	}
	columns := make(map[string]bool)
	for rows.Next() {
		var index, notNull, primaryKey int
		var name, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&index, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			db.Close()
			return nil, err
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		db.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		db.Close()
		return nil, err
	}
	for _, column := range []string{"profile", "model", "effort", "fast_mode"} {
		if columns[column] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE chat_state ADD COLUMN ` + column + ` TEXT NOT NULL DEFAULT ''`); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) CreateNotification(n Notification) error {
	_, err := s.db.Exec(`INSERT INTO notifications VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		n.ID, n.Source, n.Level, n.Title, n.Body, n.SessionID, n.Channel, n.ExternalMsgID, n.Status, n.Error, n.CreatedAt)
	return err
}

func (s *Store) UpdateNotificationDelivery(id, status, externalMsgID, errMsg string) error {
	_, err := s.db.Exec(`UPDATE notifications SET status=?, external_msg_id=?, error=? WHERE id=?`, status, externalMsgID, errMsg, id)
	return err
}

func (s *Store) ListNotifications(limit int) ([]Notification, error) {
	rows, err := s.db.Query(`SELECT * FROM notifications ORDER BY created_at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Notification, 0)
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.Source, &n.Level, &n.Title, &n.Body, &n.SessionID, &n.Channel, &n.ExternalMsgID, &n.Status, &n.Error, &n.CreatedAt); err != nil {
			return nil, err
		}
		items = append(items, n)
	}
	return items, rows.Err()
}

func (s *Store) FindNotificationByExternalMsgID(channel, externalMsgID string) (Notification, error) {
	var n Notification
	err := s.db.QueryRow(`SELECT * FROM notifications WHERE channel=? AND external_msg_id=? ORDER BY created_at DESC, rowid DESC LIMIT 1`, channel, externalMsgID).Scan(
		&n.ID, &n.Source, &n.Level, &n.Title, &n.Body, &n.SessionID, &n.Channel, &n.ExternalMsgID, &n.Status, &n.Error, &n.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Notification{}, ErrNotFound
	}
	return n, err
}

func (s *Store) CreateAsk(a Ask) error {
	options, _ := json.Marshal(a.Options)
	_, err := s.db.Exec(`INSERT INTO asks VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Source, a.Prompt, string(options), a.TimeoutSec, a.Channel, a.ExternalMsgID, a.Status,
		a.ReplyChoice, a.ReplyText, a.RepliedBy, a.CreatedAt, a.AnsweredAt)
	return err
}

func (s *Store) SetAskMessage(id, externalMsgID string) error {
	_, err := s.db.Exec(`UPDATE asks SET external_msg_id=? WHERE id=?`, externalMsgID, id)
	return err
}

func (s *Store) ResolveAsk(id, status, choice, text, repliedBy string, answeredAt int64) (bool, error) {
	result, err := s.db.Exec(`UPDATE asks SET status=?, reply_choice=?, reply_text=?, replied_by=?, answered_at=? WHERE id=? AND status='pending'`,
		status, choice, text, repliedBy, answeredAt, id)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	return count == 1, err
}

func (s *Store) GetAsk(id string) (Ask, error) {
	var a Ask
	var options string
	err := s.db.QueryRow(`SELECT * FROM asks WHERE id=?`, id).Scan(
		&a.ID, &a.Source, &a.Prompt, &options, &a.TimeoutSec, &a.Channel, &a.ExternalMsgID,
		&a.Status, &a.ReplyChoice, &a.ReplyText, &a.RepliedBy, &a.CreatedAt, &a.AnsweredAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Ask{}, ErrNotFound
	}
	if err != nil {
		return Ask{}, err
	}
	if err := json.Unmarshal([]byte(options), &a.Options); err != nil {
		return Ask{}, err
	}
	return a, nil
}

func (s *Store) ListPendingAsks() ([]Ask, error) {
	rows, err := s.db.Query(`SELECT * FROM asks WHERE status='pending' ORDER BY created_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Ask, 0)
	for rows.Next() {
		var a Ask
		var options string
		if err := rows.Scan(&a.ID, &a.Source, &a.Prompt, &options, &a.TimeoutSec, &a.Channel, &a.ExternalMsgID,
			&a.Status, &a.ReplyChoice, &a.ReplyText, &a.RepliedBy, &a.CreatedAt, &a.AnsweredAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(options), &a.Options); err != nil {
			return nil, err
		}
		items = append(items, a)
	}
	return items, rows.Err()
}

func (s *Store) CreateSession(v Session) error {
	_, err := s.db.Exec(`INSERT INTO sessions VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		v.ID, v.Agent, v.ExternalID, v.Project, v.Workdir, v.Title, v.CreatedAt, v.LastActiveAt)
	return err
}

func (s *Store) GetSession(id string) (Session, error) {
	var v Session
	err := s.db.QueryRow(`SELECT * FROM sessions WHERE id=?`, id).Scan(
		&v.ID, &v.Agent, &v.ExternalID, &v.Project, &v.Workdir, &v.Title, &v.CreatedAt, &v.LastActiveAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return v, err
}

func (s *Store) FindSessionByExternalID(externalID string) (Session, error) {
	var v Session
	err := s.db.QueryRow(`SELECT * FROM sessions WHERE external_id=? ORDER BY last_active_at DESC, rowid DESC LIMIT 1`, externalID).Scan(
		&v.ID, &v.Agent, &v.ExternalID, &v.Project, &v.Workdir, &v.Title, &v.CreatedAt, &v.LastActiveAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return v, err
}

func (s *Store) UpdateSessionExternalID(id, externalID string, activeAt int64) error {
	_, err := s.db.Exec(`UPDATE sessions SET external_id=?, last_active_at=? WHERE id=?`, externalID, activeAt, id)
	return err
}

func (s *Store) TouchSession(id string, activeAt int64) error {
	_, err := s.db.Exec(`UPDATE sessions SET last_active_at=? WHERE id=?`, activeAt, id)
	return err
}

func (s *Store) ListSessions(limit int) ([]Session, error) {
	rows, err := s.db.Query(`SELECT * FROM sessions ORDER BY last_active_at DESC, rowid DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Session, 0)
	for rows.Next() {
		var v Session
		if err := rows.Scan(&v.ID, &v.Agent, &v.ExternalID, &v.Project, &v.Workdir, &v.Title, &v.CreatedAt, &v.LastActiveAt); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}

func (s *Store) CreateRun(v Run) error {
	_, err := s.db.Exec(`INSERT INTO runs VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.ID, v.SessionID, v.Prompt, v.Sandbox, v.Status, v.OutputSummary, v.Error, v.StartedAt, v.FinishedAt)
	return err
}

func (s *Store) FinishRun(id, status, summary, errMsg string, finishedAt int64) error {
	_, err := s.db.Exec(`UPDATE runs SET status=?, output_summary=?, error=?, finished_at=? WHERE id=?`, status, summary, errMsg, finishedAt, id)
	return err
}

func (s *Store) ListRunningRuns() ([]Run, error) {
	rows, err := s.db.Query(`SELECT * FROM runs WHERE status='running' ORDER BY started_at, rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Run, 0)
	for rows.Next() {
		var v Run
		if err := rows.Scan(&v.ID, &v.SessionID, &v.Prompt, &v.Sandbox, &v.Status, &v.OutputSummary, &v.Error, &v.StartedAt, &v.FinishedAt); err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}

func (s *Store) GetChatState(chatID string) (ChatState, error) {
	var v ChatState
	err := s.db.QueryRow(`SELECT chat_id, active_project, active_session_id, default_sandbox, updated_at, profile, model, effort, fast_mode FROM chat_state WHERE chat_id=?`, chatID).Scan(
		&v.ChatID, &v.ActiveProject, &v.ActiveSessionID, &v.DefaultSandbox, &v.UpdatedAt, &v.Profile, &v.Model, &v.Effort, &v.FastMode)
	if errors.Is(err, sql.ErrNoRows) {
		return ChatState{}, ErrNotFound
	}
	return v, err
}

func (s *Store) UpsertChatState(v ChatState) error {
	_, err := s.db.Exec(`INSERT INTO chat_state (chat_id, active_project, active_session_id, default_sandbox, updated_at, profile, model, effort, fast_mode) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(chat_id) DO UPDATE SET active_project=excluded.active_project,
 active_session_id=excluded.active_session_id, default_sandbox=excluded.default_sandbox, updated_at=excluded.updated_at,
 profile=excluded.profile, model=excluded.model, effort=excluded.effort, fast_mode=excluded.fast_mode`,
		v.ChatID, v.ActiveProject, v.ActiveSessionID, v.DefaultSandbox, v.UpdatedAt, v.Profile, v.Model, v.Effort, v.FastMode)
	return err
}

func (s *Store) PutMessageLink(v MessageLink) error {
	_, err := s.db.Exec(`INSERT INTO message_links VALUES (?, ?, ?, ?, ?)
ON CONFLICT(channel, external_msg_id) DO UPDATE SET kind=excluded.kind, target_id=excluded.target_id, created_at=excluded.created_at`,
		v.Channel, v.ExternalMsgID, v.Kind, v.TargetID, v.CreatedAt)
	return err
}

func (s *Store) GetMessageLink(channel, externalMsgID string) (MessageLink, error) {
	var v MessageLink
	err := s.db.QueryRow(`SELECT * FROM message_links WHERE channel=? AND external_msg_id=?`, channel, externalMsgID).Scan(
		&v.Channel, &v.ExternalMsgID, &v.Kind, &v.TargetID, &v.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageLink{}, ErrNotFound
	}
	return v, err
}

func (s *Store) CreateInboxMessage(m InboxMessage) error {
	_, err := s.db.Exec(`INSERT INTO inbox_messages VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.Agent, m.Channel, m.ChatID, m.Sender, m.Text, m.ReplyToMsgID, m.Status, m.CreatedAt, m.AckedAt)
	return err
}

func (s *Store) ListInboxMessages(agent string, includeAcked bool, limit int) ([]InboxMessage, error) {
	query := `SELECT id, agent, channel, chat_id, sender, text, reply_to_msg_id, status, created_at, acked_at FROM inbox_messages WHERE agent=? AND status='pending' ORDER BY created_at ASC, rowid ASC LIMIT ?`
	if includeAcked {
		query = `SELECT id, agent, channel, chat_id, sender, text, reply_to_msg_id, status, created_at, acked_at FROM inbox_messages WHERE agent=? ORDER BY created_at DESC, rowid DESC LIMIT ?`
	}
	rows, err := s.db.Query(query, agent, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]InboxMessage, 0)
	for rows.Next() {
		var m InboxMessage
		if err := rows.Scan(&m.ID, &m.Agent, &m.Channel, &m.ChatID, &m.Sender, &m.Text, &m.ReplyToMsgID, &m.Status, &m.CreatedAt, &m.AckedAt); err != nil {
			return nil, err
		}
		items = append(items, m)
	}
	return items, rows.Err()
}

func (s *Store) AckInboxMessages(agent string, ids []string, ackedAt int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var total int64
	for _, id := range ids {
		result, err := tx.Exec(`UPDATE inbox_messages SET status='acked', acked_at=? WHERE agent=? AND status='pending' AND id=?`, ackedAt, agent, id)
		if err != nil {
			return 0, err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return 0, err
		}
		total += affected
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return total, nil
}

func (s *Store) ClearPendingInbox(agent string, ackedAt int64) (int64, error) {
	result, err := s.db.Exec(`UPDATE inbox_messages SET status='acked', acked_at=? WHERE agent=? AND status='pending'`, ackedAt, agent)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *Store) CountPendingInbox(agent string) (int, error) {
	var count int
	if agent == "" {
		err := s.db.QueryRow(`SELECT COUNT(*) FROM inbox_messages WHERE status='pending'`).Scan(&count)
		return count, err
	}
	err := s.db.QueryRow(`SELECT COUNT(*) FROM inbox_messages WHERE agent=? AND status='pending'`, agent).Scan(&count)
	return count, err
}

func (s *Store) RecoverInterrupted(now int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE runs SET status='failed', error='interrupted by restart', finished_at=? WHERE status='running'`, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE asks SET status='timeout', answered_at=? WHERE status='pending' AND created_at + timeout_sec <= ?`, now, now); err != nil {
		return err
	}
	return tx.Commit()
}
