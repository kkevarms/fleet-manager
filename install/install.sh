#!/bin/sh
# Fleet Manager installer for Linux.
#
# Set up the dashboard (the hub) on one computer:
#   curl --proto '=https' --tlsv1.2 -fsSL https://github.com/kkevarms/fleet-manager/releases/latest/download/install.sh | sudo sh -s -- hub
#
# Set up a mining rig (the dashboard's "Add a rig" button shows this line with
# a join code filled in):
#   curl --proto '=https' --tlsv1.2 -fsSL https://github.com/kkevarms/fleet-manager/releases/latest/download/install.sh | sudo sh -s -- agent --join FM1.xxxx
#
# Running it again updates what is installed and keeps your settings and data.
# Prefer to read it first? Download it, open it, then run:  sudo sh install.sh hub
#
# What it does: downloads the program for this computer from the project's
# GitHub release, checks the download against the release's SHA256SUMS, copies
# it into place, and sets it up as a systemd service that starts on boot. It
# changes nothing else. "install.sh help" lists the options.
#
# Settings for packagers and tests (all optional): FLEET_BASE_URL (download
# folder, https:// or file://), FLEET_BIN_DIR, FLEET_LIBEXEC_DIR, FLEET_UNIT_DIR,
# FLEET_CONF_DIR, FLEET_AGENT_DATA, FLEET_HUB_DATA, FLEET_HUB_USER,
# FLEET_SYSTEMD (yes or no, instead of detecting), FLEET_NO_ROOT_CHECK.
#
# Everything is inside functions and the last line starts it, so a download
# that was cut short cannot run half a script.

set -eu

VERSION='@@VERSION@@'
RELEASES='https://github.com/kkevarms/fleet-manager/releases'

BIN_DIR=${FLEET_BIN_DIR:-/usr/local/bin}
LIBEXEC_DIR=${FLEET_LIBEXEC_DIR:-/usr/local/libexec/fleet-manager}
UNIT_DIR=${FLEET_UNIT_DIR:-/etc/systemd/system}
CONF_DIR=${FLEET_CONF_DIR:-/etc/fleet-manager}
AGENT_DATA=${FLEET_AGENT_DATA:-/var/lib/fleet-agent}
HUB_DATA=${FLEET_HUB_DATA:-/var/lib/fleet-hub}
HUB_USER=${FLEET_HUB_USER:-fleet-hub}
HUB_PORT=9500

TMP=''
BASE=''
PROTO=''
ASSET_OS=linux
ASSET_ARCH=''
USE_SYSTEMD=no

usage() {
  cat <<'EOF'
Fleet Manager installer (Linux)

  install.sh hub                       set up the dashboard on this computer
  install.sh agent [--join CODE]       set up this computer as a mining rig
  install.sh uninstall hub|agent [--purge]
  install.sh help

Options for hub and agent:
  --join CODE      pair this rig with your hub (the dashboard's "Add a rig"
                   button makes the code). Also read from FLEET_JOIN_CODE.
  --version TAG    install that release (for example v0.2.0). Default: the
                   release this installer came from, or the newest one.
  --no-service     install the program only; do not set up starting on boot.

Uninstalling keeps your data (settings, miners, logs) unless you add --purge.

Run it with sudo. Running it again updates in place.
EOF
}

say() { printf '%s\n' "$*"; }
warn() { printf '%s\n' "$*" >&2; }
die() {
  printf 'install.sh: %s\n' "$*" >&2
  exit 1
}
have() { command -v "$1" >/dev/null 2>&1; }

cleanup() {
  if [ -n "$TMP" ] && [ -d "$TMP" ]; then
    rm -rf "$TMP"
  fi
}

# A path or name that ends up in a service file or a command may contain only
# these characters, so nothing in it can be read as anything but a name.
check_path() {
  case $2 in
    /*) ;;
    *) die "$1 must be a full path starting with /, got '$2'" ;;
  esac
  case $2 in
    *[!A-Za-z0-9._/-]*) die "$1 may only use letters, digits and . _ - /, got '$2'" ;;
  esac
  case $2 in
    */../* | */.. | */./* | */. | //*) die "$1 must not contain . or .. parts, got '$2'" ;;
  esac
}

check_name() {
  case $2 in
    "" | *[!a-z0-9_-]* | [!a-z_]*) die "$1 must be a plain user name (lower case letters, digits, _ and -), got '$2'" ;;
  esac
}

