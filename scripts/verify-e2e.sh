#!/usr/bin/env bash
# End-to-end check of the real binary against a throwaway database.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d "${TMPDIR:-/tmp}/timebox-e2e.XXXXXX")
TIMER= EXT=
cleanup() { kill $TIMER $EXT 2>/dev/null || true; rm -rf "$WORK"; }
trap cleanup EXIT

export TIMEBOX_GO_DB="$WORK/timebox.sqlite3"
TB="$WORK/timebox"
run() { echo "\$ $*"; "$@"; echo; }
fail() { echo "FAIL: $*" >&2; exit 1; }
# Every timer here runs 10m or more, so none reaches time-up (which would pop a real dialog).
wait_exit() { for _ in $(seq 50); do kill -0 "$1" 2>/dev/null || { wait "$1"; return; }; sleep 0.1; done; fail "pid $1 did not exit"; }
wait_active() { for _ in $(seq 50); do "$TB" status | grep -q "$1" && return; sleep 0.1; done; fail "task never became active: $1"; }

go build -o "$TB" .

echo "== 1. timer pane starts a task; notes come from separate processes"
"$TB" start 10m "Write the report" >"$WORK/timer.log" 2>&1 &
TIMER=$!
wait_active "Write the report"
run "$TB" note "first update"
run "$TB" note "second update"
run "$TB" status
run "$TB" stop
wait "$TIMER" || fail "timer exited non-zero"
TIMER=
echo "\$ cat timer.log   # output of the timer pane"
tr '\r' '\n' <"$WORK/timer.log" | grep -v '^Remaining' ; echo

echo "== 2. reopen the database with sqlite3"
Q="SELECT t.id, t.name, (SELECT w.stopped_at IS NOT NULL FROM windows w WHERE w.task_id = t.id ORDER BY w.id DESC LIMIT 1), n.id, n.body
   FROM notes n JOIN tasks t ON t.id = n.task_id ORDER BY n.id;"
echo "\$ sqlite3 \$TIMEBOX_GO_DB \"$Q\""
ROWS=$(sqlite3 "$TIMEBOX_GO_DB" "$Q")
echo "$ROWS"; echo
[ "$ROWS" = $'1|Write the report|1|1|first update\n1|Write the report|1|2|second update' ] || fail "unexpected rows"
[ "$(sqlite3 "$TIMEBOX_GO_DB" "PRAGMA user_version;")" = 3 ] || fail "database is not schema version 3"
[ -z "$(ls "$TIMEBOX_GO_DB".pre-v* 2>/dev/null)" ] || fail "a fresh database wrote an upgrade backup"

echo "== 3. closing the timer pane keeps the task and its notes"
"$TB" start 10m "Second block" >"$WORK/timer2.log" 2>&1 &
TIMER=$!
wait_active "Second block"
run "$TB" note "before closing the pane"
echo "\$ kill -TERM <timer pid>"
kill -TERM "$TIMER"; wait "$TIMER" || true; TIMER=
run "$TB" note "after closing the pane"
run "$TB" status
run "$TB" stop
N=$(sqlite3 "$TIMEBOX_GO_DB" "SELECT count(*) FROM notes WHERE task_id = 2;")
[ "$N" = 2 ] || fail "expected 2 notes on task 2, got $N"

echo "== 4. log lists tasks with ids, most recently active first, notes in save order"
LOG=$("$TB" log)
echo "\$ timebox log"; echo "$LOG"; echo
[ "$(echo "$LOG" | grep -c '^#[0-9]')" = 2 ] || fail "expected 2 tasks in log"
echo "$LOG" | grep '^#' | head -1 | grep -Eq '^#2  Second block  [0-9]+s in last 24h \(total [0-9]+s\)  last [0-9:]+$' || fail "log not most recent first"
echo "$LOG" | grep -A2 '^#1  Write the report' | tail -2 | sed 's/.*] //' | paste -sd, - | grep -qx 'first update,second update' || fail "log notes out of order"
"$TB" log 1m0x >/dev/null 2>&1 && fail "bad window accepted"

