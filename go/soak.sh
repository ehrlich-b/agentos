#!/usr/bin/env bash
# Run on an isolated Linux host; all model traffic stays on loopback.
set -euo pipefail
cd "$(dirname "$0")"
export GOFLAGS=-mod=vendor GOTOOLCHAIN=local GOPROXY=off
export GOCACHE="${GOCACHE:-$PWD/.gocache}"
mode=''; metrics=0
for arg in "$@"; do
  case "$arg" in
    --quick|--selftest) [[ -z $mode ]] || { echo 'duplicate soak mode' >&2; exit 2; }; mode=$arg ;;
    --metrics) metrics=1 ;;
    *) echo 'usage: ./soak.sh [--quick|--selftest] [--metrics]' >&2; exit 2 ;;
  esac
done
if [[ $mode == --selftest && $metrics == 1 ]]; then
  echo 'FAIL: --metrics requires a Linux soak with local sockets' >&2; exit 2
fi
if [[ $mode == --selftest ]]; then
  echo 'Selftest: one lane, in-process fake transport, SIGKILL and resume (no sockets or /proc needed)'
  go test -v -count=1 -run '^TestHTTPAttemptKilledAndResumed$' .
  python3 soak_monitor.py --selftest
  echo 'PASS selftest (the Linux load, /proc, outage, and health criteria require forge)'
  exit 0
fi
if [[ $(uname -s) != Linux || ! -r /proc/self/stat ]]; then
  echo 'FAIL: the soak requires Linux /proc; use --selftest for the offline accounting checks' >&2; exit 1
fi
lanes=256; duration=1200; sample=60; window=120; first_restart=300; second_restart=600; third_restart=900; kill_at=600; short_outage=20; long_outage=60
if [[ $mode == --quick ]]; then
  lanes=64; duration=180; first_restart=30; second_restart=0; third_restart=0; kill_at=105; short_outage=20; long_outage=0
fi
rss_bound_kib=${SOAK_RSS_BOUND_KIB:-2097152}
port=${SOAK_PORT:-18480}
work=${SOAK_DIR:-"$PWD/soak-$(date +%Y%m%d-%H%M%S)-$$"}
if [[ -e $work ]]; then
  echo "FAIL: artifact directory already exists: $work" >&2; exit 1
fi
mkdir -p "$work/source" "$work/run"
work=$(cd "$work" && pwd)
server_pid=''; controller_pid=''; monitor_pid=''; metrics_pid=''
metrics_args=()
if [[ $metrics == 1 ]]; then metrics_args=(--metrics-addr "127.0.0.1:${SOAK_METRICS_PORT:-19464}"); fi
cleanup() {
  [[ -n $controller_pid ]] && kill "$controller_pid" 2>/dev/null || true
  [[ -n $monitor_pid ]] && kill "$monitor_pid" 2>/dev/null || true
  [[ -n $metrics_pid ]] && kill "$metrics_pid" 2>/dev/null || true
  [[ -f $work/client.pid ]] && kill "$(cat "$work/client.pid")" 2>/dev/null || true
  [[ -f $work/server.pid ]] && kill "$(cat "$work/server.pid")" 2>/dev/null || true
}
trap cleanup EXIT INT TERM
printf '%s\n' 'theorem foo : True := by' '  sorry' > "$work/source/Proof.lean"
python3 - "$work/tasks.jsonl" <<'PY'
import json, sys
with open(sys.argv[1], 'w') as f:
    for i in range(20000):
        f.write(json.dumps({'id':f'soak{i:05}', 'path':'Proof.lean', 'file':'theorem foo : True := by\n  sorry\n', 'decl':'foo'})+'\n')