check_settings() {
  check_path FLEET_BIN_DIR "$BIN_DIR"
  check_path FLEET_LIBEXEC_DIR "$LIBEXEC_DIR"
  check_path FLEET_UNIT_DIR "$UNIT_DIR"
  check_path FLEET_CONF_DIR "$CONF_DIR"
  check_path FLEET_AGENT_DATA "$AGENT_DATA"
  check_path FLEET_HUB_DATA "$HUB_DATA"
  check_name FLEET_HUB_USER "$HUB_USER"
}

need_root() {
  if [ "$(id -u)" -ne 0 ] && [ -z "${FLEET_NO_ROOT_CHECK:-}" ]; then
    die "this needs administrator rights. Run the same command again with sudo in front of sh, for example: curl ... | sudo sh -s -- $*"
  fi
}

is_root() { [ "$(id -u)" -eq 0 ]; }

check_machine() {
  [ "$(uname -s)" = Linux ] || die "this installer is for Linux. On Windows, use install.ps1."
  case $(uname -m) in
    x86_64 | amd64) ASSET_ARCH=amd64 ;;
    aarch64 | arm64) ASSET_ARCH=arm64 ;;
    *) die "this computer's processor ($(uname -m)) is not supported yet. Supported: x86_64 and arm64." ;;
  esac
  if ! have curl && ! have wget; then
    die "needs curl or wget to download. Install one (for example: sudo apt install curl) and run this again."
  fi
  if ! have sha256sum && ! have shasum && ! have openssl; then
    die "needs sha256sum, shasum or openssl to check the download."
  fi
}

# Is this computer running systemd? (/run/systemd/system is how programs ask.)
detect_systemd() {
  case ${FLEET_SYSTEMD:-} in
    yes | no) USE_SYSTEMD=$FLEET_SYSTEMD; return ;;
    "") ;;
    *) die "FLEET_SYSTEMD must be yes or no" ;;
  esac
  if [ -d /run/systemd/system ] && have systemctl; then
    USE_SYSTEMD=yes
  else
    USE_SYSTEMD=no
  fi
}

# ---- downloading -----------------------------------------------------------

check_tag() {
  case $1 in
    latest) return ;;
    v[0-9]*.[0-9]*.[0-9]*) ;;
    *) die "--version wants a release name such as v0.2.0, got '$1'" ;;
  esac
  case $1 in
    *[!A-Za-z0-9.-]*) die "--version wants a release name such as v0.2.0, got '$1'" ;;
  esac
}

# set_base decides which folder of files to download from.
set_base() {
  _tag=$1
  if [ -n "${FLEET_BASE_URL:-}" ]; then
    BASE=${FLEET_BASE_URL%/}
  elif [ "$_tag" = latest ]; then
    BASE="$RELEASES/latest/download"
  else
    BASE="$RELEASES/download/$_tag"
  fi
  case $BASE in
    https://*) PROTO='=https' ;;
    file://*)
      PROTO='=file'
      have curl || die "installing from a file:// folder needs curl"
      ;;
    *) die "the download address must start with https:// (or file:// for a local folder), got '$BASE'" ;;
  esac
  case $BASE in
    *[!A-Za-z0-9._~:/%+@-]*) die "the download address has characters that are not allowed: '$BASE'" ;;
  esac
}

fetch() {
  _url=$1
  _out=$2
  if have curl; then
    curl --proto "$PROTO" --proto-redir =https --tlsv1.2 --fail --silent --show-error --location \
      --retry 3 --connect-timeout 20 --max-time 900 --output "$_out" "$_url" ||
      die "could not download $_url
Check this computer's internet connection, and that the release exists: $RELEASES"
  else
    _only=''
    if wget --help 2>&1 | grep -q -- --https-only; then _only=--https-only; fi
    # shellcheck disable=SC2086 # _only is empty or one fixed option
    wget --quiet --tries=3 --timeout=30 $_only --output-document="$_out" "$_url" ||
      die "could not download $_url
Check this computer's internet connection, and that the release exists: $RELEASES"
  fi
}

sha256_of() {
  if have sha256sum; then
    sha256sum "$1" | awk '{ print $1 }'
  elif have shasum; then
    shasum -a 256 "$1" | awk '{ print $1 }'
  else
    openssl dgst -sha256 "$1" | awk '{ print $NF }'
  fi
}

