package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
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

func tempStore(t *testing.T) *Store { return open(t, filepath.Join(t.TempDir(), "timebox.db")) }

var t0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)

func TestNotesFromSecondHandleSurviveStopAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	a, b := open(t, path), open(t, path)

	t0 := time.Now().Truncate(time.Millisecond)
	task, win, err := a.Start("focus", 25*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !win.EndsAt.Equal(t0.Add(25*time.Minute)) || win.TaskID != task.ID {
		t.Errorf("window = %+v, want ends %v for task %d", win, t0.Add(25*time.Minute), task.ID)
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
		if n.TaskID != task.ID {
			t.Errorf("note task = %d, want %d", n.TaskID, task.ID)
		}
	}

	check := func(s *Store) {
		t.Helper()
		notes, err := s.Notes(task.ID)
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
	check(a)

	stopAt := t0.Add(3 * time.Minute)
	_, stopped, err := a.Stop(stopAt)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stopped.StoppedAt == nil || !stopped.StoppedAt.Equal(stopAt) {
		t.Fatalf("Stop returned StoppedAt = %v, want %v", stopped.StoppedAt, stopAt)
	}
	check(b)

	a.Close()
	b.Close()
	c := open(t, path)
	got, err := c.Window(win.ID)
	if err != nil {
		t.Fatalf("Window: %v", err)
	}
	if got.StoppedAt == nil || !got.StoppedAt.Equal(stopAt) {
		t.Errorf("reopened StoppedAt = %v, want %v", got.StoppedAt, stopAt)
	}
	check(c)
	if cur, w, err := c.Current(); err != nil || cur.ID != task.ID || w.StoppedAt == nil {
		t.Errorf("Current after stop = %+v %+v, %v; want stopped window of task %d", cur, w, err, task.ID)
	}
}

func TestLifecycleErrors(t *testing.T) {
	s := tempStore(t)
	now := time.Now()

	if _, err := s.AddNote("x", now); !errors.Is(err, ErrNoTask) {
		t.Errorf("AddNote with no task: err = %v, want ErrNoTask", err)
	}
	if _, _, err := s.Stop(now); !errors.Is(err, ErrNoRunning) {
		t.Errorf("Stop with nothing open: err = %v, want ErrNoRunning", err)
	}
	if _, _, err := s.Current(); !errors.Is(err, ErrNoTask) {
		t.Errorf("Current on an empty database: err = %v, want ErrNoTask", err)
	}
	if _, _, err := s.Extend(time.Minute, now, nil); !errors.Is(err, ErrNoTask) {
		t.Errorf("Extend with no task: err = %v, want ErrNoTask", err)
	}
	if _, _, err := s.Extend(time.Minute, now, ptr(1)); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("Extend of unknown task: err = %v, want ErrUnknownTask", err)
	}

	first, _, err := s.Start("one", time.Hour, now)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, _, err = s.Start("two", time.Hour, now)
	var running *RunningError
	if !errors.Is(err, ErrRunning) || !errors.As(err, &running) || running.Task.ID != first.ID || running.Task.Name != "one" {
		t.Errorf("Start while running: err = %v, want ErrRunning naming task %d", err, first.ID)
	}
	if _, _, err := s.Extend(time.Minute, now, ptr(99)); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("Extend of unknown task: err = %v, want ErrUnknownTask", err)
	}
	if cur, _, err := s.Current(); err != nil || cur.ID != first.ID {
		t.Errorf("Current = %+v, %v; want task %d", cur, err, first.ID)
	}
	if tasks, _ := s.TasksSince(time.Time{}); len(tasks) != 1 {
		t.Errorf("a refused Start left %d tasks, want 1", len(tasks))
	}
}

func ptr(n int64) *int64 { return &n }

func TestRejectsEmptyInput(t *testing.T) {
	s := tempStore(t)
	now := time.Now()
	if _, _, err := s.Start("", time.Hour, now); err == nil {
		t.Error("Start with empty name succeeded")
	}
	if tasks, _ := s.TasksSince(time.Time{}); len(tasks) != 0 {
		t.Errorf("a refused Start left tasks: %+v", tasks)
	}
	if _, _, err := s.Start("ok", time.Hour, now); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.AddNote("", now); err == nil || errors.Is(err, ErrNoTask) {
		t.Errorf("AddNote with empty body: err = %v, want a constraint error", err)
	}
}

