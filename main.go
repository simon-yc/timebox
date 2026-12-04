package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"golang.org/x/sys/unix"

	"github.com/simon-yc/timebox/internal/store"
)

const usage = `Usage:
  timebox start <duration> <name...>   start a new task and count down (e.g. 25m, 1h, 90s; max 2h)
  timebox start <duration> <id>        resume task 3 (or #3); a lone number is an id, not a name
  timebox start <duration>             pick a recent task or type a new name (needs a terminal)
  timebox extend <duration>            add time to the current task and count down again (max 2h)
  timebox note <text...>               save a timestamped note on the current task, even after its timer ended
  timebox status                       show the current task, its total time, and its notes
  timebox stop                         stop the running timer early
  timebox tasks [n]                    list the n (default 10) most recent tasks with today's and total time
  timebox show <id>                    show a task's windows and notes
  timebox log [window]                 time worked per task in the last 24h (or 1h, 3d, ...), plus totals and notes

Starting a task while a timer runs stops that timer first.
`

const timeFmt = "15:04:05"

// maxWindow caps each start or extend.
const maxWindow = 2 * time.Hour

const (
	defaultTasks = 10
	maxTasks     = 100
	maxPicks     = 9
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, isTerminal(os.Stdin), os.Stdout, os.Stderr))
}

// isTerminal reports whether f is a terminal. A termios query tells one from
// /dev/null, which is a character device too.
func isTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), ioctlGetTermios)
	return err == nil
}

// run executes one command line. in and tty are stdin and whether it is a
// terminal; only a bare start reads it, to pick a task.
func run(args []string, in io.Reader, tty bool, stdout, stderr io.Writer) int {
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
		req.d, req.text, req.taskID, err = parseStart(rest)
		if err == nil && req.text == "" && req.taskID == nil && !tty {
			err = errors.New("start needs a task name or id when stdin is not a terminal")
		}
	case "extend":
		req.d, err = parseExtend(rest)
	case "tasks":
		req.n, err = parseTasks(rest)
	case "show":
		req.taskID, err = parseShow(rest)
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

	code, err := dispatch(cmd, req, st, in, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
	}
	return code
}

// request is the parsed command line. text is the task name for start, the
// note body for note, and the window label for log; d is the duration for start
// and extend, and the window for log. taskID is the task start resumes or show
// shows, and n is how many tasks tasks lists.
type request struct {
	d      time.Duration
	text   string
	taskID *int64
	n      int
}

