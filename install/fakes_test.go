//go:build !windows

package install

// fakeSystemctl stands in for systemd inside the tests. It records every call
// and, to start a unit, reads the unit file the installer wrote and runs its
// ExecStart line with its Environment= lines, so a wrong path or setting in
// the unit file shows up as a service that does not come up.
const fakeSystemctl = `#!/bin/sh
set -u
echo "$*" >>"$FAKE_STATE/calls.log"
cmd=$1
shift
unit=''
now=no
for a in "$@"; do
  case $a in
    --now) now=yes ;;
    -*) ;;
    *) unit=$a ;;
  esac
done
pidfile="$FAKE_STATE/$unit.pid"
alive() { [ -f "$pidfile" ] && kill -0 "$(cat "$pidfile")" 2>/dev/null; }
stop_unit() {
  if alive; then
    kill "$(cat "$pidfile")" 2>/dev/null
    i=0
    while alive && [ "$i" -lt 50 ]; do sleep 0.1; i=$((i + 1)); done
  fi
  rm -f "$pidfile"
}
case $cmd in
  daemon-reload) ;;
  enable) echo "$unit" >>"$FAKE_STATE/enabled" ;;
  disable) if [ "$now" = yes ]; then stop_unit; fi; rm -f "$FAKE_STATE/enabled" ;;
  is-active) alive ;;
  show) if alive; then cat "$pidfile"; else echo 0; fi ;; # show -p MainPID --value UNIT
  stop) stop_unit ;;
  start | restart)
    stop_unit
    file="$FLEET_UNIT_DIR/$unit"
    [ -f "$file" ] || { echo "no unit file $file" >&2; exit 5; }
    envs=$(sed -n 's/^Environment=//p' "$file")
    exec_line=$(sed -n 's/^ExecStart=//p' "$file")
    user=$(sed -n 's/^User=//p' "$file")
    as=''
    if [ -n "$user" ] && [ "${FAKE_REAL_USERS:-}" = 1 ] && [ "$(id -u)" = 0 ]; then
      as="setpriv --reuid=$(id -u "$user") --regid=$(id -g "$user") --init-groups"
    fi
    # shellcheck disable=SC2086
    $as env $envs $exec_line >>"$FAKE_STATE/$unit.log" 2>&1 </dev/null &
    echo $! >"$pidfile"
    ;;
  *) echo "fake systemctl: unsupported $cmd" >&2; exit 1 ;;
esac
`

// fakeRunuser runs the command as the named user (really, when the tests run as
// root with FLEET_INSTALLER_TEST_USERS=1; otherwise as whoever is running).
const fakeRunuser = `#!/bin/sh
user=''
if [ "${1:-}" = "-u" ]; then user=$2; shift 2; fi
[ "${1:-}" = "--" ] && shift
if [ -n "$user" ] && [ "${FAKE_REAL_USERS:-}" = 1 ] && [ "$(id -u)" = 0 ]; then
  exec setpriv --reuid="$(id -u "$user")" --regid="$(id -g "$user")" --init-groups "$@"
fi
exec "$@"
`

// fakeJournalctl prints what the fake systemctl's unit wrote, as the real one
// prints a unit's log: journalctl -u NAME -n 15 --no-pager.
const fakeJournalctl = `#!/bin/sh
u=''
while [ $# -gt 0 ]; do
  case $1 in
    -u) u=$2; shift 2 ;;
    *) shift ;;
  esac
done
cat "$FAKE_STATE/$u.service.log" 2>/dev/null
exit 0
`