func TestWindowState(t *testing.T) {
	stopped := t0.Add(time.Minute)
	run := Window{StartedAt: t0, EndsAt: t0.Add(time.Hour)}
	end := Window{StartedAt: t0, EndsAt: t0.Add(time.Hour), StoppedAt: &stopped}
	for _, c := range []struct {
		w    Window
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
		if got := c.w.State(c.now); got != c.want {
			t.Errorf("State(%v) = %v, want %v", c.now, got, c.want)
		}
	}
}

func TestStartClosesTimeUpWindow(t *testing.T) {
	s := tempStore(t)

	old, oldWin, err := s.Start("old", 25*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, _, err := s.Start("early", time.Hour, t0.Add(25*time.Minute-time.Nanosecond)); !errors.Is(err, ErrRunning) {
		t.Fatalf("Start before time-up: err = %v, want ErrRunning", err)
	}
	if got, _ := s.Window(oldWin.ID); got.State(t0.Add(time.Minute)) != Running {
		t.Fatalf("a rejected Start changed the running window: %+v", got)
	}

	// A late note still belongs to the timed-up task.
	late := t0.Add(40 * time.Minute)
	if _, w, _ := s.Current(); w.State(late) != TimeUp {
		t.Fatalf("state at %v = %v, want TimeUp", late, w.State(late))
	}
	if n, err := s.AddNote("late", late); err != nil || n.TaskID != old.ID {
		t.Fatalf("late note: %+v, %v; want task %d", n, err, old.ID)
	}

	next, nextWin, err := s.Start("next", time.Hour, late)
	if err != nil {
		t.Fatalf("Start after time-up: %v", err)
	}
	closed, err := s.Window(oldWin.ID)
	if err != nil {
		t.Fatalf("Window: %v", err)
	}
	if closed.StoppedAt == nil || !closed.StoppedAt.Equal(oldWin.EndsAt) {
		t.Errorf("auto-closed StoppedAt = %v, want its EndsAt %v", closed.StoppedAt, oldWin.EndsAt)
	}
	if cur, w, err := s.Current(); err != nil || cur.ID != next.ID || w.ID != nextWin.ID || w.StoppedAt != nil {
		t.Errorf("Current = %+v %+v, %v; want running window of task %d", cur, w, err, next.ID)
	}
	if n, err := s.AddNote("new", late); err != nil || n.TaskID != next.ID {
		t.Errorf("note after start: %+v, %v; want task %d", n, err, next.ID)
	}
	if got, _ := s.Task(old.ID); got.Total != 25*time.Minute {
		t.Errorf("old task total = %v, want 25m (the idle gap is not counted)", got.Total)
	}
}

func TestConcurrentStartCreatesOneTask(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	handles := []*Store{open(t, path), open(t, path), open(t, path), open(t, path)}
	errs := make(chan error, len(handles))
	for _, h := range handles {
		go func() {
			_, _, err := h.Start("race", time.Hour, time.Now())
			errs <- err
		}()
	}
	var ok, running int
	for range handles {
		switch err := <-errs; {
		case err == nil:
			ok++
		case errors.Is(err, ErrRunning):
			running++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || running != len(handles)-1 {
		t.Errorf("ok=%d running=%d, want 1 and %d", ok, running, len(handles)-1)
	}
	if tasks, _ := handles[0].TasksSince(time.Time{}); len(tasks) != 1 {
		t.Errorf("%d tasks, want 1", len(tasks))
	}
}

func TestExtendCurrentWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	a, b := open(t, path), open(t, path)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)

	task, win, err := a.Start("focus", 20*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Before time-up the extension adds to the existing end (10:20 -> 10:30).
	gotTask, got, err := b.Extend(10*time.Minute, t0.Add(5*time.Minute), nil)
	if err != nil {
		t.Fatalf("Extend before time-up: %v", err)
	}
	if want := t0.Add(30 * time.Minute); got.ID != win.ID || !got.EndsAt.Equal(want) || got.Planned != 30*time.Minute {
		t.Errorf("before time-up: %+v, want window %d ending %v planned 30m", got, win.ID, want)
	}
	if gotTask.ID != task.ID || gotTask.Total != 30*time.Minute {
		t.Errorf("before time-up: task %+v, want id %d total 30m", gotTask, task.ID)
	}
	if _, w, err := a.Current(); err != nil || !w.EndsAt.Equal(got.EndsAt) || w.Planned != got.Planned {
		t.Errorf("Current after extend = %+v, %v; want EndsAt %v", w, err, got.EndsAt)
	}

	// After time-up the timed-up window closes at its deadline and the extension
	// opens a new window counting from now (10:45 -> 10:55), so the idle gap
	// between 10:30 and 10:45 never sits inside a window.
	gotTask, got, err = b.Extend(10*time.Minute, t0.Add(45*time.Minute), ptr(task.ID))
	if err != nil {
		t.Fatalf("Extend after time-up: %v", err)
	}
	if want := t0.Add(55 * time.Minute); got.ID == win.ID || !got.EndsAt.Equal(want) || got.Planned != 10*time.Minute {
		t.Errorf("after time-up: %+v, want a new window ending %v planned 10m", got, want)
	}
	if gotTask.Total != 40*time.Minute {
		t.Errorf("after time-up: total = %v, want 40m", gotTask.Total)
	}

	// Stopping 5m into the new window counts 30m + 5m, not the idle gap.
	stopped, _, err := a.Stop(t0.Add(50 * time.Minute))
	if err != nil || stopped.Total != 35*time.Minute {
		t.Fatalf("Stop = %+v, %v; want total 35m", stopped, err)
	}
	// With the window stopped, extending the same task opens a new window.
	_, again, err := b.Extend(time.Minute, t0.Add(51*time.Minute), nil)
	if err != nil || again.ID == win.ID || again.TaskID != task.ID || again.Planned != time.Minute {
		t.Errorf("Extend after stop = %+v, %v; want a new 1m window for task %d", again, err, task.ID)
	}
}

func TestSwitchingBetweenTasks(t *testing.T) {
	s := tempStore(t)
	sec := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Second) }

	a, _, err := s.Start("A", time.Second, sec(0))
	if err != nil {
		t.Fatalf("Start A: %v", err)
	}
	// A is time-up at 1s and closed by the next Start; B is time-up at 11s.
	b, _, err := s.Start("B", time.Second, sec(10))
	if err != nil {
		t.Fatalf("Start B: %v", err)
	}
	if cur, _, _ := s.Current(); cur.ID != b.ID {
		t.Fatalf("current = %d, want B (%d)", cur.ID, b.ID)
	}

	// Extending A (not the most recent task) while B is only time-up switches back to A.
	gotA, w, err := s.Extend(2*time.Second, sec(20), &a.ID)
	if err != nil {
		t.Fatalf("Extend A: %v", err)
	}
	if gotA.ID != a.ID || gotA.Total != 3*time.Second || w.TaskID != a.ID || w.Planned != 2*time.Second || !w.EndsAt.Equal(sec(22)) {
		t.Errorf("Extend A = %+v %+v; want task A, total 3s, a new 2s window ending 22s", gotA, w)
	}
	if cur, _, _ := s.Current(); cur.ID != a.ID {
		t.Fatalf("current = %d, want A (%d)", cur.ID, a.ID)
	}
	if bw, _ := s.Task(b.ID); bw.Total != time.Second {
		t.Errorf("B total = %v, want 1s", bw.Total)
	}

	// Notes follow the current task, and B's window was closed at its deadline.
	if n, err := s.AddNote("back on A", sec(21)); err != nil || n.TaskID != a.ID {
		t.Fatalf("note: %+v, %v; want task A", n, err)
	}
	if notes, _ := s.Notes(b.ID); len(notes) != 0 {
		t.Errorf("B notes = %+v, want none", notes)
	}

	tasks, err := s.TasksSince(t0)
	if err != nil || len(tasks) != 2 || tasks[0].ID != a.ID || tasks[1].ID != b.ID {
		t.Fatalf("TasksSince = %+v, %v; want A then B", tasks, err)
	}
	if tasks[0].Total != 3*time.Second || !tasks[0].LastActive.Equal(sec(20)) || tasks[1].Total != time.Second || !tasks[1].LastActive.Equal(sec(10)) {
		t.Errorf("tasks = %+v", tasks)
	}

	// B cannot take the slot while A's window is running.
	_, _, err = s.Extend(time.Second, sec(21), &b.ID)
	var running *RunningError
	if !errors.As(err, &running) || running.Task.ID != a.ID {
		t.Errorf("Extend B while A runs: err = %v, want ErrRunning naming A", err)
	}
	// Once A's window is time-up, B can.
	if _, w, err := s.Extend(time.Second, sec(30), &b.ID); err != nil || w.TaskID != b.ID {
		t.Errorf("Extend B after A is time-up: %+v, %v", w, err)
	}
	if aw, _ := s.Task(a.ID); aw.Total != 3*time.Second {
		t.Errorf("A total = %v, want 3s after its window was closed at the deadline", aw.Total)
	}
}

