package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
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

func TestParseStartCollapsesWhitespace(t *testing.T) {
	_, name, err := parseStart([]string{"25m", "write\n[09:00:00]", "forged\t\r\nrow", "  "})
	if err != nil || name != "write [09:00:00] forged row" {
		t.Fatalf("got %q %v", name, err)
	}
}

func TestParseDuration(t *testing.T) {
	ok := map[string]time.Duration{
		"1s":     time.Second,
		"1000ms": time.Second,
		"90s":    90 * time.Second,
		"25m":    25 * time.Minute,
		"2h":     2 * time.Hour,
		"120m":   2 * time.Hour,
	}
	for arg, want := range ok {
		if d, err := parseDuration(arg); err != nil || d != want {
			t.Errorf("parseDuration(%q) = %v %v, want %v", arg, d, err, want)
		}
	}
	const bounds = "duration must be whole seconds between 1s and 2h"
	for _, arg := range []string{"0s", "-5m", "500ms", "1300ms", "1s1ns", "2h1s", "121m", "24h", "2562047h"} {
		if _, err := parseDuration(arg); err == nil || err.Error() != bounds {
			t.Errorf("parseDuration(%q) error = %v, want %q", arg, err, bounds)
		}
	}
	if _, err := parseDuration("soon"); err == nil {
		t.Error(`parseDuration("soon") should fail`)
	}
}

