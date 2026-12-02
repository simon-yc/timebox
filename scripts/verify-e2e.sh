#!/usr/bin/env bash
# End-to-end check of the real binary against a throwaway database.
set -euo pipefail
cd "$(dirname "$0")/.."

WORK=$(mktemp -d "${TMPDIR:-/tmp}/timebox-e2e.XXXXXX")
TIMER=
cleanup() { [ -n "$TIMER" ] && kill "$TIMER" 2>/dev/null; rm -rf "$WORK"; }
trap cleanup EXIT

export TIMEBOX_GO_DB="$WORK/timebox.sqlite3"
TB="$WORK/timebox"
run() { echo "\$ $*"; "$@"; echo; }
fail() { echo "FAIL: $*" >&2; exit 1; }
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

echo "== 5. extend from another process; the timer pane keeps the same session (stays short of time-up)"
"$TB" start 10m "Extend me" >"$WORK/timer3.log" 2>&1 &
TIMER=$!
wait_active "Extend me"
run "$TB" extend 5m
STATUS=$("$TB" status)
echo "\$ timebox status"; echo "$STATUS"; echo
echo "$STATUS" | grep -Eq 'Remaining: 1[4-5]m ' || fail "status remaining not over 14m after extend"
LOG=$("$TB" log)
echo "\$ timebox log"; echo "$LOG"; echo
echo "$LOG" | grep -q 'Extend me  (active, 15m planned)' || fail "log does not show 15m planned"
run "$TB" stop
wait "$TIMER" || fail "timer exited non-zero after extend"
TIMER=
"$TB" extend 5m >/dev/null 2>&1 && fail "extend with no active session accepted"

echo "PASS"
