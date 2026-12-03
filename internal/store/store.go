package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"modernc.org/sqlite"
)

var (
	ErrActiveSession = errors.New("a session is already running")
	ErrNoActive      = errors.New("no running or timed-up session")
	ErrNoSession     = errors.New("no session yet")
)

type Session struct {
	ID        int64
	Name      string
	StartedAt time.Time
	EndsAt    time.Time
	StoppedAt *time.Time
	// Planned is the sum of the session's timed windows: the start duration plus
	// each extension. It differs from EndsAt-StartedAt once a window is extended
	// after time-up, because the idle gap is not planned time.
	Planned time.Duration
}

// State is derived from the stored columns: a session is stopped once
// stopped_at is set, running until ends_at, and timed-up after ends_at until it
// is stopped or the next Start closes it.
type State int

const (
	Running State = iota
	TimeUp
	Stopped
)

func (s Session) State(now time.Time) State {
	switch {
	case s.StoppedAt != nil:
		return Stopped
	case now.Before(s.EndsAt):
		return Running
	}
	return TimeUp
}

type Note struct {
	ID        int64
	SessionID int64
	CreatedAt time.Time
	Body      string
}

type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL CHECK(name <> ''),
	started_at INTEGER NOT NULL,
	ends_at    INTEGER NOT NULL,
	stopped_at INTEGER NULL,
	planned_ns INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS one_active_session
	ON sessions((stopped_at IS NULL)) WHERE stopped_at IS NULL;
CREATE TABLE IF NOT EXISTS notes (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id INTEGER NOT NULL REFERENCES sessions(id),
	created_at INTEGER NOT NULL,
	body       TEXT NOT NULL CHECK(body <> '')
);
CREATE INDEX IF NOT EXISTS notes_by_session ON notes(session_id, id);
`

const sessionCols = `id, name, started_at, ends_at, stopped_at, planned_ns`

const sqliteConstraintUnique = 2067

var pathEscaper = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

func Open(path string) (*Store, error) {
	dsn := "file:" + pathEscaper.Replace(path) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	if err := addPlannedColumn(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	return &Store{db: db}, nil
}

// addPlannedColumn upgrades a sessions table created before planned_ns existed.
// Old rows are backfilled with ends_at - started_at, the best that was recorded.
// The check, the ALTER and the backfill run in one IMMEDIATE transaction, so two
// processes opening the same old database cannot both try to add the column.
func addPlannedColumn(db *sql.DB) (err error) {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			conn.ExecContext(ctx, `ROLLBACK`)
		}
	}()
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(sessions)`)
	if err != nil {
		return err
	}
	has := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		has = has || name == "planned_ns"
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !has {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN planned_ns INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE sessions SET planned_ns = ends_at - started_at`); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

// Start begins a session. A time-up session is closed at its own deadline
// first, in the same transaction, so a new block never needs a manual stop.
// A running session still blocks it.
func (s *Store) Start(name string, d time.Duration, now time.Time) (Session, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return Session{}, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(
		`UPDATE sessions SET stopped_at = ends_at WHERE stopped_at IS NULL AND ends_at <= ?`,
		now.UnixNano()); err != nil {
		return Session{}, err
	}
	sess, err := scanSession(tx.QueryRow(
		`INSERT INTO sessions(name, started_at, ends_at, planned_ns) VALUES (?, ?, ?, ?) RETURNING `+sessionCols,
		name, now.UnixNano(), now.Add(d).UnixNano(), int64(d)))
	if isUniqueViolation(err) {
		return Session{}, ErrActiveSession
	}
	if err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, err
	}
	return sess, nil
}

// Latest returns the most recent session in any state.
func (s *Store) Latest() (Session, error) {
	sess, err := scanSession(s.db.QueryRow(
		`SELECT ` + sessionCols + ` FROM sessions ORDER BY id DESC LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNoSession
	}
	return sess, err
}

