package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
)

// OpenReadOnly opens an existing database for reading only, as replay does.
// It never creates the file and never migrates it: a database at an older
// schema version is rejected with a message saying how to upgrade it.
// Writes through the returned Store fail.
func OpenReadOnly(path string) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// mode=ro opens the file read-only; query_only(1) also makes SQLite
	// refuse any statement that would write.
	dsn := "file:" + path + "?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	db.SetMaxOpenConns(1)
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		db.Close()
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	switch {
	case v < SchemaVersion:
		db.Close()
		return nil, fmt.Errorf("database schema v%d is older than this afr (v%d); run \"afr sessions -db %s\" once to upgrade it",
			v, SchemaVersion, path)
	case v > SchemaVersion:
		db.Close()
		return nil, fmt.Errorf("database schema v%d is newer than this afr (v%d); upgrade afr", v, SchemaVersion)
	}
	return &Store{db: db}, nil
}

// SessionsByName returns the sessions with exactly this name, newest first.
// Names are not unique.
func (s *Store) SessionsByName(ctx context.Context, name string) ([]Session, error) {
	return s.querySessions(ctx, "WHERE s.name = ?", []any{name})
}

// ReplayIndex maps each fingerprint in a session to the IDs of the
// interactions that replay may serve for it, in seq order. Only complete
// interactions with a non-empty fingerprint are included. Bodies are not
// loaded.
func (s *Store) ReplayIndex(ctx context.Context, sessionID int64) (map[string][]int64, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT fingerprint, id FROM interactions INDEXED BY interactions_fingerprint
		WHERE session_id = ? AND complete = 1 AND fingerprint <> ''
		ORDER BY fingerprint, seq`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	idx := map[string][]int64{}
	for rows.Next() {
		var fp string
		var id int64
		if err := rows.Scan(&fp, &id); err != nil {
			return nil, err
		}
		idx[fp] = append(idx[fp], id)
	}
	return idx, rows.Err()
}

// EachReplayable calls fn with the request of every interaction that replay
// may serve, in seq order, holding one body at a time in memory. Only the ID,
// method, path, query and request body are filled in. fn must not use the
// Store: its only connection is busy.
func (s *Store) EachReplayable(ctx context.Context, sessionID int64, fn func(*Interaction) error) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, method, path, query, request_body FROM interactions
		WHERE session_id = ? AND complete = 1 AND fingerprint <> '' ORDER BY seq`, sessionID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ix Interaction
		if err := rows.Scan(&ix.ID, &ix.Method, &ix.Path, &ix.Query, &ix.RequestBody); err != nil {
			return err
		}
		if err := fn(&ix); err != nil {
			return err
		}
	}
	return rows.Err()
}

// InteractionByID returns one interaction, bodies included.
func (s *Store) InteractionByID(ctx context.Context, id int64) (*Interaction, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+interactionCols+` FROM interactions WHERE id = ?`, id)
	ix, err := scanInteraction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("interaction %d: %w", id, ErrNotFound)
	}
	return ix, err
}

// Candidates are the recordings a missed request can be compared with.
type Candidates struct {
	IDs        []int64 // closest in body length first, then by seq; at most the limit
	Total      int     // how many there are before applying the limit
	Incomplete int     // recordings for the same method and path that replay never uses
}

// FindCandidates returns the replayable recordings in a session with this
// method and path. If there are more than limit, it keeps the ones whose
// request body length is closest to bodyLen. Bodies are not loaded.
func (s *Store) FindCandidates(ctx context.Context, sessionID int64, method, path string, bodyLen, limit int) (Candidates, error) {
	var c Candidates
	const usable = `complete = 1 AND fingerprint <> ''`
	err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(`+usable+`), 0), COALESCE(SUM(NOT (`+usable+`)), 0)
		FROM interactions WHERE session_id = ? AND method = ? AND path = ?`,
		sessionID, method, path).Scan(&c.Total, &c.Incomplete)
	if err != nil {
		return c, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id FROM interactions
		WHERE session_id = ? AND method = ? AND path = ? AND `+usable+`
		ORDER BY ABS(COALESCE(LENGTH(request_body), 0) - ?), seq LIMIT ?`,
		sessionID, method, path, bodyLen, limit)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return c, err
		}
		c.IDs = append(c.IDs, id)
	}
	return c, rows.Err()
}

// RecordedRequest returns the seq, query and body of one recorded request,
// without loading its response.
func (s *Store) RecordedRequest(ctx context.Context, id int64) (seq int, query string, body []byte, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT seq, query, request_body FROM interactions WHERE id = ?`, id).Scan(&seq, &query, &body)
	return seq, query, body, err
}

// OutlineRow is an interaction without its headers and bodies.
type OutlineRow struct {
	ID         int64
	Seq        int
	DurationMs int64
}

// Outline lists a session's interactions in seq order without loading them.
func (s *Store) Outline(ctx context.Context, sessionID int64) ([]OutlineRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, seq, duration_ms FROM interactions WHERE session_id = ? ORDER BY seq`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutlineRow
	for rows.Next() {
		var r OutlineRow
		if err := rows.Scan(&r.ID, &r.Seq, &r.DurationMs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