# fetch_verified NAME DEST downloads one release file and refuses to go on
# unless it matches the release's SHA256SUMS.
fetch_verified() {
  _name=$1
  _dest=$2
  if [ ! -f "$TMP/SHA256SUMS" ]; then
    fetch "$BASE/SHA256SUMS" "$TMP/SHA256SUMS"
  fi
  _want=$(awk -v n="$_name" '$2 == n || $2 == "*" n { print $1 }' "$TMP/SHA256SUMS" | tr 'A-F' 'a-f')
  case $_want in
    "" | *[!0-9a-f]*) die "SHA256SUMS has no single checksum for $_name, so the download cannot be checked. Nothing was installed." ;;
  esac
  [ ${#_want} -eq 64 ] || die "SHA256SUMS has a malformed checksum for $_name. Nothing was installed."
  fetch "$BASE/$_name" "$_dest"
  _got=$(sha256_of "$_dest" | tr 'A-F' 'a-f')
  if [ "$_got" != "$_want" ]; then
    die "the downloaded $_name does not match its checksum, so it was thrown away (expected $_want, got $_got). Nothing was installed. Try again; if it keeps happening, do not use this download."
  fi
}

# ---- putting files in place --------------------------------------------------

# install_file SRC DEST MODE copies into place in one step, so a program that is
# running keeps working and a half-copied file is never left behind.
install_file() {
  _src=$1
  _dest=$2
  _mode=$3
  _new="$_dest.new.$$"
  if cp "$_src" "$_new" && chmod "$_mode" "$_new" && { ! is_root || chown 0:0 "$_new"; } && mv -f "$_new" "$_dest"; then
    return 0
  fi
  rm -f "$_new"
  die "could not write $_dest"
}

make_dir() {
  mkdir -p "$1" || die "could not create $1"
  chmod 0755 "$1"
}

# same_file A B: are both there and identical?
same_file() { [ -f "$1" ] && [ -f "$2" ] && cmp -s "$1" "$2"; }

version_of() {
  # prints "fleet-agent v0.2.0" or nothing
  if [ -x "$1" ]; then "$1" version 2>/dev/null || true; fi
}

# ---- systemd -------------------------------------------------------------------

sc() { systemctl "$@"; }

unit_active() { sc is-active --quiet "$1" 2>/dev/null; }

# write_unit NAME FILE: install the unit if it is new or changed. Sets
# UNIT_CHANGED=yes when it did.
write_unit() {
  _target="$UNIT_DIR/$1"
  UNIT_CHANGED=no
  if same_file "$2" "$_target"; then
    return
  fi
  make_dir "$UNIT_DIR"
  install_file "$2" "$_target" 0644
  UNIT_CHANGED=yes
}

# start_service NAME RESTART: enable on boot, and (re)start now.
start_service() {
  _unit=$1
  _restart=$2
  sc daemon-reload || die "systemctl daemon-reload failed"
  sc enable "$_unit" >/dev/null 2>&1 || die "could not enable $_unit (try: systemctl status $_unit)"
  if [ "$_restart" = yes ] || ! unit_active "$_unit"; then
    sc restart "$_unit" || die "could not start $_unit (see: journalctl -u ${_unit%.service} -n 30)"
  fi
  _i=0
  while [ "$_i" -lt 10 ]; do
    if unit_active "$_unit"; then
      sleep 3 # a service that dies right after starting should not count as started
      if unit_active "$_unit"; then
        return 0
      fi
    fi
    _i=$((_i + 1))
    sleep 1
  done
  warn "$_unit did not stay running. Its log says:"
  if have journalctl; then journalctl -u "${_unit%.service}" -n 15 --no-pager 2>/dev/null >&2 || true; fi
  die "the service did not start; see the log above"
}

stop_and_remove_unit() {
  _unit=$1
  if [ "$USE_SYSTEMD" = yes ]; then
    sc disable --now "$_unit" >/dev/null 2>&1 || true
  fi
  if [ -f "$UNIT_DIR/$_unit" ]; then
    rm -f "$UNIT_DIR/$_unit"
    if [ "$USE_SYSTEMD" = yes ]; then sc daemon-reload >/dev/null 2>&1 || true; fi
  fi
}

# ---- files the services use ------------------------------------------------------

write_agent_unit() {
  cat >"$1" <<EOF
[Unit]
Description=Fleet Manager agent (mining rig)
Documentation=https://github.com/kkevarms/fleet-manager
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=FLEET_AGENT_DATA=$AGENT_DATA
EnvironmentFile=-$CONF_DIR/agent.env
ExecStart=$BIN_DIR/fleet-agent run
Restart=always
RestartSec=5
TimeoutStopSec=20
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
EOF
}

# The hub is the part that listens on your network, so it runs as its own user
# with no rights, and can write nowhere but its data folder.
write_hub_unit() {
  cat >"$1" <<EOF
[Unit]
Description=Fleet Manager hub (dashboard)
Documentation=https://github.com/kkevarms/fleet-manager
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$HUB_USER
Group=$HUB_USER
Environment=FLEET_HUB_DATA=$HUB_DATA
EnvironmentFile=-$CONF_DIR/hub.env
ExecStart=$LIBEXEC_DIR/fleet-hub run
Restart=always
RestartSec=5
TimeoutStopSec=20
NoNewPrivileges=yes
CapabilityBoundingSet=
ProtectSystem=strict
ReadWritePaths=$HUB_DATA
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
ProtectHostname=yes
RestrictAddrFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK
RestrictRealtime=yes
RestrictNamespaces=yes
LockPersonality=yes

[Install]
WantedBy=multi-user.target
EOF
}

# A settings file the owner can edit. Never overwritten once it exists.
write_env_template() {
  _file="$CONF_DIR/$1.env"
  [ -e "$_file" ] && return 0
  make_dir "$CONF_DIR"
  case $1 in
    agent)
      cat >"$TMP/env.new" <<'EOF'
# Settings for the Fleet Manager agent. Remove the # in front of a line to use it,
# then run: sudo systemctl restart fleet-agent
#
# Where the agent listens. The default only accepts connections from this
# computer; change it only if you know why.
#FLEET_AGENT_ADDR=127.0.0.1:9400
EOF
      ;;
    hub)
      cat >"$TMP/env.new" <<'EOF'