// SessionsSince returns every session, active or stopped, that started at or
// after t, newest first.
func (s *Store) SessionsSince(t time.Time) ([]Session, error) {
	rows, err := s.db.Query(
		`SELECT `+sessionCols+` FROM sessions WHERE started_at >= ? ORDER BY started_at DESC, id DESC`,
		t.UnixNano())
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
		out = append(out, sess)
	}
	return out, rows.Err()
}

// AddNote attaches the note to the most recent session, running or not, so a
// note about a block that just ended still lands there until the next Start.
// It is a single INSERT ... SELECT, so finding the session and writing the note
// are atomic without a read-then-write transaction upgrade.
func (s *Store) AddNote(body string, now time.Time) (Note, error) {
	var n Note
	var created int64
	err := s.db.QueryRow(
		`INSERT INTO notes(session_id, created_at, body)
		 SELECT id, ?, ? FROM sessions ORDER BY id DESC LIMIT 1
		 RETURNING id, session_id, created_at, body`,
		now.UnixNano(), body).Scan(&n.ID, &n.SessionID, &created, &n.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return Note{}, ErrNoSession
	}
	if err != nil {
		return Note{}, err
	}
	n.CreatedAt = time.Unix(0, created).In(time.Local)
	return n, nil
}

func (s *Store) Notes(sessionID int64) ([]Note, error) {
	rows, err := s.db.Query(
		`SELECT id, session_id, created_at, body FROM notes WHERE session_id = ? ORDER BY id`,
		sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []Note
	for rows.Next() {
		var n Note
		var created int64
		if err := rows.Scan(&n.ID, &n.SessionID, &created, &n.Body); err != nil {
			return nil, err
		}
		n.CreatedAt = time.Unix(0, created).In(time.Local)
		notes = append(notes, n)
	}
	return notes, rows.Err()
}

func (s *Store) Stop(now time.Time) (Session, error) {
	sess, err := scanSession(s.db.QueryRow(
		`UPDATE sessions SET stopped_at = ? WHERE stopped_at IS NULL RETURNING `+sessionCols,
		now.UnixNano()))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNoActive
	}
	return sess, err
}

// Extend moves the deadline of the not-stopped session d later. Before time-up it
// adds to the existing end; after time-up it counts from now. Either way d is
// added to Planned. One UPDATE keeps that atomic against a concurrent stop or
// extend.
func (s *Store) Extend(d time.Duration, now time.Time) (Session, error) {
	sess, err := scanSession(s.db.QueryRow(
		`UPDATE sessions SET ends_at = max(ends_at, ?) + ?, planned_ns = planned_ns + ? WHERE stopped_at IS NULL RETURNING `+sessionCols,
		now.UnixNano(), int64(d), int64(d)))
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNoActive
	}
	return sess, err
}

func (s *Store) Session(id int64) (Session, error) {
	sess, err := scanSession(s.db.QueryRow(
		`SELECT `+sessionCols+` FROM sessions WHERE id = ?`, id))
	if err != nil {
		return Session{}, fmt.Errorf("session %d: %w", id, err)
	}
	return sess, nil
}

// scanner is the Scan method shared by *sql.Row and *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

func scanSession(row scanner) (Session, error) {
	var sess Session
	var started, ends, planned int64
	var stopped sql.NullInt64
	if err := row.Scan(&sess.ID, &sess.Name, &started, &ends, &stopped, &planned); err != nil {
		return Session{}, err
	}
	sess.Planned = time.Duration(planned)
	sess.StartedAt = time.Unix(0, started).In(time.Local)
	sess.EndsAt = time.Unix(0, ends).In(time.Local)
	if stopped.Valid {
		t := time.Unix(0, stopped.Int64).In(time.Local)
		sess.StoppedAt = &t
	}
	return sess, nil
}

func isUniqueViolation(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code() == sqliteConstraintUnique
}
