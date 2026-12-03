package store

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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
	task, win, _, err := a.Start("focus", nil, 25*time.Minute, t0)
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
	if _, _, err := s.Extend(time.Minute, now); !errors.Is(err, ErrNoTask) {
		t.Errorf("Extend with no task: err = %v, want ErrNoTask", err)
	}
	if _, _, _, err := s.Start("", ptr(1), time.Hour, now); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("Start of unknown task: err = %v, want ErrUnknownTask", err)
	}
	if tasks, _ := s.TasksSince(time.Time{}); len(tasks) != 0 {
		t.Errorf("a refused Start left %d tasks, want 0", len(tasks))
	}
}

func ptr(n int64) *int64 { return &n }

func TestRejectsEmptyInput(t *testing.T) {
	s := tempStore(t)
	now := time.Now()
	if _, _, _, err := s.Start("", nil, time.Hour, now); err == nil {
		t.Error("Start with empty name succeeded")
	}
	if tasks, _ := s.TasksSince(time.Time{}); len(tasks) != 0 {
		t.Errorf("a refused Start left tasks: %+v", tasks)
	}
	if _, _, _, err := s.Start("ok", nil, time.Hour, now); err != nil {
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

	old, oldWin, _, err := s.Start("old", nil, 25*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// A late note still belongs to the timed-up task.
	late := t0.Add(40 * time.Minute)
	if _, w, _ := s.Current(); w.State(late) != TimeUp {
		t.Fatalf("state at %v = %v, want TimeUp", late, w.State(late))
	}
	if n, err := s.AddNote("late", late); err != nil || n.TaskID != old.ID {
		t.Fatalf("late note: %+v, %v; want task %d", n, err, old.ID)
	}

	next, nextWin, switched, err := s.Start("next", nil, time.Hour, late)
	if err != nil {
		t.Fatalf("Start after time-up: %v", err)
	}
	if switched != nil {
		t.Errorf("a time-up window was reported as switched: %+v", switched)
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

func TestConcurrentStartsLeaveOneOpenWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	handles := []*Store{open(t, path), open(t, path), open(t, path), open(t, path)}
	errs := make(chan error, len(handles))
	for i, h := range handles {
		go func() {
			_, _, _, err := h.Start("race"+string(rune('a'+i)), nil, time.Hour, time.Now())
			errs <- err
		}()
	}
	for range handles {
		if err := <-errs; err != nil {
			t.Errorf("Start: %v", err)
		}
	}
	if tasks, _ := handles[0].TasksSince(time.Time{}); len(tasks) != len(handles) {
		t.Errorf("%d tasks, want %d", len(tasks), len(handles))
	}
	if n := rawCount(t, path, `SELECT count(*) FROM windows WHERE stopped_at IS NULL`); n != 1 {
		t.Errorf("%d open windows, want 1", n)
	}
}

func TestExtendCurrentWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	a, b := open(t, path), open(t, path)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)

	task, win, _, err := a.Start("focus", nil, 20*time.Minute, t0)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Before time-up the extension adds to the existing end (10:20 -> 10:30).
	gotTask, got, err := b.Extend(10*time.Minute, t0.Add(5*time.Minute))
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
	gotTask, got, err = b.Extend(10*time.Minute, t0.Add(45*time.Minute))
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
	_, again, err := b.Extend(time.Minute, t0.Add(51*time.Minute))
	if err != nil || again.ID == win.ID || again.TaskID != task.ID || again.Planned != time.Minute {
		t.Errorf("Extend after stop = %+v, %v; want a new 1m window for task %d", again, err, task.ID)
	}
}

func TestStartSwitchesAndResumes(t *testing.T) {
	s := tempStore(t)
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }
	openWindows := func() int {
		n := 0
		for _, id := range []int64{1, 2} {
			ws, _ := s.Windows(id)
			for _, w := range ws {
				if w.StoppedAt == nil {
					n++
				}
			}
		}
		return n
	}

	a, aw, _, err := s.Start("A", nil, time.Hour, at(0))
	if err != nil {
		t.Fatalf("Start A: %v", err)
	}

	// Starting B 12m into A's running window stops A there, in the same call.
	b, bw, sw, err := s.Start("B", nil, 30*time.Minute, at(12))
	if err != nil {
		t.Fatalf("Start B: %v", err)
	}
	if sw == nil || sw.Task.ID != a.ID || sw.Task.Total != 12*time.Minute || sw.Window.ID != aw.ID ||
		sw.Window.StoppedAt == nil || !sw.Window.StoppedAt.Equal(at(12)) {
		t.Fatalf("switched = %+v, want A stopped at 12m with total 12m", sw)
	}
	if got, _ := s.Window(aw.ID); got.StoppedAt == nil || !got.StoppedAt.Equal(at(12)) {
		t.Errorf("A's stored window = %+v, want stopped at 12m", got)
	}
	if cur, w, _ := s.Current(); cur.ID != b.ID || w.ID != bw.ID || w.StoppedAt != nil || openWindows() != 1 {
		t.Errorf("after the switch current = %+v %+v, open windows %d; want B running alone", cur, w, openWindows())
	}

	// Resuming A by id stops B and opens a second window on A.
	got, aw2, sw, err := s.Start("", &a.ID, 10*time.Minute, at(20))
	if err != nil {
		t.Fatalf("resume A: %v", err)
	}
	if got.ID != a.ID || got.Total != 22*time.Minute || aw2.ID == aw.ID || aw2.TaskID != a.ID || !aw2.EndsAt.Equal(at(30)) {
		t.Errorf("resume A = %+v %+v; want task A total 22m with a new window ending at 30m", got, aw2)
	}
	if sw == nil || sw.Task.ID != b.ID || sw.Task.Total != 8*time.Minute {
		t.Errorf("switched = %+v, want B stopped with total 8m", sw)
	}

	// Resuming the running task is refused and changes nothing.
	before := [2][]Window{}
	before[0], _ = s.Windows(a.ID)
	before[1], _ = s.Windows(b.ID)
	_, _, _, err = s.Start("", &a.ID, time.Hour, at(21))
	var running *RunningError
	if !errors.Is(err, ErrRunning) || !errors.As(err, &running) || running.Task.ID != a.ID {
		t.Fatalf("resume running A: err = %v, want ErrRunning naming A", err)
	}
	for i, id := range []int64{a.ID, b.ID} {
		if after, _ := s.Windows(id); !reflect.DeepEqual(after, before[i]) {
			t.Errorf("a refused Start changed task %d's windows:\n%+v\nwas\n%+v", id, after, before[i])
		}
	}
	if _, _, _, err := s.Start("", ptr(99), time.Hour, at(21)); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("resume unknown: err = %v, want ErrUnknownTask", err)
	}
	if cur, w, _ := s.Current(); cur.ID != a.ID || w.ID != aw2.ID || w.StoppedAt != nil {
		t.Errorf("a refused Start changed the running window: %+v %+v", cur, w)
	}
	if tasks, _ := s.TasksSince(t0); len(tasks) != 2 {
		t.Errorf("a refused Start left %d tasks, want 2", len(tasks))
	}

	// Once A's window is time-up, resuming A closes it at its deadline: no switch.
	back, aw3, sw, err := s.Start("", &a.ID, 5*time.Minute, at(40))
	if err != nil || sw != nil || aw3.ID == aw2.ID {
		t.Fatalf("resume A after time-up: %+v %+v %+v, %v; want a new window and no switch", back, aw3, sw, err)
	}
	if closed, _ := s.Window(aw2.ID); closed.StoppedAt == nil || !closed.StoppedAt.Equal(at(30)) {
		t.Errorf("time-up window = %+v, want closed at its deadline, 30m", closed)
	}
	if back.Total != 12*time.Minute+10*time.Minute+5*time.Minute {
		t.Errorf("A total = %v, want 27m", back.Total)
	}

	// Notes follow the current task, and B kept none.
	if n, err := s.AddNote("back on A", at(41)); err != nil || n.TaskID != a.ID {
		t.Fatalf("note: %+v, %v; want task A", n, err)
	}
	if notes, _ := s.Notes(b.ID); len(notes) != 0 {
		t.Errorf("B notes = %+v, want none", notes)
	}
	if tasks, err := s.TasksSince(t0); err != nil || len(tasks) != 2 || tasks[0].ID != a.ID || tasks[1].ID != b.ID {
		t.Errorf("TasksSince = %+v, %v; want A then B", tasks, err)
	}
}

