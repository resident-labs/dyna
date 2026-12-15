#!/usr/bin/env bash
set -euo pipefail
script=$(cd "$(dirname "$0")" && pwd)/deploy-trial.sh
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export TEST_ROOT="$tmp/repo" TEST_LOG="$tmp/log"
export TEST_FROM=0123456789abcdef0123456789abcdef01234567 TEST_TO=abc1237890abcdef0123456789abcdef01234567
export TEST_PROOF=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
export TEST_REAL_NODE=$(command -v node)
# The session running the deploy is ready and idle but skipped: its box would refresh only after the deploy ends.
unset DEPLOY_SMOKE_ONLY
export DEPLOY_SMOKE_SKIP=deployer
export TEST_REFRESH="$tmp/refreshed" TEST_CLOCK="$tmp/clock.cjs" TEST_EVENTS="$tmp/events-polls"
cat > "$TEST_CLOCK" <<'JS'
if (process.env.FAKE_TIMEOUT === "1") {
  let now = 0;
  Date.now = () => (now += 5000);
}
JS
mkdir -p "$TEST_ROOT/next/web" "$tmp/tools" "$tmp/install/bin"
printf old > "$tmp/install/bin/dyna"
cat > "$tmp/tools/git" <<'SH'
#!/usr/bin/env bash
case $* in
  *show-toplevel*) echo "$TEST_ROOT" ;;
  *rev-parse\ HEAD) echo "$TEST_TO" ;;
  *--short=12\ "$TEST_TO") echo "${TEST_TO:0:12}" ;;
  *"$TEST_TO:next") echo tree123 ;;
  *) exit 1 ;;
esac
SH
cat > "$tmp/tools/npm" <<'SH'
#!/usr/bin/env bash
if [[ $FAKE_UPGRADE == finish* ]]; then echo 'unexpected build' >> "$TEST_LOG"; exit 1; fi
if [[ $* == 'run build' ]]; then mkdir -p dist; echo html > dist/index.html; fi
SH
cat > "$tmp/tools/go" <<'SH'
#!/usr/bin/env bash
if [[ $1 == version ]]; then
  [[ $2 == -m && $3 == "${TEST_ROOT%/*}/install/bin/dyna" ]] || exit 1
  if [[ $FAKE_UPGRADE != unstamped ]]; then printf '\tbuild\tvcs.revision=%s\n' "$TEST_FROM"; fi
elif [[ -n ${FAKE_BINARY:-} ]]; then printf '%s' "$FAKE_BINARY" > "$3"
else cp "$TEST_ROOT/dyna" "$3"; fi
SH
cat > "$TEST_ROOT/dyna" <<'SH'
#!/usr/bin/env bash
# assets/index-app.js
set -eu
base=${TEST_ROOT%/*}
if [[ $9 == verify ]]; then [[ $0 == "$base/install/bin/dyna" ]]
else [[ $0 == "$base/install/stage/${TEST_TO:0:12}/dyna" ]]; fi
[[ $1 == runtime-upgrade && $2 == --data && $3 == "$base/data" && $4 == --socket && $5 == "$base/socket" ]]
[[ $6 == --host-data && $7 == "$base/host" && $8 == --mode ]]
case $9 in
  check|preflight) [[ $# == 9 ]] ;;
  preview|fence)
    case $FAKE_UPGRADE in
      native*|dry-*) [[ $# == 9 ]] ;;
      *) [[ $# == 11 && ${10} == --expected && ${11} == "$TEST_PROOF" ]] ;;
    esac ;;
  release|prepare|verify) [[ $# == 11 && ${10} == --ticket && ${11} == 'opaque ticket' ]] ;;
  *) exit 2 ;;
esac
echo "upgrade $9" >> "$TEST_LOG"
[[ ${FAKE_UPGRADE:-} != "$9" ]] || exit 75
case $9 in
  preview)
    case ${FAKE_UPGRADE:-} in
      blocker) exit 1 ;;
      dry-busy) exit 75 ;;
      *drain) if [[ ! -f $base/$FAKE_UPGRADE ]]; then touch "$base/$FAKE_UPGRADE"; exit 75; fi ;;
    esac ;;
  fence)
    [[ ${FAKE_UPGRADE:-} != empty ]] || exit 0
    echo 'opaque ticket'
    [[ ${FAKE_UPGRADE:-} != partial ]] || exit 1 ;;
  prepare)
    case ${FAKE_UPGRADE:-} in
      restore-fails) exit 75 ;;
      rename) rm "$base/install/bin/dyna.new" ;;
      interrupt) kill -TERM "$PPID" ;;
    esac ;;
  verify) echo 'Runtime upgrade verified' ;;
esac
SH
chmod +x "$TEST_ROOT/dyna"
cat > "$tmp/tools/operator" <<'SH'
#!/usr/bin/env bash
[[ $# == 1 && $DYNA_UPGRADE_TO == "$TEST_TO" ]] || exit 2
if [[ $FAKE_UPGRADE == unstamped ]]; then [[ ! -v DYNA_UPGRADE_FROM ]] || exit 2
else [[ $DYNA_UPGRADE_FROM == "$TEST_FROM" ]] || exit 2; fi
echo "operator $1" >> "$TEST_LOG"
[[ $FAKE_UPGRADE != "operator-$1" ]] || exit 1
if [[ $1 == prepare ]]; then
  if [[ $FAKE_UPGRADE == operator-interrupt ]]; then kill -TERM "$(<"${TEST_ROOT%/*}/deploy.pid")"; fi
  if [[ $FAKE_UPGRADE == bad-proof ]]; then echo 'not a hash'; else echo "$TEST_PROOF"; fi
fi
SH
cat > "$tmp/tools/systemd-run" <<'SH'
#!/usr/bin/env bash
echo "$PPID" > "${TEST_ROOT%/*}/deploy.pid"
echo 'stage hosts' >> "$TEST_LOG"
[[ ${FAKE_UNIT_COLLISION:-0} == 0 ]] || exit 1
while (($#)); do
 if [[ $1 == --report-dir ]]; then
  report=$2
  if [[ ${FAKE_STAGE_SLOW:-0} == 1 ]]; then echo arch > "$report/pending"; else touch "$report/done"; fi
  break
 fi
 shift
done
SH
cat > "$tmp/tools/sync" <<'SH'
#!/usr/bin/env bash
case "$1" in
  */bin/dyna.new) [[ ${FAKE_UPGRADE:-} != file-sync ]] ;;
  */bin) [[ ${FAKE_UPGRADE:-} != dir-sync ]] ;;
