# timebox
A local-first Golang CLI for planning focus blocks and recording their outcomes. Tasks, notes, and history stay in a local SQLite database.

## Usage

```sh
go build -o timebox .

timebox start 25m write the design doc   # pane 1: starts the session and counts down
timebox note "found the flaky test"      # pane 2: saves a timestamped note, repeat as needed
timebox status                           # remaining time and all notes
timebox extend 10m                       # add time to the active session (any pane)
timebox stop                             # end the session
timebox log [window]                     # newest sessions first, with notes, from the last 24h (or 3d, 36h, ...)
```

Durations use Go syntax (`90s`, `25m`, `1h30m`). `log` also accepts whole days (`3d`). Only one session can be active at a time.

Each `note` is written to the database immediately. Closing or interrupting the timer pane (Ctrl+C) does not stop the session; keep adding notes, check `status`, and run `stop` when done. When time runs out the timer plays a sound and shows a dialog, but the session stays active until `stop`.

When time is up, `timebox extend 10m` gives the same session 10 more minutes. Before time-up it adds to the current end; after time-up it counts from now. The timer pane picks the extension up on its next tick, shows the new countdown, and reminds again at the new end. If the timer pane was closed, there is no countdown or reminder for the extension; `status` still shows the new end.

The database is `~/.local/share/timebox-go/timebox.sqlite3`. Set `TIMEBOX_GO_DB` to use another path.

To check the real binary end to end against a throwaway database, run `scripts/verify-e2e.sh`.