func TestWindowsAndLength(t *testing.T) {
	s := tempStore(t)
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }
	a, _, _, _ := s.Start("A", nil, 25*time.Minute, at(0))
	s.Start("B", nil, 25*time.Minute, at(10))   // stops A early at 10m
	s.Start("", &a.ID, 25*time.Minute, at(100)) // closes B at its deadline, 35m
	s.Stop(at(130))                             // stopped long after A's deadline
	s.Start("", &a.ID, 20*time.Minute, at(200)) // still running

	ws, err := s.Windows(a.ID)
	if err != nil || len(ws) != 3 {
		t.Fatalf("Windows = %+v, %v; want 3", ws, err)
	}
	want := []time.Duration{10 * time.Minute, 25 * time.Minute, 20 * time.Minute}
	var sum time.Duration
	for i, w := range ws {
		if i > 0 && w.StartedAt.Before(ws[i-1].StartedAt) {
			t.Errorf("windows out of start order: %+v", ws)
		}
		if w.Length() != want[i] {
			t.Errorf("window %d Length = %v, want %v", i, w.Length(), want[i])
		}
		sum += w.Length()
	}
	if got, _ := s.Task(a.ID); got.Total != sum {
		t.Errorf("Total = %v, want the sum of window lengths %v", got.Total, sum)
	}
}