func TestEarlyStopCountsElapsedTime(t *testing.T) {
	s := tempStore(t)
	task, _, err := s.Start("early", time.Hour, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got, _ := s.Task(task.ID); got.Total != time.Hour {
		t.Errorf("running total = %v, want the full planned 1h", got.Total)
	}
	stopped, _, err := s.Stop(t0.Add(10 * time.Minute))
	if err != nil || stopped.Total != 10*time.Minute {
		t.Errorf("Stop = %+v, %v; want total 10m", stopped, err)
	}
	// A second window adds on top of the first.
	if _, _, err := s.Extend(20*time.Minute, t0.Add(30*time.Minute), nil); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if got, _ := s.Task(task.ID); got.Total != 30*time.Minute {
		t.Errorf("total = %v, want 30m", got.Total)
	}
	if got, _, _ := s.Stop(t0.Add(32 * time.Minute)); got.Total != 12*time.Minute {
		t.Errorf("total after second early stop = %v, want 12m", got.Total)
	}
}

func TestTasksSince(t *testing.T) {
	s := tempStore(t)

	// Started out of chronological order with a tie on started_at, to show the
	// result is most recently active first, then by id, not by insertion.
	ids := map[string]int64{}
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
		task, _, err := s.Start(in.name, 25*time.Minute, in.at)
		if err != nil {
			t.Fatalf("Start(%q): %v", in.name, err)
		}
		ids[in.name] = task.ID
		if in.stop {
			if _, _, err := s.Stop(in.at.Add(time.Minute)); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		}
	}

	got, err := s.TasksSince(t0)
	if err != nil {
		t.Fatalf("TasksSince: %v", err)
	}
	wantNames := []string{"active", "late", "tie-b", "tie-a"}
	if len(got) != len(wantNames) {
		t.Fatalf("got %d tasks, want %d: %+v", len(got), len(wantNames), got)
	}
	for i, name := range wantNames {
		if got[i].Name != name || got[i].ID != ids[name] {
			t.Errorf("tasks[%d] = %q (#%d), want %q (#%d)", i, got[i].Name, got[i].ID, name, ids[name])
		}
	}

	// A task with an old window and a new one is listed once, with both counted.
	if _, _, err := s.Stop(t0.Add(3*time.Hour + time.Minute)); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, _, err := s.Extend(10*time.Minute, t0.Add(5*time.Hour), ptr(ids["too old"])); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	got, _ = s.TasksSince(t0)
	if len(got) != 5 || got[0].Name != "too old" || got[0].Total != time.Minute+10*time.Minute {
		t.Errorf("after switching back: %+v", got)
	}

	none, err := s.TasksSince(t0.Add(24 * time.Hour))
	if err != nil || len(none) != 0 {
		t.Errorf("TasksSince(future) = %+v, %v; want empty", none, err)
	}
}

