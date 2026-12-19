// Package store persists recorded sessions and interactions in SQLite.
//
// A session is one run of `afr record`. Each request that passes through the
// proxy during that run is stored as an interaction: the request, the
// response, and timing metadata.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver: no cgo, builds anywhere Go does
)

// SchemaVersion is stored in PRAGMA user_version.
const SchemaVersion = 1

// ErrNotFound is returned when a session or interaction does not exist.
var ErrNotFound = errors.New("not found")

const schemaV1 = `
CREATE TABLE sessions (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT    NOT NULL,
	started_at TEXT    NOT NULL,
	ended_at   TEXT
);

CREATE TABLE interactions (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id       INTEGER NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	seq              INTEGER NOT NULL,
	route            TEXT    NOT NULL,
	method           TEXT    NOT NULL,
	path             TEXT    NOT NULL,
	query            TEXT    NOT NULL DEFAULT '',
	upstream_url     TEXT    NOT NULL,
	request_headers  TEXT    NOT NULL,
	request_body     BLOB,
	body_hash        TEXT    NOT NULL,
	status           INTEGER NOT NULL,
	response_headers TEXT    NOT NULL,
	response_body    BLOB,
	streamed         INTEGER NOT NULL DEFAULT 0,
	error            TEXT    NOT NULL DEFAULT '',
	started_at       TEXT    NOT NULL,
	duration_ms      INTEGER NOT NULL,
	UNIQUE (session_id, seq)
);

CREATE INDEX interactions_match ON interactions (session_id, method, path, body_hash);
`

// Store is a handle to an AFR database.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the database at path and applies the schema.
func Open(path string) (*Store, error) {
	// WAL lets `afr sessions` read while `afr record` writes; busy_timeout
	// waits for locks instead of failing immediately.
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	if path == ":memory:" {
		dsn = "file::memory:?_pragma=foreign_keys(1)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// SQLite allows one writer at a time. A single connection serializes
	// writes in-process and keeps :memory: databases on one connection.
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	switch {
	case v == SchemaVersion:
		return nil
	case v > SchemaVersion:
		return fmt.Errorf("database schema v%d is newer than this afr (v%d); upgrade afr", v, SchemaVersion)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schemaV1); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// ---- sessions ----

// Session is a recorded session.
type Session struct {
	ID        int64
	Name      string
	StartedAt time.Time
	EndedAt   *time.Time // nil while recording, or if afr exited abnormally

	// Filled by ListSessions and GetSession.
	Requests     int
	Errors       int       // interactions with a transport error or status >= 400
	LastActivity time.Time // start of the last interaction, or StartedAt if none
}

// CreateSession starts a new session. An empty name gets a timestamped default.
func (s *Store) CreateSession(ctx context.Context, name string) (*Session, error) {
	now := time.Now().UTC()
	if strings.TrimSpace(name) == "" {
		name = "session-" + now.Format("20060102-150405")
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (name, started_at) VALUES (?, ?)`, name, formatTime(now))
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return &Session{ID: id, Name: name, StartedAt: now}, nil
}

// EndSession marks a session as finished.
func (s *Store) EndSession(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET ended_at = ? WHERE id = ?`, formatTime(time.Now().UTC()), id)
	return err
}

// ListSessions returns all sessions, newest first, with request counts.
func (s *Store) ListSessions(ctx context.Context) ([]Session, error) {
	return s.querySessions(ctx, "", nil)
}

// GetSession returns one session by ID.
func (s *Store) GetSession(ctx context.Context, id int64) (*Session, error) {
	out, err := s.querySessions(ctx, "WHERE s.id = ?", []any{id})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("session %d: %w", id, ErrNotFound)
	}
	return &out[0], nil
}

func (s *Store) querySessions(ctx context.Context, where string, args []any) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.id, s.name, s.started_at, s.ended_at,
		       COUNT(i.id),
		       COALESCE(SUM(CASE WHEN i.error <> '' OR i.status >= 400 THEN 1 ELSE 0 END), 0),
		       COALESCE(MAX(i.started_at), s.started_at)
		FROM sessions s
		LEFT JOIN interactions i ON i.session_id = s.id
		`+where+`
		GROUP BY s.id
		ORDER BY s.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Session
	for rows.Next() {
		var ss Session
		var started string
		var ended sql.NullString
		var last string
		if err := rows.Scan(&ss.ID, &ss.Name, &started, &ended, &ss.Requests, &ss.Errors, &last); err != nil {
			return nil, err
		}
		ss.StartedAt = parseTime(started)
		ss.LastActivity = parseTime(last)
		if ended.Valid {
			t := parseTime(ended.String)
			ss.EndedAt = &t
		}
		out = append(out, ss)
	}
	return out, rows.Err()
}

