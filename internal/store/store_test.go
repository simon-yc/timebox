package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestNotesFromSecondHandleSurviveStopAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	a, b := open(t, path), open(t, path)

	t0 := time.Now().Truncate(time.Millisecond)
	sess, err := a.Start("focus", 25*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !sess.EndsAt.Equal(t0.Add(25 * time.Minute)) {
		t.Errorf("EndsAt = %v, want %v", sess.EndsAt, t0.Add(25*time.Minute))
	}

	t1, t2 := t0.Add(time.Minute), t0.Add(2*time.Minute)
	for _, in := range []struct {
		body string
		at   time.Time
	}{{"first", t1}, {"second", t2}} {
		n, err := b.AddNote(in.body, in.at)
		if err != nil {
			t.Fatalf("AddNote(%q): %v", in.body, err)
		}
		if n.SessionID != sess.ID {
			t.Errorf("note session = %d, want %d", n.SessionID, sess.ID)
		}
	}

	check := func(s *Store, id int64) {
		t.Helper()
		notes, err := s.Notes(id)
		if err != nil {
			t.Fatalf("Notes: %v", err)
		}
		if len(notes) != 2 || notes[0].Body != "first" || notes[1].Body != "second" {
			t.Fatalf("notes = %+v, want [first second]", notes)
		}
		if !notes[0].CreatedAt.Equal(t1) || !notes[1].CreatedAt.Equal(t2) {
			t.Errorf("timestamps = %v, %v; want %v, %v", notes[0].CreatedAt, notes[1].CreatedAt, t1, t2)
		}
	}
	check(a, sess.ID)

	stopAt := t0.Add(3 * time.Minute)
	stopped, err := a.Stop(stopAt)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stopped.StoppedAt == nil || !stopped.StoppedAt.Equal(stopAt) {
		t.Fatalf("Stop returned StoppedAt = %v, want %v", stopped.StoppedAt, stopAt)
	}
	check(b, sess.ID)

	a.Close()
	b.Close()
	c := open(t, path)
	got, err := c.Session(sess.ID)
	if err != nil {
		t.Fatalf("Session: %v", err)
	}
	if got.StoppedAt == nil || !got.StoppedAt.Equal(stopAt) {
		t.Errorf("reopened StoppedAt = %v, want %v", got.StoppedAt, stopAt)
	}
	check(c, sess.ID)
	if latest, err := c.Latest(); err != nil || latest.ID != sess.ID || latest.StoppedAt == nil {
		t.Errorf("Latest after stop = %+v, %v; want stopped session %d", latest, err, sess.ID)
	}
}

func TestSessionLifecycleErrors(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "timebox.db"))
	now := time.Now()

	if _, err := s.AddNote("x", now); !errors.Is(err, ErrNoSession) {
		t.Errorf("AddNote with no session: err = %v, want ErrNoSession", err)
	}
	if _, err := s.Stop(now); !errors.Is(err, ErrNoActive) {
		t.Errorf("Stop with nothing active: err = %v, want ErrNoActive", err)
	}
	if _, err := s.Latest(); !errors.Is(err, ErrNoSession) {
		t.Errorf("Latest on an empty database: err = %v, want ErrNoSession", err)
	}

	first, err := s.Start("one", time.Hour, now)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.Start("two", time.Hour, now); !errors.Is(err, ErrActiveSession) {
		t.Errorf("Start while active: err = %v, want ErrActiveSession", err)
	}
	if latest, err := s.Latest(); err != nil || latest.ID != first.ID {
		t.Errorf("Latest = %+v, %v; want session %d", latest, err, first.ID)
	}
	if _, err := s.AddNote("old", now); err != nil {
		t.Fatalf("AddNote: %v", err)
	}
	if _, err := s.Stop(now); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	second, err := s.Start("two", time.Hour, now)
	if err != nil {
		t.Fatalf("Start after stop: %v", err)
	}
	if second.ID == first.ID {
		t.Fatalf("second session reused id %d", second.ID)
	}
	if _, err := s.AddNote("new", now); err != nil {
		t.Fatalf("AddNote: %v", err)
	}

	oldNotes, _ := s.Notes(first.ID)
	newNotes, _ := s.Notes(second.ID)
	if len(oldNotes) != 1 || oldNotes[0].Body != "old" {
		t.Errorf("old session notes = %+v, want [old]", oldNotes)
	}
	if len(newNotes) != 1 || newNotes[0].Body != "new" {
		t.Errorf("new session notes = %+v, want [new]", newNotes)
	}
}

