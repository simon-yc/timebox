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
wait_active() { for _ in $(seq 50); do "$TB" status | grep -q "$1" && return; sleep 0.1; done; fail "session never became active"; }

go build -o "$TB" .

echo "== 1. timer pane starts a session; notes come from separate processes"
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
Q="SELECT s.id, s.name, s.stopped_at IS NOT NULL AS stopped, n.id, n.body
   FROM notes n JOIN sessions s ON s.id = n.session_id ORDER BY n.id;"
echo "\$ sqlite3 \$TIMEBOX_GO_DB \"$Q\""
ROWS=$(sqlite3 "$TIMEBOX_GO_DB" "$Q")
echo "$ROWS"; echo
[ "$ROWS" = $'1|Write the report|1|1|first update\n1|Write the report|1|2|second update' ] || fail "unexpected rows"

echo "== 3. closing the timer pane keeps the session and its notes"
"$TB" start 10m "Second block" >"$WORK/timer2.log" 2>&1 &
TIMER=$!
wait_active "Second block"
run "$TB" note "before closing the pane"
echo "\$ kill -TERM <timer pid>"
kill -TERM "$TIMER"; wait "$TIMER" || true; TIMER=
run "$TB" note "after closing the pane"
run "$TB" status
run "$TB" stop
N=$(sqlite3 "$TIMEBOX_GO_DB" "SELECT count(*) FROM notes WHERE session_id = 2;")
[ "$N" = 2 ] || fail "expected 2 notes on session 2, got $N"

echo "== 4. log lists sessions newest first, notes in save order"
LOG=$("$TB" log)
echo "\$ timebox log"; echo "$LOG"; echo
[ "$(echo "$LOG" | grep -c 'planned)')" = 2 ] || fail "expected 2 sessions in log"
[ "$(echo "$LOG" | grep "planned)" | head -1 | grep -c "Second block")" = 1 ] || fail "log not newest first"
echo "$LOG" | grep -A2 'Write the report' | tail -2 | sed 's/.*] //' | paste -sd, - | grep -qx 'first update,second update' || fail "log notes out of order"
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
echo "$STATUS" | grep -qx 'Planned: 15m' || fail "status does not show Planned: 15m"
LOG=$("$TB" log)
echo "\$ timebox log"; echo "$LOG"; echo
echo "$LOG" | grep -q 'Extend me  (active, 15m planned)' || fail "log does not show 15m planned"
run "$TB" stop
wait_exit "$EXT" || fail "extend timer exited non-zero after stop"
EXT=
echo "\$ cat ext.log   # extend timer pane"
tr '\r' '\n' <"$WORK/ext.log" | grep -v '^Remaining' ; echo
tr '\r' '\n' <"$WORK/ext.log" | grep -qx 'Session stopped\.' || fail "extend timer did not report the stop"
"$TB" extend 5m >/dev/null 2>&1 && fail "extend after stop accepted"

echo "== 6. a note after stop attaches to the stopped session, not a new one"
run "$TB" note "after stop"
run "$TB" status
[ "$(sqlite3 "$TIMEBOX_GO_DB" "SELECT count(*) FROM sessions;")" = 3 ] || fail "note created a session"
ROW=$(sqlite3 "$TIMEBOX_GO_DB" "SELECT s.name, s.stopped_at IS NOT NULL, n.body FROM notes n JOIN sessions s ON s.id = n.session_id WHERE n.body = 'after stop';")
echo "$ROW"; echo
[ "$ROW" = "Extend me|1|after stop" ] || fail "note did not attach to the stopped session: $ROW"
"$TB" status | grep -q '^Stopped at ' || fail "status does not show the stopped state"

echo "PASS"