// ---- interactions ----

// Interaction is one recorded request/response exchange.
type Interaction struct {
	ID        int64
	SessionID int64
	Seq       int // order the request arrived in the session, from 1

	Route       string
	Method      string
	Path        string // path as received by the proxy, including the route prefix
	Query       string
	UpstreamURL string

	RequestHeaders http.Header
	RequestBody    []byte
	BodyHash       string

	Status          int
	ResponseHeaders http.Header
	ResponseBody    []byte
	Streamed        bool
	Error           string // transport error, if the upstream call failed

	StartedAt time.Time
	Duration  time.Duration
}

// RecordInteraction saves an interaction.
func (s *Store) RecordInteraction(ctx context.Context, ix *Interaction) error {
	reqH, err := json.Marshal(ix.RequestHeaders)
	if err != nil {
		return err
	}
	respH, err := json.Marshal(ix.ResponseHeaders)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO interactions (
			session_id, seq, route, method, path, query, upstream_url,
			request_headers, request_body, body_hash,
			status, response_headers, response_body, streamed, error,
			started_at, duration_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ix.SessionID, ix.Seq, ix.Route, ix.Method, ix.Path, ix.Query, ix.UpstreamURL,
		string(reqH), ix.RequestBody, ix.BodyHash,
		ix.Status, string(respH), ix.ResponseBody, ix.Streamed, ix.Error,
		formatTime(ix.StartedAt), ix.Duration.Milliseconds(),
	)
	if err != nil {
		return fmt.Errorf("record interaction: %w", err)
	}
	ix.ID, err = res.LastInsertId()
	return err
}

// SessionRecorder records interactions into one session.
type SessionRecorder struct {
	Store     *Store
	SessionID int64
}

// Record saves ix as part of the recorder's session.
func (r *SessionRecorder) Record(ctx context.Context, ix *Interaction) error {
	ix.SessionID = r.SessionID
	return r.Store.RecordInteraction(ctx, ix)
}

const interactionCols = `id, session_id, seq, route, method, path, query, upstream_url,
	request_headers, request_body, body_hash, status, response_headers, response_body,
	streamed, error, started_at, duration_ms`

// ListInteractions returns a session's interactions in arrival order.
func (s *Store) ListInteractions(ctx context.Context, sessionID int64) ([]Interaction, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+interactionCols+` FROM interactions WHERE session_id = ? ORDER BY seq`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Interaction
	for rows.Next() {
		ix, err := scanInteraction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ix)
	}
	return out, rows.Err()
}

// GetInteraction returns one interaction by session and sequence number.
func (s *Store) GetInteraction(ctx context.Context, sessionID int64, seq int) (*Interaction, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+interactionCols+` FROM interactions WHERE session_id = ? AND seq = ?`, sessionID, seq)
	ix, err := scanInteraction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("session %d interaction #%d: %w", sessionID, seq, ErrNotFound)
	}
	return ix, err
}

type scanner interface{ Scan(dest ...any) error }

func scanInteraction(r scanner) (*Interaction, error) {
	var ix Interaction
	var reqH, respH, started string
	var durMS int64
	err := r.Scan(&ix.ID, &ix.SessionID, &ix.Seq, &ix.Route, &ix.Method, &ix.Path, &ix.Query,
		&ix.UpstreamURL, &reqH, &ix.RequestBody, &ix.BodyHash, &ix.Status, &respH,
		&ix.ResponseBody, &ix.Streamed, &ix.Error, &started, &durMS)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(reqH), &ix.RequestHeaders); err != nil {
		return nil, fmt.Errorf("decode request headers: %w", err)
	}
	if err := json.Unmarshal([]byte(respH), &ix.ResponseHeaders); err != nil {
		return nil, fmt.Errorf("decode response headers: %w", err)
	}
	ix.StartedAt = parseTime(started)
	ix.Duration = time.Duration(durMS) * time.Millisecond
	return &ix, nil
}

// Timestamps are stored as fixed-width RFC 3339 text in UTC: readable with
// the sqlite3 CLI, and sortable as strings (time.RFC3339Nano is not, because
// it drops trailing zeros from the fraction).
const timeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTime(t time.Time) string { return t.UTC().Format(timeLayout) }

// parseTime accepts any RFC 3339 timestamp (RFC3339Nano parsing allows any
// number of fractional digits, including the fixed-width ones we write).
func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}
