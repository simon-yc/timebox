package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/simon-yc/timebox/internal/store"
)

func TestParseStart(t *testing.T) {
	d, name, err := parseStart([]string{"25m", "write", "the", "docs"})
	if err != nil || d != 25*time.Minute || name != "write the docs" {
		t.Fatalf("got %v %q %v", d, name, err)
	}
	for _, args := range [][]string{nil, {"25m"}, {"25m", "  "}, {"soon", "x"}, {"0s", "x"}, {"-5m", "x"}, {"25", "x"}} {
		if _, _, err := parseStart(args); err == nil {
			t.Errorf("parseStart(%q) should fail", args)
		}
	}
}

func TestParseExtend(t *testing.T) {
	if d, err := parseExtend([]string{"10m"}); err != nil || d != 10*time.Minute {
		t.Fatalf("got %v %v", d, err)
	}
	for _, args := range [][]string{nil, {"10m", "5m"}, {"10m", "x"}, {"soon"}, {"0s"}, {"-5m"}, {"10"}} {
		if _, err := parseExtend(args); err == nil {
			t.Errorf("parseExtend(%q) should fail", args)
		}
	}
}

func TestParseNote(t *testing.T) {
	if got, err := parseNote([]string{" fix ", "the bug "}); err != nil || got != "fix  the bug" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := parseNote([]string{" ", ""}); err == nil {
		t.Fatal("blank note should fail")
	}
}

