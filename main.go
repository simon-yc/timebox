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
  timebox start <duration> <name...>   start a session and count down until time is up (e.g. 25m, 1h, 90s)
  timebox extend <duration>            add time to the running or timed-up session and count down again (e.g. 10m)
  timebox note <text...>               save a timestamped note on the most recent session, even after it ended
  timebox status                       show the most recent session and its notes
  timebox stop                         stop the running session early
  timebox log [window]                 show sessions and notes from the last 24h (or 3d, 36h, ...)
`

const timeFmt = "15:04:05"

const maxWindow = 24 * time.Hour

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
		d    time.Duration
		text string
		err  error
	)
	switch cmd {
	case "start":
		d, text, err = parseStart(rest)
	case "extend":
		d, err = parseExtend(rest)
	case "note":
		text, err = parseNote(rest)
	case "log":
		d, text, err = parseLog(rest)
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

	code, err := dispatch(cmd, d, text, st, stdout, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
	}
	return code
}

func dispatch(cmd string, d time.Duration, text string, st *store.Store, stdout, stderr io.Writer) (int, error) {
	switch cmd {
	case "start":
		s, err := st.Start(text, d, time.Now())
		if errors.Is(err, store.ErrActiveSession) {
			fmt.Fprintln(stderr, `Error: a session is already active. Run "timebox status".`)
			return 1, nil
		}
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Task: %s\nDuration: %s\nStarted: %s\nEnds: %s\nCtrl+C or closing this pane keeps the session saved; use \"timebox note\" from another pane.\n",
			s.Name, d, s.StartedAt.Format(timeFmt), s.EndsAt.Format(timeFmt))
		return runCountdown(stdout, stderr, st, s), nil

	case "extend":
		s, err := st.Extend(d, time.Now())
		if errors.Is(err, store.ErrNoActive) {
			fmt.Fprintln(stderr, `Error: no running or timed-up session to extend. Start one with "timebox start".`)
			return 1, nil
		}
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Extended \"%s\" by %s. Now ends at %s.\n", s.Name, formatPlanned(d), s.EndsAt.Format(timeFmt))
		return runCountdown(stdout, stderr, st, s), nil

	case "note":
		n, err := st.AddNote(text, time.Now())
		if errors.Is(err, store.ErrNoSession) {
			fmt.Fprintln(stderr, `Error: no session yet. Start one with "timebox start".`)
			return 1, nil
		}
		if err != nil {
			return 1, err
		}
		s, err := st.Session(n.SessionID)
		if err != nil {
			return 1, err
		}
		notes, err := st.Notes(n.SessionID)
		if err != nil {
			return 1, err
		}
		pos := len(notes)
		for i, x := range notes {
			if x.ID == n.ID {
				pos = i + 1
			}
		}
		fmt.Fprintf(stdout, "Saved note #%d at %s to \"%s\".\n", pos, n.CreatedAt.Format(timeFmt), s.Name)

	case "status":
		s, err := st.Latest()
		if errors.Is(err, store.ErrNoSession) {
			fmt.Fprintln(stdout, "No sessions yet.")
			return 0, nil
		}
		if err != nil {
			return 1, err
		}
		notes, err := st.Notes(s.ID)
		if err != nil {
			return 1, err
		}
		fmt.Fprint(stdout, renderStatus(s, notes, time.Now()))

	case "log":
		now := time.Now()
		sessions, err := st.SessionsSince(now.Add(-d))
		if err != nil {
			return 1, err
		}
		notes := make(map[int64][]store.Note, len(sessions))
		for _, s := range sessions {
			if notes[s.ID], err = st.Notes(s.ID); err != nil {
				return 1, err
			}
		}
		fmt.Fprint(stdout, renderLog(sessions, notes, text, now))

	case "stop":
		s, err := st.Stop(time.Now())
		if errors.Is(err, store.ErrNoActive) {
			fmt.Fprintln(stdout, "No running session.")
			return 0, nil
		}
		if err != nil {
			return 1, err
		}
		notes, err := st.Notes(s.ID)
		if err != nil {
			return 1, err
		}
		fmt.Fprintf(stdout, "Stopped \"%s\". Kept %d note(s).\n", s.Name, len(notes))
	}
	return 0, nil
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

func parseExtend(args []string) (time.Duration, error) {
	if len(args) != 1 {
		return 0, errors.New("extend takes exactly one duration")
	}
	return parseDuration(args[0])
}

// parseDuration parses a timed window for start and extend. Whole seconds keep
// the clock and "planned" displays exact, and the 24h cap keeps the nanosecond
// arithmetic in the store far from overflow.
func parseDuration(arg string) (time.Duration, error) {
	d, err := time.ParseDuration(arg)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q (try 25m, 1h, 90s)", arg)
	}
	if d%time.Second != 0 || d < time.Second || d > maxWindow {
		return 0, errors.New("duration must be whole seconds between 1s and 24h")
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

func renderStatus(s store.Session, notes []store.Note, now time.Time) string {
	const full = "2006-01-02 15:04:05"
	var b strings.Builder
	fmt.Fprintf(&b, "Session: %s\nStarted: %s\nEnds: %s\nPlanned: %s\n",
		s.Name, s.StartedAt.Local().Format(full), s.EndsAt.Local().Format(full), formatPlanned(s.Planned))
	const carryOn = `(notes still go to this session until the next "timebox start")`
	switch s.State(now) {
	case store.Running:
		fmt.Fprintf(&b, "Remaining: %s\n", formatRemaining(s.EndsAt.Sub(now)))
	case store.TimeUp:
		fmt.Fprintf(&b, "Time is up %s.\n", carryOn)
	case store.Stopped:
		fmt.Fprintf(&b, "Stopped at %s %s.\n", s.StoppedAt.Local().Format(timeFmt), carryOn)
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

// formatPlanned renders d compactly: 25m, 1h30m, 1m30s.
func formatPlanned(d time.Duration) string {
	s := d.Round(time.Second).String()
	if t, ok := strings.CutSuffix(s, "m0s"); ok {
		s = t + "m"
	}
	if t, ok := strings.CutSuffix(s, "h0m"); ok {
		s = t + "h"
	}
	return s
}

// renderLog prints sessions (newest first, as the store returns them) grouped
// by local start date, each followed by its notes. A timed-up session that was
// never stopped ends at its deadline.
func renderLog(sessions []store.Session, notes map[int64][]store.Note, window string, now time.Time) string {
	if len(sessions) == 0 {
		return fmt.Sprintf("No sessions in the last %s.\n", window)
	}
	var b strings.Builder
	day := ""
	for _, s := range sessions {
		if d := s.StartedAt.Local().Format("2006-01-02"); d != day {
			if day != "" {
				b.WriteByte('\n')
			}
			day = d
			fmt.Fprintln(&b, day)
		}
		span, state := s.StartedAt.Local().Format("15:04")+"-", ""
		switch s.State(now) {
		case store.Running:
			state = "active, "
		case store.TimeUp:
			span += s.EndsAt.Local().Format("15:04")
			state = "time up, "
		case store.Stopped:
			span += s.StoppedAt.Local().Format("15:04")
		}
		fmt.Fprintf(&b, "  %-11s  %s  (%s%s planned)\n", span, s.Name, state, formatPlanned(s.Planned))
		ns := notes[s.ID]
		if len(ns) == 0 {
			b.WriteString("    (no notes)\n")
		}
		for _, n := range ns {
			b.WriteString(noteLine("    ", n))
		}
	}
	return b.String()
}

// runCountdown counts down s until its deadline. It is the tail of both start
// and extend, so each deadline gets exactly one live timer.
func runCountdown(stdout, stderr io.Writer, st *store.Store, s store.Session) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	return countdown(ctx, stdout, st.Session, s, time.Now(), time.After, systemNotify(stderr))
}

// countdown runs until s's deadline passes, then notifies and returns 0, so
// the shell is free for the next command. wait(d) returns a channel that yields
// the time after d; each loop waits one second, or less when the deadline is
// nearer, so the timer wakes at the deadline rather than a tick after it. Each
// wake re-reads the session by id: a stop ends the timer, and a moved deadline
// hands the countdown to the pane that moved it, so only one live timer ever
// reminds. A session closed at or after this deadline, which is what a later
// start does to a timed-up session, counts as time-up, so that start cannot eat
// the reminder. A fetch error (e.g. a briefly locked DB) is transient; the timer
// keeps its last known values.
func countdown(ctx context.Context, out io.Writer, fetch func(id int64) (store.Session, error), s store.Session, start time.Time, wait func(time.Duration) <-chan time.Time, notify func(string)) int {
	deadline := s.EndsAt
	fmt.Fprintf(out, "\rRemaining: %s ", formatClock(deadline.Sub(start)))
	for now := start; ; {
		select {
		case <-ctx.Done():
			fmt.Fprintf(out, "\nTimer closed. Session \"%s\" is still active; use \"timebox note\", \"timebox status\", or \"timebox stop\".\n", s.Name)
			return 130
		case now = <-wait(min(time.Second, deadline.Sub(now))):
			timeUp := !now.Before(deadline)
			if cur, err := fetch(s.ID); err == nil {
				switch {
				case cur.StoppedAt != nil && cur.EndsAt.Equal(deadline) && !cur.StoppedAt.Before(deadline):
					timeUp = true
				case cur.StoppedAt != nil:
					fmt.Fprintln(out, "\nSession stopped.")
					return 0
				case !cur.EndsAt.Equal(deadline):
					fmt.Fprintf(out, "\nExtended to %s from another pane; the countdown continues there.\n", cur.EndsAt.Format(timeFmt))
					return 0
				}
			}
			if timeUp {
				fmt.Fprintf(out, "\nTime is up: %s.\nAdd notes with \"timebox note\", run \"timebox extend 10m\" for more time, or \"timebox start\" the next session.\n", s.Name)
				notify(s.Name)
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