# Settings for the Fleet Manager hub. Remove the # in front of a line to use it,
# then run: sudo systemctl restart fleet-hub
#
# The name or address rigs use to reach this computer (default: the address of
# this computer on your network). Set it if you use a fixed name or the wrong
# address is picked. Rigs that already joined keep the old one.
#FLEET_HUB_ADVERTISE=192.168.1.20
#
# Where the hub listens (default: all addresses, port 9500). The hub runs
# without special rights, so it cannot use a port below 1024.
#FLEET_HUB_ADDR=0.0.0.0:9500
EOF
      ;;
  esac
  install_file "$TMP/env.new" "$_file" 0644
}

# The hub's own commands (setup-code, reset-password, ...) have to see the hub's
# data, which belongs to the hub's user. This stand-in for fleet-hub runs them
# as that user, so "sudo fleet-hub reset-password" just works.
write_hub_wrapper() {
  sed -e "s|@HUB_USER@|$HUB_USER|g" \
    -e "s|@HUB_DATA@|$HUB_DATA|g" \
    -e "s|@LIBEXEC@|$LIBEXEC_DIR|g" \
    -e "s|@CONF@|$CONF_DIR|g" >"$1" <<'EOF'
#!/bin/sh
# Installed by the Fleet Manager installer.
set -eu
REAL='@LIBEXEC@/fleet-hub'
case "${1:-}" in
  help | -h | --help | version | --version) exec "$REAL" "$@" ;;
esac
if [ "$(id -u)" -ne 0 ]; then
  echo "fleet-hub: run this with sudo, so it can act as the hub's own user: sudo fleet-hub $*" >&2
  exit 1
fi
command -v runuser >/dev/null 2>&1 || { echo "fleet-hub: needs the runuser program (package util-linux)" >&2; exit 1; }
# settings the hub service was given in its settings file
setting() {
  [ -r '@CONF@/hub.env' ] || return 0
  sed -n "s/^$1=//p" '@CONF@/hub.env' | tail -n 1 | sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'\$/\1/"
}
ADDR=$(setting FLEET_HUB_ADDR)
ADVERTISE=$(setting FLEET_HUB_ADVERTISE)
exec runuser -u '@HUB_USER@' -- env "FLEET_HUB_DATA=@HUB_DATA@" \
  ${ADDR:+"FLEET_HUB_ADDR=$ADDR"} ${ADVERTISE:+"FLEET_HUB_ADVERTISE=$ADVERTISE"} \
  "$REAL" "$@"
EOF
}

