package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T, path string, opts ...Option) *Store {
	t.Helper()
	s, err := Open(path, opts...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var t0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)

// farFuture is a now after every window in a test, so TasksSince clips nothing.
var farFuture = t0.Add(1000 * time.Hour)

// clock is a store clock the tests set, so windows can sit anywhere in time.
type clock struct{ t time.Time }

// tstore is a Store on a clock.
type tstore struct {
	*Store
	clk *clock
}

func openAt(t *testing.T, path string, clk *clock) tstore {
	t.Helper()
	return tstore{open(t, path, WithClock(func() time.Time { return clk.t })), clk}
}

// at sets the clock to t and returns the store, for the one call that follows.
func (s tstore) at(t time.Time) *Store {
	s.clk.t = t
	return s.Store
}

func tempStore(t *testing.T) tstore {
	return openAt(t, filepath.Join(t.TempDir(), "timebox.db"), &clock{t0})
}

func TestNotesFromSecondHandleSurviveStopAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	clk := &clock{}
	a, b := openAt(t, path, clk), openAt(t, path, clk)

	t0 := time.Now().Truncate(time.Millisecond)
	task, win, _, err := a.at(t0).Start("focus", nil, 25*time.Minute)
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
		n, err := b.at(in.at).AddNote(in.body)
		if err != nil {
			t.Fatalf("AddNote(%q): %v", in.body, err)
		}
		if n.TaskID != task.ID {
			t.Errorf("note task = %d, want %d", n.TaskID, task.ID)
		}
	}

	check := func(s tstore) {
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
	_, stopped, err := a.at(stopAt).Stop()
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stopped.StoppedAt == nil || !stopped.StoppedAt.Equal(stopAt) {
		t.Fatalf("Stop returned StoppedAt = %v, want %v", stopped.StoppedAt, stopAt)
	}
	check(b)

	a.Close()
	b.Close()
	c := openAt(t, path, clk)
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

	if _, err := s.at(now).AddNote("x"); !errors.Is(err, ErrNoTask) {
		t.Errorf("AddNote with no task: err = %v, want ErrNoTask", err)
	}
	if _, _, err := s.at(now).Stop(); !errors.Is(err, ErrNoRunning) {
		t.Errorf("Stop with nothing open: err = %v, want ErrNoRunning", err)
	}
	if _, _, err := s.Current(); !errors.Is(err, ErrNoTask) {
		t.Errorf("Current on an empty database: err = %v, want ErrNoTask", err)
	}
	if _, _, err := s.at(now).Extend(time.Minute); !errors.Is(err, ErrNoTask) {
		t.Errorf("Extend with no task: err = %v, want ErrNoTask", err)
	}
	if _, _, _, err := s.at(now).Start("", ptr(1), time.Hour); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("Start of unknown task: err = %v, want ErrUnknownTask", err)
	}
	if tasks, _ := s.TasksSince(time.Time{}, farFuture); len(tasks) != 0 {
		t.Errorf("a refused Start left %d tasks, want 0", len(tasks))
	}
}

func ptr(n int64) *int64 { return &n }

func TestRejectsEmptyInput(t *testing.T) {
	s := tempStore(t)
	now := time.Now()
	if _, _, _, err := s.at(now).Start("", nil, time.Hour); err == nil {
		t.Error("Start with empty name succeeded")
	}
	if tasks, _ := s.TasksSince(time.Time{}, farFuture); len(tasks) != 0 {
		t.Errorf("a refused Start left tasks: %+v", tasks)
	}
	if _, _, _, err := s.at(now).Start("ok", nil, time.Hour); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.at(now).AddNote(""); err == nil || errors.Is(err, ErrNoTask) {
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

	old, oldWin, _, err := s.at(t0).Start("old", nil, 25*time.Minute)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// A late note still belongs to the timed-up task.
	late := t0.Add(40 * time.Minute)
	if _, w, _ := s.Current(); w.State(late) != TimeUp {
		t.Fatalf("state at %v = %v, want TimeUp", late, w.State(late))
	}
	if n, err := s.at(late).AddNote("late"); err != nil || n.TaskID != old.ID {
		t.Fatalf("late note: %+v, %v; want task %d", n, err, old.ID)
	}

	next, nextWin, switched, err := s.at(late).Start("next", nil, time.Hour)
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
	if n, err := s.at(late).AddNote("new"); err != nil || n.TaskID != next.ID {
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
			_, _, _, err := h.Start("race"+string(rune('a'+i)), nil, time.Hour)
			errs <- err
		}()
	}
	for range handles {
		if err := <-errs; err != nil {
			t.Errorf("Start: %v", err)
		}
	}
	if tasks, _ := handles[0].TasksSince(time.Time{}, farFuture); len(tasks) != len(handles) {
		t.Errorf("%d tasks, want %d", len(tasks), len(handles))
	}
	if n := rawCount(t, path, `SELECT count(*) FROM windows WHERE stopped_at IS NULL`); n != 1 {
		t.Errorf("%d open windows, want 1", n)
	}
}