func dispatch(cmd string, req request, st *store.Store, in io.Reader, stdout, stderr io.Writer) (int, error) {
	switch cmd {
	case "start":
		t, w, code, err := begin(req, st, in, stdout, stderr)
		if code != 0 {
			return code, err
		}
		return runCountdown(stdout, stderr, st, t.Name, w), nil

	case "extend":
		t, w, err := st.Extend(req.d)
		if code, ok := reportRefusal(err, nil, stderr); ok {
			return code, nil
		}
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Extended #%d \"%s\" by %s. Now ends at %s. Total: %s.\n", t.ID, t.Name, formatDuration(req.d), w.EndsAt.Format(timeFmt), formatDuration(t.Total))
		return runCountdown(stdout, stderr, st, t.Name, w), nil

	case "note":
		n, err := st.AddNote(req.text)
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

	case "tasks":
		now := time.Now()
		tasks, err := st.Recent(req.n, midnight(now))
		if err != nil {
			return 1, err
		}
		fmt.Fprint(stdout, renderTasks(tasks, runningTask(st, now), now))

	case "show":
		t, err := st.Task(*req.taskID)
		if code, ok := reportRefusal(err, req.taskID, stderr); ok {
			return code, nil
		}
		if err != nil {
			return 1, err
		}
		windows, err := st.Windows(t.ID)
		if err != nil {
			return 1, err
		}
		notes, err := st.Notes(t.ID)
		if err != nil {
			return 1, err
		}
		fmt.Fprint(stdout, renderShow(t, windows, notes, time.Now()))

	case "log":
		now := time.Now()
		since := now.Add(-req.d)
		tasks, err := st.TasksSince(since, now)
		if err != nil {
			return 1, err
		}
		notes := make(map[int64][]store.Note, len(tasks))
		for _, t := range tasks {
			all, err := st.Notes(t.ID)
			if err != nil {
				return 1, err
			}
			for _, n := range all {
				if !n.CreatedAt.Before(since) {
					notes[t.ID] = append(notes[t.ID], n)
				}
			}
		}
		fmt.Fprint(stdout, renderLog(tasks, notes, req.text, now, runningTask(st, now)))

	case "stop":
		t, _, err := st.Stop()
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

// begin does what start does before the countdown: pick a task when none was
// named, open its window (stopping the one that runs, if any), and print the
// switch and the header. A non-zero code means no window opened; err, if set, is
// for the caller to print, and every other message is already printed.
func begin(req request, st *store.Store, in io.Reader, stdout, stderr io.Writer) (t store.Task, w store.Window, code int, err error) {
	name, id := req.text, req.taskID
	if name == "" && id == nil {
		name, id, err = pick(st, in, stdout)
		if errors.Is(err, errCancelled) {
			fmt.Fprintln(stderr, "Cancelled.")
			return t, w, 1, nil
		}
		if err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return t, w, 1, nil
		}
	}
	t, w, sw, err := st.Start(name, id, req.d)
	if code, ok := reportRefusal(err, id, stderr); ok {
		return t, w, code, nil
	}
	if err != nil {
		return t, w, 1, err
	}
	if sw != nil {
		fmt.Fprintf(stdout, "Stopped #%d \"%s\" after %s (total %s).\n",
			sw.Task.ID, sw.Task.Name, formatDuration(sw.Window.StoppedAt.Sub(sw.Window.StartedAt)), formatDuration(sw.Task.Total))
	}
	fmt.Fprintf(stdout, "Task: #%d %s\nDuration: %s\nStarted: %s\nEnds: %s\nCtrl+C or closing this pane keeps the task saved; use \"timebox note\" from another pane.\n",
		t.ID, t.Name, formatDuration(req.d), w.StartedAt.Format(timeFmt), w.EndsAt.Format(timeFmt))
	return t, w, 0, nil
}

var errCancelled = errors.New("cancelled")

// pick lists the recent tasks and reads one line: a listed number or a #id picks
// that task, a number off the list is refused, any other text is a new task
// name, and nothing cancels. With no tasks yet it only asks for a name.
func pick(st *store.Store, in io.Reader, stdout io.Writer) (name string, id *int64, err error) {
	recent, err := st.Recent(maxPicks, midnight(time.Now()))
	if err != nil {
		return "", nil, err
	}
	if len(recent) == 0 {
		fmt.Fprint(stdout, "Task name: ")
	} else {
		for i, t := range recent {
			fmt.Fprintf(stdout, "  %d) #%d %s    %s\n", i+1, t.ID, t.Name, formatDuration(t.Total))
		}
		fmt.Fprint(stdout, "Pick a number, or type a new task name: ")
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err == io.EOF {
		fmt.Fprintln(stdout)
	} else if err != nil {
		return "", nil, err
	}
	line = oneLine(line)
	if line == "" {
		return "", nil, errCancelled
	}
	if idArg.MatchString(line) {
		if strings.HasPrefix(line, "#") {
			id, err := parseTaskID(line)
			if err != nil {
				return "", nil, err
			}
			return "", &id, nil
		}
		if len(recent) > 0 {
			n, err := strconv.Atoi(line)
			if err != nil || n < 1 || n > len(recent) {
				return "", nil, fmt.Errorf("no choice %s; pick 1-%d, a task id like #3, or type a name", line, len(recent))
			}
			return "", &recent[n-1].ID, nil
		}
	}
	return line, nil, nil
}

// reportRefusal prints the user-facing error for the ways start, extend and show
// can be refused, and returns the exit code. taskID is the id the command was
// given, if any. ok is false for any other error.
func reportRefusal(err error, taskID *int64, stderr io.Writer) (code int, ok bool) {
	var running *store.RunningError
	switch {
	case errors.As(err, &running):
		fmt.Fprintf(stderr, "Error: #%d \"%s\" is already running. Use \"timebox extend\" to add time.\n", running.Task.ID, running.Task.Name)
	case errors.Is(err, store.ErrNoTask):
		fmt.Fprintln(stderr, noTask)
	case errors.Is(err, store.ErrUnknownTask) && taskID != nil:
		fmt.Fprintf(stderr, "Error: no task #%d. Run \"timebox tasks\" to see task ids.\n", *taskID)
	default:
		return 0, false
	}
	return 1, true
}

// runningTask is the id of the task whose window is running at now, or 0.
func runningTask(st *store.Store, now time.Time) int64 {
	if t, w, err := st.Current(); err == nil && w.State(now) == store.Running {
		return t.ID
	}
	return 0
}

// midnight is the start of now's local day.
func midnight(now time.Time) time.Time {
	y, m, d := now.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, now.Location())
}

// oneLine collapses all whitespace runs to single spaces, so a name cannot
// carry a newline that would pass for a new log row.
func oneLine(s string) string { return escapeControls(strings.Join(strings.Fields(s), " ")) }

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

// idArg is how a task id is typed: 3 or #3.
var idArg = regexp.MustCompile(`^#?[0-9]+$`)

func parseTaskID(arg string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(arg, "#"), 10, 64)
	if !idArg.MatchString(arg) || err != nil {
		return 0, fmt.Errorf("invalid task id %q (try 3 or #3)", arg)
	}
	return id, nil
}

// parseStart returns the duration and then either a task name, a task id, or
// neither, which asks for the picker. One token that looks like an id is an id;
// any other words are a name, so "fix 3 bugs" and "2 3" are names.
func parseStart(args []string) (time.Duration, string, *int64, error) {
	if len(args) == 0 {
		return 0, "", nil, errors.New("start needs a duration")
	}
	d, err := parseDuration(args[0])
	if err != nil {
		return 0, "", nil, err
	}
	if len(args) == 2 && idArg.MatchString(args[1]) {
		id, err := parseTaskID(args[1])
		if err != nil {
			return 0, "", nil, err
		}
		return d, "", &id, nil
	}
	return d, oneLine(strings.Join(args[1:], " ")), nil, nil
}