# ---- install ---------------------------------------------------------------------

# get_program NAME: download, check and test-run one program into $TMP.
get_program() {
  _asset="$1-$ASSET_OS-$ASSET_ARCH"
  fetch_verified "$_asset" "$TMP/$1"
  chmod 0755 "$TMP/$1"
  _out=$("$TMP/$1" version 2>&1) || die "the downloaded $1 does not run on this computer: $_out"
  NEW_VERSION=${_out#"$1 "}
}

install_cmd() {
  _what=$1
  shift
  _join=''
  if [ "$_what" = agent ]; then _join=${FLEET_JOIN_CODE:-}; fi
  _tag=$VERSION
  case $_tag in "@@"*) _tag=latest ;; esac
  _service=yes
  while [ $# -gt 0 ]; do
    case $1 in
      --join)
        [ "$_what" = agent ] || die "--join is for the agent (a rig), not the hub"
        [ $# -ge 2 ] || die "--join needs the code from the dashboard's Add a rig button"
        _join=$2
        shift 2
        ;;
      --join=*)
        [ "$_what" = agent ] || die "--join is for the agent (a rig), not the hub"
        _join=${1#--join=}
        shift
        ;;
      --version)
        [ $# -ge 2 ] || die "--version needs a release name such as v0.2.0"
        _tag=$2
        shift 2
        ;;
      --version=*)
        _tag=${1#--version=}
        shift
        ;;
      --no-service)
        _service=no
        shift
        ;;
      *) die "unknown option '$1'. Run: install.sh help" ;;
    esac
  done
  if [ -n "$_join" ]; then
    case $_join in
      FM1.*) ;;
      *) die "that is not a join code (they start with FM1.). Make one with the dashboard's Add a rig button." ;;
    esac
    case $_join in
      *[!A-Za-z0-9._-]*) die "the join code has characters a join code never has; copy it again from the dashboard" ;;
    esac
  fi
  check_tag "$_tag"
  check_settings
  need_root "$_what"
  check_machine
  detect_systemd
  [ "$_service" = yes ] || USE_SYSTEMD=no
  set_base "$_tag"

  TMP=$(mktemp -d "${TMPDIR:-/tmp}/fleet-install.XXXXXX") || die "could not make a temporary folder"
  chmod 0700 "$TMP"

  case $_what in
    agent) install_agent "$_join" ;;
    hub) install_hub ;;
  esac
}

install_agent() {
  _join=$1
  _bin="$BIN_DIR/fleet-agent"
  _old=$(version_of "$_bin")
  get_program fleet-agent
  if [ -n "$_old" ] && [ "$_old" = "fleet-agent $NEW_VERSION" ] && same_file "$TMP/fleet-agent" "$_bin"; then
    say "fleet-agent $NEW_VERSION is already installed."
    BIN_CHANGED=no
  else
    if [ -n "$_old" ]; then say "Updating ${_old} to $NEW_VERSION"; else say "Installing fleet-agent $NEW_VERSION"; fi
    make_dir "$BIN_DIR"
    install_file "$TMP/fleet-agent" "$_bin" 0755
    BIN_CHANGED=yes
  fi

  _paired=no
  _join_failed=no
  if [ -n "$_join" ]; then
    if [ -f "$AGENT_DATA/hub.json" ]; then
      _paired=already
      say ""
      say "This rig is already paired with a hub, so it was left as it is."
      say "To pair it with another hub: sudo fleet-agent leave, then run this again."
    else
      say ""
      say "Pairing with your hub..."
      if _out=$(FLEET_AGENT_DATA="$AGENT_DATA" "$_bin" join "$_join" 2>&1); then
        _paired=yes
        printf '%s\n' "$_out" | sed 's/^/  /'
      else
        _join_failed=yes
        printf '%s\n' "$_out" | sed 's/^/  /' >&2
      fi
    fi
  fi

  if [ "$USE_SYSTEMD" = yes ]; then
    write_env_template agent
    write_agent_unit "$TMP/fleet-agent.service"
    write_unit fleet-agent.service "$TMP/fleet-agent.service"
    _restart=no
    if [ "$BIN_CHANGED" = yes ] || [ "$UNIT_CHANGED" = yes ]; then _restart=yes; fi
    if [ "$_restart" = yes ] && unit_active fleet-agent.service; then
      say ""
      say "Restarting the agent. A miner it started stops with it; start it again from the dashboard."
    fi
    start_service fleet-agent.service "$_restart"
    say ""
    say "The agent is running and starts again whenever this computer does."
  else
    say ""
    say "Installed. Start the agent with:  sudo $_bin"
    say "(This computer does not use systemd, or you chose --no-service, so nothing starts it for you.)"
  fi

  say ""
  if [ "$_paired" = yes ]; then
    say "Next: open the dashboard, check that the waiting rig shows the pairing code above, and press Accept."
  elif [ "$_join_failed" = yes ]; then
    warn "This rig is NOT paired yet. Fix the problem above, then run:  sudo fleet-agent join <code>"
    warn "(or run this installer again with a new code from the dashboard's Add a rig button)."
    exit 1
  elif [ "$_paired" = already ]; then
    say "Next: use the dashboard as usual."
  else
    say "Next: on the dashboard press Add a rig and paste the command it shows, or run:  sudo fleet-agent join <code>"
  fi
}

