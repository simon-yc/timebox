package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNoRunning   = errors.New("no running or timed-up window")
	ErrNoTask      = errors.New("no task yet")
	ErrUnknownTask = errors.New("unknown task")
	// ErrRunning is returned when a new window cannot open because one is still
	// running. The error is a *RunningError that names the task that holds it.
	ErrRunning = errors.New("a window is already running")
)

type RunningError struct{ Task Task }

func (e *RunningError) Error() string {
	return fmt.Sprintf("#%d %q is still running", e.Task.ID, e.Task.Name)
}
func (e *RunningError) Is(target error) bool { return target == ErrRunning }

// Task is a named piece of work. Its time is the sum of its windows, so work
// can be split across idle gaps and interleaved with other tasks.
type Task struct {
	ID   int64
	Name string
	// Total is the sum of the task's window lengths. A running window counts in
	// full, and a window stopped early counts only the time that elapsed.
	Total time.Duration
	// LastActive is when the task's latest window started.
	LastActive time.Time
}

// Window is one timed block of work on a task.
type Window struct {
	ID        int64
	TaskID    int64
	StartedAt time.Time
	EndsAt    time.Time
	StoppedAt *time.Time
	// Planned is the sum of the window's timed parts: the start or extend
	// duration plus each extension. It differs from EndsAt-StartedAt once the
	// window is extended after time-up, because the idle gap is not planned time.
	Planned time.Duration
}

// State is derived from the stored columns: a window is stopped once stopped_at
// is set, running until ends_at, and timed-up after ends_at until it is stopped
// or the next Start or Extend closes it.
type State int

const (
	Running State = iota
	TimeUp
	Stopped
)

func (w Window) State(now time.Time) State {
	switch {
	case w.StoppedAt != nil:
		return Stopped
	case now.Before(w.EndsAt):
		return Running
	}
	return TimeUp
}

type Note struct {
	ID        int64
	TaskID    int64
	CreatedAt time.Time
	Body      string
}

type Store struct{ db *sql.DB }

const schemaVersion = 2

const schema = `
CREATE TABLE tasks (
	id   INTEGER PRIMARY KEY,
	name TEXT NOT NULL CHECK(name <> '')
);
CREATE TABLE windows (
	id         INTEGER PRIMARY KEY,
	task_id    INTEGER NOT NULL REFERENCES tasks(id),
	started_at INTEGER NOT NULL,
	ends_at    INTEGER NOT NULL,
	stopped_at INTEGER NULL,
	planned_ns INTEGER NOT NULL
);
CREATE UNIQUE INDEX one_open_window
	ON windows((stopped_at IS NULL)) WHERE stopped_at IS NULL;
CREATE INDEX windows_by_task ON windows(task_id, started_at);
CREATE TABLE notes (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	task_id    INTEGER NOT NULL REFERENCES tasks(id),
	created_at INTEGER NOT NULL,
	body       TEXT NOT NULL CHECK(body <> '')
);
CREATE INDEX notes_by_task ON notes(task_id, id);
`

// upgradeV1 moves the sessions and notes tables of the first two schema
// versions into schema. Each session becomes a task with one window, and ids
// carry over. %s is the planned_ns expression: the column itself where
// version 1 had it, else the recorded span.
const upgradeV1 = `
ALTER TABLE sessions RENAME TO old_sessions;
ALTER TABLE notes RENAME TO old_notes;
` + schema + `
INSERT INTO tasks(id, name) SELECT id, name FROM old_sessions;
INSERT INTO windows(id, task_id, started_at, ends_at, stopped_at, planned_ns)
	SELECT id, id, started_at, ends_at, stopped_at, %s FROM old_sessions ORDER BY id;
INSERT INTO notes(id, task_id, created_at, body)
	SELECT id, session_id, created_at, body FROM old_notes ORDER BY id;
DROP TABLE old_notes;
DROP TABLE old_sessions;
`

const windowCols = `id, task_id, started_at, ends_at, stopped_at, planned_ns`

// taskSelect needs a WHERE and a GROUP BY t.id. A window's length is its
// planned time, or less when it was stopped before it ran out.
const taskSelect = `
SELECT t.id, t.name,
	SUM(min(w.planned_ns, coalesce(w.stopped_at - w.started_at, w.planned_ns))),
	MAX(w.started_at)
FROM tasks t JOIN windows w ON w.task_id = t.id `

var pathEscaper = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

// Open opens the database at path, creating or upgrading it to the current
// schema. _txlock=immediate makes every transaction take the write lock up
// front, so a read inside one never has to upgrade it and fail with BUSY.
func Open(path string) (*Store, error) {
	dsn := "file:" + pathEscaper.Replace(path) +
		"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := migrate(db, path); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return &Store{db: db}, nil
}

