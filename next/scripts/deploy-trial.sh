#!/usr/bin/env bash
# Builds next/ from this checkout's HEAD and installs it on the trial host. Run it on that host. See docs/m1-run.md.
set -euo pipefail

prefix="$HOME/.local/opt/dyna-next"
node_bin="$prefix/node/bin"
socket="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}/dyna-next/owner.sock"
unit=dyna-next.service
web_url=http://127.0.0.1:7790
web_host=dyna.localhost:7790
dry_run=false
runtime_upgrade=false
bootstrap_operator=
data="$HOME/.local/share/dyna-next"
host_data="$HOME/.local/share/dyna-next-host"
stage_wait=1200
quiet_wait=0
while (($#)); do
  case "$1" in
    --prefix|--node-bin|--socket|--unit|--web-url|--web-host|--data|--host-data|--stage-wait|--quiet-wait|--bootstrap-operator)
      (($# >= 2)) || { echo "Missing value for $1" >&2; exit 2; }
      case "$1" in
        --prefix) prefix=$2 ;;
        --node-bin) node_bin=$2 ;;
        --socket) socket=$2 ;;
        --unit) unit=$2 ;;
        --web-url) web_url=$2 ;;
        --web-host) web_host=$2 ;;
        --data) data=$2 ;;
        --host-data) host_data=$2 ;;
        --stage-wait) stage_wait=$2 ;;
        --quiet-wait) quiet_wait=$2 ;;
        --bootstrap-operator) bootstrap_operator=${2:?Missing bootstrap operator path} ;;
      esac
      shift 2 ;;
    --dry-run) dry_run=true; shift ;;
    --runtime-upgrade) runtime_upgrade=true; shift ;;
    *) echo "Unknown option: $1" >&2; exit 2 ;;
  esac
done
if [[ -n $bootstrap_operator ]] && ! "$runtime_upgrade"; then
  echo '--bootstrap-operator requires --runtime-upgrade' >&2
  exit 2
fi
[[ $stage_wait =~ ^(0|[1-9][0-9]{0,3})$ ]] && ((stage_wait <= 1200)) || { echo 'stage-wait must be seconds from 0 to 1200' >&2; exit 2; }
[[ $quiet_wait =~ ^(0|[1-9][0-9]{0,3})$ ]] && ((quiet_wait <= 1800)) || { echo 'quiet-wait must be seconds from 0 to 1800' >&2; exit 2; }
if ((quiet_wait)) && ! "$runtime_upgrade"; then
  echo '--quiet-wait requires --runtime-upgrade' >&2
  exit 2
fi
root=$(git rev-parse --show-toplevel)
head=$(git -C "$root" rev-parse HEAD)
sha=$(git -C "$root" rev-parse --short=12 "$head")
tree=$(git -C "$root" rev-parse "$head:next")
mkdir -p "$prefix"
exec 9>"$prefix/deploy.lock"
flock -n 9 || { echo 'Another deploy is running; skipped.'; exit 0; }
if ! "$dry_run" && [[ -f $prefix/failed-next && $(<"$prefix/failed-next") == "$tree" ]]; then
  echo "Deploy of $sha already failed; waiting for a new next/ change." >&2
  exit 1
fi
if ! "$dry_run" && [[ -f $prefix/deployed-next && $(<"$prefix/deployed-next") == "$tree" ]]; then
  echo 'No next/ change since the last deploy; skipped.'
  exit 0
fi
step=build
failure() {
  printf '%s\n' "$tree" > "$prefix/failed-next"
  if [[ $step == build || $step == 'stage hosts' || $step == install ]]; then
    echo "Deploy of $sha failed: $step. Nothing was installed." >&2
  else
    echo "Deploy of $sha failed: $step. The trial keeps the new binary; fix forward on main." >&2
  fi
}
# A deferred upgrade can be retried from this same tree. Only record an
# upgrade failure once the new binary is installed.
if ! "$dry_run" && ! "$runtime_upgrade"; then trap failure ERR; fi
stage="$prefix/stage/$sha"
bin="$prefix/bin"
export PATH="$node_bin:$PATH"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
mkdir -p "$stage"
rm -rf "$root/next/web/dist"
(cd "$root/next/web" && npm ci && npm run build)
test -s "$root/next/web/dist/index.html"
(cd "$root/next" && go build -o "$stage/dyna" ./cmd/dyna)
strings "$stage/dyna" | grep 'assets/index-' >/dev/null
upgrade=("$stage/dyna" runtime-upgrade --data "$data" --socket "$socket" --host-data "$host_data" --mode)
if "$dry_run"; then
  if "$runtime_upgrade"; then "${upgrade[@]}" preview; fi
  echo "Dry run passed; staged $sha without installing."
  exit 0