// TestSwitchesFollowCommitOrder queues staggered switches behind a held write
// lock, so they commit in an order unrelated to when each was issued. Each must
// still start where the one before it stopped.
func TestSwitchesFollowCommitOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	const n = 8
	handles := make([]*Store, n)
	for i := range handles {
		handles[i] = open(t, path)
	}
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	ctx := context.Background()
	conn, err := raw.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i, h := range handles {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 20 * time.Millisecond)
			if _, _, _, err := h.Start("t"+string(rune('a'+i)), nil, time.Hour); err != nil {
				t.Errorf("Start: %v", err)
			}
		}()
	}
	time.Sleep(time.Duration(n)*20*time.Millisecond + 100*time.Millisecond)
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if got := rawCount(t, path, `SELECT count(*) FROM windows`); got != n {
		t.Fatalf("%d windows, want %d", got, n)
	}
	if got := rawCount(t, path, `SELECT count(*) FROM windows WHERE stopped_at < started_at`); got != 0 {
		t.Errorf("%d windows stopped before they started", got)
	}
	if got := rawCount(t, path, `SELECT count(*) FROM windows a JOIN windows b ON b.id = a.id + 1
		WHERE b.started_at < a.started_at OR a.stopped_at <> b.started_at`); got != 0 {
		t.Errorf("%d switches did not hand over at the moment the next window started", got)
	}
	for id := int64(1); id <= n; id++ {
		if task, err := handles[0].Task(id); err != nil || task.Total < 0 {
			t.Errorf("task %d = %+v, %v; want a total of at least 0", id, task, err)
		}
	}
}

func TestExtendCurrentWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	clk := &clock{}
	a, b := openAt(t, path, clk), openAt(t, path, clk)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.Local)

	task, win, _, err := a.at(t0).Start("focus", nil, 20*time.Minute)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Before time-up the extension adds to the existing end (10:20 -> 10:30).
	gotTask, got, err := b.at(t0.Add(5 * time.Minute)).Extend(10 * time.Minute)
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
	gotTask, got, err = b.at(t0.Add(45 * time.Minute)).Extend(10 * time.Minute)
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
	stopped, _, err := a.at(t0.Add(50 * time.Minute)).Stop()
	if err != nil || stopped.Total != 35*time.Minute {
		t.Fatalf("Stop = %+v, %v; want total 35m", stopped, err)
	}
	// With the window stopped, extending the same task opens a new window.
	_, again, err := b.at(t0.Add(51 * time.Minute)).Extend(time.Minute)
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

	a, aw, _, err := s.at(at(0)).Start("A", nil, time.Hour)
	if err != nil {
		t.Fatalf("Start A: %v", err)
	}

	// Starting B 12m into A's running window stops A there, in the same call.
	b, bw, sw, err := s.at(at(12)).Start("B", nil, 30*time.Minute)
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
	got, aw2, sw, err := s.at(at(20)).Start("", &a.ID, 10*time.Minute)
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
	_, _, _, err = s.at(at(21)).Start("", &a.ID, time.Hour)
	var running *RunningError
	if !errors.Is(err, ErrRunning) || !errors.As(err, &running) || running.Task.ID != a.ID {
		t.Fatalf("resume running A: err = %v, want ErrRunning naming A", err)
	}
	for i, id := range []int64{a.ID, b.ID} {
		if after, _ := s.Windows(id); !reflect.DeepEqual(after, before[i]) {
			t.Errorf("a refused Start changed task %d's windows:\n%+v\nwas\n%+v", id, after, before[i])
		}
	}
	if _, _, _, err := s.at(at(21)).Start("", ptr(99), time.Hour); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("resume unknown: err = %v, want ErrUnknownTask", err)
	}
	if cur, w, _ := s.Current(); cur.ID != a.ID || w.ID != aw2.ID || w.StoppedAt != nil {
		t.Errorf("a refused Start changed the running window: %+v %+v", cur, w)
	}
	if tasks, _ := s.TasksSince(t0, farFuture); len(tasks) != 2 {
		t.Errorf("a refused Start left %d tasks, want 2", len(tasks))
	}

	// Once A's window is time-up, resuming A closes it at its deadline: no switch.
	back, aw3, sw, err := s.at(at(40)).Start("", &a.ID, 5*time.Minute)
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
	if n, err := s.at(at(41)).AddNote("back on A"); err != nil || n.TaskID != a.ID {
		t.Fatalf("note: %+v, %v; want task A", n, err)
	}
	if notes, _ := s.Notes(b.ID); len(notes) != 0 {
		t.Errorf("B notes = %+v, want none", notes)
	}
	if tasks, err := s.TasksSince(t0, farFuture); err != nil || len(tasks) != 2 || tasks[0].ID != a.ID || tasks[1].ID != b.ID {
		t.Errorf("TasksSince = %+v, %v; want A then B", tasks, err)
	}
}

