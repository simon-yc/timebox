package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/simon-yc/timebox/internal/store"
)

func TestParseStart(t *testing.T) {
	for _, c := range []struct {
		args []string
		name string // "" for none
		id   int64  // 0 for none
	}{
		{[]string{"25m", "write", "the", "docs"}, "write the docs", 0},
		{[]string{"25m", "write the docs"}, "write the docs", 0},
		// One id-shaped token is an id; anything else is a name.
		{[]string{"25m", "3"}, "", 3},
		{[]string{"25m", "#3"}, "", 3},
		{[]string{"25m", "#12"}, "", 12},
		{[]string{"25m", "007"}, "", 7},
		{[]string{"25m", "fix", "3", "bugs"}, "fix 3 bugs", 0},
		{[]string{"25m", "2", "3"}, "2 3", 0},
		{[]string{"25m", "3 4"}, "3 4", 0},
		{[]string{"25m", "#3x"}, "#3x", 0},
		{[]string{"25m", "+3"}, "+3", 0},
		{[]string{"25m", "##3"}, "##3", 0},
		{[]string{"25m", "#"}, "#", 0},
		{[]string{"25m", "x"}, "x", 0},
		// No name asks for the picker.
		{[]string{"25m"}, "", 0},
		{[]string{"25m", "  "}, "", 0},
	} {
		d, name, id, err := parseStart(c.args)
		if err != nil || d != 25*time.Minute || name != c.name || (id == nil) != (c.id == 0) || (id != nil && *id != c.id) {
			t.Errorf("parseStart(%q) = %v %q %v %v, want name %q id %d", c.args, d, name, id, err, c.name, c.id)
		}
	}
	for _, args := range [][]string{nil, {"soon", "x"}, {"0s", "x"}, {"-5m", "x"}, {"25", "x"}, {"25m", "99999999999999999999"}} {
		if _, _, _, err := parseStart(args); err == nil {
			t.Errorf("parseStart(%q) should fail", args)
		}
	}
}

func TestParseStartCollapsesWhitespace(t *testing.T) {
	_, name, _, err := parseStart([]string{"25m", "write\n[09:00:00]", "forged\t\r\nrow", "  "})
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
	for arg, want := range map[string]time.Duration{"10m": 10 * time.Minute, "2h": 2 * time.Hour, "90s": 90 * time.Second} {
		if d, err := parseExtend([]string{arg}); err != nil || d != want {
			t.Errorf("parseExtend(%q) = %v %v, want %v", arg, d, err, want)
		}
	}
	// A task id is no longer an argument.
	for _, args := range [][]string{nil, {"10m", "3"}, {"10m", "#3"}, {"10m", "3", "4"}, {"soon"}, {"0s"}, {"-5m"}, {"10"}, {"3", "10m"}, {"2h1s"}} {
		if _, err := parseExtend(args); err == nil {
			t.Errorf("parseExtend(%q) should fail", args)
		}
	}
}

func TestParseTasks(t *testing.T) {
	for _, c := range []struct {
		args []string
		n    int
	}{{nil, 10}, {[]string{"1"}, 1}, {[]string{"25"}, 25}, {[]string{"100"}, 100}} {
		if n, err := parseTasks(c.args); err != nil || n != c.n {
			t.Errorf("parseTasks(%q) = %d %v, want %d", c.args, n, err, c.n)
		}
	}
	for _, args := range [][]string{{"0"}, {"101"}, {"-1"}, {"x"}, {"1.5"}, {"#3"}, {"1", "2"}} {
		if _, err := parseTasks(args); err == nil {
			t.Errorf("parseTasks(%q) should fail", args)
		}
	}
}