func TestFormatting(t *testing.T) {
	clock := map[time.Duration]string{
		25 * time.Minute:                  "25:00",
		90*time.Second + time.Millisecond: "01:31",
		time.Hour:                         "01:00:00",
		-time.Second:                      "00:00",
	}
	for d, want := range clock {
		if got := formatClock(d); got != want {
			t.Errorf("formatClock(%v) = %q, want %q", d, got, want)
		}
	}
	rem := map[time.Duration]string{
		12*time.Minute + 5*time.Second: "12m 05s",
		time.Hour + 2*time.Minute:      "1h 02m 00s",
		0:                              "time is up",
		-time.Minute:                   "time is up",
	}
	for d, want := range rem {
		if got := formatRemaining(d); got != want {
			t.Errorf("formatRemaining(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRenderStatus(t *testing.T) {
	start := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)
	s := store.Session{ID: 1, Name: "deep work", StartedAt: start, EndsAt: start.Add(25 * time.Minute)}
	notes := []store.Note{
		{Body: "first", CreatedAt: start.Add(time.Minute)},
		{Body: "second", CreatedAt: start.Add(2*time.Minute + 3*time.Second)},
	}
	want := "Session: deep work\nStarted: 2026-01-02 09:00:00\nEnds: 2026-01-02 09:25:00\nRemaining: 12m 05s\n" +
		"Notes (2):\n  [09:01:00] first\n  [09:02:03] second\n"
	if got := renderStatus(s, notes, start.Add(12*time.Minute+55*time.Second)); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	got := renderStatus(s, nil, start.Add(time.Hour))
	if !strings.Contains(got, "Remaining: time is up\n") || !strings.HasSuffix(got, "Notes (0):\n  (none)\n") {
		t.Errorf("empty/expired status wrong:\n%s", got)
	}
}

func TestParseLog(t *testing.T) {
	ok := []struct {
		args  []string
		d     time.Duration
		label string
	}{
		{nil, 24 * time.Hour, "24h"},
		{[]string{"3d"}, 72 * time.Hour, "3d"},
		{[]string{"36h"}, 36 * time.Hour, "36h"},
		{[]string{"90m"}, 90 * time.Minute, "90m"},
		{[]string{"1h30m"}, 90 * time.Minute, "1h30m"},
	}
	for _, c := range ok {
		d, label, err := parseLog(c.args)
		if err != nil || d != c.d || label != c.label {
			t.Errorf("parseLog(%q) = %v %q %v, want %v %q", c.args, d, label, err, c.d, c.label)
		}
	}
	for _, args := range [][]string{{"x"}, {"d"}, {"1.5d"}, {"0d"}, {"-2d"}, {"0s"}, {"-5m"}, {"24"}, {"99999999999d"}, {"1h", "2h"}} {
		if _, _, err := parseLog(args); err == nil {
			t.Errorf("parseLog(%q) should fail", args)
		}
	}
	if _, _, err := parseLog([]string{"x"}); err == nil || err.Error() != `invalid window "x" (try 24h, 3d, 90m)` {
		t.Errorf("error text = %v", err)
	}
}

func TestFormatPlanned(t *testing.T) {
	cases := map[time.Duration]string{
		25 * time.Minute:                      "25m",
		time.Hour:                             "1h",
		90 * time.Minute:                      "1h30m",
		90 * time.Second:                      "1m30s",
		45 * time.Second:                      "45s",
		time.Hour + 5*time.Second:             "1h0m5s",
		25*time.Minute + 400*time.Millisecond: "25m",
	}
	for d, want := range cases {
		if got := formatPlanned(d); got != want {
			t.Errorf("formatPlanned(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRenderLog(t *testing.T) {
	at := func(month time.Month, day, h, m, sec int) time.Time {
		return time.Date(2026, month, day, h, m, sec, 0, time.Local)
	}
	stopped := at(time.November, 30, 17, 36, 0)
	sessions := []store.Session{
		{ID: 3, Name: "second thing", StartedAt: at(time.December, 1, 17, 40, 0), EndsAt: at(time.December, 1, 18, 5, 0)},
		{ID: 2, Name: "write the design doc", StartedAt: at(time.November, 30, 17, 11, 0), EndsAt: at(time.November, 30, 17, 36, 0), StoppedAt: &stopped},
		{ID: 1, Name: "plan the week", StartedAt: at(time.November, 30, 9, 0, 0), EndsAt: at(time.November, 30, 10, 30, 0), StoppedAt: &stopped},
	}
	notes := map[int64][]store.Note{
		2: {
			{Body: "found the flaky test", CreatedAt: at(time.November, 30, 17, 15, 2)},
			{Body: "fixed it", CreatedAt: at(time.November, 30, 17, 18, 40)},
		},
	}
	want := "2026-12-01\n" +
		"  17:40-       second thing  (active, 25m planned)\n" +
		"    (no notes)\n" +
		"\n" +
		"2026-11-30\n" +
		"  17:11-17:36  write the design doc  (25m planned)\n" +
		"    [17:15:02] found the flaky test\n" +
		"    [17:18:40] fixed it\n" +
		"  09:00-17:36  plan the week  (1h30m planned)\n" +
		"    (no notes)\n"
	if got := renderLog(sessions, notes, "3d"); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	if got, want := renderLog(nil, nil, "3d"), "No sessions in the last 3d.\n"; got != want {
		t.Errorf("empty = %q, want %q", got, want)
	}
}

func TestEscapeAppleScript(t *testing.T) {
	if got := escapeAppleScript(`say "hi" \ bye`); got != `say \"hi\" \\ bye` {
		t.Errorf("got %s", got)
	}
}

func TestCountdown(t *testing.T) {
	start := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)
	s := store.Session{ID: 7, Name: "focus", StartedAt: start, EndsAt: start.Add(3 * time.Second)}
	stay := func() (store.Session, error) { return s, nil }

	// script answers active() with one reply per tick, then reports the
	// session stopped, which is how a real countdown ends after time-up.
	type reply struct {
		ends time.Duration // deadline offset from start; ignored when err is set
		err  error
	}
	ends := func(d time.Duration) reply { return reply{ends: d} }
	script := func(replies ...reply) func() (store.Session, error) {
		return func() (store.Session, error) {
			if len(replies) == 0 {
				return store.Session{}, store.ErrNoActive
			}
			r := replies[0]
			replies = replies[1:]
			if r.err != nil {
				return store.Session{}, r.err
			}
			cur := s
			cur.EndsAt = start.Add(r.ends)
			return cur, nil
		}
	}
	sec := func(ns ...int) []time.Duration {
		var ds []time.Duration
		for _, n := range ns {
			ds = append(ds, time.Duration(n)*time.Second)
		}
		return ds
	}

	run := func(ctx context.Context, active func() (store.Session, error), ticks ...time.Duration) (string, int, []string) {
		tick := make(chan time.Time, len(ticks))
		for _, d := range ticks {
			tick <- start.Add(d)
		}
		var out bytes.Buffer
		var notified []string
		code := countdown(ctx, &out, s, active, tick, func(n string) { notified = append(notified, n) })
		return out.String(), code, notified
	}
	const timeUp = "\nTime is up: focus. Run \"timebox extend <duration>\" or \"timebox stop\".\n"

	t.Run("time up notifies once and keeps running until stop", func(t *testing.T) {
		d3 := ends(3 * time.Second)
		out, code, notified := run(context.Background(), script(d3, d3, d3, d3, d3), sec(1, 2, 3, 4, 5, 6)...)
		if code != 0 || len(notified) != 1 || notified[0] != "focus" {
			t.Fatalf("code=%d notified=%q", code, notified)
		}
		for _, want := range []string{"\rRemaining: 00:03 ", "\rRemaining: 00:02 ", "\rRemaining: 00:01 ", timeUp} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q: %q", want, out)
			}
		}
		after := out[strings.Index(out, timeUp)+len(timeUp):]
		if after != "\nSession stopped.\n" || strings.Count(out, "Time is up") != 1 {
			t.Errorf("after time-up = %q, want only the stop line", after)
		}
	})

	t.Run("extend after time-up resumes and notifies again", func(t *testing.T) {
		d3, d9 := ends(3*time.Second), ends(9*time.Second)
		out, code, notified := run(context.Background(), script(d3, d3, d3, d9, d9, d9, d9), sec(1, 3, 4, 6, 8, 9, 10, 11)...)
		if code != 0 || len(notified) != 2 {
			t.Fatalf("code=%d notified=%q", code, notified)
		}
		if got := strings.Count(out, timeUp); got != 2 {
			t.Errorf("time-up lines = %d, want 2: %q", got, out)
		}
		const extended = "\nExtended. Now ends at 09:00:09.\n"
		if strings.Count(out, extended) != 1 {
			t.Errorf("want one %q in %q", extended, out)
		}
		order := []string{timeUp, extended, "\rRemaining: 00:03 ", "\rRemaining: 00:01 ", timeUp, "\nSession stopped.\n"}
		rest := out
		for _, want := range order {
			i := strings.Index(rest, want)
			if i < 0 {
				t.Fatalf("missing %q (in order) in %q", want, out)
			}
			rest = rest[i+len(want):]
		}
	})

	t.Run("extend before time-up changes remaining and notifies at the new deadline", func(t *testing.T) {
		d3, d10 := ends(3*time.Second), ends(10*time.Second)
		out, code, notified := run(context.Background(), script(d3, d10, d10, d10, d10), sec(1, 2, 3, 9, 10, 11)...)
		if code != 0 || len(notified) != 1 {
			t.Fatalf("code=%d notified=%q", code, notified)
		}
		for _, want := range []string{"\rRemaining: 00:02 ", "\rRemaining: 00:08 ", "\rRemaining: 00:07 ", "\rRemaining: 00:01 ", timeUp} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q: %q", want, out)
			}
		}
		if strings.Contains(out, "Extended.") || strings.Index(out, timeUp) < strings.Index(out, "\rRemaining: 00:01 ") {
			t.Errorf("unexpected Extended line or early time-up: %q", out)
		}
	})

	t.Run("stopped session exits without notifying", func(t *testing.T) {
		gone := func() (store.Session, error) { return store.Session{}, store.ErrNoActive }
		out, code, notified := run(context.Background(), gone, 5*time.Second)
		if code != 0 || len(notified) != 0 || !strings.HasSuffix(out, "\nSession stopped.\n") {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
	})

	t.Run("replaced session counts as stopped", func(t *testing.T) {
		other := func() (store.Session, error) { return store.Session{ID: 8}, nil }
		out, code, notified := run(context.Background(), other, 5*time.Second)
		if code != 0 || len(notified) != 0 || !strings.Contains(out, "Session stopped.") {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
	})

	t.Run("transient store error keeps the last known deadline", func(t *testing.T) {
		busy := reply{err: context.DeadlineExceeded}
		// Never read a deadline: the start-time one applies and time-up fires.
		_, code, notified := run(context.Background(), script(busy, busy, busy), sec(1, 2, 3, 4)...)
		if code != 0 || len(notified) != 1 {
			t.Fatalf("code=%d notified=%q", code, notified)
		}
		// An extension already seen survives a later error.
		out, code, notified := run(context.Background(), script(ends(10*time.Second), busy), sec(1, 5, 6)...)
		if code != 0 || len(notified) != 0 || !strings.Contains(out, "\rRemaining: 00:05 ") {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
	})

	t.Run("signal leaves session active", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out, code, notified := run(ctx, stay)
		want := "\nTimer closed. Session \"focus\" is still active; use \"timebox note\", \"timebox status\", or \"timebox stop\".\n"
		if code != 130 || len(notified) != 0 || !strings.HasSuffix(out, want) {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
	})
}

func TestRunUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 0 || !strings.Contains(out.String(), "Usage:") {
			t.Errorf("run(%q) = %d %q", args, code, out.String())
		}
	}
	for _, args := range [][]string{{"bogus"}, {"extend"}, {"extend", "10m", "5m"}, {"extend", "soon"}, {"extend", "0s"}, {"extend", "-5m"}, {"start"}, {"start", "25m"}, {"note", " "}, {"status", "x"}, {"stop", "x"}, {"log", "1h", "2h"}, {"log", "soon"}, {"log", "0d"}, {"log", "-1h"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || !strings.Contains(errb.String(), "Usage:") {
			t.Errorf("run(%q) = %d %q", args, code, errb.String())
		}
	}
}

func TestRunExtend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t.Setenv("TIMEBOX_GO_DB", path)

	var out, errb bytes.Buffer
	if code := run([]string{"extend", "10m"}, &out, &errb); code != 1 || out.Len() != 0 ||
		errb.String() != "Error: no active session. Start one with \"timebox start\".\n" {
		t.Fatalf("no active: code=%d out=%q err=%q", code, out.String(), errb.String())
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Start("focus", 20*time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"extend", "10m"}, &out, &errb); code != 0 || errb.Len() != 0 {
		t.Fatalf("extend: code=%d err=%q", code, errb.String())
	}
	cur, err := st.Active()
	if err != nil {
		t.Fatal(err)
	}
	if want := "Extended \"focus\" by 10m. Now ends at " + cur.EndsAt.Format(timeFmt) + ".\n"; out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
	if got := cur.EndsAt.Sub(cur.StartedAt); got != 30*time.Minute {
		t.Errorf("planned = %v, want 30m", got)
	}
}