fi
if ! "$runtime_upgrade"; then
  # A pending major needs an explicit upgrade, not a failed-next marker.
  trap - ERR
  "${upgrade[@]}" check
  trap failure ERR
fi
# The independent unit owns this immutable artifact until it finishes, so staging/ is pruned separately
# from stage/ and never removes an artifact whose unit is still active.
# Its ready-host snapshot is read-only, so a new binary cannot migrate the live old engine's store.
step='stage hosts'
sum=$(sha256sum "$stage/dyna" | cut -d ' ' -f 1)
artifact="$prefix/staging/$sum"
mkdir -p "$artifact"
if [[ ! -f $artifact/dyna ]]; then cp "$stage/dyna" "$artifact/dyna.new"; mv "$artifact/dyna.new" "$artifact/dyna"; fi
stage_unit="dyna-stage-${sum:0:12}"
systemd-run --user --collect --unit="$stage_unit" \
  --property="StandardOutput=append:$artifact/staging.log" --property="StandardError=append:$artifact/staging.log" \
  "$artifact/dyna" stage-host-binaries --data "$data" --host-data "$host_data" \
  --runtime "$XDG_RUNTIME_DIR/$stage_unit" --report-dir "$artifact"
waited=0
while [[ ! -f $artifact/done && $waited -lt $stage_wait ]]; do sleep 1; waited=$((waited + 1)); done
if [[ ! -f $artifact/done ]]; then
  if systemctl --user is-active --quiet "$stage_unit"; then
    echo "Host staging reached ${stage_wait}s wait cap; copies continue in $stage_unit."
  else
    echo "Host staging is incomplete and $stage_unit is not active; see its log."
  fi
  if [[ -f $artifact/pending ]]; then echo 'Not staged:'; cat "$artifact/pending"; else echo 'Ready-host snapshot not yet available; see staging log.'; fi
fi
if [[ -f $artifact/staging.log ]]; then cat "$artifact/staging.log"; fi
echo "Host staging log: $artifact/staging.log"
step=install
wait_for_quiet() {
  # Only exit 75 means busy. Report a permanent blocker immediately.
  local deadline=$((SECONDS + quiet_wait)) rc
  until "${upgrade[@]}" preview "$@"; do
    rc=$?
    if ((rc != 75 || SECONDS >= deadline)); then return "$rc"; fi
    sleep 1
  done
}
if "$runtime_upgrade"; then
  if [[ -n $bootstrap_operator ]]; then
    # Rule out permanent blockers now. Existing turns can drain once the
    # operator has paused the rooms, before we acquire the admission fence.
    "${upgrade[@]}" preflight
  else
    wait_for_quiet
  fi
  systemctl --user is-active --quiet "$unit"
  if [[ -n $bootstrap_operator ]]; then
    # deployed-next names a subtree, not a commit. If the old binary has
    # no VCS stamp, leave FROM unset for the operator's locked local plan.
    operator=(env -u DYNA_UPGRADE_FROM "DYNA_UPGRADE_TO=$head")
    if build=$(go version -m "$bin/dyna") && [[ $build =~ [[:space:]]build[[:space:]]vcs\.revision=([0-9a-f]{40})([[:space:]]|$) ]]; then
      operator+=("DYNA_UPGRADE_FROM=${BASH_REMATCH[1]}")
    fi
    operator+=("$bootstrap_operator")
  fi
  ticket=
  stopping=false
  operator_prepared=false
  abort_upgrade() {
    trap '' HUP INT TERM
    echo 'Runtime upgrade aborted before replacement. The previous binary remains installed.' >&2
    # A failed stop may already have stopped the service. Start is idempotent
    # if it is still running. Always try release, even if start failed.
    local running=true
    if "$stopping" && ! systemctl --user start "$unit"; then
      echo 'Could not start the previous engine.' >&2
      running=false
    fi
    if [[ -n $ticket ]]; then
      "${upgrade[@]}" release --ticket "$ticket" || echo 'Could not release the runtime upgrade fence.' >&2
    fi
    if "$operator_prepared"; then
      if "$running" && systemctl --user is-active --quiet "$unit"; then
        "${operator[@]}" resume || echo 'Bootstrap operator could not resume rooms.' >&2
      else
        echo 'Previous engine not running. Bootstrap rooms remain paused.' >&2
      fi
    fi
    rm -f "$bin/dyna.new"
  }
  trap abort_upgrade EXIT
  trap 'exit 1' HUP INT TERM
