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
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver: no cgo, builds anywhere Go does

	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/redact"
)

// SchemaVersion is stored in PRAGMA user_version. It equals len(migrations).
const SchemaVersion = 3

// ErrNotFound is returned when a session or interaction does not exist.
var ErrNotFound = errors.New("not found")

// schemaV1 is the C2 schema. Never edit it: change the schema by adding a
// migration step instead.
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

// schemaV2 adds completeness tracking, the replay fingerprint and the count
// of interactions that could not be saved. It replaces the lookup index with
// one on the fingerprint (seq orders repeated identical requests).
const schemaV2 = `
ALTER TABLE interactions ADD COLUMN complete          INTEGER NOT NULL DEFAULT 1;
ALTER TABLE interactions ADD COLUMN incomplete_reason TEXT    NOT NULL DEFAULT '';
ALTER TABLE interactions ADD COLUMN fingerprint       TEXT    NOT NULL DEFAULT '';
ALTER TABLE sessions     ADD COLUMN record_failures   INTEGER NOT NULL DEFAULT 0;

UPDATE interactions SET complete = 0, incomplete_reason = 'upstream_error' WHERE error <> '';

DROP INDEX interactions_match;
CREATE INDEX interactions_fingerprint ON interactions (session_id, fingerprint, seq);
`

// schemaV3 adds stream chunk timing. A chunk is one write the upstream made
// while streaming, stored as a byte range into response_body (the bytes are
// not copied). ttfb_ms is -1 when there was no body, and for rows recorded
// before v3: nothing is backfilled.
const schemaV3 = `
CREATE TABLE stream_chunks (
	interaction_id INTEGER NOT NULL REFERENCES interactions(id) ON DELETE CASCADE,
	idx            INTEGER NOT NULL,
	offset_ms      INTEGER NOT NULL,
	byte_offset    INTEGER NOT NULL,
	byte_len       INTEGER NOT NULL,
	UNIQUE (interaction_id, idx)
);

ALTER TABLE interactions ADD COLUMN ttfb_ms INTEGER NOT NULL DEFAULT -1;
`

// migrations[i] upgrades a database from version i to version i+1.
var migrations = []func(ctx context.Context, tx *sql.Tx) error{
	func(ctx context.Context, tx *sql.Tx) error { // v0 -> v1
		_, err := tx.ExecContext(ctx, schemaV1)
		return err
	},
	migrateV1toV2,
	func(ctx context.Context, tx *sql.Tx) error { // v2 -> v3
		_, err := tx.ExecContext(ctx, schemaV3)
		return err
	},
}

func migrateV1toV2(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV2); err != nil {
		return err
	}
	// Backfill from the stored columns. v1 stored the decoded path, so it is
	// converted to its escaped form (identical for ordinary paths); queries
	// and upstream URLs are re-redacted with the current default list, which
	// gained "appid" in v2.
	rows, err := tx.QueryContext(ctx, `SELECT id, method, path, query, upstream_url, request_body FROM interactions`)
	if err != nil {
		return err
	}
	type row struct {
		id                               int64
		method, path, query, upstreamURL string
		body                             []byte
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.method, &r.path, &r.query, &r.upstreamURL, &r.body); err != nil {
			rows.Close()
			return err
		}
		all = append(all, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range all {
		path := (&url.URL{Path: r.path}).EscapedPath()
		query := match.CanonicalQuery(redact.Default.Query(r.query))
		upstream := r.upstreamURL
		if u, err := url.Parse(upstream); err == nil && u.RawQuery != "" {
			u.RawQuery = match.CanonicalQuery(redact.Default.Query(u.RawQuery))
			upstream = u.String()
		}
		fp := match.Fingerprint(r.method, path, query, r.body)
		if _, err := tx.ExecContext(ctx,
			`UPDATE interactions SET path = ?, query = ?, upstream_url = ?, fingerprint = ? WHERE id = ?`,
			path, query, upstream, fp, r.id); err != nil {
			return err
		}
	}
	return nil
}

// Store is a handle to an AFR database.
type Store struct {
	db *sql.DB
}