func TestRecent(t *testing.T) {
	s := tempStore(t)
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.Local) }
	a, _, _, err := s.Start("A", nil, 25*time.Minute, day(1, 23, 50)) // starts before midnight
	if err != nil {
		t.Fatal(err)
	}
	b, _, _, err := s.Start("B", nil, 30*time.Minute, day(2, 9, 0))
	if err != nil {
		t.Fatal(err)
	}
	// Resuming A stops B after 60m, which counts as its planned 30m.
	if _, _, _, err := s.Start("", &a.ID, 40*time.Minute, day(2, 10, 0)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Stop(day(2, 10, 15)); err != nil { // 15m of 40m
		t.Fatal(err)
	}

	midnight := day(2, 0, 0)
	got, err := s.Recent(10, midnight)
	if err != nil || len(got) != 2 {
		t.Fatalf("Recent = %+v, %v; want 2 tasks", got, err)
	}
	if got[0].ID != a.ID || got[0].Total != 25*time.Minute+15*time.Minute || got[0].Today != 15*time.Minute || !got[0].LastActive.Equal(day(2, 10, 0)) {
		t.Errorf("A = %+v; want total 40m, today 15m (the window before midnight is not today's)", got[0])
	}
	if got[1].ID != b.ID || got[1].Total != 30*time.Minute || got[1].Today != 30*time.Minute {
		t.Errorf("B = %+v; want total 30m, today 30m", got[1])
	}
	if one, _ := s.Recent(1, midnight); len(one) != 1 || one[0].ID != a.ID {
		t.Errorf("Recent(1) = %+v, want only A", one)
	}
	// A running window counts in full toward today, like Total.
	if _, _, _, err := s.Start("C", nil, time.Hour, day(2, 11, 0)); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Recent(1, midnight); got[0].Name != "C" || got[0].Today != time.Hour {
		t.Errorf("running C = %+v, want today 1h", got)
	}
}

func TestEarlyStopCountsElapsedTime(t *testing.T) {
	s := tempStore(t)
	task, _, _, err := s.Start("early", nil, time.Hour, t0)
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
	if _, _, err := s.Extend(20*time.Minute, t0.Add(30*time.Minute)); err != nil {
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
		task, _, _, err := s.Start(in.name, nil, 25*time.Minute, in.at)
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
	if _, _, _, err := s.Start("", ptr(ids["too old"]), 10*time.Minute, t0.Add(5*time.Hour)); err != nil {
		t.Fatalf("resume: %v", err)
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