func TestNotesFollowTheMostRecentSession(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "timebox.db"))
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)

	first, err := s.Start("one", time.Hour, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.Stop(t0.Add(10 * time.Minute)); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	n, err := s.AddNote("after stop", t0.Add(11*time.Minute))
	if err != nil || n.SessionID != first.ID {
		t.Fatalf("note after stop: %+v, %v; want session %d", n, err, first.ID)
	}

	second, err := s.Start("two", time.Hour, t0.Add(12*time.Minute))
	if err != nil {
		t.Fatalf("Start after stop: %v", err)
	}
	n, err = s.AddNote("after start", t0.Add(13*time.Minute))
	if err != nil || n.SessionID != second.ID {
		t.Fatalf("note after start: %+v, %v; want session %d", n, err, second.ID)
	}
	if old, _ := s.Notes(first.ID); len(old) != 1 || old[0].Body != "after stop" {
		t.Errorf("first session notes = %+v, want [after stop]", old)
	}
}

func TestStartClosesTimedUpSession(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "timebox.db"))
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)

	old, err := s.Start("old", 25*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.Start("early", time.Hour, t0.Add(25*time.Minute-time.Nanosecond)); !errors.Is(err, ErrActiveSession) {
		t.Fatalf("Start before time-up: err = %v, want ErrActiveSession", err)
	}
	if got, _ := s.Session(old.ID); got.State(t0.Add(time.Minute)) != Running {
		t.Fatalf("a rejected Start changed the running session: %+v", got)
	}

	// A late note still belongs to the timed-up session.
	late := t0.Add(40 * time.Minute)
	if got, _ := s.Latest(); got.State(late) != TimeUp {
		t.Fatalf("state at %v = %v, want TimeUp", late, got.State(late))
	}
	if n, err := s.AddNote("late", late); err != nil || n.SessionID != old.ID {
		t.Fatalf("late note: %+v, %v; want session %d", n, err, old.ID)
	}

	next, err := s.Start("next", time.Hour, late)
	if err != nil {
		t.Fatalf("Start after time-up: %v", err)
	}
	closed, err := s.Session(old.ID)
	if err != nil {
		t.Fatalf("Session: %v", err)
	}
	if closed.StoppedAt == nil || !closed.StoppedAt.Equal(old.EndsAt) {
		t.Errorf("auto-closed StoppedAt = %v, want its EndsAt %v", closed.StoppedAt, old.EndsAt)
	}
	if latest, err := s.Latest(); err != nil || latest.ID != next.ID || latest.StoppedAt != nil {
		t.Errorf("Latest = %+v, %v; want running session %d", latest, err, next.ID)
	}
	if n, err := s.AddNote("new", late); err != nil || n.SessionID != next.ID {
		t.Errorf("note after start: %+v, %v; want session %d", n, err, next.ID)
	}
}

func TestSessionState(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)
	stopped := t0.Add(time.Minute)
	run := Session{StartedAt: t0, EndsAt: t0.Add(time.Hour)}
	end := Session{StartedAt: t0, EndsAt: t0.Add(time.Hour), StoppedAt: &stopped}
	for _, c := range []struct {
		s    Session
		now  time.Time
		want State
	}{
		{run, t0, Running},
		{run, run.EndsAt.Add(-time.Nanosecond), Running},
		{run, run.EndsAt, TimeUp},
		{run, run.EndsAt.Add(time.Hour), TimeUp},
		{end, t0, Stopped},
		{end, end.EndsAt.Add(time.Hour), Stopped},
	} {
		if got := c.s.State(c.now); got != c.want {
			t.Errorf("State(%v) = %v, want %v", c.now, got, c.want)
		}
	}
}

func TestRejectsEmptyInput(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "timebox.db"))
	now := time.Now()
	if _, err := s.Start("", time.Hour, now); err == nil {
		t.Error("Start with empty name succeeded")
	}
	if _, err := s.Start("ok", time.Hour, now); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.AddNote("", now); err == nil || errors.Is(err, ErrNoSession) {
		t.Errorf("AddNote with empty body: err = %v, want a constraint error", err)
	}
}

func TestConcurrentStartCreatesOneSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	handles := []*Store{open(t, path), open(t, path), open(t, path), open(t, path)}
	errs := make(chan error, len(handles))
	for _, h := range handles {
		go func() {
			_, err := h.Start("race", time.Hour, time.Now())
			errs <- err
		}()
	}
	var ok, active int
	for range handles {
		switch err := <-errs; {
		case err == nil:
			ok++
		case errors.Is(err, ErrActiveSession):
			active++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || active != len(handles)-1 {
		t.Errorf("ok=%d active=%d, want 1 and %d", ok, active, len(handles)-1)
	}
}

func TestSessionsSince(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "timebox.db"))
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)

	// Inserted out of chronological order, with a tie on started_at, to show
	// that the result is newest first by started_at then id, not by insertion.
	var ids []int64
	for _, in := range []struct {
		name string
		at   time.Time
		stop bool
	}{
		{"late", t0.Add(2 * time.Hour), true},
		{"tie-a", t0, true},
		{"tie-b", t0, true},
		{"too old", t0.Add(-time.Nanosecond), true},
		{"active", t0.Add(3 * time.Hour), false},
	} {
		sess, err := s.Start(in.name, 25*time.Minute, in.at)
		if err != nil {
			t.Fatalf("Start(%q): %v", in.name, err)
		}
		ids = append(ids, sess.ID)
		if in.stop {
			if _, err := s.Stop(in.at.Add(time.Minute)); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		}
	}

	got, err := s.SessionsSince(t0)
	if err != nil {
		t.Fatalf("SessionsSince: %v", err)
	}
	wantNames := []string{"active", "late", "tie-b", "tie-a"}
	if len(got) != len(wantNames) {
		t.Fatalf("got %d sessions, want %d: %+v", len(got), len(wantNames), got)
	}
	for i, name := range wantNames {
		if got[i].Name != name {
			t.Errorf("sessions[%d] = %q, want %q", i, got[i].Name, name)
		}
	}
	if got[2].ID != ids[2] || got[3].ID != ids[1] {
		t.Errorf("tie order = %d, %d; want %d, %d", got[2].ID, got[3].ID, ids[2], ids[1])
	}
	if got[0].StoppedAt != nil || got[3].StoppedAt == nil {
		t.Errorf("active/stopped state wrong: %v, %v", got[0].StoppedAt, got[3].StoppedAt)
	}

	none, err := s.SessionsSince(t0.Add(24 * time.Hour))
	if err != nil || len(none) != 0 {
		t.Errorf("SessionsSince(future) = %+v, %v; want empty", none, err)
	}
}

func TestExtend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	a, b := open(t, path), open(t, path)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)

	if _, err := a.Extend(time.Minute, t0); !errors.Is(err, ErrNoActive) {
		t.Fatalf("Extend with nothing active: err = %v, want ErrNoActive", err)
	}

	sess, err := a.Start("focus", 20*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Before time-up the extension adds to the existing end (10:20 -> 10:30).
	got, err := b.Extend(10*time.Minute, t0.Add(5*time.Minute))
	if err != nil {
		t.Fatalf("Extend before time-up: %v", err)
	}
	if want := t0.Add(30 * time.Minute); got.ID != sess.ID || !got.EndsAt.Equal(want) {
		t.Errorf("before time-up: id=%d EndsAt=%v, want id=%d %v", got.ID, got.EndsAt, sess.ID, want)
	}
	if want := 30 * time.Minute; got.Planned != want {
		t.Errorf("before time-up: Planned = %v, want %v", got.Planned, want)
	}
	if latest, err := a.Latest(); err != nil || !latest.EndsAt.Equal(got.EndsAt) || latest.Planned != got.Planned {
		t.Errorf("Latest after extend = %+v, %v; want EndsAt %v", latest, err, got.EndsAt)
	}

	// After time-up the extension counts from now (ends 10:30, now 10:45 -> 10:55).
	got, err = b.Extend(10*time.Minute, t0.Add(45*time.Minute))
	if err != nil {
		t.Fatalf("Extend after time-up: %v", err)
	}
	if want := t0.Add(55 * time.Minute); !got.EndsAt.Equal(want) {
		t.Errorf("after time-up: EndsAt = %v, want %v", got.EndsAt, want)
	}
	if want := 40 * time.Minute; got.Planned != want {
		t.Errorf("after time-up: Planned = %v, want %v", got.Planned, want)
	}

	if _, err := a.Stop(t0.Add(50 * time.Minute)); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := b.Extend(time.Minute, t0.Add(51*time.Minute)); !errors.Is(err, ErrNoActive) {
		t.Errorf("Extend after stop: err = %v, want ErrNoActive", err)
	}
}