// Open opens (creating if needed) the database at path and applies the schema.
func Open(path string) (*Store, error) {
	db, err := openDB(path)
	if err != nil {
		return nil, err
	}
	if err := migrateTo(context.Background(), db, SchemaVersion); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func openDB(path string) (*sql.DB, error) {
	// WAL lets `afr sessions` read while `afr record` writes; busy_timeout
	// waits for locks instead of failing immediately.
	// synchronous=NORMAL does not wait for the disk on every commit: a crash of
	// afr loses nothing and the file stays valid, but a power cut or a crash of
	// the operating system can lose the last recordings.
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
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
	return db, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// migrateTo applies migration steps in order, from the database's current
// version up to target. Each step runs in its own transaction together with
// its version bump, so a failure leaves the database at the last good version.
func migrateTo(ctx context.Context, db *sql.DB, target int) error {
	var v int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if v > len(migrations) {
		return fmt.Errorf("database schema v%d is newer than this afr (v%d); upgrade afr", v, SchemaVersion)
	}
	for ; v < target; v++ {
		if err := applyStep(ctx, db, v); err != nil {
			return fmt.Errorf("migrate schema v%d to v%d: %w", v, v+1, err)
		}
	}
	return nil
}

func applyStep(ctx context.Context, db *sql.DB, from int) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := migrations[from](ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", from+1)); err != nil {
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

	// RecordFailures counts interactions that were proxied but could not be
	// saved. Non-zero means the session is missing recordings.
	RecordFailures int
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
		SELECT s.id, s.name, s.started_at, s.ended_at, s.record_failures,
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
		if err := rows.Scan(&ss.ID, &ss.Name, &started, &ended, &ss.RecordFailures, &ss.Requests, &ss.Errors, &last); err != nil {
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
	RequestBody    []byte // may be cut short; see Complete
	BodyHash       string
	// Fingerprint is the replay match key (match.Fingerprint). It is empty
	// when the request body was truncated, and lookups must never match "".
	Fingerprint string

	Status          int
	ResponseHeaders http.Header
	ResponseBody    []byte
	Streamed        bool
	Error           string // transport error, if the upstream call failed

	// Complete is false when the exchange was cut short (interrupted,
	// truncated by a size limit, or failed upstream). Replay must never
	// serve an incomplete interaction.
	Complete         bool
	IncompleteReason string

	StartedAt time.Time
	Duration  time.Duration
	// TTFBMs is the time from the request starting to the first response
	// byte, in ms; -1 when there was no body (or it was recorded before v3).
	TTFBMs int64

	// Chunks are the writes of a streamed response, in order. They tile
	// ResponseBody exactly (see ValidateChunks). Empty for non-streamed
	// responses and for streams recorded before v3. Loaded by GetInteraction
	// and Chunks only.
	Chunks []Chunk
}

// Chunk is one write of a streamed response: ResponseBody[ByteOffset :
// ByteOffset+ByteLen], written OffsetMs after the first byte of the body.
type Chunk struct {
	OffsetMs   int64
	ByteOffset int64
	ByteLen    int64
}

// ValidateChunks checks that chunks cover a body of bodyLen bytes exactly,
// in order, with no gaps, overlaps or empty chunks, and that their times
// never go backwards. No chunks at all is valid.
func ValidateChunks(chunks []Chunk, bodyLen int) error {
	if len(chunks) == 0 {
		return nil
	}
	var next, last int64
	for i, c := range chunks {
		switch {
		case c.ByteOffset != next:
			return fmt.Errorf("chunk %d starts at byte %d, want %d", i, c.ByteOffset, next)
		case c.ByteLen <= 0:
			return fmt.Errorf("chunk %d is empty", i)
		case c.OffsetMs < last || c.OffsetMs < 0:
			return fmt.Errorf("chunk %d at %d ms is earlier than the one before it", i, c.OffsetMs)
		}
		next += c.ByteLen
		last = c.OffsetMs
	}
	if next != int64(bodyLen) {
		return fmt.Errorf("chunks cover %d bytes, body has %d", next, bodyLen)
	}
	return nil
}

// RecordInteraction saves an interaction and its chunks in one transaction.
func (s *Store) RecordInteraction(ctx context.Context, ix *Interaction) error {
	reqH, err := json.Marshal(ix.RequestHeaders)
	if err != nil {
		return err
	}
	respH, err := json.Marshal(ix.ResponseHeaders)
	if err != nil {
		return err
	}
	if err := ValidateChunks(ix.Chunks, len(ix.ResponseBody)); err != nil {
		return fmt.Errorf("record interaction: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record interaction: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO interactions (
			session_id, seq, route, method, path, query, upstream_url,
			request_headers, request_body, body_hash, fingerprint,
			status, response_headers, response_body, streamed, error,
			complete, incomplete_reason, started_at, duration_ms, ttfb_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ix.SessionID, ix.Seq, ix.Route, ix.Method, ix.Path, ix.Query, ix.UpstreamURL,
		string(reqH), ix.RequestBody, ix.BodyHash, ix.Fingerprint,
		ix.Status, string(respH), ix.ResponseBody, ix.Streamed, ix.Error,
		ix.Complete, ix.IncompleteReason, formatTime(ix.StartedAt), ix.Duration.Milliseconds(), ix.TTFBMs,
	)
	if err != nil {
		return fmt.Errorf("record interaction: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	for i, c := range ix.Chunks {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO stream_chunks (interaction_id, idx, offset_ms, byte_offset, byte_len) VALUES (?, ?, ?, ?, ?)`,
			id, i, c.OffsetMs, c.ByteOffset, c.ByteLen); err != nil {
			return fmt.Errorf("record chunk %d: %w", i, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record interaction: %w", err)
	}
	ix.ID = id
	return nil
}

// Chunks returns the stream chunks of one interaction, in order.
func (s *Store) Chunks(ctx context.Context, interactionID int64) ([]Chunk, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT offset_ms, byte_offset, byte_len FROM stream_chunks WHERE interaction_id = ? ORDER BY idx`, interactionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chunk
	for rows.Next() {
		var c Chunk
		if err := rows.Scan(&c.OffsetMs, &c.ByteOffset, &c.ByteLen); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SessionRecorder records interactions into one session and counts the
// ones it fails to save.
type SessionRecorder struct {
	Store     *Store
	SessionID int64

	failures atomic.Int64
}

// Record saves ix as part of the recorder's session. On failure it counts
// the loss and tries to persist the count on the session right away, so a
// session from a process that is later killed still shows it.
func (r *SessionRecorder) Record(ctx context.Context, ix *Interaction) error {
	ix.SessionID = r.SessionID
	err := r.Store.RecordInteraction(ctx, ix)
	if err != nil {
		r.failures.Add(1)
		_, _ = r.Store.db.ExecContext(ctx,
			`UPDATE sessions SET record_failures = record_failures + 1 WHERE id = ?`, r.SessionID)
	}
	return err
}

// Failures returns how many interactions could not be saved.
func (r *SessionRecorder) Failures() int64 { return r.failures.Load() }

// End marks the session finished and stores the final failure count (the
// in-memory count is authoritative: the best-effort updates in Record can
// themselves fail).
func (r *SessionRecorder) End(ctx context.Context) error {
	_, err := r.Store.db.ExecContext(ctx,
		`UPDATE sessions SET ended_at = ?, record_failures = MAX(record_failures, ?) WHERE id = ?`,
		formatTime(time.Now().UTC()), r.Failures(), r.SessionID)
	return err
}

const interactionCols = `id, session_id, seq, route, method, path, query, upstream_url,
	request_headers, request_body, body_hash, fingerprint, status, response_headers, response_body,
	streamed, error, complete, incomplete_reason, started_at, duration_ms, ttfb_ms`

// ListInteractions returns a session's interactions in arrival order.
func (s *Store) ListInteractions(ctx context.Context, sessionID int64) ([]Interaction, error) {
	var out []Interaction
	err := s.EachInteraction(ctx, sessionID, func(ix *Interaction) error {
		out = append(out, *ix)
		return nil
	})
	return out, err
}

// EachInteraction calls fn for each of a session's interactions in arrival
// order, holding one at a time in memory. fn must not use the Store: its
// only connection is busy.
func (s *Store) EachInteraction(ctx context.Context, sessionID int64, fn func(*Interaction) error) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+interactionCols+` FROM interactions WHERE session_id = ? ORDER BY seq`, sessionID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		ix, err := scanInteraction(rows)
		if err != nil {
			return err
		}
		if err := fn(ix); err != nil {
			return err
		}
	}
	return rows.Err()
}

// GetInteraction returns one interaction by session and sequence number,
// with its chunks.
func (s *Store) GetInteraction(ctx context.Context, sessionID int64, seq int) (*Interaction, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+interactionCols+` FROM interactions WHERE session_id = ? AND seq = ?`, sessionID, seq)
	ix, err := scanInteraction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("session %d interaction #%d: %w", sessionID, seq, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	if ix.Chunks, err = s.Chunks(ctx, ix.ID); err != nil {
		return nil, err
	}
	return ix, nil
}

type scanner interface{ Scan(dest ...any) error }

func scanInteraction(r scanner) (*Interaction, error) {
	var ix Interaction
	var reqH, respH, started string
	var durMS int64
	err := r.Scan(&ix.ID, &ix.SessionID, &ix.Seq, &ix.Route, &ix.Method, &ix.Path, &ix.Query,
		&ix.UpstreamURL, &reqH, &ix.RequestBody, &ix.BodyHash, &ix.Fingerprint, &ix.Status, &respH,
		&ix.ResponseBody, &ix.Streamed, &ix.Error, &ix.Complete, &ix.IncompleteReason, &started, &durMS, &ix.TTFBMs)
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