PY
printf '%s\n' '[{"turn":1,"tool":"edit_file","arguments":{"path":"Proof.lean","old_string":"sorry","new_string":"trivial"}},{"turn":2,"tool":"lean_check","arguments":{}},{"tool":"bash","arguments":{"command":"echo soak"}}]' > "$work/fake.json"
go build -o "$work/agentos" .
"$work/agentos" image --out "$work/image.tar.gz" --add "tauceti=$work/source"
start_server() {
  "$work/agentos" fakevllm --listen "127.0.0.1:$port" --script "$work/fake.json" --first-token 2s --jitter 500ms --rate-5xx 0.01 --disconnect-rate 0.002 >"$work/fake.log" 2>&1 &
  echo $! > "$work/server.pid"
}
wait_killed() {
  local pid=$1 state i
  for ((i=0; i<100; i++)); do
    [[ -r /proc/$pid/stat ]] || return 0
    state=$(awk '{print $3}' "/proc/$pid/stat")
    [[ $state == Z ]] && return 0
    sleep 0.05
  done
  echo "FAIL: killed client $pid did not exit" >&2
  return 1
}
start_client() {
  if [[ $1 == initial ]]; then
    "$work/agentos" run --no-sandbox "${metrics_args[@]}" --tasks "$work/tasks.jsonl" --image "$work/image.tar.gz" --out "$work/run" --base-url "http://127.0.0.1:$port/v1" --model deepseek-flash --check-mode review --lanes "$lanes" --attempts 1 --max-turns 60 --budget-usd 100000 --first-token-timeout 30s --stream-idle-timeout 30s --stall-timeout 5m >"$work/client.log" 2>&1 &
  else
    "$work/agentos" run --no-sandbox "${metrics_args[@]}" --resume "$work/run" >>"$work/client.log" 2>&1 &
  fi
  echo $! > "$work/client.pid"
}
event() { printf '%s %s\n' "$(date +%s)" "$1" >> "$work/events"; }
restart_server() {
  event outage_start
  kill "$(cat "$work/server.pid")" 2>/dev/null || true
  sleep "$1"
  start_server
  event outage_end
}
start_server
start_client initial
if [[ $metrics == 1 ]]; then python3 soak_metrics.py scrape "$work" "127.0.0.1:${SOAK_METRICS_PORT:-19464}" & metrics_pid=$!; fi
event start
python3 soak_monitor.py monitor "$work" "$duration" "$sample" "$window" "$rss_bound_kib" > "$work/monitor.log" 2>&1 & monitor_pid=$!
(
  sleep "$first_restart"
  restart_server "$short_outage"
  if [[ $second_restart -gt 0 ]]; then
    sleep "$((second_restart-first_restart-short_outage))"
    event outage_start
    kill "$(cat "$work/server.pid")" 2>/dev/null || true
    event kill
    old_pid=$(cat "$work/client.pid")
    kill -KILL "$old_pid"
    wait_killed "$old_pid"
    start_client resume
    sleep "$long_outage"
    start_server
    event outage_end
    sleep "$((third_restart-second_restart-long_outage))"
    restart_server "$short_outage"
  else
    sleep "$((kill_at-first_restart-short_outage))"
    event kill
    old_pid=$(cat "$work/client.pid")
    kill -KILL "$old_pid"
    wait_killed "$old_pid"
    start_client resume
  fi
) & controller_pid=$!
printf 'Soak: %s lanes for %ss; RSS limit %s KiB; artifacts %s\n' "$lanes" "$duration" "$rss_bound_kib" "$work"
printf 'The controller will restart the server, kill and resume the client; monitoring completes at the time limit.\n'
wait "$monitor_pid" || true
monitor_pid=''
kill -TERM "$(cat "$work/client.pid")" 2>/dev/null || true
# The resumed client belongs to the controller; wait for its run_end record.
for ((i=0; i<60; i++)); do
  if ! kill -0 "$(cat "$work/client.pid")" 2>/dev/null; then break; fi
  if tail -n 5 "$work/run/journal.jsonl" | grep -q '"event":"run_end"'; then break; fi
  sleep 1
done
"$work/agentos" report --json "$work/run" > "$work/report.json" || true
result=0
python3 soak_monitor.py verify "$work" "$duration" "$window" "$rss_bound_kib" || result=1
if [[ $metrics == 1 ]]; then
  for ((i=0; i<60; i++)); do [[ -f $work/run/metrics-final.prom ]] && break; sleep 1; done
  python3 soak_metrics.py verify "$work/run" || result=1
fi
exit "$result"