func TestWindowsAndLength(t *testing.T) {
	s := tempStore(t)
	at := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Minute) }
	a, _, _, _ := s.at(at(0)).Start("A", nil, 25*time.Minute)
	s.at(at(10)).Start("B", nil, 25*time.Minute)   // stops A early at 10m
	s.at(at(100)).Start("", &a.ID, 25*time.Minute) // closes B at its deadline, 35m
	s.at(at(130)).Stop()                           // stopped long after A's deadline
	s.at(at(200)).Start("", &a.ID, 20*time.Minute) // still running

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
	a, _, _, err := s.at(day(1, 23, 50)).Start("A", nil, 25*time.Minute) // starts before midnight
	if err != nil {
		t.Fatal(err)
	}
	b, _, _, err := s.at(day(2, 9, 0)).Start("B", nil, 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Resuming A stops B after 60m, which counts as its planned 30m.
	if _, _, _, err := s.at(day(2, 10, 0)).Start("", &a.ID, 40*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.at(day(2, 10, 15)).Stop(); err != nil { // 15m of 40m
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
	if _, _, _, err := s.at(day(2, 11, 0)).Start("C", nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Recent(1, midnight); got[0].Name != "C" || got[0].Today != time.Hour {
		t.Errorf("running C = %+v, want today 1h", got)
	}
}

func TestEarlyStopCountsElapsedTime(t *testing.T) {
	s := tempStore(t)
	task, _, _, err := s.at(t0).Start("early", nil, time.Hour)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got, _ := s.Task(task.ID); got.Total != time.Hour {
		t.Errorf("running total = %v, want the full planned 1h", got.Total)
	}
	stopped, _, err := s.at(t0.Add(10 * time.Minute)).Stop()
	if err != nil || stopped.Total != 10*time.Minute {
		t.Errorf("Stop = %+v, %v; want total 10m", stopped, err)
	}
	// A second window adds on top of the first.
	if _, _, err := s.at(t0.Add(30 * time.Minute)).Extend(20 * time.Minute); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if got, _ := s.Task(task.ID); got.Total != 30*time.Minute {
		t.Errorf("total = %v, want 30m", got.Total)
	}
	if got, _, _ := s.at(t0.Add(32 * time.Minute)).Stop(); got.Total != 12*time.Minute {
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
		{"too old", t0.Add(-time.Hour), true},
		{"active", t0.Add(3 * time.Hour), false},
	} {
		task, _, _, err := s.at(in.at).Start(in.name, nil, 25*time.Minute)
		if err != nil {
			t.Fatalf("Start(%q): %v", in.name, err)
		}
		ids[in.name] = task.ID
		if in.stop {
			if _, _, err := s.at(in.at.Add(time.Minute)).Stop(); err != nil {
				t.Fatalf("Stop: %v", err)
			}
		}
	}

	got, err := s.TasksSince(t0, farFuture)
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
	if _, _, err := s.at(t0.Add(3*time.Hour + time.Minute)).Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, _, _, err := s.at(t0.Add(5*time.Hour)).Start("", ptr(ids["too old"]), 10*time.Minute); err != nil {
		t.Fatalf("resume: %v", err)
	}
	got, _ = s.TasksSince(t0, farFuture)
	if len(got) != 5 || got[0].Name != "too old" || got[0].Total != 11*time.Minute || got[0].Worked != 10*time.Minute {
		t.Errorf("after switching back: %+v", got)
	}

	none, err := s.TasksSince(t0.Add(24*time.Hour), farFuture)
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
	if tasks, err := s.TasksSince(t0, farFuture); err != nil || len(tasks) != 3 || tasks[0].ID != 4 || tasks[1].ID != 2 || tasks[2].ID != 1 {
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
		version     int
	}{
		// v1 recorded planned_ns; v0 only had the span, which for session 1 includes the idle gap.
		{"v1 with planned_ns", true, 30 * time.Minute, 1},
		{"v0 without planned_ns", false, 45 * time.Minute, 0},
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
			// The backup is taken before the commit but holds the old schema.
			if n := rawCount(t, bak, `PRAGMA user_version`); n != c.version {
				t.Errorf("backup user_version = %d, want %d", n, c.version)
			}
			if n := rawCount(t, bak, `SELECT count(*) FROM sqlite_master WHERE name IN ('tasks', 'windows', 'old_sessions')`); n != 0 {
				t.Errorf("backup has %d new-schema tables, want none", n)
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
			if n, err := s.AddNote("after"); err != nil || n.TaskID != 4 || n.ID != 4 {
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

// TestBackupKeepsAnExistingBackup checks an old backup is never overwritten and
// never blocks the new one, which goes under a timestamped name.
func TestBackupKeepsAnExistingBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	seedV1(t, path, true)
	if err := os.WriteFile(path+".pre-v2.bak", []byte("an older backup"), 0o600); err != nil {
		t.Fatal(err)
	}
	open(t, path).Close()

	if got, _ := os.ReadFile(path + ".pre-v2.bak"); string(got) != "an older backup" {
		t.Errorf("the existing backup was overwritten: %q", got)
	}
	extra, _ := filepath.Glob(path + ".pre-v2.*.bak")
	if len(extra) != 1 {
		t.Fatalf("timestamped backups = %v, want 1", extra)
	}
	if n := rawCount(t, extra[0], `SELECT count(*) FROM sessions`); n != 3 {
		t.Errorf("new backup has %d sessions, want this database's 3", n)
	}
}

// TestBackupClearsCrashLeftovers checks the temporary files of a backup that was
// killed midway are removed, and only this database's.
func TestBackupClearsCrashLeftovers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "timebox.db")
	seedV1(t, path, true)
	stale := []string{path + ".pre-v2.bak.tmp123", path + ".pre-v2.bak.tmp123-journal"}
	other := filepath.Join(dir, "other.db.pre-v2.bak.tmp9")
	for _, name := range append(stale, other) {
		if err := os.WriteFile(name, []byte("half a backup"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	open(t, path).Close()

	for _, name := range stale {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Errorf("%s survived: %v", name, err)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another database's file was removed: %v", err)
	}
	if n := rawCount(t, path+".pre-v2.bak", `SELECT count(*) FROM sessions`); n != 3 {
		t.Errorf("backup has %d sessions, want 3", n)
	}
}

// TestMigrationDropsTheIdleGapOfAStoppedExtendedSession checks a version 1
// session extended after time-up and then stopped early counts what was
// planned and elapsed, not the idle gap: planned 15m of a window that ran to
// 35m, stopped at 32m, is 12m.
func TestMigrationDropsTheIdleGapOfAStoppedExtendedSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	seedV1(t, path, true)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	at := func(m int) int64 { return t0.Add(time.Duration(m) * time.Minute).UnixNano() }
	_, err = raw.Exec(`INSERT INTO sessions(id, name, started_at, ends_at, stopped_at, planned_ns) VALUES (3, 'extended', ?, ?, ?, ?)`,
		at(300), at(335), at(332), int64(15*time.Minute))
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := open(t, path).Task(3); err != nil || got.Total != 12*time.Minute {
		t.Errorf("task 3 = %+v, %v; want total 12m", got, err)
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

// copyV2 builds a version 2 database with one stopped window and a note, then
// sets its user_version to v, as a restore or PRAGMA tampering could.
func copyV2(t *testing.T, path string, v int) {
	t.Helper()
	clk := &clock{t0}
	s := openAt(t, path, clk)
	if _, _, _, err := s.at(t0).Start("kept", nil, 25*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddNote("kept note"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.at(t0.Add(5 * time.Minute)).Stop(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v)); err != nil {
		t.Fatal(err)
	}
}

func TestOpenStampsCurrentTablesWithALostVersion(t *testing.T) {
	for _, v := range []int{0, 1} {
		path := filepath.Join(t.TempDir(), "timebox.db")
		copyV2(t, path, v)
		if n := rawCount(t, path, `PRAGMA user_version`); n != v {
			t.Fatalf("setup user_version = %d, want %d", n, v)
		}
		s := open(t, path)
		if got, err := s.Task(1); err != nil || got.Name != "kept" || got.Total != 5*time.Minute {
			t.Errorf("v%d: task 1 = %+v, %v; want kept, 5m", v, got, err)
		}
		if notes, err := s.Notes(1); err != nil || len(notes) != 1 || notes[0].Body != "kept note" {
			t.Errorf("v%d: notes = %+v, %v", v, notes, err)
		}
		if n := rawCount(t, path, `PRAGMA user_version`); n != schemaVersion {
			t.Errorf("v%d: user_version = %d, want %d", v, n, schemaVersion)
		}
		if baks, _ := filepath.Glob(path + ".pre-v2*"); len(baks) != 0 {
			t.Errorf("v%d: backups written: %v", v, baks)
		}
	}
}

// TestBackwardsClockNeverRecordsNegativeWindows steps the clock back before a
// window's start, for Stop and for the stop inside a Start switch.
func TestBackwardsClockNeverRecordsNegativeWindows(t *testing.T) {
	for _, back := range []time.Duration{10 * time.Minute, 3 * time.Second} {
		for _, how := range []string{"stop", "switch"} {
			s := tempStore(t)
			if _, _, _, err := s.at(t0).Start("a", nil, 25*time.Minute); err != nil {
				t.Fatal(err)
			}
			now := t0.Add(-back)
			switch how {
			case "stop":
				if _, _, err := s.at(now).Stop(); err != nil {
					t.Fatal(err)
				}
			case "switch":
				if _, _, sw, err := s.at(now).Start("b", nil, 25*time.Minute); err != nil || sw == nil {
					t.Fatalf("switch = %+v, %v", sw, err)
				} else if sw.Task.Total != 0 || sw.Window.Length() != 0 {
					t.Errorf("%v %s: switched total %v length %v, want 0", back, how, sw.Task.Total, sw.Window.Length())
				}
			}
			ws, err := s.Windows(1)
			if err != nil || len(ws) != 1 || ws[0].StoppedAt == nil {
				t.Fatalf("windows = %+v, %v", ws, err)
			}
			if ws[0].Length() != 0 || ws[0].StoppedAt.Before(ws[0].StartedAt) {
				t.Errorf("%v %s: window %+v has length %v", back, how, ws[0], ws[0].Length())
			}
			if got, err := s.Task(1); err != nil || got.Total != 0 {
				t.Errorf("%v %s: total = %v, %v; want 0", back, how, got.Total, err)
			}
		}
	}
}

// TestMigrationClampsAWindowStoppedBeforeItStarted checks a version 1 session
// that a backwards clock step stopped before its start migrates to length 0.
func TestMigrationClampsAWindowStoppedBeforeItStarted(t *testing.T) {
	for _, withPlanned := range []bool{true, false} {
		path := filepath.Join(t.TempDir(), "timebox.db")
		seedV1(t, path, withPlanned)
		raw, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		q := `INSERT INTO sessions(id, name, started_at, ends_at, stopped_at) VALUES (3, 'backwards', 1700010000000000000, 1700011500000000000, 1700009400000000000)`
		if withPlanned {
			q = `INSERT INTO sessions(id, name, started_at, ends_at, stopped_at, planned_ns) VALUES (3, 'backwards', 1700010000000000000, 1700011500000000000, 1700009400000000000, 1500000000000)`
		}
		_, err = raw.Exec(q)
		raw.Close()
		if err != nil {
			t.Fatal(err)
		}
		s := open(t, path)
		got, err := s.Task(3)
		if err != nil || got.Total != 0 {
			t.Errorf("planned=%v: task 3 = %+v, %v; want total 0", withPlanned, got, err)
		}
		if w, err := s.Window(3); err != nil || w.Length() != 0 || w.StoppedAt == nil || w.StoppedAt.Before(w.StartedAt) {
			t.Errorf("planned=%v: window 3 = %+v, %v; want length 0", withPlanned, w, err)
		}
	}
}

// TestFailedMigrationLeavesNoBackupAndReportsTheError uses an orphan note,
// which breaks the foreign key during the upgrade.
func TestFailedMigrationLeavesNoBackupAndReportsTheError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	seedV1(t, path, true)
	raw, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(0)")
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`INSERT INTO notes(session_id, created_at, body) VALUES (99, 1, 'orphan')`)
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		_, err := Open(path)
		if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") || strings.Contains(err.Error(), "back up") {
			t.Fatalf("Open #%d error = %v, want the foreign key error", i, err)
		}
		if baks, _ := filepath.Glob(path + ".pre-v2*"); len(baks) != 0 {
			t.Fatalf("Open #%d left backups: %v", i, baks)
		}
		if n := rawCount(t, path, `PRAGMA user_version`); n != 1 {
			t.Errorf("user_version = %d after failed upgrade, want 1", n)
		}
		if n := rawCount(t, path, `SELECT count(*) FROM sessions`); n != 3 {
			t.Errorf("sessions = %d after failed upgrade, want 3", n)
		}
		if n := rawCount(t, path, `SELECT count(*) FROM sqlite_master WHERE name IN ('tasks', 'windows', 'old_sessions', 'old_notes')`); n != 0 {
			t.Errorf("failed upgrade left %d new tables", n)
		}
	}
}

// TestBackupNamesNeverCollide takes more backups than there are plain names.
func TestBackupNamesNeverCollide(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	s := open(t, path)
	for range 4 {
		if err := backup(s.db, path, "pre-v2"); err != nil {
			t.Fatal(err)
		}
	}
	baks, _ := filepath.Glob(path + ".pre-v2*.bak")
	if _, err := os.Stat(path + ".pre-v2.bak"); err != nil || len(baks) != 4 {
		t.Errorf("backups = %v (%v), want .pre-v2.bak and 3 more", baks, err)
	}
}

// TestTasksSinceWorked shows Worked counts only the part of each window inside
// since..now: a window that began before since and a running window are clipped.
func TestTasksSinceWorked(t *testing.T) {
	s := tempStore(t)
	// A: 09:00-09:40 stopped. B: 09:40, 30m planned, still running.
	if _, _, _, err := s.at(t0).Start("A", nil, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.at(t0.Add(40*time.Minute)).Start("B", nil, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	now := t0.Add(time.Hour) // 10:00
	got, err := s.TasksSince(now.Add(-30*time.Minute), now)
	if err != nil || len(got) != 2 {
		t.Fatalf("TasksSince = %+v, %v; want B and A", got, err)
	}
	if got[0].Name != "B" || got[0].Worked != 20*time.Minute || got[0].Total != 30*time.Minute {
		t.Errorf("B = %+v; want 20m worked of 30m total", got[0])
	}
	if got[1].Name != "A" || got[1].Worked != 10*time.Minute || got[1].Total != 40*time.Minute {
		t.Errorf("A = %+v; want 10m worked of 40m total", got[1])
	}
	if got, _ := s.TasksSince(now.Add(-15*time.Minute), now); len(got) != 1 || got[0].Name != "B" || got[0].Worked != 15*time.Minute {
		t.Errorf("last 15m = %+v; want only B with 15m", got)
	}
}

// TestMigrationRemovesTheIdleGapOfAnOpenExtendedSession upgrades a version 1
// session that was extended after time-up and is still running: 15m from 09:00,
// then extended at 09:45 by 15m, so it ends at 10:00 with 30m planned.
func TestMigrationRemovesTheIdleGapOfAnOpenExtendedSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	seedV1(t, path, true)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	at := func(m int) int64 { return t0.Add(time.Duration(m) * time.Minute).UnixNano() }
	_, err = raw.Exec(`UPDATE sessions SET stopped_at = ends_at WHERE stopped_at IS NULL`)
	if err == nil {
		_, err = raw.Exec(`INSERT INTO sessions(id, name, started_at, ends_at, stopped_at, planned_ns) VALUES (9, 'gap', ?, ?, NULL, ?)`,
			at(1000), at(1060), int64(30*time.Minute))
	}
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	s := openAt(t, path, &clock{})
	now := t0.Add(1050 * time.Minute)
	got, err := s.TasksSince(now.Add(-10*time.Minute), now)
	if err != nil || len(got) != 1 || got[0].ID != 9 || got[0].Worked != 10*time.Minute {
		t.Errorf("log 10m at T+50m = %+v, %v; want task 9 with 10m worked", got, err)
	}
	if _, _, err := s.at(now).Stop(); err != nil {
		t.Fatal(err)
	}
	if task, _ := s.Task(9); task.Total != 20*time.Minute {
		t.Errorf("total after stopping at T+50m = %v, want 20m (15m + 5m)", task.Total)
	}
}

// TestUpgradeToV3RepairsBadWindows opens a version 2 database holding a
// negative window and a window with an idle gap, as earlier builds could leave.
func TestUpgradeToV3RepairsBadWindows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	copyV2(t, path, 2)
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	at := func(m int) int64 { return t0.Add(time.Duration(m) * time.Minute).UnixNano() }
	_, err = raw.Exec(`INSERT INTO windows(task_id, started_at, ends_at, stopped_at, planned_ns) VALUES
		(1, ?, ?, ?, ?), (1, ?, ?, ?, ?)`,
		at(100), at(125), at(85), int64(25*time.Minute),
		at(200), at(260), at(260), int64(30*time.Minute))
	raw.Close()
	if err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if task, err := s.Task(1); err != nil || task.Total != 35*time.Minute {
		t.Errorf("total = %v, %v; want 35m (5m + 0s + 30m)", task.Total, err)
	}
	ws, _ := s.Windows(1)
	if len(ws) != 3 || ws[1].Length() != 0 || !ws[2].StartedAt.Equal(t0.Add(230*time.Minute)) {
		t.Errorf("windows = %+v; want the negative one at 0s and the gapped one starting at 12:50", ws)
	}
	if n := rawCount(t, path, `PRAGMA user_version`); n != schemaVersion {
		t.Errorf("user_version = %d, want %d", n, schemaVersion)
	}
	if n := rawCount(t, path+".pre-v3.bak", `SELECT count(*) FROM windows WHERE stopped_at < started_at`); n != 1 {
		t.Errorf("backup holds %d negative windows, want the 1 from before the repair", n)
	}
}

func TestUpgradeToV3WithNothingToRepairWritesNoBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	copyV2(t, path, 2)
	if task, err := open(t, path).Task(1); err != nil || task.Total != 5*time.Minute {
		t.Errorf("task 1 = %+v, %v", task, err)
	}
	if baks, _ := filepath.Glob(path + ".pre-v*"); len(baks) != 0 {
		t.Errorf("backups written: %v", baks)
	}
	if n := rawCount(t, path, `PRAGMA user_version`); n != schemaVersion {
		t.Errorf("user_version = %d, want %d", n, schemaVersion)
	}
}

func TestOpenPathWithLeadingDoubleSlash(t *testing.T) {
	dir := t.TempDir()
	s := open(t, "/"+filepath.Join(dir, "timebox.db"))
	if _, _, _, err := s.Start("x", nil, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "timebox.db")); err != nil {
		t.Errorf("database not at the cleaned path: %v", err)
	}
}
