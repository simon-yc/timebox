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
	}
	for d, want := range rem {
		if got := formatRemaining(d); got != want {
			t.Errorf("formatRemaining(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRenderStatus(t *testing.T) {
	start := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)
	s := store.Session{ID: 1, Name: "deep work", StartedAt: start, EndsAt: start.Add(25 * time.Minute), Planned: 20 * time.Minute}
	notes := []store.Note{
		{Body: "first", CreatedAt: start.Add(time.Minute)},
		{Body: "second", CreatedAt: start.Add(2*time.Minute + 3*time.Second)},
	}
	head := "Session: deep work\nStarted: 2026-01-02 09:00:00\nEnds: 2026-01-02 09:25:00\nPlanned: 20m\n"
	tail := "Notes (2):\n  [09:01:00] first\n  [09:02:03] second\n"
	const carryOn = `(notes still go to this session until the next "timebox start").` + "\n"

	if got, want := renderStatus(s, notes, start.Add(12*time.Minute+55*time.Second)), head+"Remaining: 12m 05s\n"+tail; got != want {
		t.Errorf("running:\n%s\nwant:\n%s", got, want)
	}

	// Time-up and stopped sessions still take notes, and the state line says so.
	timeUp := renderStatus(s, nil, start.Add(time.Hour))
	if want := head + "Time is up " + carryOn + "Notes (0):\n  (none)\n"; timeUp != want {
		t.Errorf("time-up:\n%s\nwant:\n%s", timeUp, want)
	}
	stopped := start.Add(10*time.Minute + 7*time.Second)
	s.StoppedAt = &stopped
	if got, want := renderStatus(s, notes, start.Add(time.Hour)), head+"Stopped at 09:10:07 "+carryOn+tail; got != want {
		t.Errorf("stopped:\n%s\nwant:\n%s", got, want)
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
	now := at(time.December, 1, 17, 50, 0)
	sessions := []store.Session{
		{ID: 4, Name: "running thing", StartedAt: at(time.December, 1, 17, 45, 0), EndsAt: at(time.December, 1, 18, 10, 0), Planned: 25 * time.Minute},
		{ID: 3, Name: "second thing", StartedAt: at(time.December, 1, 17, 15, 0), EndsAt: at(time.December, 1, 17, 40, 0), Planned: 20 * time.Minute},
		{ID: 2, Name: "write the design doc", StartedAt: at(time.November, 30, 17, 11, 0), EndsAt: at(time.November, 30, 17, 36, 0), StoppedAt: &stopped, Planned: 25 * time.Minute},
		{ID: 1, Name: "plan the week", StartedAt: at(time.November, 30, 9, 0, 0), EndsAt: at(time.November, 30, 10, 30, 0), StoppedAt: &stopped, Planned: 90 * time.Minute},
	}
	notes := map[int64][]store.Note{
		2: {
			{Body: "found the flaky test", CreatedAt: at(time.November, 30, 17, 15, 2)},
			{Body: "fixed it", CreatedAt: at(time.November, 30, 17, 18, 40)},
		},
	}
	want := "2026-12-01\n" +
		"  17:45-       running thing  (active, 25m planned)\n" +
		"    (no notes)\n" +
		"  17:15-17:40  second thing  (time up, 20m planned)\n" +
		"    (no notes)\n" +
		"\n" +
		"2026-11-30\n" +
		"  17:11-17:36  write the design doc  (25m planned)\n" +
		"    [17:15:02] found the flaky test\n" +
		"    [17:18:40] fixed it\n" +
		"  09:00-17:36  plan the week  (1h30m planned)\n" +
		"    (no notes)\n"
	if got := renderLog(sessions, notes, "3d", now); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	if got, want := renderLog(nil, nil, "3d", now), "No sessions in the last 3d.\n"; got != want {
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

	// fetcher answers each tick with the next reply, then repeats the last.
	type reply struct {
		s   store.Session
		err error
	}
	fetcher := func(replies ...reply) func(int64) (store.Session, error) {
		return func(id int64) (store.Session, error) {
			if id != s.ID {
				t.Errorf("fetched session %d, want %d", id, s.ID)
			}
			r := replies[0]
			if len(replies) > 1 {
				replies = replies[1:]
			}
			return r.s, r.err
		}
	}
	same := reply{s: s}
	busy := reply{err: context.DeadlineExceeded}
	stopped := func() reply {
		at := start.Add(time.Second)
		cur := s
		cur.StoppedAt = &at
		return reply{s: cur}
	}
	extended := func(d time.Duration) reply {
		cur := s
		cur.EndsAt = start.Add(d)
		return reply{s: cur}
	}

	run := func(ctx context.Context, fetch func(int64) (store.Session, error), ticks ...int) (string, int, []string) {
		tick := make(chan time.Time, len(ticks))
		for _, n := range ticks {
			tick <- start.Add(time.Duration(n) * time.Second)
		}
		var out bytes.Buffer
		var notified []string
		code := countdown(ctx, &out, fetch, s, start, tick, func(n string) { notified = append(notified, n) })
		return out.String(), code, notified
	}
	const timeUp = "\nTime is up: focus.\nAdd notes with \"timebox note\", run \"timebox extend 10m\" for more time, or \"timebox start\" the next session.\n"

	t.Run("time up exits 0 and notifies once", func(t *testing.T) {
		// A fourth tick is queued; the countdown must not consume it.
		out, code, notified := run(context.Background(), fetcher(same), 1, 2, 3, 4)
		if code != 0 || len(notified) != 1 || notified[0] != "focus" {
			t.Fatalf("code=%d notified=%q", code, notified)
		}
		want := "\rRemaining: 00:03 \rRemaining: 00:02 \rRemaining: 00:01 " + timeUp
		if out != want {
			t.Errorf("got %q, want %q", out, want)
		}
	})

	t.Run("stopped session exits without notifying, even past its deadline", func(t *testing.T) {
		out, code, notified := run(context.Background(), fetcher(same, stopped()), 1, 5)
		if code != 0 || len(notified) != 0 || !strings.HasSuffix(out, "\nSession stopped.\n") {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
	})

	t.Run("extended from another pane exits without notifying", func(t *testing.T) {
		const handoff = "\nExtended to 09:00:13 from another pane; the countdown continues there.\n"
		for _, tick := range []int{1, 4} { // before and after the old deadline
			out, code, notified := run(context.Background(), fetcher(extended(13*time.Second)), tick)
			if code != 0 || len(notified) != 0 || !strings.HasSuffix(out, handoff) || strings.Contains(out, "Time is up") {
				t.Errorf("tick %d: code=%d notified=%q out=%q", tick, code, notified, out)
			}
		}
	})

	t.Run("transient store error keeps the last known deadline", func(t *testing.T) {
		out, code, notified := run(context.Background(), fetcher(busy), 1, 2, 3)
		if code != 0 || len(notified) != 1 || !strings.HasSuffix(out, timeUp) {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
		// An error is not a stop: the timer keeps drawing until the next good read.
		out, code, notified = run(context.Background(), fetcher(busy, same, busy, stopped()), 1, 1, 2, 2)
		if code != 0 || len(notified) != 0 || !strings.Contains(out, "\rRemaining: 00:01 ") || !strings.HasSuffix(out, "\nSession stopped.\n") {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
	})

	t.Run("signal leaves session running", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out, code, notified := run(ctx, fetcher(same))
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

// runCLI runs the CLI against the database at the TIMEBOX_GO_DB path.
func runCLI(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRunWithoutRunningSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t.Setenv("TIMEBOX_GO_DB", path)

	const noSession = "Error: no session yet. Start one with \"timebox start\".\n"
	const noExtend = "Error: no running or timed-up session to extend. Start one with \"timebox start\".\n"
	if code, out, errs := runCLI("extend", "10m"); code != 1 || out != "" || errs != noExtend {
		t.Fatalf("extend, no session: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, errs := runCLI("note", "x"); code != 1 || out != "" || errs != noSession {
		t.Fatalf("note, no session: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := runCLI("status"); code != 0 || out != "No sessions yet.\n" {
		t.Fatalf("status, no session: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("stop"); code != 0 || out != "No running session.\n" {
		t.Fatalf("stop, no session: code=%d out=%q", code, out)
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.Start("focus", 20*time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := runCLI("start", "5m", "other"); code != 1 || out != "" ||
		errs != "Error: a session is already active. Run \"timebox status\".\n" {
		t.Fatalf("start while running: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := runCLI("stop"); code != 0 || out != "Stopped \"focus\". Kept 0 note(s).\n" {
		t.Fatalf("stop: code=%d out=%q", code, out)
	}

	// The stopped session is still the one notes, status and log talk about.
	if code, out, _ := runCLI("note", "late thought"); code != 0 || !strings.HasPrefix(out, "Saved note #1 at ") || !strings.HasSuffix(out, " to \"focus\".\n") {
		t.Fatalf("note after stop: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("status"); code != 0 || !strings.Contains(out, "Stopped at ") || !strings.Contains(out, "] late thought\n") {
		t.Fatalf("status after stop: code=%d out=%q", code, out)
	}
	if code, out, errs := runCLI("extend", "10m"); code != 1 || out != "" || errs != noExtend {
		t.Fatalf("extend after stop: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := runCLI("stop"); code != 0 || out != "No running session.\n" {
		t.Fatalf("second stop: code=%d out=%q", code, out)
	}
}