// seedV1 builds a database in the first two schema versions: sessions and notes,
// with planned_ns only when withPlanned. It holds three sessions (ids 1, 2, 4):
//
//	1: planned 30m, extended after time-up so it spans 45m, stopped at its end
//	2: stopped after 5m of 25m
//	4: still open, 20m planned
func seedV1(t *testing.T, path string, withPlanned bool) {
	t.Helper()
	cols, marks := "", ""
	if withPlanned {
		cols, marks = ", planned_ns", ", ?"
	}
	ddl := `CREATE TABLE sessions (
		id         INTEGER PRIMARY KEY,
		name       TEXT NOT NULL CHECK(name <> ''),
		started_at INTEGER NOT NULL,
		ends_at    INTEGER NOT NULL,
		stopped_at INTEGER NULL`
	if withPlanned {
		ddl += `,
		planned_ns INTEGER NOT NULL`
	}
	ddl += `);
	CREATE UNIQUE INDEX one_active_session ON sessions((stopped_at IS NULL)) WHERE stopped_at IS NULL;
	CREATE TABLE notes (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id INTEGER NOT NULL REFERENCES sessions(id),
		created_at INTEGER NOT NULL,
		body       TEXT NOT NULL CHECK(body <> '')
	);
	CREATE INDEX notes_by_session ON notes(session_id, id);`
	// Every released version opened its database in WAL mode, so old databases are WAL.
	// (Switching a rollback-journal database to WAL is the one step two first openers can race on.)
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(ddl); err != nil {
		t.Fatalf("seed schema: %v", err)
	}
	if withPlanned {
		if _, err := raw.Exec(`PRAGMA user_version = 1`); err != nil {
			t.Fatal(err)
		}
	}
	ns := func(d time.Duration) int64 { return int64(d) }
	at := func(d time.Duration) int64 { return t0.Add(d).UnixNano() }
	type row struct {
		id             int64
		name           string
		start, end     int64
		stopped        any
		plannedIfExtra int64
	}
	for _, r := range []row{
		{1, "legacy one", at(0), at(45 * time.Minute), at(45 * time.Minute), ns(30 * time.Minute)},
		{2, "legacy two", at(time.Hour), at(time.Hour + 25*time.Minute), at(time.Hour + 5*time.Minute), ns(25 * time.Minute)},
		{4, "legacy open", at(2 * time.Hour), at(2*time.Hour + 20*time.Minute), nil, ns(20 * time.Minute)},
	} {
		args := []any{r.id, r.name, r.start, r.end, r.stopped}
		if withPlanned {
			args = append(args, r.plannedIfExtra)
		}
		if _, err := raw.Exec(`INSERT INTO sessions(id, name, started_at, ends_at, stopped_at`+cols+`) VALUES (?, ?, ?, ?, ?`+marks+`)`, args...); err != nil {
			t.Fatalf("seed session %d: %v", r.id, err)
		}
	}
	for _, n := range []struct {
		session int64
		at      time.Duration
		body    string
	}{{1, time.Minute, "one-a"}, {1, 2 * time.Minute, "one-b"}, {4, 2*time.Hour + time.Minute, "open-a"}} {
		if _, err := raw.Exec(`INSERT INTO notes(session_id, created_at, body) VALUES (?, ?, ?)`, n.session, at(n.at), n.body); err != nil {
			t.Fatalf("seed note: %v", err)
		}
	}
}