// runner is the part of *sql.DB and *sql.Tx the queries below share.
type runner interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// migrate brings the database to schemaVersion in one transaction. The version
// is checked again inside it, so of two processes opening the same old database
// one migrates and the other finds nothing to do.
func migrate(db *sql.DB, path string) error {
	if v, err := userVersion(db); err != nil || v >= schemaVersion {
		return err
	}
	if old, err := hasTable(db, "sessions"); err != nil {
		return err
	} else if old {
		if err := backup(db, path+".pre-v2.bak"); err != nil {
			return fmt.Errorf("back up before upgrade: %w", err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if v, err := userVersion(tx); err != nil || v >= schemaVersion {
		return err
	}
	old, err := hasTable(tx, "sessions")
	if err != nil {
		return err
	}
	if !old {
		_, err = tx.Exec(schema)
	} else {
		var planned int
		if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('sessions') WHERE name = 'planned_ns'`).Scan(&planned); err != nil {
			return err
		}
		expr := "ends_at - started_at"
		if planned > 0 {
			expr = "planned_ns"
		}
		_, err = tx.Exec(fmt.Sprintf(upgradeV1, expr))
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func userVersion(q runner) (v int, err error) {
	err = q.QueryRow(`PRAGMA user_version`).Scan(&v)
	return v, err
}

func hasTable(q runner, name string) (has bool, err error) {
	err = q.QueryRow(`SELECT count(*) > 0 FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&has)
	return has, err
}

// backup writes a full copy of the database to dst unless dst exists. The copy
// is made under a temporary name and linked into place, so a crash never leaves
// a half-written backup behind and two openers cannot both write it. An upgrade
// starts only after dst exists, so the backup always holds the old data.
func backup(db *sql.DB, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".tmp*")
	if err != nil {
		return err
	}
	f.Close()
	defer os.Remove(f.Name())
	if _, err := db.Exec(`VACUUM INTO '` + strings.ReplaceAll(f.Name(), "'", "''") + `'`); err != nil {
		return err
	}
	if err := os.Link(f.Name(), dst); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// update runs fn in one transaction, committed when fn succeeds.
func (s *Store) update(fn func(tx *sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Start creates a task and opens its first window. A time-up window is closed
// at its own deadline first, so a new task never needs a manual stop. A running
// window still blocks it.
func (s *Store) Start(name string, d time.Duration, now time.Time) (t Task, w Window, err error) {
	err = s.update(func(tx *sql.Tx) error {
		if err := freeSlot(tx, now); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO tasks(name) VALUES (?)`, name)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if w, err = insertWindow(tx, id, d, now); err != nil {
			return err
		}
		t, err = task(tx, id)
		return err
	})
	return t, w, err
}

// Extend adds d of time to the task with taskID, or to the current task when
// taskID is nil. If that task holds the open window, the window's deadline moves
// d later: before time-up it adds to the existing end, after time-up it counts
// from now. Otherwise a new window opens for the task, which first closes a
// time-up window and is refused while another window is still running.
func (s *Store) Extend(d time.Duration, now time.Time, taskID *int64) (t Task, w Window, err error) {
	err = s.update(func(tx *sql.Tx) error {
		cur, err := currentWindow(tx)
		if err != nil && !errors.Is(err, ErrNoTask) {
			return err
		}
		target := cur.TaskID
		switch {
		case taskID != nil:
			target = *taskID
		case err != nil:
			return err
		}
		if _, err := task(tx, target); err != nil {
			return err
		}
		if cur.TaskID == target && cur.StoppedAt == nil && cur.EndsAt.After(now) {
			w, err = scanWindow(tx.QueryRow(
				`UPDATE windows SET ends_at = ends_at + ?, planned_ns = planned_ns + ? WHERE id = ? RETURNING `+windowCols,
				int64(d), int64(d), cur.ID))
		} else if err = freeSlot(tx, now); err == nil {
			w, err = insertWindow(tx, target, d, now)
		}
		if err != nil {
			return err
		}
		t, err = task(tx, target)
		return err
	})
	return t, w, err
}

// Stop ends the open window at now. A time-up window that was never closed
// counts as open.
func (s *Store) Stop(now time.Time) (t Task, w Window, err error) {
	err = s.update(func(tx *sql.Tx) error {
		var err error
		w, err = scanWindow(tx.QueryRow(
			`UPDATE windows SET stopped_at = ? WHERE stopped_at IS NULL RETURNING `+windowCols, now.UnixNano()))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoRunning
		}
		if err != nil {
			return err
		}
		t, err = task(tx, w.TaskID)
		return err
	})
	return t, w, err
}

// freeSlot makes room for a new window: it closes a time-up window at its own
// deadline and reports ErrRunning if a window is still running.
func freeSlot(tx *sql.Tx, now time.Time) error {
	if _, err := tx.Exec(
		`UPDATE windows SET stopped_at = ends_at WHERE stopped_at IS NULL AND ends_at <= ?`, now.UnixNano()); err != nil {
		return err
	}
	var id int64
	err := tx.QueryRow(`SELECT task_id FROM windows WHERE stopped_at IS NULL`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	t, err := task(tx, id)
	if err != nil {
		return err
	}
	return &RunningError{Task: t}
}

func insertWindow(tx *sql.Tx, taskID int64, d time.Duration, now time.Time) (Window, error) {
	return scanWindow(tx.QueryRow(
		`INSERT INTO windows(task_id, started_at, ends_at, planned_ns) VALUES (?, ?, ?, ?) RETURNING `+windowCols,
		taskID, now.UnixNano(), now.Add(d).UnixNano(), int64(d)))
}

// Current returns the most recent window and its task. The task is the one
// notes go to and the default for Extend.
func (s *Store) Current() (Task, Window, error) {
	w, err := currentWindow(s.db)
	if err != nil {
		return Task{}, Window{}, err
	}
	t, err := task(s.db, w.TaskID)
	return t, w, err
}

func currentWindow(q runner) (Window, error) {
	w, err := scanWindow(q.QueryRow(`SELECT ` + windowCols + ` FROM windows ORDER BY id DESC LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return Window{}, ErrNoTask
	}
	return w, err
}

func (s *Store) Window(id int64) (Window, error) {
	w, err := scanWindow(s.db.QueryRow(`SELECT `+windowCols+` FROM windows WHERE id = ?`, id))
	if err != nil {
		return Window{}, fmt.Errorf("window %d: %w", id, err)
	}
	return w, nil
}

func (s *Store) Task(id int64) (Task, error) { return task(s.db, id) }

func task(q runner, id int64) (Task, error) {
	t, err := scanTask(q.QueryRow(taskSelect+`WHERE t.id = ? GROUP BY t.id`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrUnknownTask
	}
	return t, err
}

// TasksSince returns every task with a window that started at or after t, most
// recently active first. Totals cover all of a task's windows, not only those
// since t.
func (s *Store) TasksSince(t time.Time) ([]Task, error) {
	rows, err := s.db.Query(
		taskSelect+`WHERE t.id IN (SELECT task_id FROM windows WHERE started_at >= ?)
		 GROUP BY t.id ORDER BY MAX(w.started_at) DESC, t.id DESC`, t.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		task, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, task)
	}
	return out, rows.Err()
}

// AddNote attaches the note to the current task, whatever state its window is
// in, so a note about a block that just ended still lands there. It is a single
// INSERT ... SELECT, so finding the task and writing the note are atomic.
func (s *Store) AddNote(body string, now time.Time) (Note, error) {
	var n Note
	var created int64
	err := s.db.QueryRow(
		`INSERT INTO notes(task_id, created_at, body)
		 SELECT task_id, ?, ? FROM windows ORDER BY id DESC LIMIT 1
		 RETURNING id, task_id, created_at, body`,
		now.UnixNano(), body).Scan(&n.ID, &n.TaskID, &created, &n.Body)
	if errors.Is(err, sql.ErrNoRows) {
		return Note{}, ErrNoTask
	}
	if err != nil {
		return Note{}, err
	}
	n.CreatedAt = time.Unix(0, created).In(time.Local)
	return n, nil
}

func (s *Store) Notes(taskID int64) ([]Note, error) {
	rows, err := s.db.Query(
		`SELECT id, task_id, created_at, body FROM notes WHERE task_id = ? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []Note
	for rows.Next() {
		var n Note
		var created int64
		if err := rows.Scan(&n.ID, &n.TaskID, &created, &n.Body); err != nil {
			return nil, err
		}
		n.CreatedAt = time.Unix(0, created).In(time.Local)
		notes = append(notes, n)
	}
	return notes, rows.Err()
}

// scanner is the Scan method shared by *sql.Row and *sql.Rows.
type scanner interface{ Scan(dest ...any) error }

func scanTask(row scanner) (Task, error) {
	var t Task
	var total, last int64
	if err := row.Scan(&t.ID, &t.Name, &total, &last); err != nil {
		return Task{}, err
	}
	t.Total = time.Duration(total)
	t.LastActive = time.Unix(0, last).In(time.Local)
	return t, nil
}

func scanWindow(row scanner) (Window, error) {
	var w Window
	var started, ends, planned int64
	var stopped sql.NullInt64
	if err := row.Scan(&w.ID, &w.TaskID, &started, &ends, &stopped, &planned); err != nil {
		return Window{}, err
	}
	w.Planned = time.Duration(planned)
	w.StartedAt = time.Unix(0, started).In(time.Local)
	w.EndsAt = time.Unix(0, ends).In(time.Local)
	if stopped.Valid {
		t := time.Unix(0, stopped.Int64).In(time.Local)
		w.StoppedAt = &t
	}
	return w, nil
}
