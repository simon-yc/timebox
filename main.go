package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/simon-yc/timebox/internal/store"
)

const usage = `Usage:
  timebox start <duration> <name...>   start a task and count down until time is up (e.g. 25m, 1h, 90s; max 2h)
  timebox extend <duration> [id]       add a window to the current task, or to task <id> (3 or #3), and count down again (max 2h)
  timebox note <text...>               save a timestamped note on the current task, even after its timer ended
  timebox status                       show the current task, its total time, and its notes
  timebox stop                         stop the running timer early
  timebox log [window]                 show tasks worked on in the last 24h (or 3d, 36h, ...) with total time and notes
`

const timeFmt = "15:04:05"

// maxWindow caps each start or extend.
const maxWindow = 2 * time.Hour

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, rest := args[0], args[1:]
	if n := len(rest); n > 0 && (rest[n-1] == "-h" || rest[n-1] == "--help") {
		fmt.Fprint(stdout, usage)
		return 0
	}
	var (
		req request
		err error
	)
	switch cmd {
	case "start":
		req.d, req.text, err = parseStart(rest)
	case "extend":
		req.d, req.taskID, err = parseExtend(rest)
	case "note":
		req.text, err = parseNote(rest)
	case "log":
		req.d, req.text, err = parseLog(rest)
	case "status", "stop":
		if len(rest) > 0 {
			err = fmt.Errorf("%s takes no arguments", cmd)
		}
	default:
		err = fmt.Errorf("unknown command %q", cmd)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n%s", err, usage)
		return 2
	}

	path, err := dbPath()
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	var st *store.Store
	if err == nil {
		st, err = store.Open(path)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	defer st.Close()

	code, err := dispatch(cmd, req, st, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
	}
	return code
}

// request is the parsed command line. text is the task name for start, the
// note body for note, and the window label for log; d is the duration for start
// and extend, and the window for log.
type request struct {
	d      time.Duration
	text   string
	taskID *int64
}

func dispatch(cmd string, req request, st *store.Store, stdout, stderr io.Writer) (int, error) {
	switch cmd {
	case "start":
		t, w, err := st.Start(req.text, req.d, time.Now())
		if code, ok := reportOpenFailure(err, req.taskID, stderr); ok {
			return code, nil
		}
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Task: #%d %s\nDuration: %s\nStarted: %s\nEnds: %s\nCtrl+C or closing this pane keeps the task saved; use \"timebox note\" from another pane.\n",
			t.ID, t.Name, req.d, w.StartedAt.Format(timeFmt), w.EndsAt.Format(timeFmt))
		return runCountdown(stdout, stderr, st, t.Name, w), nil

	case "extend":
		t, w, err := st.Extend(req.d, time.Now(), req.taskID)
		if code, ok := reportOpenFailure(err, req.taskID, stderr); ok {
			return code, nil
		}
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Extended #%d \"%s\" by %s. Now ends at %s. Total: %s.\n", t.ID, t.Name, formatDuration(req.d), w.EndsAt.Format(timeFmt), formatDuration(t.Total))
		return runCountdown(stdout, stderr, st, t.Name, w), nil

	case "note":
		n, err := st.AddNote(req.text, time.Now())
		if errors.Is(err, store.ErrNoTask) {
			fmt.Fprintln(stderr, noTask)
			return 1, nil
		}
		if err != nil {
			return 1, err
		}
		t, err := st.Task(n.TaskID)
		if err != nil {
			return 1, err
		}
		notes, err := st.Notes(n.TaskID)
		if err != nil {
			return 1, err
		}
		pos := len(notes)
		for i, x := range notes {
			if x.ID == n.ID {
				pos = i + 1
			}
		}
		fmt.Fprintf(stdout, "Saved note #%d at %s to \"%s\".\n", pos, n.CreatedAt.Format(timeFmt), t.Name)

	case "status":
		t, w, err := st.Current()
		if errors.Is(err, store.ErrNoTask) {
			fmt.Fprintln(stdout, "No tasks yet.")
			return 0, nil
		}
		if err != nil {
			return 1, err
		}
		notes, err := st.Notes(t.ID)
		if err != nil {
			return 1, err
		}
		fmt.Fprint(stdout, renderStatus(t, w, notes, time.Now()))

	case "log":
		now := time.Now()
		tasks, err := st.TasksSince(now.Add(-req.d))
		if err != nil {
			return 1, err
		}
		notes := make(map[int64][]store.Note, len(tasks))
		for _, t := range tasks {
			if notes[t.ID], err = st.Notes(t.ID); err != nil {
				return 1, err
			}
		}
		var running int64
		if t, w, err := st.Current(); err == nil && w.State(now) == store.Running {
			running = t.ID
		}
		fmt.Fprint(stdout, renderLog(tasks, notes, req.text, now, running))

	case "stop":
		t, _, err := st.Stop(time.Now())
		if errors.Is(err, store.ErrNoRunning) {
			fmt.Fprintln(stdout, "No running timer.")
			return 0, nil
		}
		if err != nil {
			return 1, err
		}
		notes, err := st.Notes(t.ID)
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Stopped \"%s\". Kept %d note(s).\n", t.Name, len(notes))
	}
	return 0, nil
}

