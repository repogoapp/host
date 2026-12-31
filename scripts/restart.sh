#!/usr/bin/env bash
# Rebuild the host and restart it in the background, then return.
#
# It exits once the new host is listening, so it can run from an action button.
#
#   scripts/restart.sh        rebuild + restart
#   scripts/restart.sh -v     extra args go to `serve`
#   scripts/restart.sh -lan   also serve phones on the local network, this run only
#   scripts/restart.sh -build rebuild only; the running host is left alone
#
# A number in dev-version.txt (git-ignored, such as 0.1.0) is what the host
# tells phones, to try their "needs an update" on it. Update on the phone
# raises it by one and runs this script (repogo/devupdate.go).
set -euo pipefail

# Run from an action, this script is the host's own child: the host kills the
# action's process group when it shuts down, taking this script with it. So
# re-run in a new session and stream its output here until it finishes.
if [ -z "${REPOGO_RESTART_DETACHED:-}" ] && [ "${1:-}" != -build ]; then
  out="${TMPDIR:-/tmp}/repogo-restart.log"
  : > "$out"
  REPOGO_RESTART_DETACHED=1 nohup perl -MPOSIX -e 'POSIX::setsid(); exec @ARGV' \
    bash "$0" "$@" >>"$out" 2>&1 </dev/null &
  child=$!
  tail -n +1 -f "$out" &
  tail_pid=$!
  status=0; wait "$child" || status=$?
  sleep 0.2; kill "$tail_pid" 2>/dev/null || true
  exit "$status"
fi
# The new host passes its environment to the actions it runs; left set, the
# next restart from an action would skip the detach above.
unset REPOGO_RESTART_DETACHED

cd "$(dirname "$0")/.."

PORT="${REPOGO_PORT:-51999}"
LOG="${TMPDIR:-/tmp}/repogo-host.log"
BIN="${TMPDIR:-/tmp}/repogo-host"

say() { printf '\n\033[1m▸ %s\033[0m\n' "$1"; }

# Compile before touching the running host, so a broken build leaves it up.
say "Building host"
# iOS 27 simulators take touches only through the Universal HID bridge; link
# it when scripts/build-simcap-uhid.sh has built it, or Screens taps do nothing.
tags=()
case "$(uname -m)" in arm64) uhid_arch=arm64 ;; *) uhid_arch=x86_64 ;; esac
uhid_lib="internal/screens/capture/uhid/build/$uhid_arch/libsimcapuhid.a"
if [ -f "$uhid_lib" ]; then
  if [[ packaging/macos/Info.plist -nt "$uhid_lib" || scripts/build-simcap-uhid.sh -nt "$uhid_lib" ]]; then
    scripts/build-simcap-uhid.sh "$uhid_arch"
  fi
  tags=(-tags simcap_uhid)
else
  echo "  no simulator touch: run scripts/build-simcap-uhid.sh $uhid_arch to link it"
fi
dev_version=$(tr -d '[:space:]' 2>/dev/null <dev-version.txt || true)
scripts/build-host.sh "$BIN" ${tags[@]+"${tags[@]}"} \
  -ldflags "-X github.com/repogoapp/host/internal/release.BundledVersion=$dev_version"
[ "${1:-}" = -build ] && exit 0

# Dev only: Go profiles on loopback, for bench/monitor and `go tool pprof`.
export REPOGO_PPROF="${REPOGO_PPROF:-127.0.0.1:6061}"
PPROF_PORT="${REPOGO_PPROF##*:}"

# A stopping host closes the runtime port before the pprof one, so wait for
# whatever holds either port to exit, or the new host can't bind pprof.
# lsof exits 1 when either port is free; with pipefail that hid a host
# holding only the runtime port (one started without pprof).
listeners() { { lsof -t -iTCP:"$PORT" -iTCP:"$PPROF_PORT" -sTCP:LISTEN 2>/dev/null || true; } | sort -u; }

say "Stopping the old host"
"$BIN" stop
if pids=$(listeners) && [ -n "$pids" ]; then
  kill $pids 2>/dev/null || true
  for _ in $(seq 1 50); do
    [ -z "$(listeners)" ] && break
    sleep 0.1
  done
  if [ -n "$(listeners)" ]; then
    kill -9 $(listeners) 2>/dev/null || true
    sleep 0.2
  fi
  echo "  stopped (pid $(echo "$pids" | tr '\n' ' '))"
else
  echo "  nothing was running on :$PORT or :$PPROF_PORT"
fi

say "Starting host"
: > "$LOG"
# Dev only: the host also sends its logs to apps/log-server (bun run
# log-server), beside the phone's. A release host never sets this.
export REPOGO_LOG_SERVER="${REPOGO_LOG_SERVER:-http://127.0.0.1:${REPOGO_LOG_SERVER_PORT:-3939}}"
# Dev only: the plugins SDK in this checkout runs the project plugins in .repogo/plugins.
export REPOGO_PLUGINS_SDK="${REPOGO_PLUGINS_SDK:-$PWD/plugins-sdk}"
# Dev only: Update on a phone runs this script again.
export REPOGO_RESTART_SCRIPT="$PWD/scripts/restart.sh"
# A new session, so the host outlives this script and whatever launched it.
nohup perl -MPOSIX -e 'POSIX::setsid(); exec @ARGV' \
  "$BIN" serve -port "$PORT" "$@" >>"$LOG" 2>&1 </dev/null &
HOST_PID=$!

for _ in $(seq 1 100); do
  grep -q "runtime listening" "$LOG" && break
  kill -0 "$HOST_PID" 2>/dev/null || { echo "host exited:"; cat "$LOG"; exit 1; }
  sleep 0.1
done
if ! grep -q "runtime listening" "$LOG"; then
  echo "host did not report listening within 10s; log: $LOG"
  exit 1
fi
grep -E "device identity|runtime listening" "$LOG" | sed 's/^/  /' || true
echo "  running as pid $HOST_PID; log: $LOG"