echo "== 5. extend from a second process: the original timer hands over and exits 0, the extend timer keeps counting"
"$TB" start 10m "Extend me" >"$WORK/timer3.log" 2>&1 &
TIMER=$!
wait_active "Extend me"
"$TB" extend 5m >"$WORK/ext.log" 2>&1 &
EXT=$!
wait_exit "$TIMER" || fail "original timer exited non-zero after extend"
TIMER=
kill -0 "$EXT" 2>/dev/null || fail "extend process stopped counting"
echo "\$ cat timer3.log   # original timer pane"
tr '\r' '\n' <"$WORK/timer3.log" | grep -v '^Remaining' ; echo
tr '\r' '\n' <"$WORK/timer3.log" | grep -Eq '^Extended to [0-9:]+ from another pane; the countdown continues there\.$' || fail "original timer did not hand over"
tr '\r' '\n' <"$WORK/timer3.log" | grep -q 'Time is up' && fail "original timer reported time-up"
STATUS=$("$TB" status)
echo "\$ timebox status"; echo "$STATUS"; echo
echo "$STATUS" | grep -Eq 'Remaining: 1[4-5]m ' || fail "status remaining not over 14m after extend"
echo "$STATUS" | grep -qx 'Task: #3 Extend me' || fail "status does not show the task id"
echo "$STATUS" | grep -qx 'Total: 15m, running' || fail "status does not show Total: 15m, running"
LOG=$("$TB" log)
echo "\$ timebox log"; echo "$LOG"; echo
echo "$LOG" | grep -Eq '^#3  Extend me  [0-9]+s in last 24h \(total 15m\), running  last ' || fail "log does not show elapsed time and 15m total, running"
run "$TB" stop
wait_exit "$EXT" || fail "extend timer exited non-zero after stop"
EXT=
echo "\$ cat ext.log   # extend timer pane"
tr '\r' '\n' <"$WORK/ext.log" | grep -v '^Remaining' ; echo
tr '\r' '\n' <"$WORK/ext.log" | grep -Eq '^Extended #3 "Extend me" by 5m\. Now ends at [0-9:]+\. Total: 15m\.$' || fail "extend did not report the new total"
tr '\r' '\n' <"$WORK/ext.log" | grep -qx 'Timer stopped\.' || fail "extend timer did not report the stop"

echo "== 6. a note after stop attaches to the stopped task, not a new one"
run "$TB" note "after stop"
run "$TB" status
[ "$(sqlite3 "$TIMEBOX_GO_DB" "SELECT count(*) FROM tasks;")" = 3 ] || fail "note created a task"
ROW=$(sqlite3 "$TIMEBOX_GO_DB" "SELECT t.name, n.body FROM notes n JOIN tasks t ON t.id = n.task_id WHERE n.body = 'after stop';")
echo "$ROW"; echo
[ "$ROW" = "Extend me|after stop" ] || fail "note did not attach to the stopped task: $ROW"
"$TB" status | grep -q '^Stopped at ' || fail "status does not show the stopped state"

echo "== 7. switching: start B stops A, start A by id stops B, notes and windows follow"
"$TB" start 10m "Alpha" >"$WORK/alpha.log" 2>&1 &
TIMER=$!
wait_active "Task: #4 Alpha"
"$TB" start 10m "Beta" >"$WORK/beta.log" 2>&1 &
EXT=$!
wait_exit "$TIMER" || fail "alpha timer exited non-zero after the switch"
TIMER=
echo "\$ cat alpha.log   # Alpha's timer pane, after Beta started"
tr '\r' '\n' <"$WORK/alpha.log" | grep -v '^Remaining' ; echo
tr '\r' '\n' <"$WORK/alpha.log" | grep -qx 'Timer stopped\.' || fail "alpha timer did not report the stop"
wait_active "Task: #5 Beta"
echo "\$ cat beta.log   # Beta's pane"
tr '\r' '\n' <"$WORK/beta.log" | grep -v '^Remaining' ; echo
grep -Eq '^Stopped #4 "Alpha" after [0-9hms]+ \(total [0-9hms]+\)\.$' "$WORK/beta.log" || fail "start did not report stopping Alpha"
"$TB" start 5m 4 >"$WORK/alpha2.log" 2>&1 &
TIMER=$!
wait_exit "$EXT" || fail "beta timer exited non-zero after the switch"
EXT=
tr '\r' '\n' <"$WORK/beta.log" | grep -qx 'Timer stopped\.' || fail "beta timer did not report the stop"
wait_active "Task: #4 Alpha"
echo "\$ cat alpha2.log   # resumed Alpha's pane"
tr '\r' '\n' <"$WORK/alpha2.log" | grep -v '^Remaining' ; echo
grep -Eq '^Stopped #5 "Beta" after [0-9hms]+ \(total [0-9hms]+\)\.$' "$WORK/alpha2.log" || fail "resume did not report stopping Beta"
run "$TB" note "alpha again"
NOTE=$(sqlite3 "$TIMEBOX_GO_DB" "SELECT task_id FROM notes WHERE body = 'alpha again';")
[ "$NOTE" = 4 ] || fail "note landed on task $NOTE, not 4"

