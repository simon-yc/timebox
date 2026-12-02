package store

import (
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
	if _, err := c.Active(); !errors.Is(err, ErrNoActive) {
		t.Errorf("Active after stop: err = %v, want ErrNoActive", err)
	}
}

func TestSessionLifecycleErrors(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "timebox.db"))
	now := time.Now()

	if _, err := s.AddNote("x", now); !errors.Is(err, ErrNoActive) {
		t.Errorf("AddNote with nothing active: err = %v, want ErrNoActive", err)
	}
	if _, err := s.Stop(now); !errors.Is(err, ErrNoActive) {
		t.Errorf("Stop with nothing active: err = %v, want ErrNoActive", err)
	}
	if _, err := s.Active(); !errors.Is(err, ErrNoActive) {
		t.Errorf("Active with nothing active: err = %v, want ErrNoActive", err)
	}

	first, err := s.Start("one", time.Hour, now)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.Start("two", time.Hour, now); !errors.Is(err, ErrActiveSession) {
		t.Errorf("Start while active: err = %v, want ErrActiveSession", err)
	}
	if active, err := s.Active(); err != nil || active.ID != first.ID {
		t.Errorf("Active = %+v, %v; want session %d", active, err, first.ID)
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

func TestRejectsEmptyInput(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "timebox.db"))
	now := time.Now()
	if _, err := s.Start("", time.Hour, now); err == nil {
		t.Error("Start with empty name succeeded")
	}
	if _, err := s.Start("ok", time.Hour, now); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := s.AddNote("", now); err == nil || errors.Is(err, ErrNoActive) {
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
	if active, err := a.Active(); err != nil || !active.EndsAt.Equal(got.EndsAt) {
		t.Errorf("Active after extend = %+v, %v; want EndsAt %v", active, err, got.EndsAt)
	}

	// After time-up the extension counts from now (ends 10:30, now 10:45 -> 10:55).
	got, err = b.Extend(10*time.Minute, t0.Add(45*time.Minute))
	if err != nil {
		t.Fatalf("Extend after time-up: %v", err)
	}
	if want := t0.Add(55 * time.Minute); !got.EndsAt.Equal(want) {
		t.Errorf("after time-up: EndsAt = %v, want %v", got.EndsAt, want)
	}

	if _, err := a.Stop(t0.Add(50 * time.Minute)); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := b.Extend(time.Minute, t0.Add(51*time.Minute)); !errors.Is(err, ErrNoActive) {
		t.Errorf("Extend after stop: err = %v, want ErrNoActive", err)
	}
}
