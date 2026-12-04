# timebox
A local-first Golang CLI for planning focus blocks and recording their outcomes. Tasks, notes, and history stay in a local SQLite database.

## Usage

```sh
go build -o timebox .

timebox start 25m write the design doc   # pane 1: new task #7; counts down and exits when time is up
timebox start 25m 3                      # resume task #3 (or '#3'): a new window on it
timebox start 25m                        # pick a recent task by number, or type a new name (terminal only)
timebox note "found the flaky test"      # pane 2: saves a timestamped note on the current task
timebox extend 10m                       # more time for the current task; counts down again
timebox status                           # the current task, its total time, and its notes
timebox stop                             # end the running timer early
timebox tasks [n]                        # the n (default 10, max 100) most recent tasks, with ids
timebox show 3                           # one task: today and total time, every window, all notes
timebox log [window]                     # time worked per task and notes, in the last 24h (or 1h, 3d, 36h, ...)
```

Durations use Go syntax (`90s`, `25m`, `1h30m`) and must be whole seconds from `1s` to `2h`. The cap is per command, and extending a running window adds to its time left, so each `extend` can push the end out by up to two more hours. `log` also accepts whole days (`3d`). `-h` or `--help` after any command prints usage and does nothing else.

Every new task gets an id, shown by `start`, `status`, `tasks`, `show` and `log`. A task is the sum of its timed windows: `start` opens one, and `extend` adds time. Idle gaps never count. A window stopped early counts only the time that elapsed, and a running window counts in full until it ends (`status`, `tasks` and `log` label it `running`). `tasks` also shows today's time, from windows that started since local midnight. `log 1h` shows only the time worked in the last hour, with each task's all-time total beside it, and only the notes written in that hour; a window that began earlier or is still running counts just the part inside the hour.

**Switching tasks.** `start` on a lone number is an id, so `start 25m 3` resumes task 3, and an unknown id is an error. Any other words are a new task name, so `start 25m fix 3 bugs` is a name. To name a task with just a number, add a word. `start 25m` with no name lists up to nine recent tasks: a listed number resumes that task, a number that is not on the list is refused, `#3` resumes task 3, any other text is a new task name (so `#1 review` is a name), and an empty line cancels. It needs a terminal; `start 25m </dev/null` is a usage error. Starting anything while a window runs stops that window at that moment and opens the new one in one step, and prints what it stopped. The old timer pane sees the stop and exits. Resuming the task that is already running is refused; use `extend` to add time.

Only one window runs at a time. When it runs out, the countdown plays a sound, shows a dialog, and exits, so the pane is ready for your next command. The window is not stopped yet, so you can still add notes about the block that just ended. `start` and `extend` close a timed-up window at its end time.

`extend` works on the current task, the one of the most recent window. While its window runs it moves the end: it adds to the current end, and the other pane's timer notices the new end, says so, and exits, so only one timer reminds you. After time-up or a stop it opens a new window on that task. To add time to an older task, `start` it by id.

`note` and `status` use the current task, whether its window is running, timed up, or stopped, until you `start` another task.

Ctrl+C or closing the timer pane does not stop the timer; keep adding notes, check `status`, and run `stop` when done.

The database is `~/.local/share/timebox-go/timebox.sqlite3`. Set `TIMEBOX_GO_DB` to use another path. The first run of this version upgrades an older database in place, turning each session into a task with one window and keeping ids and notes. Before changing anything it writes a full copy next to the database as `timebox.sqlite3.pre-v2.bak`, which you can delete once you are happy. If that file already exists it is kept, and the copy goes to `timebox.sqlite3.pre-v2.<unix-seconds>.bak` (with `-2`, `-3`, ... added if that is taken too). An upgrade that fails changes nothing and writes no backup. Opening a database from an earlier build of this version also repairs any window it left with a stop before its start (from a clock stepped back) or an idle gap inside (from an old session extended after time-up): the gapped window keeps its length and end, so its time sits in its last block. It backs up to `timebox.sqlite3.pre-v3.bak` first, and only when a window actually needs repairing.

To check the real binary end to end against a throwaway database, run `scripts/verify-e2e.sh`.