fi
cp "$stage/dyna" "$bin/dyna.new"
if "$runtime_upgrade"; then
  # The operator owns the pause set and cleans up a failed prepare. Defer
  # interrupts until we know which successful acquisitions to unwind.
  interrupted=false
  expected=()
  if [[ -n $bootstrap_operator ]]; then
    trap 'interrupted=true' HUP INT TERM
    proof=$("${operator[@]}" prepare)
    operator_prepared=true
    trap 'exit 1' HUP INT TERM
    if "$interrupted"; then exit 1; fi
    [[ $proof =~ ^[0-9a-f]{64}$ ]] || { echo 'Invalid bootstrap operator proof.' >&2; exit 1; }
    expected=(--expected "$proof")
    wait_for_quiet "${expected[@]}"
  fi
  trap 'interrupted=true' HUP INT TERM
  ticket=$("${upgrade[@]}" fence "${expected[@]}")
  trap 'exit 1' HUP INT TERM
  if "$interrupted"; then exit 1; fi
  [[ -n $ticket ]] || { echo 'Missing runtime upgrade ticket.' >&2; exit 1; }
  stopping=true
  systemctl --user stop "$unit"
  state=$(systemctl --user show "$unit" --property=ActiveState --value)
  result=$(systemctl --user show "$unit" --property=Result --value)
  if [[ $state != inactive || $result != success ]]; then
    echo "Unclean engine shutdown: state=$state result=$result" >&2
    exit 1
  fi
  "${upgrade[@]}" prepare --ticket "$ticket"
  # Do not interrupt the handoff between the atomic rename and start.
  trap '' HUP INT TERM
fi
mv -T "$bin/dyna.new" "$bin/dyna"
step=restart
if "$runtime_upgrade"; then
  trap - EXIT
  trap failure ERR
  systemctl --user start "$unit"
  trap - HUP INT TERM
else
  systemctl --user restart "$unit"