func TestParseExtend(t *testing.T) {
	for _, c := range []struct {
		args []string
		d    time.Duration
		id   int64 // 0 for none
	}{
		{[]string{"10m"}, 10 * time.Minute, 0},
		{[]string{"2h", "3"}, 2 * time.Hour, 3},
		{[]string{"90s", "#3"}, 90 * time.Second, 3},
		{[]string{"10m", "#12"}, 10 * time.Minute, 12},
	} {
		d, id, err := parseExtend(c.args)
		if err != nil || d != c.d || (id == nil) != (c.id == 0) || (id != nil && *id != c.id) {
			t.Errorf("parseExtend(%q) = %v %v %v, want %v id %d", c.args, d, id, err, c.d, c.id)
		}
	}
	for _, args := range [][]string{nil, {"10m", "3", "4"}, {"10m", "x"}, {"10m", "#"}, {"10m", "##3"}, {"10m", "0"}, {"10m", "#0"}, {"10m", "-1"}, {"10m", "1.5"}, {"10m", "99999999999999999999"}, {"soon"}, {"0s"}, {"-5m"}, {"10"}, {"2h1s", "3"}, {"3", "10m"}} {
		if _, _, err := parseExtend(args); err == nil {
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

func TestRenderMultiLineNote(t *testing.T) {
	start := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)
	task := store.Task{ID: 1, Name: "deep work", Total: 25 * time.Minute, LastActive: start}
	w := store.Window{ID: 1, TaskID: 1, StartedAt: start, EndsAt: start.Add(25 * time.Minute), Planned: 25 * time.Minute}
	notes := []store.Note{
		{Body: "line one\n[09:59:59] forged entry\r\n  Task: fake", CreatedAt: start.Add(time.Minute)},
		{Body: "next", CreatedAt: start.Add(2 * time.Minute)},
	}
	gotStatus := renderStatus(task, w, notes, start.Add(time.Minute))
	wantStatus := "Notes (2):\n" +
		"  [09:01:00] line one\n" +
		"             [09:59:59] forged entry\n" +
		"               Task: fake\n" +
		"  [09:02:00] next\n"
	if !strings.HasSuffix(gotStatus, wantStatus) {
		t.Errorf("status:\n%s\nwant suffix:\n%s", gotStatus, wantStatus)
	}
	gotLog := renderLog([]store.Task{task}, map[int64][]store.Note{1: notes}, "24h", start.Add(time.Minute), 0)
	wantLog := "    [09:01:00] line one\n" +
		"               [09:59:59] forged entry\n" +
		"                 Task: fake\n" +
		"    [09:02:00] next\n"
	if !strings.HasSuffix(gotLog, wantLog) {
		t.Errorf("log:\n%s\nwant suffix:\n%s", gotLog, wantLog)
	}
}

func TestRenderStatus(t *testing.T) {
	start := time.Date(2026, 1, 2, 9, 0, 0, 0, time.Local)
	task := store.Task{ID: 7, Name: "deep work", Total: 45 * time.Minute, LastActive: start}
	w := store.Window{ID: 9, TaskID: 7, StartedAt: start, EndsAt: start.Add(25 * time.Minute), Planned: 20 * time.Minute}
	notes := []store.Note{
		{Body: "first", CreatedAt: start.Add(time.Minute)},
		{Body: "second", CreatedAt: start.Add(2*time.Minute + 3*time.Second)},
	}
	head := "Task: #7 deep work\nTotal: 45m\nStarted: 2026-01-02 09:00:00\nEnds: 2026-01-02 09:25:00\n"
	tail := "Notes (2):\n  [09:01:00] first\n  [09:02:03] second\n"
	const carryOn = `(notes still go to this task until you start or extend another).` + "\n"

	if got, want := renderStatus(task, w, notes, start.Add(12*time.Minute+55*time.Second)),
		"Task: #7 deep work\nTotal: 45m, running\nStarted: 2026-01-02 09:00:00\nEnds: 2026-01-02 09:25:00\nRemaining: 12m 05s\n"+tail; got != want {
		t.Errorf("running:\n%s\nwant:\n%s", got, want)
	}

	// Time-up and stopped windows still take notes, and the state line says so.
	timeUp := renderStatus(task, w, nil, start.Add(time.Hour))
	if want := head + "Time is up " + carryOn + "Notes (0):\n  (none)\n"; timeUp != want {
		t.Errorf("time-up:\n%s\nwant:\n%s", timeUp, want)
	}
	stopped := start.Add(10*time.Minute + 7*time.Second)
	w.StoppedAt = &stopped
	if got, want := renderStatus(task, w, notes, start.Add(time.Hour)), head+"Stopped at 09:10:07 "+carryOn+tail; got != want {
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

func TestFormatDuration(t *testing.T) {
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
		if got := formatDuration(d); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRenderLog(t *testing.T) {
	at := func(month time.Month, day, h, m, sec int) time.Time {
		return time.Date(2026, month, day, h, m, sec, 0, time.Local)
	}
	now := at(time.December, 1, 17, 50, 0)
	tasks := []store.Task{
		{ID: 4, Name: "running thing", Total: 25 * time.Minute, LastActive: at(time.December, 1, 17, 45, 0)},
		{ID: 2, Name: "write the design doc", Total: 70 * time.Minute, LastActive: at(time.December, 1, 14, 20, 0)},
		{ID: 1, Name: "plan the week", Total: 90 * time.Minute, LastActive: at(time.November, 30, 9, 0, 0)},
	}
	notes := map[int64][]store.Note{
		2: {
			{Body: "found the flaky test", CreatedAt: at(time.November, 30, 17, 15, 2)},
			{Body: "fixed it", CreatedAt: at(time.December, 1, 14, 21, 40)},
		},
	}
	want := "#4  running thing  25m total, running  last 17:45\n" +
		"    (no notes)\n" +
		"#2  write the design doc  1h10m total  last 14:20\n" +
		"    [17:15:02] found the flaky test\n" +
		"    [14:21:40] fixed it\n" +
		"#1  plan the week  1h30m total  last Nov 30 09:00\n" +
		"    (no notes)\n"
	if got := renderLog(tasks, notes, "3d", now, 4); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	// Without a running window nothing is labelled running.
	if got := renderLog(tasks[:1], nil, "3d", now, 0); got != "#4  running thing  25m total  last 17:45\n    (no notes)\n" {
		t.Errorf("got:\n%s", got)
	}

	if got, want := renderLog(nil, nil, "3d", now, 0), "No tasks in the last 3d.\n"; got != want {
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
	w := store.Window{ID: 7, TaskID: 3, StartedAt: start, EndsAt: start.Add(3 * time.Second)}

	// fetcher answers each tick with the next reply, then repeats the last.
	type reply struct {
		w   store.Window
		err error
	}
	fetcher := func(replies ...reply) func(int64) (store.Window, error) {
		return func(id int64) (store.Window, error) {
			if id != w.ID {
				t.Errorf("fetched window %d, want %d", id, w.ID)
			}
			r := replies[0]
			if len(replies) > 1 {
				replies = replies[1:]
			}
			return r.w, r.err
		}
	}
	same := reply{w: w}
	busy := reply{err: context.DeadlineExceeded}
	stopped := func() reply {
		at := start.Add(time.Second)
		cur := w
		cur.StoppedAt = &at
		return reply{w: cur}
	}
	extended := func(d time.Duration) reply {
		cur := w
		cur.EndsAt = start.Add(d)
		return reply{w: cur}
	}

	run := func(ctx context.Context, fetch func(int64) (store.Window, error), ticks ...int) (string, int, []string) {
		tick := make(chan time.Time, len(ticks))
		for _, n := range ticks {
			tick <- start.Add(time.Duration(n) * time.Second)
		}
		var out bytes.Buffer
		var notified []string
		wait := func(time.Duration) <-chan time.Time { return tick }
		code := countdown(ctx, &out, fetch, "focus", w, start, wait, func(n string) { notified = append(notified, n) })
		return out.String(), code, notified
	}
	const timeUp = "\nTime is up: focus.\nAdd notes with \"timebox note\", run \"timebox extend 10m\" for more time, or \"timebox start\" the next task.\n"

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

	t.Run("wakes at the deadline between ticks", func(t *testing.T) {
		// A fake clock: each wait of d returns the time d later and records d.
		odd := w
		odd.EndsAt = start.Add(2500 * time.Millisecond)
		now := start
		var waits []time.Duration
		wait := func(d time.Duration) <-chan time.Time {
			waits = append(waits, d)
			now = now.Add(d)
			c := make(chan time.Time, 1)
			c <- now
			return c
		}
		var out bytes.Buffer
		var notified []string
		code := countdown(context.Background(), &out, func(int64) (store.Window, error) { return odd, nil }, "focus", odd, start, wait, func(n string) { notified = append(notified, n) })
		wantWaits := []time.Duration{time.Second, time.Second, 500 * time.Millisecond}
		if code != 0 || len(notified) != 1 || !slices.Equal(waits, wantWaits) || !now.Equal(odd.EndsAt) {
			t.Fatalf("code=%d notified=%q waits=%v now=%v", code, notified, waits, now)
		}
		if !strings.HasSuffix(out.String(), timeUp) {
			t.Errorf("out = %q", out.String())
		}
	})

	t.Run("window closed at its deadline by another pane is time-up, notified once", func(t *testing.T) {
		for _, closedAfter := range []time.Duration{0, 40 * time.Millisecond} {
			at := w.EndsAt.Add(closedAfter)
			cur := w
			cur.StoppedAt = &at
			out, code, notified := run(context.Background(), fetcher(reply{w: cur}), 3)
			if code != 0 || len(notified) != 1 || notified[0] != "focus" || !strings.HasSuffix(out, timeUp) || strings.Contains(out, "Timer stopped") {
				t.Errorf("closed +%v: code=%d notified=%q out=%q", closedAfter, code, notified, out)
			}
		}
	})

	t.Run("stop before the deadline reports the stop without notifying", func(t *testing.T) {
		at := w.EndsAt.Add(-time.Nanosecond)
		cur := w
		cur.StoppedAt = &at
		out, code, notified := run(context.Background(), fetcher(reply{w: cur}), 3)
		if code != 0 || len(notified) != 0 || !strings.HasSuffix(out, "\nTimer stopped.\n") || strings.Contains(out, "Time is up") {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
	})

	t.Run("stopped window exits without notifying, even past its deadline", func(t *testing.T) {
		out, code, notified := run(context.Background(), fetcher(same, stopped()), 1, 5)
		if code != 0 || len(notified) != 0 || !strings.HasSuffix(out, "\nTimer stopped.\n") {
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
		if code != 0 || len(notified) != 0 || !strings.Contains(out, "\rRemaining: 00:01 ") || !strings.HasSuffix(out, "\nTimer stopped.\n") {
			t.Fatalf("code=%d notified=%q out=%q", code, notified, out)
		}
	})

	t.Run("signal leaves window running", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		out, code, notified := run(ctx, fetcher(same))
		want := "\nTimer closed. Task \"focus\" is still active; use \"timebox note\", \"timebox status\", or \"timebox stop\".\n"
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
	for _, args := range [][]string{{"bogus"}, {"extend"}, {"extend", "10m", "5m"}, {"extend", "10m", "3", "4"}, {"extend", "10m", "x"}, {"extend", "10m", "0"}, {"extend", "10m", "#-1"}, {"extend", "soon"}, {"extend", "0s"}, {"extend", "-5m"}, {"extend", "3h"}, {"extend", "2h1s", "3"}, {"start", "3h", "x"}, {"start", "2h1s", "x"}, {"start"}, {"start", "25m"}, {"note", " "}, {"status", "x"}, {"stop", "x"}, {"log", "1h", "2h"}, {"log", "soon"}, {"log", "0d"}, {"log", "-1h"}, {"log", "99999999d"}, {"start", "500ms", "x"}, {"start", "2562047h", "x"}, {"extend", "2562047h"}, {"extend", "1300ms"}} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 2 || !strings.Contains(errb.String(), "Usage:") {
			t.Errorf("run(%q) = %d %q", args, code, errb.String())
		}
	}
}

func TestRunHelpAfterCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t.Setenv("TIMEBOX_GO_DB", path)
	cmds := [][]string{{"start", "25m", "x"}, {"start"}, {"extend", "10m"}, {"extend", "10m", "#3"}, {"extend"}, {"note", "x"}, {"note"}, {"status"}, {"stop"}, {"log", "3d"}, {"log"}}
	for _, flag := range []string{"-h", "--help"} {
		for _, c := range cmds {
			for _, args := range [][]string{append(slices.Clone(c[:1]), flag), append(slices.Clone(c), flag)} {
				code, out, errs := runCLI(args...)
				if code != 0 || out != usage || errs != "" {
					t.Errorf("run(%q) = %d out=%q err=%q", args, code, out, errs)
				}
			}
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("help opened the database: %v", err)
	}

	// With data in place, help still changes nothing.
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, _, err := st.Start("focus", 20*time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"note", "--help"}, {"stop", "-h"}, {"start", "25m", "--help"}, {"extend", "5m", "-h"}, {"extend", "5m", "1", "-h"}} {
		if code, out, _ := runCLI(args...); code != 0 || out != usage {
			t.Errorf("run(%q) = %d %q", args, code, out)
		}
	}
	task, w, err := st.Current()
	if err != nil {
		t.Fatal(err)
	}
	notes, err := st.Notes(task.ID)
	if err != nil || len(notes) != 0 || task.ID != 1 || task.Name != "focus" || w.StoppedAt != nil || w.Planned != 20*time.Minute || task.Total != 20*time.Minute {
		t.Fatalf("help changed the database: %+v %+v notes=%v err=%v", task, w, notes, err)
	}
	if code, out, _ := runCLI("note", "fix", "the", "-h", "flag"); code != 0 || !strings.Contains(out, "Saved note #1") {
		t.Errorf("a note mentioning -h mid-text must be saved, got %d %q", code, out)
	}
}

// runCLI runs the CLI against the database at the TIMEBOX_GO_DB path.
func runCLI(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRunWithoutRunningWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t.Setenv("TIMEBOX_GO_DB", path)

	const noTask = "Error: no task yet. Start one with \"timebox start\".\n"
	if code, out, errs := runCLI("extend", "10m"); code != 1 || out != "" || errs != noTask {
		t.Fatalf("extend, no task: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, errs := runCLI("extend", "10m", "#1"); code != 1 || out != "" || errs != "Error: no task #1. Run \"timebox log\" to see task ids.\n" {
		t.Fatalf("extend unknown id: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, errs := runCLI("note", "x"); code != 1 || out != "" || errs != noTask {
		t.Fatalf("note, no task: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := runCLI("status"); code != 0 || out != "No tasks yet.\n" {
		t.Fatalf("status, no task: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("log"); code != 0 || out != "No tasks in the last 24h.\n" {
		t.Fatalf("log, no task: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("stop"); code != 0 || out != "No running timer.\n" {
		t.Fatalf("stop, no task: code=%d out=%q", code, out)
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, _, err := st.Start("focus", 20*time.Minute, time.Now()); err != nil {
		t.Fatal(err)
	}
	const running = "Error: #1 \"focus\" is still running. Run \"timebox stop\" first.\n"
	if code, out, errs := runCLI("start", "5m", "other"); code != 1 || out != "" || errs != running {
		t.Fatalf("start while running: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, errs := runCLI("extend", "5m", "9"); code != 1 || out != "" || errs != "Error: no task #9. Run \"timebox log\" to see task ids.\n" {
		t.Fatalf("extend unknown id while running: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := runCLI("stop"); code != 0 || out != "Stopped \"focus\". Kept 0 note(s).\n" {
		t.Fatalf("stop: code=%d out=%q", code, out)
	}

	// The stopped task is still the one notes and status talk about.
	if code, out, _ := runCLI("note", "late thought"); code != 0 || !strings.HasPrefix(out, "Saved note #1 at ") || !strings.HasSuffix(out, " to \"focus\".\n") {
		t.Fatalf("note after stop: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("status"); code != 0 || !strings.Contains(out, "Task: #1 focus\nTotal: ") || !strings.Contains(out, "Stopped at ") || !strings.Contains(out, "] late thought\n") {
		t.Fatalf("status after stop: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI("stop"); code != 0 || out != "No running timer.\n" {
		t.Fatalf("second stop: code=%d out=%q", code, out)
	}
}

// TestRunAfterSwitching drives status and log over two tasks that were
// interleaved, with the store standing in for the countdown commands.
func TestRunAfterSwitching(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t.Setenv("TIMEBOX_GO_DB", path)
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(d) }
	a, _, err := st.Start("task A", 10*time.Minute, at(-3*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Start("task B", 10*time.Minute, at(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, w, err := st.Extend(5*time.Minute, at(-time.Hour), &a.ID); err != nil || w.TaskID != a.ID {
		t.Fatalf("Extend A: %+v, %v", w, err)
	}
	if _, err := st.AddNote("on A", at(-50*time.Minute)); err != nil {
		t.Fatal(err)
	}

	code, out, _ := runCLI("log")
	lines := strings.Split(out, "\n")
	if code != 0 || len(lines) < 5 ||
		!strings.HasPrefix(lines[0], "#1  task A  15m total  last ") ||
		!strings.HasSuffix(lines[1], "] on A") ||
		!strings.HasPrefix(lines[2], "#2  task B  10m total  last ") || lines[3] != "    (no notes)" {
		t.Fatalf("log: code=%d out=\n%s", code, out)
	}
	if code, out, _ := runCLI("log", "90m"); code != 0 || !strings.HasPrefix(out, "#1  task A") || strings.Contains(out, "task B") {
		t.Fatalf("log 90m should list only the task with a recent window, got:\n%s", out)
	}
	if code, out, _ := runCLI("status"); code != 0 ||
		!strings.HasPrefix(out, "Task: #1 task A\nTotal: 15m\n") || !strings.Contains(out, "Time is up ") {
		t.Fatalf("status: code=%d out=\n%s", code, out)
	}
}