// wantMigrated checks the seeded database through the store. oneTotal and
// twoTotal are the totals of tasks 1 and 2, which depend on how planned time
// was recovered.
func wantMigrated(t *testing.T, s *Store, oneTotal time.Duration) {
	t.Helper()
	for _, want := range []struct {
		id    int64
		name  string
		total time.Duration
		notes []string
	}{
		{1, "legacy one", oneTotal, []string{"one-a", "one-b"}},
		{2, "legacy two", 5 * time.Minute, nil},
		{4, "legacy open", 20 * time.Minute, []string{"open-a"}},
	} {
		got, err := s.Task(want.id)
		if err != nil || got.Name != want.name || got.Total != want.total {
			t.Errorf("task %d = %+v, %v; want %q total %v", want.id, got, err, want.name, want.total)
		}
		notes, err := s.Notes(want.id)
		if err != nil || len(notes) != len(want.notes) {
			t.Errorf("task %d notes = %+v, %v; want %v", want.id, notes, err, want.notes)
			continue
		}
		for i, body := range want.notes {
			if notes[i].Body != body || notes[i].TaskID != want.id {
				t.Errorf("task %d note %d = %+v, want %q", want.id, i, notes[i], body)
			}
		}
	}
	w, err := s.Window(4)
	if err != nil || w.TaskID != 4 || w.StoppedAt != nil || !w.StartedAt.Equal(t0.Add(2*time.Hour)) || w.Planned != 20*time.Minute {
		t.Errorf("window 4 = %+v, %v", w, err)
	}
	if cur, w, err := s.Current(); err != nil || cur.ID != 4 || w.ID != 4 {
		t.Errorf("Current = %+v %+v, %v; want task 4", cur, w, err)
	}
	if tasks, err := s.TasksSince(t0); err != nil || len(tasks) != 3 || tasks[0].ID != 4 || tasks[1].ID != 2 || tasks[2].ID != 1 {
		t.Errorf("TasksSince = %+v, %v; want 4, 2, 1", tasks, err)
	}
}