esac
SH
cat > "$tmp/tools/systemctl" <<'SH'
#!/usr/bin/env bash
echo "$*" >> "$TEST_LOG"
if [[ $* == *is-active*dyna-stage-* ]]; then
  unit=${*: -1}
  if [[ -n ${FAKE_STAGE_UNIT_STATES:-} ]]; then
    for entry in $FAKE_STAGE_UNIT_STATES; do
      if [[ ${entry%%=*} == "$unit" ]]; then
        spec=${entry#*=}
        state=${spec%%:*}
        code=${spec#*:}
        [[ -z $state ]] || echo "$state"
        exit "$code"
      fi
    done
    echo inactive
    exit 3
  fi
  if [[ ${FAKE_STAGE_STOPPED:-0} == 1 ]]; then exit 3; fi
fi
case $* in
  *InvocationID*) echo 0123456789abcdef0123456789abcdef ;;
  *ActiveState*)
    [[ ${FAKE_UPGRADE:-} != state-error ]] || exit 3
    if [[ ${FAKE_UPGRADE:-} == active || ${FAKE_UPGRADE:-} == finish ]]; then echo active; else echo inactive; fi ;;
  *Result*) if [[ ${FAKE_UPGRADE:-} == timeout ]]; then echo timeout; else echo success; fi ;;
  '--user stop '*|'--user start '*)
    if [[ $2 == stop ]]; then
      pending=${TEST_ROOT%/*}/install/runtime-upgrade.pending
      [[ $(stat -c %a "$pending") == 600 ]] && grep -aq 'opaque ticket' "$pending" || exit 1
    fi
    binary=${TEST_ROOT%/*}/install/bin/dyna
    if cmp -s "$TEST_ROOT/dyna" "$binary"; then version=new; else version=old; fi
    echo "service $2-$version" >> "$TEST_LOG"
    [[ ${FAKE_UPGRADE:-} != "$2" && ! ( ${FAKE_UPGRADE:-} == restore-fails && $2 == start ) ]] || exit 6 ;;
esac
SH
cat > "$tmp/tools/curl" <<'SH'
#!/usr/bin/env bash
echo "curl $*" >> "$TEST_LOG"
case "$*" in
 *room.list*)
   case "${FAKE_ROOMS:-}" in
     paused) echo '{"rooms":[{"id":"first","paused":true},{"id":"closing","deleting":true},{"id":"room-1"}]}' ;;
     all-paused) echo '{"rooms":[{"id":"first","paused":true}]}' ;;
     pauses|busy|busy-stopped|workflow|workflow-starts|workflow-stopped)
       if [[ $FAKE_ROOMS == pauses && -f $TEST_REFRESH ]]; then echo '{"rooms":[{"id":"first","paused":true},{"id":"room-1"}]}'
       else echo '{"rooms":[{"id":"first"},{"id":"room-1"}]}'; fi ;;
     *) echo '{"rooms":[{"id":"room-1"}]}' ;;
   esac ;;
 *session.list*)
   if [[ $* == *'"room":"first"'* || $* == *'"room":"closing"'* ]]; then
     echo '{"sessions":[{"id":"early","box":"box-0","boxState":"ready","computer":"stopped"}],"seq":5}'
   elif [[ ${FAKE_PAGED:-0} == 1 && $* != *'"after":"before"'* ]]; then
     echo '{"sessions":[{"id":"before","boxState":"stopped"}],"next":"before","seq":9}'
   elif [[ ${FAKE_NOT_CURRENT:-0} == 1 && -f $TEST_REFRESH ]]; then
     echo '{"sessions":[{"id":"idle","box":"box-1","boxState":"starting","computer":"stopped"}],"seq":11}'
   elif [[ ${FAKE_JOBS_FIRST:-0} == 1 ]]; then
     echo '{"sessions":[{"id":"jobs","box":"jobs-box","boxState":"ready","computer":"stopped","shellJobs":2},{"id":"idle","box":"box-1","boxState":"ready","computer":"stopped"}],"seq":10}'
   elif [[ ${FAKE_NO_IDLE:-0} == 1 ]]; then
     echo '{"sessions":[{"id":"busy","box":"busy-box","boxState":"ready","turn":"turn-1","computer":"stopped"}],"seq":10}'
   else
     echo '{"sessions":[{"id":"busy","box":"busy-box","boxState":"ready","turn":"turn-1","computer":"stopped"},{"id":"terminal","box":"terminal-box","boxState":"ready","computer":"running"},{"id":"deployer","box":"deployer-box","boxState":"ready","computer":"stopped"},{"id":"idle","box":"box-1","boxState":"ready","computer":"stopped","shellJobs":1}],"seq":10}'
   fi ;;
 *session.responsibilities*)
   if [[ $* == *'"session":"early"'* ]]; then
     if [[ $FAKE_ROOMS == workflow || ( $FAKE_ROOMS == workflow-* && -f $TEST_REFRESH ) ]]; then
       echo '{"items":[{"group":"needs_box","kind":"workflow"}]}'
     elif [[ $FAKE_ROOMS == busy* && -f $TEST_REFRESH ]]; then
       echo '{"items":[{"group":"needs_box","kind":"turn"}]}'
     else echo '{"items":[]}'; fi
   elif [[ $* == *'"session":"jobs"'* ]]; then
     echo '{"items":[{"group":"needs_box","kind":"shell_job"}]}'
   elif [[ $* == *'"session":"idle"'* ]]; then
     echo '{"items":[{"group":"needs_box","kind":"child"},{"group":"owes_work","kind":"goal"}],"close":{"ended":[{"group":"needs_box","kind":"workflow"}]}}'
   else exit 1; fi ;;
 *session.refresh*)
   echo 0 > "$TEST_EVENTS"
   if [[ $* == *'{"session":"early"}'* ]]; then
     touch "$TEST_REFRESH"
     echo '{"marked":["early"]}'
     exit 0
   fi
   [[ $* == *'{"session":"idle"}'* && $* != *'"room"'* ]] || exit 1
   touch "$TEST_REFRESH"
   if [[ ${FAKE_REFRESH_ERROR:-0} == 1 ]]; then exit 22; fi
   if [[ ${FAKE_UNMARKED:-0} == 1 ]]; then echo '{"marked":[]}'
   else echo '{"marked":["idle"]}'; fi ;;
 *events.list*)
   polls=$(( $(<"$TEST_EVENTS") + 1 ))
   echo "$polls" > "$TEST_EVENTS"
   if [[ $* == *'"room":"first"'* ]]; then
     if [[ $FAKE_ROOMS == busy || $FAKE_ROOMS == workflow-starts ]]; then echo '{"events":null,"next":5}'
     else echo '{"events":[{"seq":6,"body":{"type":"box.changed","session":"early","box":"box-0","from":"ready","to":"stopped"}}],"next":6}'; fi
   elif [[ ${FAKE_NULL_EVENTS:-} == always || ( ${FAKE_NULL_EVENTS:-} == first && $polls == 1 ) ]]; then
     echo '{"events":null,"names":{},"next":10}'
   elif [[ ${FAKE_STOPPED:-0} == 1 ]]; then
     echo '{"events":[{"seq":11,"body":{"type":"box.changed","session":"idle","box":"box-1","from":"ready","to":"stopped"}}],"next":11}'
   elif [[ ${FAKE_NO_RETURN:-0} == 1 ]]; then echo '{"events":[],"next":10}'
   else echo '{"events":[{"seq":11,"body":{"type":"box.changed","session":"idle","box":"box-1","from":"starting","to":"ready"}}],"next":11}'; fi ;;
 *) echo "${FAKE_STATUS:-200}" ;;
esac
SH
cat > "$tmp/tools/node" <<'SH'
#!/usr/bin/env bash
if [[ $1 == - ]]; then exec "$TEST_REAL_NODE" --require "$TEST_CLOCK" "$@"; fi
cat >/dev/null; echo room-1
SH
cat > "$tmp/tools/journalctl" <<'SH'
#!/usr/bin/env bash
echo "journalctl $*" >> "$TEST_LOG"
[[ $* == *'_SYSTEMD_INVOCATION_ID=0123456789abcdef0123456789abcdef'* ]] || exit 1
if [[ -f $TEST_REFRESH && ( ${FAKE_JOURNAL_AFTER_EVENT:-0} == 0 || $(<"$TEST_EVENTS") -gt 0 ) ]]; then
  case "${FAKE_JOURNAL:-clean}" in
    fence) printf '%s\n' 'box box-1: host namespace uncertain: namespace flock held by conmon: exit status 252' 'lifecycle step box-1: namespace fence: exit status 252' ;;
    namespace) echo 'box box-1: host namespace uncertain: conmon exit status 252' ;;
    lifecycle) echo 'lifecycle step box-1: failed to start' ;;
  esac
fi
SH
cat > "$tmp/tools/sleep" <<'SH'
#!/usr/bin/env bash
exit 0
SH
chmod +x "$tmp/tools/"*
export PATH="$tmp/tools:$PATH"
args=(--prefix "$tmp/install" --node-bin "$tmp/tools" --socket "$tmp/socket" --data "$tmp/data" --host-data "$tmp/host")
"$script" "${args[@]}" --bootstrap-operator "$tmp/tools/operator" >"$tmp/out" 2>&1 && { echo 'Normal deploy accepted bootstrap operator' >&2; exit 1; }
grep -q 'requires --runtime-upgrade' "$tmp/out"
"$script" "${args[@]}" --runtime-upgrade --quiet-wait 1801 >"$tmp/out" 2>&1 && { echo 'Oversized quiet wait was accepted' >&2; exit 1; }
grep -q 'quiet-wait must be' "$tmp/out"
"$script" "${args[@]}" --stage-wait 1201 >"$tmp/out" 2>&1 && { echo 'Oversized staging wait was accepted' >&2; exit 1; }
grep -q 'stage-wait must be' "$tmp/out"
test ! -e "$TEST_LOG"
test ! -d "$TEST_ROOT/next/web/dist"
echo tree123 > "$tmp/install/deployed-next"
"$script" "${args[@]}" >"$tmp/out" 2>&1
grep -q 'No next/ change' "$tmp/out"
test ! -e "$TEST_LOG"
rm "$tmp/install/deployed-next"
FAKE_STATUS=404 "$script" "${args[@]}" >"$tmp/out" 2>&1 && { echo 'Bad HTTP status was accepted' >&2; exit 1; }
grep -q 'fix forward on main' "$tmp/out"
test "$(<"$tmp/install/failed-next")" = tree123
test "$(grep -c restart "$TEST_LOG")" = 1
test "$(ls "$tmp/install/bin")" = dyna
[[ $(head -2 "$TEST_LOG") == $'upgrade check\nstage hosts' ]]
test -s "$(find "$tmp/install/staging" -name dyna | head -1)"
"$script" "${args[@]}" >"$tmp/out" 2>&1 && { echo 'Failed tree was accepted' >&2; exit 1; }
grep -q 'already failed' "$tmp/out"
test "$(grep -c restart "$TEST_LOG")" = 1
# Dry runs build even with markers and do not change them on failure.
echo old-tree > "$tmp/install/failed-next"
echo tree123 > "$tmp/install/deployed-next"
FAKE_BINARY=empty "$script" "${args[@]}" --dry-run >"$tmp/out" 2>&1 && { echo 'Dry run missed bad binary' >&2; exit 1; }
test "$(<"$tmp/install/failed-next")" = old-tree
"$script" "${args[@]}" --dry-run >"$tmp/out" 2>&1
grep -q 'Dry run passed' "$tmp/out"
# A capped deploy leaves its independent helper's artifact outside stage/ pruning.
rm -f "$tmp/install/failed-next" "$tmp/install/deployed-next"
find "$tmp/install/staging" -name done -delete
FAKE_STAGE_SLOW=1 "$script" "${args[@]}" --stage-wait 0 >"$tmp/out" 2>&1
grep -q 'copies continue' "$tmp/out"
grep -q 'arch' "$tmp/out"
test -s "$(find "$tmp/install/staging" -name dyna | head -1)"
test "$(grep -c restart "$TEST_LOG")" = 2
# A stopped helper cannot be described as continuing. The incomplete snapshot remains visible.
rm -f "$tmp/install/deployed-next"
FAKE_STAGE_SLOW=1 FAKE_STAGE_STOPPED=1 "$script" "${args[@]}" --stage-wait 0 >"$tmp/out" 2>&1
grep -q 'not active' "$tmp/out"
! grep -q 'copies continue' "$tmp/out"
grep -q arch "$tmp/out"
# If the independent unit cannot be started (including a unit-name collision), never install or restart.
rm -f "$tmp/install/deployed-next"
before=$(sha256sum "$tmp/install/bin/dyna")
FAKE_UNIT_COLLISION=1 "$script" "${args[@]}" --stage-wait 0 >"$tmp/out" 2>&1 && { echo 'Unit launch failure was accepted' >&2; exit 1; }
[[ $before == "$(sha256sum "$tmp/install/bin/dyna")" ]]
grep -q 'Nothing was installed' "$tmp/out"
test "$(grep -c restart "$TEST_LOG")" = 3
# Clean journal plus a ready transition succeeds, and only the idle session is refreshed.
# Its last turn's shellJobs count is historical, not a reason to treat it as busy.
rm -f "$tmp/install/failed-next" "$tmp/install/deployed-next" "$TEST_REFRESH"
"$script" "${args[@]}" >"$tmp/out" 2>&1
grep -q 'Box lifecycle smoke passed: box-1 returned ready' "$tmp/out"
test "$(<"$tmp/install/deployed-next")" = tree123
test -f "$TEST_REFRESH"
# A ready session with no jobs left running wins over one listed first that has some (refresh refuses any but idle).
rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
FAKE_JOBS_FIRST=1 "$script" "${args[@]}" >"$tmp/out" 2>&1
grep -q 'Box lifecycle smoke passed: box-1 returned ready' "$tmp/out"
# A paused room can have an idle ready box, but its wake would be held until resume.
# Skip it, and find the live target on page two for both selection and confirmation.
rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
: > "$TEST_LOG"
FAKE_ROOMS=paused FAKE_PAGED=1 FAKE_TIMEOUT=1 "$script" "${args[@]}" >"$tmp/out" 2>&1
grep -q 'Box lifecycle smoke passed: box-1 returned ready' "$tmp/out"
test "$(grep -c '"after":"before".*session.list' "$TEST_LOG")" = 2
test "$(grep -c 'curl .*session.refresh' "$TEST_LOG")" = 1
# Positive scope must skip even an eligible ready session in another room.
rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
: > "$TEST_LOG"
DEPLOY_SMOKE_ONLY=idle FAKE_ROOMS=busy FAKE_TIMEOUT=1 "$script" "${args[@]}" >"$tmp/out" 2>&1
! grep -q '"session":"early".*session.refresh' "$TEST_LOG"
grep -q '"session":"idle".*session.refresh' "$TEST_LOG"
# A ready box without a turn may still run a workflow. Never mark it.
rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
: > "$TEST_LOG"
FAKE_ROOMS=workflow FAKE_TIMEOUT=1 "$script" "${args[@]}" >"$tmp/out" 2>&1
grep -q 'Box lifecycle smoke passed: box-1 returned ready' "$tmp/out"
grep -q '"session":"early".*session.responsibilities' "$TEST_LOG"
test "$(grep -c 'curl .*session.refresh' "$TEST_LOG")" = 1
# A pause after selection can strand a marked box stopped; new work can defer
# its stop. Neither is a pass: require a fresh lifecycle in the other room.
for change in pauses busy workflow-starts; do
  rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
  : > "$TEST_LOG"
  FAKE_ROOMS=$change FAKE_TIMEOUT=1 "$script" "${args[@]}" >"$tmp/out" 2>&1
  grep -q 'Box lifecycle smoke passed: box-1 returned ready' "$tmp/out"
  test "$(grep -c 'curl .*session.refresh' "$TEST_LOG")" = 2
  grep -q '"session":"early".*session.refresh' "$TEST_LOG"
  grep -q '"room":"room-1","afterSeq":10.*events.list' "$TEST_LOG"
done
# Empty event pages are null in the live API. Wait through one, then require the ready event.
rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
FAKE_NULL_EVENTS=first "$script" "${args[@]}" >"$tmp/out" 2>&1
grep -q 'Box lifecycle smoke passed: box-1 returned ready' "$tmp/out"
test "$(<"$TEST_EVENTS")" = 2
test "$(<"$tmp/install/deployed-next")" = tree123
test ! -f "$tmp/install/failed-next"
# StopStale can leave want=stop while session.list still says ready (covered by
# TestRefreshDuringStaleStopObservesUpdate in the engine). An unmarked refresh
# must observe the update's persisted ready transition, not refresh again.
rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
: > "$TEST_LOG"
FAKE_UNMARKED=1 FAKE_NULL_EVENTS=first "$script" "${args[@]}" >"$tmp/out" 2>&1
grep -q 'refresh did not mark target; waiting for a lifecycle transition' "$tmp/out"
grep -q 'refresh response: {"marked":\[\]}' "$tmp/out"
grep -q 'Box lifecycle smoke passed: box-1 returned ready' "$tmp/out"
test "$(grep -c 'curl .*session.refresh' "$TEST_LOG")" = 1
test "$(<"$TEST_EVENTS")" = 2
test "$(<"$tmp/install/deployed-next")" = tree123
# An idle stale-stop need not wake again: its persisted ready -> stopped
# transition exercises the stop path. This is allowed only for an unmarked target.
rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
: > "$TEST_LOG"
FAKE_UNMARKED=1 FAKE_STOPPED=1 FAKE_TIMEOUT=1 "$script" "${args[@]}" >"$tmp/out" 2>&1
grep -q 'Box lifecycle smoke passed: box-1 stopped after unmarked refresh' "$tmp/out"
test "$(grep -c 'curl .*session.refresh' "$TEST_LOG")" = 1
test "$(<"$tmp/install/deployed-next")" = tree123
# #2161: conmon retains the namespace flock (252), lifecycle errors follow,
# and the refreshed box never returns ready. Active service and HTTP 200 are insufficient.
rm -f "$tmp/install/deployed-next" "$TEST_REFRESH"
FAKE_JOURNAL=fence FAKE_NO_RETURN=1 "$script" "${args[@]}" >"$tmp/out" 2>&1 && { echo 'Namespace fence was accepted' >&2; exit 1; }
grep -q 'host namespace uncertain.*conmon.*252' "$tmp/out"
grep -q 'lifecycle step box-1' "$tmp/out"
grep -q 'failed: box lifecycle smoke.*fix forward' "$tmp/out"
test "$(<"$tmp/install/failed-next")" = tree123
test ! -f "$tmp/install/deployed-next"
# Either journal signature suffices; no idle box and no completed step also fail.
for scenario in namespace lifecycle no-idle all-paused paused-replacement-stuck paused-fence busy-stopped workflow-stopped \
    timeout null-timeout unmarked-timeout unmarked-fence marked-stopped stopped-fence stopped-lifecycle not-current refresh-error; do
  rm -f "$tmp/install/failed-next" "$tmp/install/deployed-next" "$TEST_REFRESH"
  case "$scenario" in
    namespace) flags=(FAKE_JOURNAL=namespace); expected='host namespace uncertain' ;;
    lifecycle) flags=(FAKE_JOURNAL=lifecycle); expected='lifecycle step box-1' ;;
    all-paused) flags=(FAKE_ROOMS=all-paused FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
    paused-replacement-stuck) flags=(FAKE_ROOMS=pauses FAKE_NO_RETURN=1 FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
    paused-fence) flags=(FAKE_ROOMS=pauses FAKE_JOURNAL=fence FAKE_JOURNAL_AFTER_EVENT=1); expected='namespace fence or lifecycle error' ;;
    busy-stopped|workflow-stopped) flags=(FAKE_ROOMS="$scenario" FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
    no-idle) flags=(FAKE_NO_IDLE=1 FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
    unmarked-timeout) flags=(FAKE_UNMARKED=1 FAKE_NO_RETURN=1 FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
    unmarked-fence) flags=(FAKE_UNMARKED=1 FAKE_JOURNAL=fence); expected='namespace fence or lifecycle error' ;;
    marked-stopped) flags=(FAKE_STOPPED=1 FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
    stopped-fence) flags=(FAKE_UNMARKED=1 FAKE_STOPPED=1 FAKE_JOURNAL=fence FAKE_JOURNAL_AFTER_EVENT=1); expected='namespace fence or lifecycle error' ;;
    stopped-lifecycle) flags=(FAKE_UNMARKED=1 FAKE_STOPPED=1 FAKE_JOURNAL=lifecycle FAKE_JOURNAL_AFTER_EVENT=1); expected='namespace fence or lifecycle error' ;;
    not-current) flags=(FAKE_UNMARKED=1 FAKE_NOT_CURRENT=1 FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
    refresh-error) flags=(FAKE_REFRESH_ERROR=1); expected='Command failed: curl' ;;
    timeout) flags=(FAKE_NO_RETURN=1 FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
    null-timeout) flags=(FAKE_NULL_EVENTS=always FAKE_TIMEOUT=1); expected='timed out after 180 seconds' ;;
  esac
  env "${flags[@]}" "$script" "${args[@]}" >"$tmp/out" 2>&1 && { echo "$scenario was accepted" >&2; exit 1; }
  grep -q "$expected" "$tmp/out"
  test "$(<"$tmp/install/failed-next")" = tree123
  test ! -f "$tmp/install/deployed-next"
  if [[ $scenario == no-idle || $scenario == all-paused ]]; then test ! -f "$TEST_REFRESH"; fi
  if [[ $scenario == unmarked-timeout ]]; then
    test "$(<"$TEST_EVENTS")" -gt 1
    grep -q 'refresh did not mark target; waiting for a lifecycle transition' "$tmp/out"
    ! grep -q 'Box lifecycle smoke passed' "$tmp/out"
  fi
  if [[ $scenario == null-timeout ]]; then
    test "$(<"$TEST_EVENTS")" -gt 1
    grep -q 'failed: box lifecycle smoke.*fix forward' "$tmp/out"
  fi
done
# Staging prune keeps the current artifact, the newest 5 others, any with an active/transitioning
# staging unit, any when systemctl errors unexpectedly, and non-SHA entries/symlinks; older inactive
# artifacts are removed.
rm -rf "$tmp/install/staging" "$tmp/install/failed-next" "$tmp/install/deployed-next" "$TEST_REFRESH"
mkdir -p "$tmp/install/staging"
current_sum=$(sha256sum "$TEST_ROOT/dyna" | cut -d ' ' -f 1)
# Pre-seed current with an ancient mtime to verify it is always kept regardless of age.
mkdir -p "$tmp/install/staging/$current_sum"
cp "$TEST_ROOT/dyna" "$tmp/install/staging/$current_sum/dyna"
touch -d '@1000000000' "$tmp/install/staging/$current_sum"
make_sha() { printf '%012x%052x' "$1" "$1"; }
sums=()
for n in 1 2 3 4 5 6 7 8 9 10; do
  s=$(make_sha "$n")
  sums+=("$s")
  mkdir -p "$tmp/install/staging/$s"
  printf 'bin-%d' "$n" > "$tmp/install/staging/$s/dyna"
  touch -d "@$((1700000000 + n * 10))" "$tmp/install/staging/$s"
done
# Non-SHA directory and symlink must be left untouched.
mkdir -p "$tmp/install/staging/notes"
ln -s "$tmp/install/staging/${sums[9]}" "$tmp/install/staging/$(make_sha 99)"
# Oldest 5 are sums[0..4]; newest 5 are sums[5..9].
# Make sums[0] inactive (exit 3), sums[1] active (exit 0), sums[2] activating (exit 3),
# sums[3] systemd error (exit 1), sums[4] unknown/missing unit (exit 4).
unit_states="dyna-stage-${sums[0]:0:12}=inactive:3"
unit_states+=" dyna-stage-${sums[1]:0:12}=active:0"
unit_states+=" dyna-stage-${sums[2]:0:12}=activating:3"
unit_states+=" dyna-stage-${sums[3]:0:12}=:1"
unit_states+=" dyna-stage-${sums[4]:0:12}=:4"
FAKE_STAGE_UNIT_STATES="$unit_states" "$script" "${args[@]}" >"$tmp/out" 2>&1
test -d "$tmp/install/staging/$current_sum"
for idx in 5 6 7 8 9; do
  test -d "$tmp/install/staging/${sums[$idx]}" || { echo "newest staging ${sums[$idx]} was pruned" >&2; exit 1; }
done
test ! -e "$tmp/install/staging/${sums[0]}" || { echo "old inactive staging was not pruned" >&2; exit 1; }
test -d "$tmp/install/staging/${sums[1]}" || { echo "active staging was pruned" >&2; exit 1; }
test -d "$tmp/install/staging/${sums[2]}" || { echo "activating staging was pruned" >&2; exit 1; }
test -d "$tmp/install/staging/${sums[3]}" || { echo "staging was pruned despite systemctl error" >&2; exit 1; }
test ! -e "$tmp/install/staging/${sums[4]}" || { echo "old unknown-unit staging was not pruned" >&2; exit 1; }
test -d "$tmp/install/staging/notes" || { echo "non-SHA directory was pruned" >&2; exit 1; }
test -L "$tmp/install/staging/$(make_sha 99)" || { echo "symlink in staging was pruned" >&2; exit 1; }
# Check the cutover from the staged CLI's perspective, including the
# installed binary at every stop/start and the operator's resume signal.
# A prepare refusal simulates work racing the live fence during shutdown.
pending=$tmp/install/runtime-upgrade.pending
finish=("$script" "${args[@]}" --finish-runtime-upgrade --bootstrap-operator "$tmp/tools/operator")
for scenario in dry dry-preview dry-busy check preflight preview blocker drain operator-prepare operator-interrupt bad-proof \
    fence empty partial stop state-error active timeout prepare restore-fails interrupt rename file-sync dir-sync start web verify operator-resume \
    smoke native native-drain unstamped success; do
  : > "$TEST_LOG"
  rm -f "$TEST_REFRESH"
  echo old > "$tmp/install/bin/dyna"
  echo previous > "$tmp/install/deployed-next"
  echo unrelated > "$tmp/install/failed-next"
  opts=(--runtime-upgrade --bootstrap-operator "$tmp/tools/operator")
  flags=(FAKE_UPGRADE="$scenario" DYNA_UPGRADE_FROM=stale DYNA_UPGRADE_TO=stale)
  case $scenario in
    dry) opts=(--dry-run) ;;
    dry-preview|dry-busy) opts+=(--dry-run --quiet-wait 5) ;;
    preflight|drain|blocker|operator-prepare) opts+=(--quiet-wait 5) ;;
    check) opts=() ;;
    native|native-drain) opts=(--runtime-upgrade --quiet-wait 5) ;;
    web) flags+=(FAKE_STATUS=404) ;;
    smoke) flags+=(FAKE_REFRESH_ERROR=1) ;;
  esac
  rc=0
  env "${flags[@]}" "$script" "${args[@]}" "${opts[@]}" >"$tmp/out" 2>&1 || rc=$?
  trace=$(sed -nE '
    s/^(upgrade|service) (.*)$/\2/p
    s/^operator (.*)$/operator-\1/p
    s/^stage hosts$/stage/p
    s/^curl .*--retry .*room.list$/socket/p
    s/^curl .*127.0.0.1:7790.*$/web/p
    s/^curl .*session.refresh$/refresh/p
    s/^--user restart .*/restart/p
  ' "$TEST_LOG" | paste -sd ' ')
  paused='stage preflight operator-prepare'
  quiet="$paused preview"
  stopped="$quiet fence stop-old"
  started="$stopped prepare start-new"
  verified="$started socket web web verify"
  case $scenario in
    dry) expected='' ;;
    dry-preview|dry-busy) expected=preview ;;
    check) expected=check ;;
    preflight) expected='stage preflight' ;;
    preview|blocker) expected="$quiet operator-resume" ;;
    drain) expected="${verified/preview/preview preview} operator-resume refresh" ;;
    operator-prepare) expected="$paused" ;;
    operator-interrupt|bad-proof) expected="$paused operator-resume" ;;
    fence|empty) expected="$quiet fence operator-resume" ;;
    partial) expected="$quiet fence release operator-resume" ;;
    stop|state-error|active|timeout) expected="$stopped start-old release operator-resume" ;;
    restore-fails) expected="$stopped prepare start-old release" ;;
    prepare|interrupt|rename) expected="$stopped prepare start-old release operator-resume" ;;
    file-sync) expected='stage preflight' ;;
    dir-sync) expected="$stopped prepare" ;;
    start) expected="$started" ;;
    web) expected="$started socket web" ;;
    verify) expected="$verified" ;;
    operator-resume) expected="$verified operator-resume" ;;
    smoke|unstamped|success) expected="$verified operator-resume refresh" ;;
    native) expected="stage preview fence stop-old prepare start-new socket web web verify refresh" ;;
    native-drain) expected="stage preview preview fence stop-old prepare start-new socket web web verify refresh" ;;
  esac
  if [[ $trace != "$expected" ]]; then
    echo "$scenario: expected '$expected', got '$trace'" >&2
    cat "$tmp/out" >&2
    exit 1
  fi
  case $scenario in
    dry|dry-preview|drain|native|native-drain|unstamped|success) [[ $rc == 0 ]] ;;
    dry-busy|preview) [[ $rc == 75 ]] ;;
    blocker) [[ $rc == 1 ]] ;;
    *) [[ $rc != 0 ]] ;;
  esac
  test ! -e "$tmp/install/bin/dyna.new"
  if [[ $rc == 0 && $scenario != dry* ]]; then
    cmp "$TEST_ROOT/dyna" "$tmp/install/bin/dyna"
    test "$(<"$tmp/install/deployed-next")" = tree123
    test ! -e "$tmp/install/failed-next"
    [[ $(grep -E '^(Runtime upgrade verified|Box lifecycle smoke selected)' "$tmp/out") == $'Runtime upgrade verified\nBox lifecycle smoke selected:'* ]]
    grep -q 'Box lifecycle smoke passed' "$tmp/out"
  else
    test "$(<"$tmp/install/deployed-next")" = previous
    case $scenario in
      dir-sync|start|web|verify|operator-resume|smoke)
        cmp "$TEST_ROOT/dyna" "$tmp/install/bin/dyna"
        test "$(<"$tmp/install/failed-next")" = tree123
        grep -q 'retry --finish-runtime-upgrade' "$tmp/out"
        test -f "$pending"
        test "$(stat -c %a "$pending")" = 600
        : > "$TEST_LOG"
        if [[ $scenario == verify ]]; then
          # No operator omission, wrong checkout, old or replaced binary,
          # unsafe permissions or damaged state can reach systemctl or resume.
          cp "$pending" "$tmp/saved"
          for mismatch in redeploy omitted scope checkout original binary mode damaged; do
            cmd=("${finish[@]}")
            cp "$tmp/saved" "$pending"
            chmod 600 "$pending"
            cp "$TEST_ROOT/dyna" "$tmp/install/bin/dyna"
            case $mismatch in
              redeploy) cmd=("$script" "${args[@]}" --runtime-upgrade) ;;
              omitted) cmd=("$script" "${args[@]}" --finish-runtime-upgrade) ;;
              scope) cmd=(env DEPLOY_SMOKE_ONLY=other "${finish[@]}") ;;
              checkout) cmd=(env TEST_TO="$TEST_FROM" "${finish[@]}") ;;
              original) echo old > "$tmp/install/bin/dyna" ;;
              binary) echo unrelated > "$tmp/install/bin/dyna" ;;
              mode) chmod 644 "$pending" ;;
              damaged) printf broken > "$pending" ;;
            esac
            FAKE_UPGRADE=finish "${cmd[@]}" >"$tmp/out" 2>&1 && { echo "Accepted $mismatch recovery" >&2; exit 1; }
            test ! -s "$TEST_LOG"
            test -f "$pending"
          done
          mv "$tmp/saved" "$pending"
        fi
        # Recover from the installed artifact even if the build disappeared.
        rm -rf "$tmp/install/stage"
        recovery=finish
        if [[ $scenario == start || $scenario == dir-sync ]]; then recovery=finish-inactive; fi
        FAKE_UPGRADE=$recovery "${finish[@]}" >"$tmp/out" 2>&1
        if [[ $scenario == start || $scenario == dir-sync ]]; then [[ $(grep '^service ' "$TEST_LOG") == 'service start-new' ]]
        else [[ -z $(grep '^service ' "$TEST_LOG") ]]; fi
        [[ $(grep -E '^(upgrade|operator|stage) ' "$TEST_LOG") == $'upgrade verify\noperator resume' ]]
        grep -q 'Box lifecycle smoke passed' "$tmp/out"
        test "$(<"$tmp/install/deployed-next")" = tree123
        test ! -f "$tmp/install/failed-next" ;;
      *)
        test "$(<"$tmp/install/bin/dyna")" = old
        test "$(<"$tmp/install/failed-next")" = unrelated ;;
    esac
  fi
  if [[ $scenario == restore-fails ]]; then
    # A failed OLD restart needs manual recovery under the deploy lock.
    test -f "$pending"
    mv "$pending" "$tmp/aborted"
  fi
  test ! -e "$pending"
done
echo 'deploy-trial tests passed'
