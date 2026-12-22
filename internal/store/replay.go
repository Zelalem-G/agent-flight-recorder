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

// InteractionByID returns one interaction, bodies included.
func (s *Store) InteractionByID(ctx context.Context, id int64) (*Interaction, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+interactionCols+` FROM interactions WHERE id = ?`, id)
	ix, err := scanInteraction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("interaction %d: %w", id, ErrNotFound)
	}
	return ix, err
}