func rawCount(t *testing.T, path, query string) (n int) {
	t.Helper()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := raw.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestOpenMigratesOldDatabases(t *testing.T) {
	for _, c := range []struct {
		name        string
		withPlanned bool
		oneTotal    time.Duration
	}{
		// v1 recorded planned_ns; v0 only had the span, which for session 1 includes the idle gap.
		{"v1 with planned_ns", true, 30 * time.Minute},
		{"v0 without planned_ns", false, 45 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "timebox.db")
			seedV1(t, path, c.withPlanned)

			s := open(t, path)
			wantMigrated(t, s, c.oneTotal)

			bak := path + ".pre-v2.bak"
			if n := rawCount(t, bak, `SELECT count(*) FROM sessions`); n != 3 {
				t.Errorf("backup has %d sessions, want the 3 original ones", n)
			}
			if n := rawCount(t, bak, `SELECT count(*) FROM notes WHERE session_id IN (1, 4)`); n != 3 {
				t.Errorf("backup has %d notes, want 3", n)
			}
			if n := rawCount(t, path, `PRAGMA user_version`); n != schemaVersion {
				t.Errorf("user_version = %d, want %d", n, schemaVersion)
			}
			for _, old := range []string{"sessions", "old_sessions", "old_notes"} {
				if n := rawCount(t, path, `SELECT count(*) FROM sqlite_master WHERE name = '`+old+`'`); n != 0 {
					t.Errorf("table %s survived the migration", old)
				}
			}

			// New rows carry on from the old ids, and a second Open changes nothing.
			if n, err := s.AddNote("after", t0.Add(3*time.Hour)); err != nil || n.TaskID != 4 || n.ID != 4 {
				t.Fatalf("AddNote after migration = %+v, %v; want note 4 on task 4", n, err)
			}
			s.Close()
			again := open(t, path)
			if notes, _ := again.Notes(4); len(notes) != 2 || notes[1].Body != "after" {
				t.Errorf("notes after reopen = %+v", notes)
			}
			if n := rawCount(t, path, `SELECT count(*) FROM tasks`); n != 3 {
				t.Errorf("tasks = %d after reopen, want 3", n)
			}
			if n := rawCount(t, bak, `SELECT count(*) FROM sessions`); n != 3 {
				t.Errorf("backup changed on reopen: %d sessions", n)
			}
			if left, _ := filepath.Glob(bak + ".tmp*"); len(left) != 0 {
				t.Errorf("temporary backup files left behind: %v", left)
			}
		})
	}
}

func TestConcurrentOpenOfOldDatabaseMigratesOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	seedV1(t, path, true)

	const n = 4
	stores := make([]*Store, n)
	errs := make([]error, n)
	var ready, done sync.WaitGroup
	gate := make(chan struct{})
	ready.Add(n)
	done.Add(n)
	for i := range n {
		go func() {
			defer done.Done()
			ready.Done()
			<-gate
			stores[i], errs[i] = Open(path)
		}()
	}
	ready.Wait()
	close(gate)
	done.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("Open #%d: %v", i, errs[i])
		}
		defer stores[i].Close()
	}
	wantMigrated(t, stores[0], 30*time.Minute)
	for _, q := range []string{`SELECT count(*) FROM tasks`, `SELECT count(*) FROM windows`} {
		if got := rawCount(t, path, q); got != 3 {
			t.Errorf("%s = %d, want 3 (one migration)", q, got)
		}
	}
	if got := rawCount(t, path, `SELECT count(*) FROM notes`); got != 3 {
		t.Errorf("notes = %d, want 3", got)
	}
	if got := rawCount(t, path+".pre-v2.bak", `SELECT count(*) FROM sessions`); got != 3 {
		t.Errorf("backup holds %d sessions, want 3", got)
	}
	if left, _ := filepath.Glob(path + ".pre-v2.bak.tmp*"); len(left) != 0 {
		t.Errorf("temporary backup files left behind: %v", left)
	}
}

func TestFreshDatabaseHasNoBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	open(t, path).Close()
	if _, err := os.Stat(path + ".pre-v2.bak"); !os.IsNotExist(err) {
		t.Errorf("a fresh database wrote a backup: %v", err)
	}
	if n := rawCount(t, path, `PRAGMA user_version`); n != schemaVersion {
		t.Errorf("user_version = %d, want %d", n, schemaVersion)
	}
}