echo "== 8. tasks and show"
TASKS=$("$TB" tasks)
echo "\$ timebox tasks"; echo "$TASKS"; echo
echo "$TASKS" | head -1 | grep -Eq '^#4  Alpha  today [0-9hms]+  total [0-9hms]+, running  last [0-9:]+$' || fail "tasks does not list Alpha first, running"
echo "$TASKS" | sed -n 2p | grep -Eq '^#5  Beta  today [0-9hms]+  total [0-9hms]+  last [0-9:]+$' || fail "tasks does not list Beta second"
[ "$("$TB" tasks 2 | wc -l)" -eq 2 ] || fail "tasks 2 did not list 2 tasks"
SHOW=$("$TB" show '#4')
echo "\$ timebox show '#4'"; echo "$SHOW"; echo
WINDOWS=$(echo "$SHOW" | grep -E '^  [A-Z][a-z]{2} [0-9]{2} [0-9]{2}:[0-9]{2}-[0-9]{2}:[0-9]{2}  ')
[ "$(echo "$WINDOWS" | wc -l)" -eq 2 ] || fail "show does not list 2 windows"
echo "$WINDOWS" | sed -n 1p | grep -q ' (stopped early)$' || fail "first window is not marked stopped early"
echo "$WINDOWS" | sed -n 2p | grep -q ' (running)$' || fail "second window is not marked running"
echo "$SHOW" | grep -qx '#4 Alpha' || fail "show has no header"
echo "$SHOW" | grep -q '\] alpha again$' || fail "show does not list the note"

echo "== 9. refusals change nothing"
ERR=$("$TB" start 5m 4 2>&1) && fail "resume of the running task accepted"
echo "\$ timebox start 5m 4   # Alpha is running"; echo "$ERR"; echo
[ "$ERR" = 'Error: #4 "Alpha" is already running. Use "timebox extend" to add time.' ] || fail "unexpected refusal: $ERR"
ERR=$("$TB" start 5m 99 2>&1) && fail "start of an unknown task accepted"
[ "$ERR" = 'Error: no task #99. Run "timebox tasks" to see task ids.' ] || fail "unexpected unknown-id error: $ERR"
ERR=$("$TB" show 99 2>&1) && fail "show of an unknown task accepted"
[ "$ERR" = 'Error: no task #99. Run "timebox tasks" to see task ids.' ] || fail "unexpected show error: $ERR"
RC=0; "$TB" extend 5m 4 >/dev/null 2>&1 || RC=$?
[ "$RC" = 2 ] || fail "extend with an id exited $RC, want 2"
"$TB" extend 3h >/dev/null 2>&1 && fail "3h extend accepted"
"$TB" start 3h "too long" >/dev/null 2>&1 && fail "3h start accepted"
RC=0; echo "a name" | "$TB" start 5m >/dev/null 2>&1 || RC=$?
[ "$RC" = 2 ] || fail "bare start without a terminal exited $RC, want 2"
RC=0; "$TB" start 5m </dev/null >/dev/null 2>&1 || RC=$?
[ "$RC" = 2 ] || fail "bare start on /dev/null exited $RC, want 2"
[ "$(sqlite3 "$TIMEBOX_GO_DB" "SELECT count(*) FROM tasks;")" = 5 ] || fail "a refused command created a task"
[ "$(sqlite3 "$TIMEBOX_GO_DB" "SELECT count(*) FROM windows WHERE task_id = 4;")" = 2 ] || fail "Alpha does not have 2 windows"
run "$TB" stop
wait_exit "$TIMER" || fail "resumed alpha timer exited non-zero after stop"
TIMER=
tr '\r' '\n' <"$WORK/alpha2.log" | grep -qx 'Timer stopped\.' || fail "resumed alpha timer did not report the stop"

echo "PASS"