func TestParseShow(t *testing.T) {
	for _, c := range []struct {
		arg string
		id  int64
	}{{"3", 3}, {"#3", 3}, {"#12", 12}} {
		if id, err := parseShow([]string{c.arg}); err != nil || *id != c.id {
			t.Errorf("parseShow(%q) = %v %v, want %d", c.arg, id, err, c.id)
		}
	}
	for _, args := range [][]string{nil, {"x"}, {"#"}, {"##3"}, {"-1"}, {"1.5"}, {"99999999999999999999"}, {"1", "2"}} {
		if _, err := parseShow(args); err == nil {
			t.Errorf("parseShow(%q) should fail", args)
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
		{ID: 4, Name: "running thing", Total: 25 * time.Minute, Worked: 5 * time.Minute, LastActive: at(time.December, 1, 17, 45, 0)},
		{ID: 2, Name: "write the design doc", Total: 70 * time.Minute, Worked: 40 * time.Minute, LastActive: at(time.December, 1, 14, 20, 0)},
		{ID: 1, Name: "plan the week", Total: 90 * time.Minute, Worked: 90 * time.Minute, LastActive: at(time.November, 30, 9, 0, 0)},
	}
	notes := map[int64][]store.Note{
		2: {
			{Body: "found the flaky test", CreatedAt: at(time.November, 30, 17, 15, 2)},
			{Body: "fixed it", CreatedAt: at(time.December, 1, 14, 21, 40)},
		},
	}
	want := "#4  running thing  5m in last 3d (total 25m), running  last 17:45\n" +
		"    (no notes)\n" +
		"#2  write the design doc  40m in last 3d (total 1h10m)  last 14:20\n" +
		"    [17:15:02] found the flaky test\n" +
		"    [14:21:40] fixed it\n" +
		"#1  plan the week  1h30m in last 3d (total 1h30m)  last Nov 30 09:00\n" +
		"    (no notes)\n"
	if got := renderLog(tasks, notes, "3d", now, 4); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	// Without a running window nothing is labelled running.
	if got := renderLog(tasks[:1], nil, "3d", now, 0); got != "#4  running thing  5m in last 3d (total 25m)  last 17:45\n    (no notes)\n" {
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
		if code := run(args, strings.NewReader(""), false, &out, &errb); code != 0 || !strings.Contains(out.String(), "Usage:") {
			t.Errorf("run(%q) = %d %q", args, code, out.String())
		}
	}
	for _, args := range [][]string{{"bogus"}, {"extend"}, {"extend", "10m", "5m"}, {"extend", "10m", "3"}, {"extend", "10m", "#3"}, {"extend", "10m", "3", "4"}, {"extend", "soon"}, {"extend", "0s"}, {"extend", "-5m"}, {"extend", "3h"}, {"extend", "2h1s"}, {"tasks", "0"}, {"tasks", "101"}, {"tasks", "x"}, {"tasks", "1", "2"}, {"show"}, {"show", "x"}, {"show", "#"}, {"show", "1", "2"}, {"start", "3h", "x"}, {"start", "2h1s", "x"}, {"start"}, {"start", "25m"}, {"note", " "}, {"status", "x"}, {"stop", "x"}, {"log", "1h", "2h"}, {"log", "soon"}, {"log", "0d"}, {"log", "-1h"}, {"log", "99999999d"}, {"start", "500ms", "x"}, {"start", "2562047h", "x"}, {"extend", "2562047h"}, {"extend", "1300ms"}} {
		var out, errb bytes.Buffer
		if code := run(args, strings.NewReader(""), false, &out, &errb); code != 2 || !strings.Contains(errb.String(), "Usage:") {
			t.Errorf("run(%q) = %d %q", args, code, errb.String())
		}
	}
}

func TestRunHelpAfterCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t.Setenv("TIMEBOX_GO_DB", path)
	cmds := [][]string{{"start", "25m", "x"}, {"start", "25m", "#3"}, {"start"}, {"extend", "10m"}, {"extend"}, {"note", "x"}, {"note"}, {"status"}, {"stop"}, {"tasks", "5"}, {"tasks"}, {"show", "3"}, {"show"}, {"log", "3d"}, {"log"}}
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
	if _, _, _, err := st.Start("focus", nil, 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"note", "--help"}, {"stop", "-h"}, {"start", "25m", "--help"}, {"start", "25m", "1", "-h"}, {"extend", "5m", "-h"}, {"tasks", "-h"}, {"show", "1", "-h"}} {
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

// runCLI runs the CLI against the database at the TIMEBOX_GO_DB path, with an
// empty stdin that is not a terminal.
func runCLI(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = run(args, strings.NewReader(""), false, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRunWithoutRunningWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t.Setenv("TIMEBOX_GO_DB", path)

	const noTask = "Error: no task yet. Start one with \"timebox start\".\n"
	if code, out, errs := runCLI("extend", "10m"); code != 1 || out != "" || errs != noTask {
		t.Fatalf("extend, no task: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, errs := runCLI("show", "#1"); code != 1 || out != "" || errs != "Error: no task #1. Run \"timebox tasks\" to see task ids.\n" {
		t.Fatalf("show unknown id: code=%d out=%q err=%q", code, out, errs)
	}
	if code, out, _ := runCLI("tasks"); code != 0 || out != "No tasks yet.\n" {
		t.Fatalf("tasks, no task: code=%d out=%q", code, out)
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
	if _, _, _, err := st.Start("focus", nil, 20*time.Minute); err != nil {
		t.Fatal(err)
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
	st := openAt(t, path)

	now := time.Now()
	at := func(d time.Duration) time.Time { return now.Add(d) }
	a, _, _, err := st.at(at(-3*time.Hour)).Start("task A", nil, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := st.at(at(-2*time.Hour)).Start("task B", nil, 10*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, w, _, err := st.at(at(-time.Hour)).Start("", &a.ID, 15*time.Minute); err != nil || w.TaskID != a.ID {
		t.Fatalf("resume A: %+v, %v", w, err)
	}
	if _, err := st.at(at(-50 * time.Minute)).AddNote("on A"); err != nil {
		t.Fatal(err)
	}

	code, out, _ := runCLI("log")
	lines := strings.Split(out, "\n")
	if code != 0 || len(lines) < 5 ||
		!strings.HasPrefix(lines[0], "#1  task A  25m in last 24h (total 25m)  last ") ||
		!strings.HasSuffix(lines[1], "] on A") ||
		!strings.HasPrefix(lines[2], "#2  task B  10m in last 24h (total 10m)  last ") || lines[3] != "    (no notes)" {
		t.Fatalf("log: code=%d out=\n%s", code, out)
	}
	if code, out, _ := runCLI("log", "90m"); code != 0 || !strings.HasPrefix(out, "#1  task A  15m in last 90m (total 25m)  last ") || strings.Contains(out, "task B") {
		t.Fatalf("log 90m should list only the task with a recent window, got:\n%s", out)
	}
	if code, out, _ := runCLI("status"); code != 0 ||
		!strings.HasPrefix(out, "Task: #1 task A\nTotal: 25m\n") || !strings.Contains(out, "Time is up ") {
		t.Fatalf("status: code=%d out=\n%s", code, out)
	}
}

// testStore is a store on a clock the test sets, so windows can sit anywhere in
// time. It starts at the real time.
type testStore struct {
	*store.Store
	now time.Time
}

func openAt(t *testing.T, path string) *testStore {
	t.Helper()
	ts := &testStore{now: time.Now()}
	st, err := store.Open(path, store.WithClock(func() time.Time { return ts.now }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ts.Store = st
	return ts
}

// at sets the clock to t and returns the store, for the one call that follows.
func (s *testStore) at(t time.Time) *store.Store {
	s.now = t
	return s.Store
}

func openTemp(t *testing.T) *testStore { return openAt(t, filepath.Join(t.TempDir(), "timebox.db")) }

// beginCLI runs start up to its countdown, which the tests cannot wait out.
func beginCLI(t *testing.T, st *testStore, now time.Time, input string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	d, name, id, err := parseStart(args)
	if err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	st.now = now
	_, _, code, err = begin(request{d: d, text: name, taskID: id}, st.Store, strings.NewReader(input), &out, &errb)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	return code, out.String(), errb.String()
}

func TestStartSwitchesAndResumesFromCLI(t *testing.T) {
	st := openTemp(t)
	at := func(m int) time.Time {
		return time.Date(2026, 12, 2, 9, 0, 0, 0, time.Local).Add(time.Duration(m) * time.Minute)
	}
	header := func(id int, name, dur string, start, end time.Time) string {
		return fmt.Sprintf("Task: #%d %s\nDuration: %s\nStarted: %s\nEnds: %s\nCtrl+C or closing this pane keeps the task saved; use \"timebox note\" from another pane.\n",
			id, name, dur, start.Format(timeFmt), end.Format(timeFmt))
	}

	code, out, errs := beginCLI(t, st, at(0), "", "1h", "review", "PR")
	if code != 0 || errs != "" || out != header(1, "review PR", "1h", at(0), at(60)) {
		t.Fatalf("first start: code=%d out=%q err=%q", code, out, errs)
	}

	// Starting another task 12m in stops the first one there.
	code, out, errs = beginCLI(t, st, at(12), "", "25m", "write", "the", "report")
	want := "Stopped #1 \"review PR\" after 12m (total 12m).\n" + header(2, "write the report", "25m", at(12), at(37))
	if code != 0 || errs != "" || out != want {
		t.Fatalf("switch: code=%d out=%q err=%q\nwant %q", code, out, errs, want)
	}
	if ws, _ := st.Windows(1); len(ws) != 1 || ws[0].StoppedAt == nil || !ws[0].StoppedAt.Equal(at(12)) {
		t.Fatalf("window of #1 = %+v, want stopped at 12m", ws)
	}
	if cur, w, _ := st.Current(); cur.ID != 2 || w.StoppedAt != nil {
		t.Fatalf("current = %+v %+v, want #2 running", cur, w)
	}

	// A lone number resumes that task and reports what it stopped.
	code, out, errs = beginCLI(t, st, at(20), "", "10m", "#1")
	want = "Stopped #2 \"write the report\" after 8m (total 8m).\n" + header(1, "review PR", "10m", at(20), at(30))
	if code != 0 || errs != "" || out != want {
		t.Fatalf("resume: code=%d out=%q err=%q\nwant %q", code, out, errs, want)
	}

	// Resuming the running task is refused and changes nothing.
	w1, _ := st.Windows(1)
	w2, _ := st.Windows(2)
	code, out, errs = beginCLI(t, st, at(21), "", "10m", "1")
	if code != 1 || out != "" || errs != "Error: #1 \"review PR\" is already running. Use \"timebox extend\" to add time.\n" {
		t.Fatalf("resume running: code=%d out=%q err=%q", code, out, errs)
	}
	if a, b := mustWindows(t, st, 1), mustWindows(t, st, 2); !reflect.DeepEqual(a, w1) || !reflect.DeepEqual(b, w2) {
		t.Fatalf("a refused resume changed the database:\n%+v %+v\nwas\n%+v %+v", a, b, w1, w2)
	}

	// An unknown id creates nothing.
	code, out, errs = beginCLI(t, st, at(21), "", "10m", "9")
	if code != 1 || out != "" || errs != "Error: no task #9. Run \"timebox tasks\" to see task ids.\n" {
		t.Fatalf("unknown id: code=%d out=%q err=%q", code, out, errs)
	}

	// A time-up window closes at its deadline, quietly.
	code, out, _ = beginCLI(t, st, at(45), "", "10m", "next", "up")
	if code != 0 || out != header(3, "next up", "10m", at(45), at(55)) {
		t.Fatalf("after time-up: code=%d out=%q", code, out)
	}
	if ws := mustWindows(t, st, 1); ws[1].StoppedAt == nil || !ws[1].StoppedAt.Equal(at(30)) {
		t.Fatalf("time-up window = %+v, want closed at its deadline", ws[1])
	}
}

func mustWindows(t *testing.T, st *testStore, id int64) []store.Window {
	t.Helper()
	ws, err := st.Windows(id)
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestStartPicker(t *testing.T) {
	at := func(m int) time.Time {
		return time.Date(2026, 12, 2, 9, 0, 0, 0, time.Local).Add(time.Duration(m) * time.Minute)
	}
	seed := func(t *testing.T) *testStore {
		st := openTemp(t)
		for i, c := range []struct {
			name string
			d    time.Duration
		}{{"plan the week", time.Hour}, {"review PR", 25 * time.Minute}, {"write the report", 70 * time.Minute}} {
			if _, _, _, err := st.at(at(i*100)).Start(c.name, nil, c.d); err != nil {
				t.Fatal(err)
			}
			if _, _, err := st.at(at(i*100 + int(c.d/time.Minute))).Stop(); err != nil {
				t.Fatal(err)
			}
		}
		// Resuming #1 makes it the most recent.
		one := int64(1)
		if _, _, _, err := st.at(at(400)).Start("", &one, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.at(at(405)).Stop(); err != nil {
			t.Fatal(err)
		}
		return st
	}
	const list = "  1) #1 plan the week    1h5m\n" +
		"  2) #3 write the report    1h10m\n" +
		"  3) #2 review PR    25m\n" +
		"Pick a number, or type a new task name: "
	now := at(500)

	for _, c := range []struct {
		name, input string
		wantTask    string // the task the window opens on
	}{
		{"a number resumes that task", "2\n", "#3 write the report"},
		{"the first number", " 1 \n", "#1 plan the week"},
		{"text creates a task", "  fix   the\tbug \n", "#4 fix the bug"},
		{"an id with a hash resumes that task", "#2\n", "#2 review PR"},
		{"no newline at the end of input", "3", "#2 review PR"},
		{"a name may start with a hash", "#1 review\n", "#4 #1 review"},
		{"a hash word that is not an id is a name", "#abc\n", "#4 #abc"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := seed(t)
			code, out, errs := beginCLI(t, st, now, c.input, "20m")
			if code != 0 || errs != "" || !strings.HasPrefix(out, list) || !strings.Contains(out, "Task: "+c.wantTask+"\n") {
				t.Fatalf("code=%d err=%q out=\n%s\nwant list then Task: %s", code, errs, out, c.wantTask)
			}
			t.Logf("input %q\n%s", c.input, out)
		})
	}

	for _, input := range []string{"7\n", "0\n"} {
		st := seed(t)
		code, out, errs := beginCLI(t, st, now, input, "20m")
		if code != 1 || !strings.Contains(errs, "no choice") || strings.Contains(out, "Task: ") {
			t.Errorf("input %q: code=%d err=%q out=%q; want a refusal, not a task named after the number", input, code, errs, out)
		}
		if tasks, _ := st.Recent(10, now); len(tasks) != 3 {
			t.Errorf("input %q left %d tasks, want 3", input, len(tasks))
		}
	}

	for _, input := range []string{"\n", "   \n", ""} {
		st := seed(t)
		code, out, errs := beginCLI(t, st, now, input, "20m")
		if code != 1 || errs != "Cancelled.\n" || !strings.HasPrefix(out, list) || strings.Contains(out, "Task: ") {
			t.Errorf("input %q: code=%d err=%q out=%q", input, code, errs, out)
		}
		if tasks, _ := st.Recent(10, now); len(tasks) != 3 {
			t.Errorf("a cancelled picker left %d tasks, want 3", len(tasks))
		}
	}

	t.Run("only nine tasks are listed", func(t *testing.T) {
		st := openTemp(t)
		for i := range 12 {
			if _, _, _, err := st.at(at(i)).Start(fmt.Sprintf("task %d", i+1), nil, time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		_, out, _ := beginCLI(t, st, now, "\n", "20m")
		if got := strings.Count(out, ") #"); got != 9 || !strings.HasPrefix(out, "  1) #12 task 12    1m\n") {
			t.Errorf("listed %d tasks:\n%s", got, out)
		}
	})

	t.Run("no tasks yet only asks for a name", func(t *testing.T) {
		st := openTemp(t)
		code, out, errs := beginCLI(t, st, now, "1\n", "20m")
		if code != 0 || errs != "" || !strings.HasPrefix(out, "Task name: Task: #1 1\n") {
			t.Fatalf("code=%d err=%q out=%q", code, errs, out)
		}
		st = openTemp(t)
		if code, out, errs := beginCLI(t, st, now, "\n", "20m"); code != 1 || errs != "Cancelled.\n" || out != "Task name: " {
			t.Errorf("cancel: code=%d err=%q out=%q", code, errs, out)
		}
	})

	t.Run("without a terminal it is a usage error and opens nothing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "timebox.db")
		t.Setenv("TIMEBOX_GO_DB", path)
		var out, errb bytes.Buffer
		code := run([]string{"start", "5m"}, strings.NewReader("a name\n"), false, &out, &errb)
		if code != 2 || out.Len() != 0 || !strings.Contains(errb.String(), "Error: start needs a task name or id when stdin is not a terminal") || !strings.Contains(errb.String(), "Usage:") {
			t.Fatalf("code=%d out=%q err=%q", code, out.String(), errb.String())
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("the usage error opened the database: %v", err)
		}
	})
}

// slowReader hands out its text only after the clock has moved on, as a person
// does who sits at the picker before typing.
type slowReader struct {
	r    io.Reader
	wait func()
}

func (s *slowReader) Read(p []byte) (int, error) {
	s.wait()
	return s.r.Read(p)
}

// TestPickerTimesFromTheWrite checks that start stamps its window when it writes,
// not when the command began, so the time spent at the picker is not lost.
func TestPickerTimesFromTheWrite(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.Local)
	// pickAfter runs a 4s start whose picker waits for a person for wait.
	pickAfter := func(st *testStore, wait time.Duration, input string) (store.Window, string) {
		t.Helper()
		var out, errb bytes.Buffer
		in := &slowReader{strings.NewReader(input), func() { st.now = st.now.Add(wait) }}
		_, w, code, err := begin(request{d: 4 * time.Second}, st.Store, in, &out, &errb)
		if code != 0 || err != nil || errb.Len() != 0 {
			t.Fatalf("begin: code=%d err=%v stderr=%q", code, err, errb.String())
		}
		return w, out.String()
	}

	t.Run("the window starts after the wait and the running task keeps its time", func(t *testing.T) {
		st := openTemp(t)
		st.at(t0).Start("A", nil, time.Hour)
		st.at(t0.Add(time.Minute)).Start("B", nil, time.Hour)
		w, out := pickAfter(st, 3*time.Second, "2\n") // the list is B, A
		if want := t0.Add(time.Minute + 3*time.Second); !w.StartedAt.Equal(want) || !w.EndsAt.Equal(want.Add(4*time.Second)) {
			t.Errorf("window = %v to %v, want %v to %v", w.StartedAt, w.EndsAt, want, want.Add(4*time.Second))
		}
		if !strings.Contains(out, "Stopped #2 \"B\" after 3s (total 3s).\n") || !strings.Contains(out, "Task: #1 A\n") {
			t.Errorf("out = %q, want B stopped after 3s and A started", out)
		}
	})

	t.Run("a window that ran out during the wait is resumed, not refused", func(t *testing.T) {
		st := openTemp(t)
		st.at(t0).Start("A", nil, 4*time.Second)
		st.now = t0.Add(time.Second)
		w, out := pickAfter(st, 3*time.Second, "1\n")
		if want := t0.Add(4 * time.Second); w.TaskID != 1 || !w.StartedAt.Equal(want) {
			t.Errorf("window = task %d from %v, want task 1 from %v", w.TaskID, w.StartedAt, want)
		}
		if strings.Contains(out, "Stopped") {
			t.Errorf("a time-up window was reported as stopped: %q", out)
		}
		if first := mustWindows(t, st, 1)[0]; first.StoppedAt == nil || !first.StoppedAt.Equal(t0.Add(4*time.Second)) {
			t.Errorf("first window = %+v, want closed at its deadline", first)
		}
	})
}

func TestIsTerminal(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	for name, f := range map[string]*os.File{"/dev/null": null, "a pipe": r} {
		if isTerminal(f) {
			t.Errorf("isTerminal(%s) = true", name)
		}
	}
}

func TestRenderTasks(t *testing.T) {
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, time.Local) }
	now := at(3, 15, 0)
	tasks := []store.Task{
		{ID: 3, Name: "write the report", Today: 25 * time.Minute, Total: 70 * time.Minute, LastActive: at(3, 14, 20)},
		{ID: 2, Name: "review PR", Today: 0, Total: 47 * time.Minute, LastActive: at(2, 14, 5)},
		{ID: 1, Name: "plan the week", Today: 90 * time.Second, Total: time.Hour, LastActive: at(3, 0, 0)},
	}
	want := "#3  write the report  today 25m  total 1h10m  last 14:20\n" +
		"#2  review PR  today 0s  total 47m  last Dec 02 14:05\n" +
		"#1  plan the week  today 1m30s  total 1h  last 00:00\n"
	if got := renderTasks(tasks, 0, now); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := renderTasks(tasks[:1], 3, now); got != "#3  write the report  today 25m  total 1h10m, running  last 14:20\n" {
		t.Errorf("running:\n%s", got)
	}
	if got := renderTasks(nil, 0, now); got != "No tasks yet.\n" {
		t.Errorf("empty = %q", got)
	}
}

func TestRenderShow(t *testing.T) {
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, time.Local) }
	win := func(start, end time.Time, stopped *time.Time) store.Window {
		return store.Window{StartedAt: start, EndsAt: end, StoppedAt: stopped, Planned: end.Sub(start)}
	}
	ptr := func(t time.Time) *time.Time { return &t }
	task := store.Task{ID: 3, Name: "write the report", Total: 70 * time.Minute}
	notes := []store.Note{{Body: "one\ntwo", CreatedAt: at(3, 9, 5)}}

	// Yesterday's windows are in the total but not in today's figure.
	closed := []store.Window{
		win(at(2, 14, 5), at(2, 14, 30), ptr(at(2, 14, 30))), // closed at its deadline
		win(at(2, 16, 0), at(2, 16, 25), ptr(at(2, 16, 10))), // stopped early
		win(at(3, 9, 0), at(3, 9, 25), ptr(at(3, 9, 40))),    // stopped after its deadline
	}
	now := at(3, 11, 0)
	want := "#3 write the report\n" +
		"Today: 25m   Total: 1h10m\n" +
		"Windows:\n" +
		"  Dec 02 14:05-14:30  25m\n" +
		"  Dec 02 16:00-16:10  10m (stopped early)\n" +
		"  Dec 03 09:00-09:25  25m\n" +
		"Notes (1):\n" +
		"  [09:05:00] one\n" +
		"             two\n"
	if got := renderShow(task, closed, notes, now); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	open := win(at(3, 10, 0), at(3, 10, 25), nil)
	for _, c := range []struct {
		now  time.Time
		want string
	}{
		{at(3, 10, 10), "  Dec 03 10:00-10:25  25m (running)\n"},
		{at(3, 10, 25), "  Dec 03 10:00-10:25  25m (time up)\n"},
		{at(3, 12, 0), "  Dec 03 10:00-10:25  25m (time up)\n"},
	} {
		got := renderShow(task, []store.Window{open}, nil, c.now)
		if !strings.Contains(got, "Windows:\n"+c.want+"Notes (0):\n  (none)\n") || !strings.Contains(got, "Today: 25m   Total: 1h10m\n") {
			t.Errorf("at %v:\n%s", c.now.Format(timeFmt), got)
		}
	}
}

// TestRunTasksAndShow drives tasks and show against a real database. The windows
// are far enough in the past, or exactly now, that midnight cannot move them.
func TestRunTasksAndShow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timebox.db")
	t.Setenv("TIMEBOX_GO_DB", path)
	st := openAt(t, path)
	now := time.Now()
	old := now.Add(-30 * time.Hour)
	for _, c := range []struct {
		name string
		at   time.Time
	}{{"plan the week", old}, {"review PR", old.Add(time.Hour)}} {
		if _, _, _, err := st.at(c.at).Start(c.name, nil, 25*time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.at(c.at.Add(10 * time.Minute)).Stop(); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := st.at(now).Start("write the report", nil, 20*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.at(now).AddNote("first\nsecond"); err != nil {
		t.Fatal(err)
	}

	code, out, _ := runCLI("tasks")
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if code != 0 || len(lines) != 3 ||
		!strings.HasPrefix(lines[0], "#3  write the report  today 20m  total 20m, running  last ") ||
		!strings.HasPrefix(lines[1], "#2  review PR  today 0s  total 10m  last "+old.Add(time.Hour).Format("Jan 02")) ||
		!strings.HasPrefix(lines[2], "#1  plan the week  today 0s  total 10m  last "+old.Format("Jan 02")) {
		t.Fatalf("tasks: code=%d out=\n%s", code, out)
	}
	if code, out, _ := runCLI("tasks", "2"); code != 0 || strings.Count(out, "\n") != 2 || strings.Contains(out, "plan the week") {
		t.Errorf("tasks 2: code=%d out=\n%s", code, out)
	}
	if code, out, errs := runCLI("tasks", "0"); code != 2 || out != "" || !strings.Contains(errs, "invalid count") {
		t.Errorf("tasks 0: code=%d out=%q err=%q", code, out, errs)
	}

	code, out, _ = runCLI("show", "#1")
	if code != 0 || !strings.HasPrefix(out, "#1 plan the week\nToday: 0s   Total: 10m\nWindows:\n  "+old.Format("Jan 02 15:04")+"-"+old.Add(10*time.Minute).Format("15:04")+"  10m (stopped early)\nNotes (0):\n  (none)\n") {
		t.Errorf("show #1: code=%d out=\n%s", code, out)
	}
	code, out, _ = runCLI("show", "3")
	if code != 0 || !strings.HasPrefix(out, "#3 write the report\nToday: 20m   Total: 20m\nWindows:\n  ") || !strings.Contains(out, "  20m (running)\nNotes (1):\n  [") || !strings.HasSuffix(out, "] first\n"+strings.Repeat(" ", len("  [00:00:00] "))+"second\n") {
		t.Errorf("show 3: code=%d out=\n%s", code, out)
	}
}

func TestNoteAndNameControlCharactersCannotForgeOutput(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.Local)
	n := store.Note{CreatedAt: at, Body: "a\f[08:00:00] b\v[08:00:01] c d\x1b[1G#9 fake"}
	want := "  [09:00:00] a\n" +
		"             [08:00:00] b\n" +
		"             [08:00:01] c\n" +
		"             d\\x1b[1G#9 fake\n"
	if got := noteLine("  ", n); got != want {
		t.Errorf("got:\n%q\nwant:\n%q", got, want)
	}
	if got := oneLine("name\x1b[2J\tx"); got != `name\x1b[2J x` {
		t.Errorf("oneLine = %q", got)
	}
}
