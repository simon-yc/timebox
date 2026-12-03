# timebox
A local-first Golang CLI for planning focus blocks and recording their outcomes. Tasks, notes, and history stay in a local SQLite database.

## Usage

```sh
go build -o timebox .

timebox start 25m write the design doc   # pane 1: starts the session and counts down; exits when time is up
timebox note "found the flaky test"      # pane 2: saves a timestamped note, repeat as needed
timebox status                           # state of the most recent session and all its notes
timebox extend 10m                       # more time for the running or timed-up session; counts down again
timebox stop                             # end the running session early
timebox log [window]                     # newest sessions first, with notes, from the last 24h (or 3d, 36h, ...)
```

Durations use Go syntax (`90s`, `25m`, `1h30m`) and must be whole seconds from `1s` to `24h`. `log` also accepts whole days (`3d`). `-h` or `--help` after any command prints usage and does nothing else.

A session is running until its end, then time-up until you start the next one or stop it. When time runs out the countdown plays a sound, shows a dialog, and exits on its own, so the pane is ready for your next command. The session is not stopped yet, so you can still add notes about the block that just ended.

`note` and `status` always use the most recent session, whether it is running, time-up, or stopped, until the next `timebox start`. `start` closes a time-up session at its end time. It is refused only while a session is still running.

`extend` adds time to the running or timed-up session and runs a countdown of its own, like `start`. Before time-up it adds to the current end; after time-up it counts from now. If another pane's timer is still counting, it notices the new end, says so, and exits, so only one timer reminds you.

Planned time is the sum of a session's timed windows (the start duration plus each extension), so time-up idle before an `extend` is not counted. `log` and `status` show it.

Ctrl+C or closing the timer pane does not stop the session; keep adding notes, check `status`, and run `stop` when done.

The database is `~/.local/share/timebox-go/timebox.sqlite3`. Set `TIMEBOX_GO_DB` to use another path.

To check the real binary end to end against a throwaway database, run `scripts/verify-e2e.sh`.