const noTask = `Error: no task yet. Start one with "timebox start".`

// reportOpenFailure prints the user-facing error for the ways start and extend
// can be refused, and returns the exit code. taskID is the id extend was given.
// ok is false for any other error.
func reportOpenFailure(err error, taskID *int64, stderr io.Writer) (code int, ok bool) {
	var running *store.RunningError
	switch {
	case errors.As(err, &running):
		fmt.Fprintf(stderr, "Error: #%d \"%s\" is still running. Run \"timebox stop\" first.\n", running.Task.ID, running.Task.Name)
	case errors.Is(err, store.ErrNoTask):
		fmt.Fprintln(stderr, noTask)
	case errors.Is(err, store.ErrUnknownTask) && taskID != nil:
		fmt.Fprintf(stderr, "Error: no task #%d. Run \"timebox log\" to see task ids.\n", *taskID)
	default:
		return 0, false
	}
	return 1, true
}

func dbPath() (string, error) {
	if p, ok := os.LookupEnv("TIMEBOX_GO_DB"); ok {
		if p == "" {
			return "", errors.New("TIMEBOX_GO_DB is set but empty")
		}
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "timebox-go", "timebox.sqlite3"), nil
}

func parseStart(args []string) (time.Duration, string, error) {
	if len(args) == 0 {
		return 0, "", errors.New("start needs a duration and a name")
	}
	d, err := parseDuration(args[0])
	if err != nil {
		return 0, "", err
	}
	name := strings.Join(strings.Fields(strings.Join(args[1:], " ")), " ")
	if name == "" {
		return 0, "", errors.New("start needs a name")
	}
	return d, name, nil
}

func parseExtend(args []string) (time.Duration, *int64, error) {
	if len(args) < 1 || len(args) > 2 {
		return 0, nil, errors.New("extend takes a duration and an optional task id")
	}
	d, err := parseDuration(args[0])
	if err != nil {
		return 0, nil, err
	}
	if len(args) == 1 {
		return d, nil, nil
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(args[1], "#"), 10, 64)
	if err != nil || id < 1 {
		return 0, nil, fmt.Errorf("invalid task id %q (try 3 or #3)", args[1])
	}
	return d, &id, nil
}

// parseDuration parses the length of one start or extend. Whole seconds keep
// the clock and the totals exact, and the 2h cap keeps a forgotten timer short
// and the nanosecond arithmetic in the store far from overflow.
func parseDuration(arg string) (time.Duration, error) {
	d, err := time.ParseDuration(arg)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (try 25m, 1h, 90s)", arg)
	}
	if d%time.Second != 0 || d < time.Second || d > maxWindow {
		return 0, errors.New("duration must be whole seconds between 1s and 2h")
	}
	return d, nil
}

func parseNote(args []string) (string, error) {
	text := strings.TrimSpace(strings.Join(args, " "))
	if text == "" {
		return "", errors.New("note needs text")
	}
	return text, nil
}