func parseExtend(args []string) (time.Duration, error) {
	if len(args) != 1 {
		return 0, errors.New("extend takes a duration")
	}
	return parseDuration(args[0])
}

func parseTasks(args []string) (int, error) {
	switch len(args) {
	case 0:
		return defaultTasks, nil
	case 1:
	default:
		return 0, errors.New("tasks takes at most one number")
	}
	n, err := strconv.Atoi(args[0])
	if err != nil || n < 1 || n > maxTasks {
		return 0, fmt.Errorf("invalid count %q (try 1 to %d)", args[0], maxTasks)
	}
	return n, nil
}

func parseShow(args []string) (*int64, error) {
	if len(args) != 1 {
		return nil, errors.New("show takes a task id")
	}
	id, err := parseTaskID(args[0])
	return &id, err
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
	writeNotes(&b, notes)
	return b.String()
}

func writeNotes(b *strings.Builder, notes []store.Note) {
	fmt.Fprintf(b, "Notes (%d):\n", len(notes))
	if len(notes) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, n := range notes {
		b.WriteString(noteLine("  ", n))
	}
}

// noteLine renders a note as "<indent>[HH:MM:SS] body". Continuation lines of a
// multi-line body are indented under the first line's text, and any other
// control character is shown escaped, so a note can never look like a new entry
// or move the cursor. Every character a terminal or reader takes as a line
// break, a bare \r included, breaks one here.
func noteLine(indent string, n store.Note) string {
	prefix := fmt.Sprintf("%s[%s] ", indent, n.CreatedAt.Local().Format(timeFmt))
	pad := "\n" + strings.Repeat(" ", len(prefix))
	body := strings.NewReplacer("\r\n", "\n", "\r", "\n", "\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n").Replace(n.Body)
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		lines[i] = escapeControls(l)
	}
	return prefix + strings.Join(lines, pad) + "\n"
}

// escapeControls shows each control character other than tab as \xNN or \uNNNN.
func escapeControls(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) && r != '\t' {
			if r < 0x100 {
				fmt.Fprintf(&b, "\\x%02x", r)
			} else {
				fmt.Fprintf(&b, "\\u%04x", r)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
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
// them) with the time worked in the window and the all-time total, each
// followed by its notes from the window. running is the id of the task whose
// window is running, or 0.
func renderLog(tasks []store.Task, notes map[int64][]store.Note, window string, now time.Time, running int64) string {
	if len(tasks) == 0 {
		return fmt.Sprintf("No tasks in the last %s.\n", window)
	}
	var b strings.Builder
	for _, t := range tasks {
		state := ""
		if t.ID == running {
			state = ", running"
		}
		fmt.Fprintf(&b, "#%d  %s  %s in last %s (total %s)%s  last %s\n",
			t.ID, t.Name, formatDuration(t.Worked), window, formatDuration(t.Total), state, lastLabel(t.LastActive, now))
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

// lastLabel is when a task was last active: the time today, else the date too.
func lastLabel(last, now time.Time) string {
	last = last.Local()
	if last.Before(midnight(now)) {
		return last.Format("Jan 02 15:04")
	}
	return last.Format("15:04")
}

// renderTasks prints one line per task, as the store returns them. running is
// the id of the task whose window is running, or 0.
func renderTasks(tasks []store.Task, running int64, now time.Time) string {
	if len(tasks) == 0 {
		return "No tasks yet.\n"
	}
	var b strings.Builder
	for _, t := range tasks {
		state := ""
		if t.ID == running {
			state = ", running"
		}
		fmt.Fprintf(&b, "#%d  %s  today %s  total %s%s  last %s\n",
			t.ID, t.Name, formatDuration(t.Today), formatDuration(t.Total), state, lastLabel(t.LastActive, now))
	}
	return b.String()
}

// renderShow prints a task's time, its windows in start order, and its notes.
func renderShow(t store.Task, windows []store.Window, notes []store.Note, now time.Time) string {
	var today time.Duration
	for _, w := range windows {
		if !w.StartedAt.Before(midnight(now)) {
			today += w.Length()
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#%d %s\nToday: %s   Total: %s\nWindows:\n", t.ID, t.Name, formatDuration(today), formatDuration(t.Total))
	for _, w := range windows {
		end, note := w.EndsAt, ""
		switch w.State(now) {
		case store.Running:
			note = " (running)"
		case store.TimeUp:
			note = " (time up)"
		case store.Stopped:
			if w.StoppedAt.Before(w.EndsAt) {
				end, note = *w.StoppedAt, " (stopped early)"
			}
		}
		fmt.Fprintf(&b, "  %s-%s  %s%s\n", w.StartedAt.Local().Format("Jan 02 15:04"), end.Local().Format("15:04"), formatDuration(w.Length()), note)
	}
	writeNotes(&b, notes)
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