func TestPlannedIsSumOfWindows(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "timebox.db"))
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)

	sess, err := s.Start("focus", 20*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if sess.Planned != 20*time.Minute {
		t.Errorf("Start: Planned = %v, want 20m", sess.Planned)
	}

	// Time is up at 10:20; extending 10m at 10:25 ends at 10:35, but only 30m was planned.
	late := t0.Add(25 * time.Minute)
	got, err := s.Extend(10*time.Minute, late)
	if err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if want := late.Add(10 * time.Minute); !got.EndsAt.Equal(want) {
		t.Errorf("EndsAt = %v, want %v", got.EndsAt, want)
	}
	if want := 30 * time.Minute; got.Planned != want {
		t.Errorf("Planned = %v, want %v (not ends-started = %v)", got.Planned, want, got.EndsAt.Sub(got.StartedAt))
	}
	if latest, err := s.Latest(); err != nil || latest.Planned != 30*time.Minute {
		t.Errorf("Latest = %+v, %v; want Planned 30m", latest, err)
	}
}

// oldSchema is the sessions table before planned_ns existed.
const oldSchema = `
CREATE TABLE sessions (
	id         INTEGER PRIMARY KEY,
	name       TEXT NOT NULL CHECK(name <> ''),
	started_at INTEGER NOT NULL,
	ends_at    INTEGER NOT NULL,
	stopped_at INTEGER NULL
);
CREATE UNIQUE INDEX one_active_session
	ON sessions((stopped_at IS NULL)) WHERE stopped_at IS NULL;
CREATE TABLE notes (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id INTEGER NOT NULL REFERENCES sessions(id),
	created_at INTEGER NOT NULL,
	body       TEXT NOT NULL CHECK(body <> '')
);
CREATE INDEX notes_by_session ON notes(session_id, id);
`

func TestOpenMigratesOldDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)
	ends := t0.Add(35 * time.Minute)
	noteAt := t0.Add(time.Minute)

	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{oldSchema, nil},
		{`INSERT INTO sessions(name, started_at, ends_at) VALUES (?, ?, ?)`, []any{"legacy", t0.UnixNano(), ends.UnixNano()}},
		{`INSERT INTO notes(session_id, created_at, body) VALUES (1, ?, 'kept')`, []any{noteAt.UnixNano()}},
	} {
		if _, err := raw.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("seed old database: %v", err)
		}
	}
	raw.Close()

	// Opening twice proves the migration is idempotent and does not re-backfill.
	for i := range 2 {
		s, err := Open(path)
		if err != nil {
			t.Fatalf("Open #%d: %v", i+1, err)
		}
		got, err := s.Session(1)
		if err != nil {
			t.Fatalf("Session #%d: %v", i+1, err)
		}
		// The first open backfills ends-started; the second must keep what Extend added.
		want := 35 * time.Minute
		if i == 1 {
			want = 40 * time.Minute
		}
		if got.Planned != want {
			t.Errorf("open #%d: Planned = %v, want %v", i+1, got.Planned, want)
		}
		if got.Name != "legacy" || !got.StartedAt.Equal(t0) || got.StoppedAt != nil || (i == 0 && !got.EndsAt.Equal(ends)) {
			t.Errorf("open #%d: session changed: %+v", i+1, got)
		}
		notes, err := s.Notes(1)
		if err != nil || len(notes) != 1 || notes[0].Body != "kept" || !notes[0].CreatedAt.Equal(noteAt) {
			t.Errorf("open #%d: notes = %+v, %v; want [kept]", i+1, notes, err)
		}
		if i == 0 {
			// The migrated database keeps working, and new rows sum their windows.
			if _, err := s.Extend(5*time.Minute, t0.Add(time.Hour)); err != nil {
				t.Fatalf("Extend on migrated session: %v", err)
			}
			if got, _ := s.Session(1); got.Planned != 40*time.Minute {
				t.Errorf("after extend: Planned = %v, want 40m", got.Planned)
			}
		}
		s.Close()
	}
}