fi
systemctl --user is-active --quiet "$unit"
step=room.list
room=$(curl --fail --silent --show-error --retry 30 --retry-delay 1 --retry-all-errors --max-time 5 --unix-socket "$socket" -H 'Content-Type: application/json' -d '{}' http://localhost/v1/room.list | node -e 'let s=""; process.stdin.on("data", c => s += c); process.stdin.on("end", () => { const id = JSON.parse(s).rooms[0]?.id; if (!id || !/^[a-zA-Z0-9_-]+$/.test(id)) process.exit(1); process.stdout.write(id); });')
step='web check'
for path in / "/r/$room"; do
  status=$(curl --silent --show-error --retry 30 --retry-delay 1 --retry-all-errors --max-time 5 -o /dev/null -w '%{http_code}' -H "Host: $web_host" "$web_url$path")
  [[ $status == 200 ]]
done
if "$runtime_upgrade"; then
  # Only resume once the new engine is serving and verified. The box
  # lifecycle smoke needs an unpaused room.
  step='verify runtime upgrade'
  "${upgrade[@]}" verify --ticket "$ticket"
  if "$operator_prepared"; then
    step='resume bootstrap rooms'
    "${operator[@]}" resume
  fi
fi
step='box lifecycle smoke'
# Scope the journal to this systemd invocation, not older processes in the unit.
invocation=$(systemctl --user show "$unit" --property=InvocationID --value)
[[ $invocation =~ ^[a-fA-F0-9]{32}$ ]]
node - "$socket" "$invocation" <<'JS'
const { execFileSync } = require("node:child_process");
const [socket, invocation] = process.argv.slice(2);
const deadline = Date.now() + 180_000;
function run(command, args) {
  const remaining = deadline - Date.now();
  if (remaining <= 0) throw new Error("Box lifecycle smoke timed out after 180 seconds");
  return execFileSync(command, args, { encoding: "utf8", timeout: Math.min(5000, remaining) });
}
function call(method, body) {
  return JSON.parse(run("curl", ["--fail", "--silent", "--show-error", "--max-time", "5",
    "--unix-socket", socket, "-H", "Content-Type: application/json", "-d", JSON.stringify(body),
    `http://localhost/v1/${method}`]));
}
function journal() {
  const log = run("journalctl", ["--user", "--no-pager", "--output=cat", `_SYSTEMD_INVOCATION_ID=${invocation}`]);
  if (/host namespace uncertain|lifecycle step /.test(log)) {
    process.stderr.write(log);
    throw new Error("Box lifecycle smoke found a namespace fence or lifecycle error");
  }
}
// A box refreshes only once its jobs end, so the session whose host job runs this deploy names itself in DEPLOY_SMOKE_SKIP.
const skip = (process.env.DEPLOY_SMOKE_SKIP || "").split(",").filter(Boolean);
function* sessions(room) {
  let after;
  do {
    const page = call("session.list", { room, after });
    for (const session of page.sessions) yield { session, seq: page.seq };
    after = page.next;
  } while (after);
}
// Match store.Held.RunsInBox: a child survives an update, but work running
// in the box defers its stop. The last turn's shellJobs count can be stale.
function runsInBox(session) {
  const { items } = call("session.responsibilities", { session });
  return items.some(item => item.group === "needs_box" && item.kind !== "child");
}
function select(rooms) {
  for (const room of rooms) {
    // WakeStopped leaves a paused room's boxes asleep even with a refresh wake pending.
    if (room.paused || room.deleting) continue;
    for (const { session: s, seq } of sessions(room.id)) {
      if (!s.box || s.boxState !== "ready" || s.turn || s.computer !== "stopped" || skip.includes(s.id)) continue;
      if (!runsInBox(s.id)) return { room: room.id, session: s.id, box: s.box, seq };
    }
  }
}
// A persisted ready transition after selection plus current ready proves completion.
// An unmarked target may instead finish its stale-stop without a wake: its persisted
// ready -> stopped transition exercises the stop path, including the namespace lock.
// A still-ready pre-refresh snapshot alone is never success.
function progress(target) {
  const page = call("events.list", { room: target.room, afterSeq: target.seq, limit: 100,
    types: ["box.changed"] });
  target.seq = page.next;
  for (const event of page.events ?? []) {
    const b = event.body;
    if (b.session !== target.session || b.box !== target.box) continue;
    target.changed = true;
    if (b.to === "ready" && b.from !== "ready") target.returnedReady = true;
    if (!target.marked && b.from === "ready" && b.to === "stopped") return "stopped after unmarked refresh";
  }
  if (target.returnedReady) {
    for (const { session: s } of sessions(target.room)) {
      if (s.id === target.session && s.box === target.box && s.boxState === "ready") return "returned ready";
    }
  }
}
let target;
for (;;) {
  journal();
  const rooms = call("room.list", {}).rooms;
  if (target) {
    const result = progress(target);
    if (result) {
      journal();
      console.log(`Box lifecycle smoke passed: ${target.box} ${result}`);
      break;
    }
  }
  const room = target && rooms.find(r => r.id === target.room);
  // New work can defer the stop. Once the box has begun transitioning,
  // keep watching it even if the wake starts work.
  if (!target || room?.paused || (!target.changed && runsInBox(target.session))) {
    const candidate = select(rooms);
    if (candidate) {
      if (target) {
        journal();
        console.log(`Box lifecycle smoke replacing ${target.box}: ${room?.paused ? "room paused" : "work started"}`);
      }
      target = candidate;
      skip.push(target.session);
      console.log(`Box lifecycle smoke selected: ${JSON.stringify(target)}`);
      const response = call("session.refresh", { session: target.session });
      console.log(`Box lifecycle smoke refresh response: ${JSON.stringify(response)}`);
      target.marked = response.marked.includes(target.session);
      if (!target.marked) {
        // StopStale can set want=stop while the public snapshot still says ready.
        console.log("Box lifecycle smoke refresh did not mark target; waiting for a lifecycle transition");
      }
      continue;
    }
  }
  // Selection, any replacement and all polls share the same deadline.
  run("sleep", ["1"]);
}
JS
step='record deploy'
printf '%s\n' "$tree" > "$prefix/deployed-next"
rm -f "$prefix/failed-next"
find "$prefix/stage" -mindepth 1 -maxdepth 1 -type d ! -name "$sha" -exec rm -rf -- {} +
staging_keep=5
if [[ -d $prefix/staging ]]; then
  mapfile -t old_staging < <(
    for dir in "$prefix/staging"/*; do
      [[ -d $dir && ! -L $dir ]] || continue
      name=${dir##*/}
      [[ $name =~ ^[0-9a-f]{64}$ && $name != "$sum" ]] || continue
      mtime=$(stat -c '%.Y' -- "$dir") || continue
      printf '%s\t%s\n' "$mtime" "$name"
    done | LC_ALL=C sort -t $'\t' -k1,1nr -k2,2
  )
  for ((i = staging_keep; i < ${#old_staging[@]}; i++)); do
    old_sum=${old_staging[i]#*$'\t'}
    rc=0
    state=$(systemctl --user is-active "dyna-stage-${old_sum:0:12}" 2>/dev/null) || rc=$?
    if [[ $rc -eq 0 || $state == activating || $state == deactivating || $state == reloading ]]; then
      continue
    fi
    if [[ $rc -ne 3 && $rc -ne 4 ]]; then
      continue
    fi
    rm -rf -- "$prefix/staging/$old_sum"
  done
fi
trap - ERR
echo "Deployed $sha; service, web and box lifecycle checks passed."
