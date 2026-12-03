# timebox
A local-first Golang CLI for planning focus blocks and recording their outcomes. Tasks, notes, and history stay in a local SQLite database.

## Usage

```sh
go build -o timebox .

timebox start 25m write the design doc   # pane 1: new task #7; counts down and exits when time is up
timebox note "found the flaky test"      # pane 2: saves a timestamped note on the current task
timebox extend 10m                       # more time for the current task; counts down again
timebox extend 25m 3                     # more time for task #3 (or '#3'), even if it is not the latest
timebox status                           # the current task, its total time, and its notes
timebox stop                             # end the running timer early
timebox log [window]                     # tasks with ids, totals and all notes, from the last 24h (or 3d, 36h, ...)
```

Durations use Go syntax (`90s`, `25m`, `1h30m`) and must be whole seconds from `1s` to `2h`. That cap applies to each `start` and each `extend`, so a forgotten timer ends within two hours. `log` also accepts whole days (`3d`). `-h` or `--help` after any command prints usage and does nothing else.

Every `start` creates a task with an id, shown by `start`, `status` and `log`. A task is the sum of its timed windows: the first window comes from `start`, and each `extend` adds time. `extend` with no id adds to the current task, which is the one of the most recent window. `extend <duration> <id>` adds to any earlier task, so you can switch between a few tasks and track each one's total. Idle gaps never count. A window stopped early counts only the time that elapsed, and a running window counts in full until it ends (`status` and `log` label it `running`).

Only one window runs at a time. When it runs out, the countdown plays a sound, shows a dialog, and exits, so the pane is ready for your next command. The window is not stopped yet, so you can still add notes about the block that just ended. `start` and `extend` on another task close a timed-up window at its end time, and are refused while a window is still running (`timebox stop` first).

`extend` on the task that holds the open window moves that window's end: before time-up it adds to the current end, after time-up it counts from now. If another pane's timer is still counting, it notices the new end, says so, and exits, so only one timer reminds you.

`note` and `status` use the current task, whether its window is running, timed up, or stopped, until you `start` a task or `extend` another one.

Ctrl+C or closing the timer pane does not stop the timer; keep adding notes, check `status`, and run `stop` when done.

The database is `~/.local/share/timebox-go/timebox.sqlite3`. Set `TIMEBOX_GO_DB` to use another path. The first run of this version upgrades an older database in place, turning each session into a task with one window and keeping ids and notes. Before changing anything it writes a full copy next to the database as `timebox.sqlite3.pre-v2.bak`, which you can delete once you are happy.

To check the real binary end to end against a throwaway database, run `scripts/verify-e2e.sh`.