install_hub() {
  _bin="$LIBEXEC_DIR/fleet-hub"
  _old=$(version_of "$_bin")
  get_program fleet-hub
  if [ -n "$_old" ] && [ "$_old" = "fleet-hub $NEW_VERSION" ] && same_file "$TMP/fleet-hub" "$_bin"; then
    say "fleet-hub $NEW_VERSION is already installed."
    BIN_CHANGED=no
  else
    if [ -n "$_old" ]; then say "Updating ${_old} to $NEW_VERSION"; else say "Installing fleet-hub $NEW_VERSION"; fi
    BIN_CHANGED=yes
  fi

  if ! id "$HUB_USER" >/dev/null 2>&1; then
    have useradd || die "needs the useradd program to make the hub's user (package passwd or shadow-utils)"
    _nologin=$(command -v nologin || true)
    useradd --system --user-group --no-create-home --home-dir /nonexistent --shell "${_nologin:-/usr/sbin/nologin}" "$HUB_USER" ||
      die "could not create the user $HUB_USER"
  fi
  make_dir "$LIBEXEC_DIR"
  make_dir "$BIN_DIR"
  mkdir -p "$HUB_DATA" || die "could not create $HUB_DATA"
  chmod 0700 "$HUB_DATA"
  if is_root; then chown "$HUB_USER:$HUB_USER" "$HUB_DATA" || die "could not give $HUB_DATA to $HUB_USER"; fi
  if [ "$BIN_CHANGED" = yes ]; then install_file "$TMP/fleet-hub" "$_bin" 0755; fi
  write_hub_wrapper "$TMP/fleet-hub.wrapper"
  if ! same_file "$TMP/fleet-hub.wrapper" "$BIN_DIR/fleet-hub"; then
    install_file "$TMP/fleet-hub.wrapper" "$BIN_DIR/fleet-hub" 0755
  fi

  if [ "$USE_SYSTEMD" = yes ]; then
    write_env_template hub
    write_hub_unit "$TMP/fleet-hub.service"
    write_unit fleet-hub.service "$TMP/fleet-hub.service"
    _restart=no
    if [ "$BIN_CHANGED" = yes ] || [ "$UNIT_CHANGED" = yes ]; then _restart=yes; fi
    start_service fleet-hub.service "$_restart"
    _i=0
    while [ "$_i" -lt 20 ] && [ ! -f "$HUB_DATA/hub.json" ]; do
      sleep 1
      _i=$((_i + 1))
    done
  fi

  _url=$("$BIN_DIR/fleet-hub" url 2>/dev/null || true)
  _code=''
  _have_data=no
  [ -f "$HUB_DATA/hub.json" ] && _have_data=yes
  if [ "$_have_data" = yes ]; then
    if _out=$("$BIN_DIR/fleet-hub" setup-code 2>&1); then
      _code=$(printf '%s\n' "$_out" | sed -n 's/^ *Setup code: *//p' | head -n 1)
    fi
  fi

  say ""
  if [ "$USE_SYSTEMD" = yes ]; then
    say "The hub is running and starts again whenever this computer does."
  else
    say "Installed. Start the hub with:  sudo fleet-hub run   (nothing starts it for you here)"
  fi
  say ""
  say "  1. Open   ${_url:-https://<this computer>:$HUB_PORT}"
  say "     Your browser warns once, because the hub made its own security certificate. That is expected."
  if [ -n "$_code" ]; then
    say "  2. Enter the setup code   $_code   and choose a password."
  elif [ "$_have_data" = no ]; then
    say "  2. The hub prints a setup code the first time it starts. Enter it and choose a password."
  else
    say "  2. Sign in with your password. (Forgot it? sudo fleet-hub reset-password)"
  fi
  say "  3. Press Add a rig, and paste the command it shows on each rig."
  firewall_hint
}