// parseLog returns the window and its label as typed. A bare `log` is 24h.
func parseLog(args []string) (time.Duration, string, error) {
	switch len(args) {
	case 0:
		return 24 * time.Hour, "24h", nil
	case 1:
	default:
		return 0, "", errors.New("log takes at most one window")
	}
	w := args[0]
	d, err := time.ParseDuration(w)
	if days, ok := strings.CutSuffix(w, "d"); ok {
		n, aerr := strconv.Atoi(days)
		if aerr == nil && n <= math.MaxInt64/int(24*time.Hour) && n >= math.MinInt64/int(24*time.Hour) {
			d, err = time.Duration(n)*24*time.Hour, nil
		}
	}
	if err != nil {
		return 0, "", fmt.Errorf("invalid window %q (try 24h, 3d, 90m)", w)
	}
	if d <= 0 {
		return 0, "", errors.New("window must be greater than zero")
	}
	return d, w, nil
}

func ceilSeconds(d time.Duration) int { return int((d + time.Second - 1) / time.Second) }

func formatClock(d time.Duration) string {
	s := max(ceilSeconds(d), 0)
	if s >= 3600 {
		return fmt.Sprintf("%02d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

func formatRemaining(d time.Duration) string {
	s := ceilSeconds(d)
	if s >= 3600 {
		return fmt.Sprintf("%dh %02dm %02ds", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%dm %02ds", s/60, s%60)
}

func renderStatus(t store.Task, w store.Window, notes []store.Note, now time.Time) string {
	const full = "2006-01-02 15:04:05"
	state := w.State(now)
	total := formatDuration(t.Total)
	if state == store.Running {
		total += ", running"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Task: #%d %s\nTotal: %s\nStarted: %s\nEnds: %s\n",
		t.ID, t.Name, total, w.StartedAt.Local().Format(full), w.EndsAt.Local().Format(full))
	const carryOn = `(notes still go to this task until you start or extend another)`
	switch state {
	case store.Running:
		fmt.Fprintf(&b, "Remaining: %s\n", formatRemaining(w.EndsAt.Sub(now)))
	case store.TimeUp:
		fmt.Fprintf(&b, "Time is up %s.\n", carryOn)
	case store.Stopped:
		fmt.Fprintf(&b, "Stopped at %s %s.\n", w.StoppedAt.Local().Format(timeFmt), carryOn)
	}
	fmt.Fprintf(&b, "Notes (%d):\n", len(notes))
	if len(notes) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, n := range notes {
		b.WriteString(noteLine("  ", n))
	}
	return b.String()
}

// noteLine renders a note as "<indent>[HH:MM:SS] body". Continuation lines of a
// multi-line body are indented under the first line's text, so a note can never
// look like a new entry. A bare \r would redraw the line, so it breaks one too.
func noteLine(indent string, n store.Note) string {
	prefix := fmt.Sprintf("%s[%s] ", indent, n.CreatedAt.Local().Format(timeFmt))
	pad := "\n" + strings.Repeat(" ", len(prefix))
	return prefix + strings.NewReplacer("\r\n", pad, "\r", pad, "\n", pad).Replace(n.Body) + "\n"
}

// formatDuration renders d compactly: 25m, 1h30m, 1m30s.
func formatDuration(d time.Duration) string {
	s := d.Round(time.Second).String()
	if t, ok := strings.CutSuffix(s, "m0s"); ok {
		s = t + "m"
	}
	if t, ok := strings.CutSuffix(s, "h0m"); ok {
		s = t + "h"
	}
	return s
}

// renderLog prints tasks (most recently active first, as the store returns
// them), each followed by all of its notes. running is the id of the task whose
// window is running, or 0.
func renderLog(tasks []store.Task, notes map[int64][]store.Note, window string, now time.Time, running int64) string {
	if len(tasks) == 0 {
		return fmt.Sprintf("No tasks in the last %s.\n", window)
	}
	var b strings.Builder
	for _, t := range tasks {
		last := t.LastActive.Local()
		layout := "15:04"
		if y, m, d := last.Date(); y != now.Year() || m != now.Month() || d != now.Day() {
			layout = "Jan 02 15:04"
		}
		state := ""
		if t.ID == running {
			state = ", running"
		}
		fmt.Fprintf(&b, "#%d  %s  %s total%s  last %s\n", t.ID, t.Name, formatDuration(t.Total), state, last.Format(layout))
		ns := notes[t.ID]
		if len(ns) == 0 {
			b.WriteString("    (no notes)\n")
		}
		for _, n := range ns {
			b.WriteString(noteLine("    ", n))
		}
	}
	return b.String()
}

// runCountdown counts down w until its deadline. It is the tail of both start
// and extend, so each deadline gets exactly one live timer.
func runCountdown(stdout, stderr io.Writer, st *store.Store, name string, w store.Window) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	return countdown(ctx, stdout, st.Window, name, w, time.Now(), time.After, systemNotify(stderr))
}

// countdown runs until w's deadline passes, then notifies and returns 0, so
// the shell is free for the next command. wait(d) returns a channel that yields
// the time after d; each loop waits one second, or less when the deadline is
// nearer, so the timer wakes at the deadline rather than a tick after it. Each
// wake re-reads the window by id: a stop ends the timer, and a moved deadline
// hands the countdown to the pane that moved it, so only one live timer ever
// reminds. A window closed at or after this deadline, which is what a later
// start or extend does to a timed-up window, counts as time-up, so that start
// cannot eat the reminder. A fetch error (e.g. a briefly locked DB) is
// transient; the timer keeps its last known values.
func countdown(ctx context.Context, out io.Writer, fetch func(id int64) (store.Window, error), name string, w store.Window, start time.Time, wait func(time.Duration) <-chan time.Time, notify func(string)) int {
	deadline := w.EndsAt
	fmt.Fprintf(out, "\rRemaining: %s ", formatClock(deadline.Sub(start)))
	for now := start; ; {
		select {
		case <-ctx.Done():
			fmt.Fprintf(out, "\nTimer closed. Task \"%s\" is still active; use \"timebox note\", \"timebox status\", or \"timebox stop\".\n", name)
			return 130
		case now = <-wait(min(time.Second, deadline.Sub(now))):
			timeUp := !now.Before(deadline)
			if cur, err := fetch(w.ID); err == nil {
				switch {
				case cur.StoppedAt != nil && cur.EndsAt.Equal(deadline) && !cur.StoppedAt.Before(deadline):
					timeUp = true
				case cur.StoppedAt != nil:
					fmt.Fprintln(out, "\nTimer stopped.")
					return 0
				case !cur.EndsAt.Equal(deadline):
					fmt.Fprintf(out, "\nExtended to %s from another pane; the countdown continues there.\n", cur.EndsAt.Format(timeFmt))
					return 0
				}
			}
			if timeUp {
				fmt.Fprintf(out, "\nTime is up: %s.\nAdd notes with \"timebox note\", run \"timebox extend 10m\" for more time, or \"timebox start\" the next task.\n", name)
				notify(name)
				return 0
			}
			fmt.Fprintf(out, "\rRemaining: %s ", formatClock(deadline.Sub(now)))
		}
	}
}

func escapeAppleScript(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
}

// systemNotify starts the sound and the dialog without waiting on them, so the
// CLI returns to the prompt while the dialog stays up.
func systemNotify(stderr io.Writer) func(string) {
	return func(name string) {
		script := fmt.Sprintf(`display dialog "Time is up: %s" with title "Timebox" buttons {"OK"} default button "OK"`, escapeAppleScript(name))
		for _, c := range [][]string{
			{"/usr/bin/afplay", "/System/Library/Sounds/Glass.aiff"},
			{"/usr/bin/osascript", "-e", script},
		} {
			if err := exec.Command(c[0], c[1:]...).Start(); err != nil {
				fmt.Fprintf(stderr, "Warning: %s failed: %v\n", filepath.Base(c[0]), err)
			}
		}
	}
}
