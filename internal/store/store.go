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
	// ErrRunning is returned when Start is asked to resume a task whose window is
	// already running. The error is a *RunningError that names the task.
	ErrRunning = errors.New("the task is already running")
)

type RunningError struct{ Task Task }

func (e *RunningError) Error() string {
	return fmt.Sprintf("#%d %q is already running", e.Task.ID, e.Task.Name)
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
	// Today is set only by Recent: the length, by the same rule as Total, of the
	// task's windows that started at or after Recent's since.
	Today time.Duration
	// Worked is set only by TasksSince: the part of the task's windows that
	// falls between its since and now.
	Worked time.Duration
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

// Length is the time the window counts toward its task: its planned time, or
// less when it was stopped before it ran out. It is the rule windowLen applies.
func (w Window) Length() time.Duration {
	if w.StoppedAt != nil {
		return min(w.Planned, w.StoppedAt.Sub(w.StartedAt))
	}
	return w.Planned
}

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

// Store owns the clock: every write reads it inside its transaction, after the
// write lock is held, so the times in the database follow commit order.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Option configures Open.
type Option func(*Store)

// WithClock replaces time.Now as the store's clock.
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

const schemaVersion = 3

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
// carry over. A stopped_at before its started_at, which a backwards clock step
// could record, is raised to started_at (max is NULL for an open session). %s
// is the planned_ns expression: the column itself where version 1 had it, else
// the recorded span.
const upgradeV1 = `
ALTER TABLE sessions RENAME TO old_sessions;
ALTER TABLE notes RENAME TO old_notes;
` + schema + `
INSERT INTO tasks(id, name) SELECT id, name FROM old_sessions;
INSERT INTO windows(id, task_id, started_at, ends_at, stopped_at, planned_ns)
	SELECT id, id, started_at, ends_at, max(started_at, stopped_at), %s FROM old_sessions ORDER BY id;
INSERT INTO notes(id, task_id, created_at, body)
	SELECT id, session_id, created_at, body FROM old_notes ORDER BY id;
DROP TABLE old_notes;
DROP TABLE old_sessions;
`

// plannedV1 is a version 1 session's planned time as a window's. A session
// stopped before its ends_at kept only the part of planned_ns that had elapsed,
// so extending it after time-up leaves no idle gap in the window's length.
const plannedV1 = `CASE WHEN stopped_at < ends_at THEN max(0, planned_ns - (ends_at - stopped_at)) ELSE planned_ns END`

// repairWindows makes every window obey the rules its length assumes: it never
// stops before it starts, and its length ends where it ends, with no idle gap
// inside. A version 1 session extended after time-up kept its first block and
// the gap in one row, and builds before version 3 wrote a stopped_at before
// started_at when the clock stepped back. Such a window keeps its length and
// end, and its start moves up to meet them, so the time sits in its last block.
const repairWindows = `
UPDATE windows SET stopped_at = started_at WHERE stopped_at < started_at;
UPDATE windows SET started_at = coalesce(min(stopped_at, ends_at), ends_at) - planned_ns
	WHERE coalesce(min(stopped_at, ends_at), ends_at) - started_at > planned_ns;
`

const windowCols = `id, task_id, started_at, ends_at, stopped_at, planned_ns`

// windowLen is a window's length: its planned time, or less when it was stopped
// before it ran out.
const windowLen = `min(w.planned_ns, coalesce(w.stopped_at - w.started_at, w.planned_ns))`

const taskCols = `t.id, t.name, SUM(` + windowLen + `), MAX(w.started_at)`
const taskFrom = ` FROM tasks t JOIN windows w ON w.task_id = t.id `

// taskSelect needs a WHERE and a GROUP BY t.id.
const taskSelect = `SELECT ` + taskCols + taskFrom

var pathEscaper = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

// Open opens the database at path, creating or upgrading it to the current
// schema. _txlock=immediate makes every transaction take the write lock up
// front, so a read inside one never has to upgrade it and fail with BUSY.
func Open(path string, opts ...Option) (*Store, error) {
	dsn := "file:" + pathEscaper.Replace(filepath.Clean(path)) +
		"?_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if err := migrate(db, path); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	s := &Store{db: db, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// runner is the part of *sql.DB and *sql.Tx the queries below share.
type runner interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// migrate brings the database to schemaVersion in one transaction. The version
// is checked again inside it, so of two processes opening the same old database
// one migrates and the other finds nothing to do. The transaction holds the
// write lock from its start. An old database is backed up only after every
// migration statement has succeeded and before the commit, so a failed upgrade
// leaves neither a changed database nor a backup, and the backup, written from
// another connection, holds the committed data the upgrade started from.
func migrate(db *sql.DB, path string) error {
	if v, err := userVersion(db); err != nil || v >= schemaVersion {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if v, err := userVersion(tx); err != nil || v >= schemaVersion {
		return err
	}
	tasks, err := hasTable(tx, "tasks")
	if err != nil {
		return err
	}
	windows, err := hasTable(tx, "windows")
	if err != nil {
		return err
	}
	old, err := hasTable(tx, "sessions")
	if err != nil {
		return err
	}
	backupTag := ""
	switch {
	case tasks && windows: // current tables with a lost version, as after a restore
	case !old:
		_, err = tx.Exec(schema)
	default:
		backupTag = "pre-v2"
		var planned int
		if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('sessions') WHERE name = 'planned_ns'`).Scan(&planned); err != nil {
			return err
		}
		expr := "ends_at - started_at"
		if planned > 0 {
			expr = plannedV1
		}
		_, err = tx.Exec(fmt.Sprintf(upgradeV1, expr))
	}
	if err != nil {
		return err
	}
	repaired, err := repair(tx)
	if err != nil {
		return err
	}
	if repaired && backupTag == "" {
		backupTag = "pre-v3"
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return err
	}
	if backupTag != "" {
		if err := backup(db, path, backupTag); err != nil {
			return fmt.Errorf("back up before upgrade: %w", err)
		}
	}
	return tx.Commit()
}

// repair runs repairWindows and reports whether it changed a row.
func repair(tx *sql.Tx) (bool, error) {
	var before int
	if err := tx.QueryRow(`SELECT total_changes()`).Scan(&before); err != nil {
		return false, err
	}
	if _, err := tx.Exec(repairWindows); err != nil {
		return false, err
	}
	var after int
	err := tx.QueryRow(`SELECT total_changes()`).Scan(&after)
	return after > before, err
}

func userVersion(q runner) (v int, err error) {
	err = q.QueryRow(`PRAGMA user_version`).Scan(&v)
	return v, err
}

func hasTable(q runner, name string) (has bool, err error) {
	err = q.QueryRow(`SELECT count(*) > 0 FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&has)
	return has, err
}

// backup writes a full copy of the database next to it as <path>.<tag>.bak, or
// as <path>.<tag>.<unix-seconds>.bak when that name is taken, or with -2, -3,
// ... after the seconds, so it never overwrites a backup and a taken name never
// fails it. The copy is made under a temporary name and linked into place, so a
// crash never leaves a half-written backup behind. Temporary files that an
// earlier crash left are removed first, which is safe because the caller holds
// the write lock that every migration needs. db must be a different connection
// from the caller's transaction: it still sees the data from before it.
func backup(db *sql.DB, path, tag string) error {
	tmpPrefix := filepath.Base(path) + "." + tag + ".bak.tmp"
	dir := filepath.Dir(path)
	left, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range left {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	f, err := os.CreateTemp(dir, tmpPrefix+"*")
	if err != nil {
		return err
	}
	f.Close()
	defer os.Remove(f.Name())
	if _, err := db.Exec(`VACUUM INTO '` + strings.ReplaceAll(f.Name(), "'", "''") + `'`); err != nil {
		return err
	}
	unix := time.Now().Unix()
	for i := 0; ; i++ {
		dst := path + "." + tag + ".bak"
		switch {
		case i == 1:
			dst = fmt.Sprintf("%s.%s.%d.bak", path, tag, unix)
		case i > 1:
			dst = fmt.Sprintf("%s.%s.%d-%d.bak", path, tag, unix, i)
		}
		if err := os.Link(f.Name(), dst); !errors.Is(err, os.ErrExist) {
			return err
		}
	}
}

func (s *Store) Close() error { return s.db.Close() }

// update runs fn in one transaction, committed when fn succeeds. The
// transaction holds the write lock from Begin, so the now it hands fn is read
// after every earlier commit and no window ends before it starts.
func (s *Store) update(fn func(tx *sql.Tx, now time.Time) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx, s.now()); err != nil {
		return err
	}
	return tx.Commit()
}

// Switched is the running window that Start stopped to make room for its own.
// Task.Total already counts the stop.
type Switched struct {
	Task   Task
	Window Window
}

// Start opens a window of d on the task with taskID, or on a new task
// named name when taskID is nil. A time-up window is closed at its own deadline
// first. A window still running on another task is stopped as
// switched, all in the one transaction, so switching leaves one window open
// whichever way it fails. Resuming the task whose window is running is refused
// with a *RunningError and changes nothing.
func (s *Store) Start(name string, taskID *int64, d time.Duration) (t Task, w Window, switched *Switched, err error) {
	err = s.update(func(tx *sql.Tx, now time.Time) error {
		if taskID != nil {
			if _, err := task(tx, *taskID); err != nil {
				return err
			}
		}
		closed, ok, err := closeOpen(tx, now)
		if err != nil {
			return err
		}
		if ok && closed.EndsAt.After(now) { // it was running, not timed up
			ct, err := task(tx, closed.TaskID)
			if err != nil {
				return err
			}
			if taskID != nil && closed.TaskID == *taskID {
				return &RunningError{Task: ct} // the rollback undoes the stop
			}
			switched = &Switched{Task: ct, Window: closed}
		}
		var id int64
		if taskID != nil {
			id = *taskID
		} else {
			res, err := tx.Exec(`INSERT INTO tasks(name) VALUES (?)`, name)
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
		}
		if w, err = insertWindow(tx, id, d, now); err != nil {
			return err
		}
		t, err = task(tx, id)
		return err
	})
	return t, w, switched, err
}

// Extend adds d of time to the current task. If its window is running, the
// window's deadline moves d later. Otherwise a new window opens for the task,
// after closing a time-up window at its own deadline.
func (s *Store) Extend(d time.Duration) (t Task, w Window, err error) {
	err = s.update(func(tx *sql.Tx, now time.Time) error {
		cur, err := currentWindow(tx)
		if err != nil {
			return err
		}
		if cur.State(now) == Running {
			w, err = scanWindow(tx.QueryRow(
				`UPDATE windows SET ends_at = ends_at + ?, planned_ns = planned_ns + ? WHERE id = ? RETURNING `+windowCols,
				int64(d), int64(d), cur.ID))
		} else if _, _, err = closeOpen(tx, now); err == nil {
			w, err = insertWindow(tx, cur.TaskID, d, now)
		}
		if err != nil {
			return err
		}
		t, err = task(tx, cur.TaskID)
		return err
	})
	return t, w, err
}

// Stop ends the open window. A time-up window that was never closed
// counts as open. A clock stepped back before the window started stops it at
// its start, so its length is 0, never negative.
func (s *Store) Stop() (t Task, w Window, err error) {
	err = s.update(func(tx *sql.Tx, now time.Time) error {
		var err error
		w, err = scanWindow(tx.QueryRow(
			`UPDATE windows SET stopped_at = max(started_at, ?) WHERE stopped_at IS NULL RETURNING `+windowCols, now.UnixNano()))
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

// closeOpen closes the open window, if there is one, at now, or at its deadline
// when that has passed. ok reports whether there was one. Like Stop, it never
// stops a window before it started, so a clock stepped back leaves length 0.
func closeOpen(tx *sql.Tx, now time.Time) (w Window, ok bool, err error) {
	w, err = scanWindow(tx.QueryRow(
		`UPDATE windows SET stopped_at = max(started_at, min(ends_at, ?)) WHERE stopped_at IS NULL RETURNING `+windowCols, now.UnixNano()))
	if errors.Is(err, sql.ErrNoRows) {
		return Window{}, false, nil
	}
	return w, err == nil, err
}

func insertWindow(tx *sql.Tx, taskID int64, d time.Duration, now time.Time) (Window, error) {
	return scanWindow(tx.QueryRow(
		`INSERT INTO windows(task_id, started_at, ends_at, planned_ns) VALUES (?, ?, ?, ?) RETURNING `+windowCols,
		taskID, now.UnixNano(), now.Add(d).UnixNano(), int64(d)))
}

// Current returns the most recent window and its task. The task is the one
// notes go to and the one Extend adds to.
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

// Windows returns the task's windows in start order.
func (s *Store) Windows(taskID int64) ([]Window, error) {
	rows, err := s.db.Query(
		`SELECT `+windowCols+` FROM windows WHERE task_id = ? ORDER BY started_at, id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Window
	for rows.Next() {
		w, err := scanWindow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) Task(id int64) (Task, error) { return task(s.db, id) }

func task(q runner, id int64) (Task, error) {
	t, err := scanTask(q.QueryRow(taskSelect+`WHERE t.id = ? GROUP BY t.id`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, ErrUnknownTask
	}
	return t, err
}

// TasksSince returns every task with a window that overlaps since..now, most
// recently active first. Worked is the time inside since..now: each window
// counts from its start to the end of its length, clipped to that span, so a
// running window counts only what has elapsed. Total covers all windows.
func (s *Store) TasksSince(since, now time.Time) ([]Task, error) {
	const end = `(w.started_at + ` + windowLen + `)`
	rows, err := s.db.Query(
		`SELECT `+taskCols+`, SUM(max(0, min(`+end+`, ?2) - max(w.started_at, ?1)))`+taskFrom+`
		 GROUP BY t.id HAVING MAX(`+end+` > ?1 OR w.started_at >= ?1)
		 ORDER BY MAX(w.started_at) DESC, t.id DESC`, since.UnixNano(), now.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var worked int64
		task, err := scanTask(rows, &worked)
		if err != nil {
			return nil, err
		}
		task.Worked = time.Duration(worked)
		out = append(out, task)
	}
	return out, rows.Err()
}

// Recent returns up to n tasks, most recently active first, with Today set from
// the windows that started at or after since.
func (s *Store) Recent(n int, since time.Time) ([]Task, error) {
	rows, err := s.db.Query(
		`SELECT `+taskCols+`, SUM(CASE WHEN w.started_at >= ? THEN `+windowLen+` ELSE 0 END)`+taskFrom+`
		 GROUP BY t.id ORDER BY MAX(w.started_at) DESC, t.id DESC LIMIT ?`, since.UnixNano(), n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var today int64
		task, err := scanTask(rows, &today)
		if err != nil {
			return nil, err
		}
		task.Today = time.Duration(today)
		out = append(out, task)
	}
	return out, rows.Err()
}

// AddNote attaches the note to the current task, whatever state its window is
// in, so a note about a block that just ended still lands there. It is a single
// INSERT ... SELECT, so finding the task and writing the note are atomic.
func (s *Store) AddNote(body string) (n Note, err error) {
	err = s.update(func(tx *sql.Tx, now time.Time) error {
		var created int64
		err := tx.QueryRow(
			`INSERT INTO notes(task_id, created_at, body)
			 SELECT task_id, ?, ? FROM windows ORDER BY id DESC LIMIT 1
			 RETURNING id, task_id, created_at, body`,
			now.UnixNano(), body).Scan(&n.ID, &n.TaskID, &created, &n.Body)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoTask
		}
		n.CreatedAt = time.Unix(0, created).In(time.Local)
		return err
	})
	if err != nil {
		return Note{}, err
	}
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

// scanTask reads the taskCols columns, then any extra columns into more.
func scanTask(row scanner, more ...any) (Task, error) {
	var t Task
	var total, last int64
	if err := row.Scan(append([]any{&t.ID, &t.Name, &total, &last}, more...)...); err != nil {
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