firewall_hint() {
  if have ufw && ufw status 2>/dev/null | grep -q '^Status: active'; then
    say ""
    say "This computer's firewall (ufw) is on. So that your rigs can reach the hub, run:  sudo ufw allow $HUB_PORT/tcp"
  elif have firewall-cmd && firewall-cmd --state 2>/dev/null | grep -q running; then
    say ""
    say "This computer's firewall (firewalld) is on. So that your rigs can reach the hub, run:"
    say "  sudo firewall-cmd --permanent --add-port=$HUB_PORT/tcp && sudo firewall-cmd --reload"
  fi
}

# ---- uninstall -------------------------------------------------------------------

# purge_dir DIR MARKER...: delete a data folder, but only one that is plainly
# ours: a folder with the expected name that holds a file the program makes.
purge_dir() {
  _dir=$1
  _expect=$2
  shift 2
  [ -d "$_dir" ] || return 0
  case ${_dir##*/} in
    "$_expect") ;;
    *) warn "Not deleting $_dir: it is not called $_expect. Delete it yourself if you are sure."; return 0 ;;
  esac
  _ours=no
  for _m in "$@"; do
    [ -e "$_dir/$_m" ] && _ours=yes
  done
  if [ "$_ours" != yes ]; then
    warn "Not deleting $_dir: it does not look like Fleet Manager's data. Delete it yourself if you are sure."
    return 0
  fi
  rm -rf "$_dir"
  say "Deleted $_dir"
}

uninstall_cmd() {
  _what=${1:-}
  [ -n "$_what" ] || die "uninstall what? Run: install.sh uninstall hub   or   install.sh uninstall agent"
  shift
  _purge=no
  for _a in "$@"; do
    case $_a in
      --purge) _purge=yes ;;
      *) die "unknown option '$_a'. Run: install.sh help" ;;
    esac
  done
  case $_what in agent | hub) ;; *) die "uninstall what? hub or agent" ;; esac
  check_settings
  need_root uninstall "$_what"
  detect_systemd
  case $_what in
    agent)
      stop_and_remove_unit fleet-agent.service
      rm -f "$BIN_DIR/fleet-agent"
      say "Removed the agent program and its service."
      if [ "$_purge" = yes ]; then
        purge_dir "$AGENT_DATA" fleet-agent agent.token hub.json miners
        rm -f "$CONF_DIR/agent.env"
      else
        say "Kept your data in $AGENT_DATA (miners, logs, pairing). Add --purge to delete it."
      fi
      say "Also remove this rig on the hub's dashboard, so its key stops working there."
      ;;
    hub)
      stop_and_remove_unit fleet-hub.service
      rm -f "$BIN_DIR/fleet-hub" "$LIBEXEC_DIR/fleet-hub"
      rmdir "$LIBEXEC_DIR" 2>/dev/null || true
      say "Removed the hub program and its service."
      if [ "$_purge" = yes ]; then
        purge_dir "$HUB_DATA" fleet-hub hub.json
        rm -f "$CONF_DIR/hub.env"
        if id "$HUB_USER" >/dev/null 2>&1 && have userdel && [ "$HUB_USER" = fleet-hub ]; then
          userdel "$HUB_USER" >/dev/null 2>&1 || true
        fi
      else
        say "Kept your data in $HUB_DATA (rigs, password, certificate). Add --purge to delete it."
      fi
      ;;
  esac
  rmdir "$CONF_DIR" 2>/dev/null || true
}

main() {
  trap cleanup EXIT
  trap 'exit 1' HUP INT TERM
  _cmd=${1:-help}
  [ $# -eq 0 ] || shift
  case $_cmd in
    hub | agent) install_cmd "$_cmd" "$@" ;;
    uninstall) uninstall_cmd "$@" ;;
    version | --version | -V)
      case $VERSION in "@@"*) say "install.sh (not from a release)" ;; *) say "install.sh $VERSION" ;; esac
      ;;
    help | -h | --help) usage ;;
    *) die "unknown command '$_cmd'. Run: install.sh help" ;;
  esac
}

main "$@"
