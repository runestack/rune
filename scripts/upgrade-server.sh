#!/usr/bin/env bash
set -euo pipefail

# Rune Server Upgrade
# - Replaces /usr/local/bin/{rune,runed} with a specific release version.
# - Re-applies cap_net_bind_service to runed if the existing install had it.
# - Optionally refreshes the systemd unit from `runed print-unit`
#   (--refresh-unit), so a host whose on-disk unit pre-dates current can
#   pick up new directives like AmbientCapabilities=CAP_NET_BIND_SERVICE.
# - Backs up the old binaries (and old unit, when refreshed) so rollback
#   on verification failure is automatic.
# - Restarts the runed systemd unit and verifies it comes up healthy.
#
# What this script DOES NOT do:
# - Without --refresh-unit, it does not touch the systemd unit. The
#   warning printed when AmbientCapabilities= is missing tells you when
#   to opt in.
# - It does NOT touch the runefile, data dir, KEK, or any Docker state.
# - It does NOT install Docker or Go.
#
# Use install-server.sh for greenfield installs.

RUNE_VERSION=""
BIN_DIR="/usr/local/bin"
SERVICE_NAME="runed"
SKIP_RESTART=false
SKIP_CAPS=false
KEEP_BACKUP=true
REFRESH_UNIT=false
UNIT_PATH="/etc/systemd/system/runed.service"

# Populated at runtime so the cleanup trap can find them.
TMP_DIR=""
BACKUP_RUNE=""
BACKUP_RUNED=""
BACKUP_UNIT=""
OLD_PID=""
STARTED=false  # the restart has begun
# The inodes of the files a run backed up. If one is unchanged, the file wasn't
# replaced, and after a write error its backup may be damaged.
RUNED_INODE=""
UNIT_INODE=""
RUNED_UP=false # the new one is up; from here on nothing is rolled back
RUNEFILE=""
# The checksums of the files a run puts in place, and once it is putting the old
# ones back, the line: rollback <the new runed's> <the old runed's>. It removes this when it is done or has rolled back.
# So if it is there, a run was killed, the power cut, or a rollback failed: the
# installed files may not work, and mustn't be backed up over the ones before.
UNFINISHED=/var/lib/rune-upgrade/unfinished
KEEP_OLD_BACKUP=false

log() { echo "[upgrade-server] $*"; }
die() { echo "[upgrade-server] ERROR: $*" >&2; exit 1; }

usage() {
  cat <<USAGE
Usage: $0 --version vX.Y.Z [--bin-dir DIR] [--skip-restart] [--skip-caps]
           [--no-keep-backup] [--refresh-unit [--unit-path PATH]]

Required:
  --version vX.Y.Z      GitHub release tag to upgrade to (e.g. v0.0.1-dev.43)

Options:
  --bin-dir DIR         Where rune/runed are installed (default: /usr/local/bin)
  --skip-restart        Replace the binaries but don't restart $SERVICE_NAME
                        (useful if you're scripting a maintenance window)
  --skip-caps           Don't set or remove cap_net_bind_service on runed.
                        By default it is set only if the unit has no
                        AmbientCapabilities.
  --no-keep-backup      Remove the backup binaries after a successful
                        upgrade. Default keeps them at \$BIN_DIR/.{rune,runed}.bak
                        so you can rollback by hand.
  --refresh-unit        Refresh /etc/systemd/system/runed.service from
                        \`runed print-systemd\` of the new binary, before
                        the restart. The previous unit is backed up to
                        \$UNIT_PATH.bak and restored on verification
                        failure. Use this when an older install is
                        missing directives shipped in newer versions
                        (e.g. AmbientCapabilities=CAP_NET_BIND_SERVICE).
                        The script warns when it detects that drift.
  --unit-path PATH      Override the unit file path (default: $UNIT_PATH).
                        Only relevant with --refresh-unit.
  -h, --help            Show help

Behaviour:
  1. Downloads rune_linux_<arch>.tar.gz from the GitHub release and checks
     it against the release's checksums.txt. If it can't be verified, the
     upgrade stops there, with the server still running as it was.
  2. Swaps the binaries, while $SERVICE_NAME keeps running.
  3. With --refresh-unit: writes \`runed print-unit\` from the NEW
     binary to $UNIT_PATH (backing up the previous unit) and runs
     \`systemctl daemon-reload\` before restart.
  4. Gives runed cap_net_bind_service if its unit doesn't grant it.
  5. Restarts $SERVICE_NAME and waits up to 60s for it to stay up with its
     gRPC port listening.
  6. If that fails, or the script is interrupted before: restores the backup
     binaries and (if refreshed) the previous unit, and restarts
     $SERVICE_NAME unless the old one is still running.
  7. Sets the host up for 'rune upgrade', if this release has it.

Example:
  curl -fsSL https://rune.sh/upgrade-server.sh | bash -s -- --version v0.0.1-dev.43
USAGE
}

arch_normalize() {
  local m
  m=$(uname -m)
  case "$m" in
    x86_64) echo amd64 ;;
    aarch64|arm64) echo arm64 ;;
    *) die "Unsupported architecture: $m" ;;
  esac
}

ensure_root() {
  if [ "${EUID:-$(id -u)}" -ne 0 ]; then
    die "Please run as root (use sudo)"
  fi
}

# Cleanup runs on every exit. On failure (non-zero exit) it also restores
# the backups so the operator isn't left with a half-upgraded host.
cleanup() {
  local rc=$? failed="" replaced=false bak name pid service
  # A second Ctrl-C must not stop the rollback, nor a terminal that is gone,
  # where every message fails.
  trap '' HUP INT PIPE TERM
  set +e
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
    rm -f "$BIN_DIR/.rune.bak.new" "$BIN_DIR/.runed.bak.new" "$UNIT_PATH.bak.new"
  fi

  if [ $rc -ne 0 ] && [ "$RUNED_UP" = true ]; then
    log "⚠️  The new version is in place, but this script didn't finish. Run it again."
  elif [ $rc -ne 0 ] && [ -n "$BACKUP_RUNED" ] && [ -s "$BACKUP_RUNED" ]; then
    log "Upgrade failed; restoring previous binaries from backup"
    [ -s "$BACKUP_RUNE" ] || BACKUP_RUNE=""
    rm -f "$UNIT_PATH.new" "$BIN_DIR/.rune.new" "$BIN_DIR/.runed.new"
    # runed is replaced first. If it wasn't, nothing was.
    if [ "$(inode "$BIN_DIR/runed")" != "$RUNED_INODE" ]; then
      replaced=true
      # Until all of it is back, check_backups keeps these backups, whichever of
      # the two is installed then, and even if it works.
      (note_unfinished "rollback $(checksum "$BIN_DIR/runed") $(checksum "$BACKUP_RUNED")")
      if [ -n "$BACKUP_UNIT" ] && [ -f "$BACKUP_UNIT" ] && [ "$(inode "$UNIT_PATH")" != "$UNIT_INODE" ] && ! cmp -s "$BACKUP_UNIT" "$UNIT_PATH"; then
        # If it can't be copied or synced, the backup itself.
        if replace_unit "$BACKUP_UNIT" || mv -f "$BACKUP_UNIT" "$UNIT_PATH"; then
          log "Restored previous systemd unit from $BACKUP_UNIT"
        else
          failed=1
        fi
        systemctl daemon-reload || true
      fi
    fi
    for bak in ${BACKUP_RUNE:+"$BACKUP_RUNE"} "$BACKUP_RUNED"; do
      name=${bak##*/.}; name=${name%.bak}
      # An empty one, from an earlier power cut, has a backup from before that.
      [ "$replaced" = true ] || [ ! -s "$BIN_DIR/$name" ] || continue
      cmp -s "$bak" "$BIN_DIR/$name" && continue
      replace_binaries "$bak" || { to_disk; mv -f "$bak" "$BIN_DIR/$name"; } || failed=1
    done
    if [ "$SKIP_CAPS" != true ]; then set_file_caps "$BIN_DIR/runed" || true; fi
    to_disk || true
    pid=$(runed_pid)
    service="Check that $SERVICE_NAME is up: systemctl status $SERVICE_NAME --no-pager"
    # With an older backup, the runed that runs may be the version that failed.
    if [ -n "$pid" ] && [ "$pid" = "$OLD_PID" ] && { [ "$KEEP_OLD_BACKUP" != true ] || cmp -s "/proc/$pid/exe" "$BIN_DIR/runed"; }; then
      # Unless it is just stopping. Then it starts again from the old files.
      [ "$STARTED" = true ] || service="$SERVICE_NAME kept running."
    elif [ -z "$pid$OLD_PID" ] && [ "$STARTED" != true ]; then
      service="$SERVICE_NAME wasn't running before."
    elif [ "$SKIP_RESTART" = true ] && [ "$pid" = "$OLD_PID" ]; then
      service="$SERVICE_NAME still runs the version that failed. Restart it: systemctl restart $SERVICE_NAME"
    else
      systemctl restart "$SERVICE_NAME" || true
    fi
    if [ -n "$failed" ]; then
      log "⚠️  The rollback failed. What is left of the previous version is in: $BACKUP_RUNED${BACKUP_RUNE:+ $BACKUP_RUNE}${BACKUP_UNIT:+ $BACKUP_UNIT}"
      log "$service"
    else
      rm -f "$UNFINISHED"
      log "Rolled back to previous state. $service"
    fi
  fi
  exit "$rc"
}
trap cleanup EXIT
# Without these, cleanup sees status 0 after a signal and rolls nothing back.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 141' PIPE
trap 'exit 143' TERM

# >>> runed checks: identical in install-server.sh and
# upgrade-server.sh, which are each fetched on their own.
# scripts/test_install.sh fails if they differ.

# set_file_caps gives the runed binary $1 a file capability for ports below 1024
# (its DNS, and the ingress) only under a unit without AmbientCapabilities. Under
# any other unit a file capability makes the kernel drop the ambient ones, and
# runed can no longer create service VIPs.
set_file_caps() {
  case "$(systemctl show -p User runed | cut -d= -f2)" in ''|root) return 0 ;; esac # root has them all
  # The kernel won't start a binary with a capability that the unit rules out.
  systemctl show -p CapabilityBoundingSet runed | grep cap_net_bind_service >/dev/null || return 0
  if systemctl cat runed | grep '^AmbientCapabilities=' >/dev/null; then
    setcap -r "$1" 2>/dev/null || true
  else
    setcap 'cap_net_bind_service=+ep' "$1" ||
      log "⚠️  runed can't use ports below 1024. Install setcap (libcap2-bin, or libcap on RHEL) and run this again."
  fi
}

# fetch_release downloads this host's release tarball to $1/rune.tgz, and dies
# unless it matches the release's checksums.txt. That catches a damaged or
# incomplete download, not a malicious release: both files come from one place.
fetch_release() {
  local asset base want have
  asset="rune_linux_$(arch_normalize).tar.gz"
  base="https://github.com/runestack/rune/releases/download/${RUNE_VERSION}"
  command -v sha256sum >/dev/null 2>&1 || die "sha256sum is needed to verify the download"
  log "Downloading $base/$asset"
  curl -fsSL -o "$1/rune.tgz" "$base/$asset" || die "Failed to download $base/$asset"
  curl -fsSL -o "$1/checksums.txt" "$base/checksums.txt" || die "Failed to download $base/checksums.txt, so $asset can't be verified"
  want=$(awk -v asset="$asset" '$2 ~ ("(^|/|[*])" asset "$") { print $1; exit }' "$1/checksums.txt")
  have=$(sha256sum "$1/rune.tgz" | awk '{ print $1 }')
  [ -n "$want" ] || die "checksums.txt for ${RUNE_VERSION} does not list $asset"
  [ "$have" = "$want" ] || die "checksum mismatch for $asset (expected $want, got $have)"
}

# to_disk makes what this script changed survive a power cut. Only on the file
# systems it writes to: a plain sync, for a coreutils from before -f, also waits
# for a network mount that no longer answers, and doesn't report a write error.
to_disk() {
  local path paths=()
  sync --help 2>/dev/null | grep -e --file-system >/dev/null || { sync; return; }
  for path in "$BIN_DIR" /etc/systemd/system "$RUNEFILE" /var/lib/rune /var/lib/rune-upgrade; do
    if [ -e "$path" ]; then paths+=("$path"); fi
  done
  sync -f "${paths[@]}" || { log "ERROR: could not write everything to the disk: ${paths[*]}" >&2; return 1; }
}

# into_place gives $1.new the name $1 once it is on the disk, so a power cut
# doesn't leave an empty file under that name.
into_place() { { to_disk && mv -f "$1.new" "$1"; } || { rm -f "$1.new"; return 1; }; }

# replace_binaries puts files named rune and runed, or their .rune.bak and
# .runed.bak, in place in BIN_DIR. The new files are on the disk before they take
# over the names, so a power cut leaves each binary complete, old or new.
replace_binaries() {
  local file name names=""
  for file in "$@"; do
    name=${file##*/}; name=${name#.}; name=${name%.bak}; names="$names $name"
    if ! install -o 0 -g 0 -m 0755 "$file" "$BIN_DIR/.$name.new"; then
      rm -f "$BIN_DIR/.rune.new" "$BIN_DIR/.runed.new"
      return 1
    fi
  done
  # Before it is in place: runed may restart at any moment. The caller does it
  # again, with the warnings, once the unit is final: it depends on that.
  if [ "${SKIP_CAPS:-}" != true ]; then set_file_caps "$BIN_DIR/.runed.new" >/dev/null 2>&1 || true; fi
  if ! to_disk; then
    rm -f "$BIN_DIR/.rune.new" "$BIN_DIR/.runed.new"
    return 1
  fi
  for name in $names; do
    mv -f "$BIN_DIR/.$name.new" "$BIN_DIR/$name" || return 1
  done
}

# runed_pid prints the PID of the runed the unit is running, which is not the
# unit's main process if a wrapper started it.
runed_pid() {
  local group pid
  group=$(systemctl show -p ControlGroup runed | cut -d= -f2)
  [ -n "$group" ] || return 0
  for pid in $(cat "/sys/fs/cgroup$group/cgroup.procs" "/sys/fs/cgroup/systemd$group/cgroup.procs" 2>/dev/null); do
    case "$(readlink "/proc/$pid/exe")" in
      */runed|*/runed\ \(deleted\)) echo "$pid"; return 0 ;;
    esac
  done
}

# flag_of prints the value of flag $1 in the command line on stdin.
flag_of() { sed -n "s/.* --\{0,1\}$1[= ]\([^ ;]*\).*/\1/p" | head -n 1; }

# find_runefile sets RUNEFILE to the runefile runed loads: its --config path,
# else the first one in its working directory or /etc/rune. Empty means there
# is none. It dies if there is one, but where runed won't look: that is the
# operator's config, and carrying on would drop it or crash-loop.
find_runefile() {
  local pid expected="" cwd="" dir ext found="" unit
  systemctl daemon-reload
  expected=$(systemctl show -p ExecStart runed 2>/dev/null | flag_of config) || true
  pid=$(runed_pid)
  if [ -n "$pid" ]; then
    cwd=$(readlink "/proc/$pid/cwd") || true
    # Only to resolve a variable: the unit is what the next start uses.
    case "$expected" in *\$*) expected=$(tr '\0' ' ' < "/proc/$pid/cmdline" | flag_of config) || true ;; esac
    # Or if the unit starts a script, which may pass its own.
    if [ -z "$expected" ] && ! systemctl show -p ExecStart runed | grep 'path=[^ ]*/runed ' >/dev/null; then
      expected=$(tr '\0' ' ' < "/proc/$pid/cmdline" | flag_of config) || true
      (cd "$cwd" && [ -f "$expected" ]) || expected=""
    fi
  fi
  case "$expected" in ''|/*|*\$*) ;; *)
    [ -n "$cwd" ] || cwd=$(systemctl show -p WorkingDirectory runed | sed 's/^[^=]*=!*//')
    expected=${cwd%/}/$expected ;;
  esac
  if [ -n "$expected" ] && [ -f "$expected" ]; then
    RUNEFILE=$expected
    return
  fi
  for dir in ${cwd:+"$cwd"} /etc/rune /var/lib/rune; do
    for ext in toml yaml yml; do
      if [ -z "$found" ] && [ -f "$dir/runefile.$ext" ]; then found=$dir/runefile.$ext; fi
    done
  done
  if [ -z "$expected" ] && { [ "${found%/*}" = /etc/rune ] || [ "${found%/*}" = "$cwd" ]; }; then
    RUNEFILE=$found
    return
  fi
  if [ -n "$found" ]; then
    echo "$found exists, but runed will not read it. To use it, run:" >&2
    if [ "${found%/*}" != /etc/rune ]; then echo "    install -d -m 0755 /etc/rune && mv $found /etc/rune/" >&2; fi
    if [ -n "$expected" ] && [ "$expected" != "/etc/rune/${found##*/}" ]; then
      unit=$(systemctl show -p FragmentPath -p DropInPaths runed | cut -d= -f2 | tr '\n' ' ')
      echo "    sed -i 's#$expected#/etc/rune/${found##*/}#' $unit" >&2
    fi
    die "nothing was changed. Run the above, then run this again."
  fi
  if [ -n "$expected" ] && [ "$expected" != /etc/rune/runefile.toml ]; then
    die "the runed unit passes --config $expected, which does not exist. Nothing was changed. Restore that file or fix the unit, then run this again."
  fi
  RUNEFILE=""
}

# grpc_port prints the port process $1 was told to serve gRPC on, in runed's
# order: flag, environment, runefile ($RUNEFILE). It prints nothing if it can't
# tell, say from an inline table.
grpc_port() {
  local addr
  addr=$(tr '\0' ' ' < "/proc/$1/cmdline" | flag_of grpc-addr)
  [ -n "$addr" ] || addr=$(tr '\0' '\n' < "/proc/$1/environ" | sed -n 's/^RUNE_SERVER_GRPC_ADDRESS=//p' | head -n 1)
  [ -n "$addr" ] || addr=$(sed -n "s/^[[:space:]]*\(server\.\)\{0,1\}grpc_address[[:space:]]*[:=][[:space:]]*[\"']\{0,1\}\([^\"'#[:space:]]*\).*/\2/p" "$RUNEFILE" | head -n 1)
  addr=${addr##*:}
  case "$addr" in
    *[!0-9]*) ;;
    *) echo "$addr" ;;
  esac
}

# listens: process $1 is listening on TCP port $2, or on any if $2 is empty. It
# reads /proc because minimal images ship neither netstat nor ss.
listens() {
  local port=""
  if [ -n "$2" ]; then port=$(printf ':%04X' "$2"); fi
  {
    ls -l "/proc/$1/fd" | sed -n 's/.*socket:\[\([0-9]*\)\].*/own \1/p'
    cat "/proc/$1/net/tcp" "/proc/$1/net/tcp6" || true
  } 2>/dev/null | awk -v port="$port" '
    $1 == "own" { own[$2] = 1; next }
    $4 == "0A" && ($10 in own) && (port == "" || substr($2, length($2) - 4) == port) { found = 1 }
    END { exit !found }'
}

# wait_for_runed succeeds once one runed process has listened for 10 seconds,
# and gives up after 60. "active" alone proves nothing: a crash-looping unit
# reports it between restarts.
wait_for_runed() {
  local now start since=0 pid="" current
  start=$(cut -d. -f1 /proc/uptime) # not date: first boot may step the clock
  while now=$(cut -d. -f1 /proc/uptime) && [ $((now - start)) -lt 60 ]; do
    current=$(runed_pid)
    if [ -n "$current" ] && PORT=$(grpc_port "$current" 2>/dev/null) && listens "$current" "$PORT"; then
      if [ "$current" != "$pid" ]; then pid=$current since=$now; fi
      if [ $((now - since)) -ge 10 ]; then return 0; fi
    else
      pid=""
    fi
    sleep 1
  done
  return 1
}

# start_runed starts runed, and remembers where its log begins: lines from
# earlier starts say nothing about this one.
start_runed() {
  to_disk
  journalctl --sync || true
  LOG_CURSOR=$(journalctl -q -n 1 -o cat --show-cursor | sed -n 's/^-- cursor: //p' || true)
  # Not stop and start: interrupted in between, that leaves the server down.
  systemctl restart runed || true # require_runed_up reports a failed start
}
# No -n for the last lines: after a cursor, journalctl counts from there.
runed_log() { journalctl -u runed --no-pager ${LOG_CURSOR:+"--after-cursor=$LOG_CURSOR"} "$@"; }

# holder says who listens on port $2 ($1: t for TCP, u for UDP), only counting
# addresses that match $3 if given. Nothing if it's free.
holder() {
  ss -Hln"$1"p "sport = :$2" 2>/dev/null | grep -E "${3:-.}" |
    sed 's/.*users:(("\([^"]*\)",pid=\([0-9]*\).*/\1 (pid \2)/; t; s/.*/another process/' | head -n 1 || true
}

# taken_port reads runed's errors since it was started. If one is about a port
# that is still taken, it prints a sentence saying by whom. Not just the last
# error: runed may log others while it stops.
taken_port() {
  local proto port who
  read -r proto port <<EOF
$(grep 'bind: address already in use' | tail -n 1 | sed -n 's/.*listen \([tu]\)[a-z0-9]* [^ ]*:\([0-9]*\): bind: address already in use.*/\1 \2/p')
EOF
  [ -n "$port" ] || return 0
  who=$(holder "$proto" "$port")
  [ -z "$who" ] || echo " Port $port is already in use by $who."
}

# require_runed_up dies, showing why, unless runed comes up and stays up.
require_runed_up() {
  PORT=""
  log "Waiting for runed to come up and stay up"
  if wait_for_runed; then
    RUNED_UP=true # before the message, which fails if nobody reads it any more
    rm -f /var/lib/rune-upgrade/unfinished # see upgrade-server.sh
    log "✅ runed is running${PORT:+ and listening on gRPC port $PORT}"
    return 0
  fi
  # The errors first: runed logs dozens of shutdown lines after the one that
  # says why it is stopping.
  echo "--- runed's last errors" >&2
  local errors
  errors=$(runed_log -o cat | tail -n 400 | grep -E 'ERR|FATAL|panic:' || true)
  echo "$errors" | tail -n 5 >&2
  echo "--- last journal lines (journalctl -u runed for more)" >&2
  runed_log | tail -n 15 >&2 || true
  die "runed did not come up and stay up${PORT:+ on gRPC port $PORT}. See its log lines above.$(echo "$errors" | taken_port)"
}

# lock_out_upgrade keeps `rune upgrade` from replacing the same files while this
# script runs, and stops if it is doing so now.
lock_out_upgrade() {
  install -d -m 0700 /var/lib/rune-upgrade
  exec 9> /var/lib/rune-upgrade/lock
  flock -n 9 || die "'rune upgrade' or another installer is working on this host right now. Wait for it to finish: journalctl -fu runed-upgrade"
}

# install_upgrader <runed> sets this host up for `rune upgrade`, or
# takes that away again if this release can't do it. Call it once runed is up;
# a problem here is no reason to fail.
install_upgrader() {
  # Of an upgrade that this script replaced. work first: alone, it means that
  # nothing had been replaced yet, and the resume would report that.
  rm -rf /var/lib/rune-upgrade/work
  rm -f /var/lib/rune-upgrade/pending.json
  # Searched for, not asked: an older runed takes an argument it doesn't know
  # for none, and starts a second server.
  if grep -qF rune-upgrade-applier-9f1c7a52e0d84b6fa3b1c85e27d6409b "$1"; then
    if "$1" install-upgrader; then
      log "This host is ready for 'rune upgrade'"
    else
      log "⚠️  'rune upgrade' won't work on this host until that is fixed"
    fi
  elif [ -e /etc/systemd/system/runed-upgrade.path ]; then
    systemctl disable --now runed-upgrade.path || true
    systemctl disable runed-upgrade-resume.service || true
    rm -f /etc/systemd/system/runed-upgrade.path /etc/systemd/system/runed-upgrade.service \
      /etc/systemd/system/runed-upgrade-resume.service /usr/local/lib/rune/apply-upgrade
    systemctl daemon-reload || true
    log "This release has no 'rune upgrade'; removed its units"
  fi
}
# <<< runed checks

# check_runefile refuses before anything changes: runed exits without a
# runefile, so the new binary would only crash-loop.
check_runefile() {
  find_runefile
  if [ -z "$RUNEFILE" ]; then
    die "this host has no runefile, and runed will not start without one. Nothing was changed. Run install-server.sh instead, which writes a default one."
  fi
}

download_release() {
  TMP_DIR=$(mktemp -d)
  fetch_release "$TMP_DIR"
  tar -C "$TMP_DIR" -xzf "$TMP_DIR/rune.tgz" rune runed
  chmod 0755 "$TMP_DIR/rune" "$TMP_DIR/runed"
  log "Fetched and verified ${RUNE_VERSION}"
}

inode() { stat -c %i "$1" 2>/dev/null || true; }
checksum() { sha256sum < "$1" | cut -c 1-64; }
# Each on a line of its own, even after one that a full disk cut short.
note_unfinished() { printf '\n%s\n' "$@" >> "$UNFINISHED" || die "could not write $UNFINISHED"; }
unfinished() { [ -s "$1" ] && [ -s "$UNFINISHED" ] && grep -qx "$(checksum "$1")" "$UNFINISHED"; }

# check_backups decides whether the backups that are there are the version to go
# back to, rather than what is installed.
check_backups() {
  local running="/proc/$OLD_PID/exe" installed="$BIN_DIR/runed" bak="$BIN_DIR/.runed.bak"
  local rollback=false why="was cut short, and the version it installed isn't up"
  if grep -qs "^rollback .*$(checksum "$installed")" "$UNFINISHED"; then
    rollback=true why="failed, and wasn't rolled back completely"
  elif ! unfinished "$installed"; then
    rm -f "$UNFINISHED" # something else was installed since
  elif cmp -s "$running" "$installed"; then
    log "An earlier upgrade was cut short. Waiting up to 60s to see whether the version it installed works"
    if wait_for_runed; then rm -f "$UNFINISHED"; fi
  fi
  # A rollback may have used up one of the backups, and still need the others.
  [ -s "$bak" ] || [ "$rollback" = true ] || return 0
  if [ -e "$UNFINISHED" ]; then
    KEEP_OLD_BACKUP=true
    log "An earlier upgrade $why. Keeping the backup of the version before it"
    if unfinished "$UNIT_PATH" && [ -s "$UNIT_PATH.bak" ]; then BACKUP_UNIT=$UNIT_PATH.bak; fi
  elif cmp -s "$running" "$bak" && ! cmp -s "$running" "$installed"; then
    KEEP_OLD_BACKUP=true
    log "$SERVICE_NAME wasn't restarted since the last upgrade. Keeping the backup of the version that is running"
  fi
}

backup_binaries() {
  local name bak
  [ -f "$BIN_DIR/runed" ] || die "$BIN_DIR/runed not found — is rune installed on this host?"
  for name in rune runed; do
    bak=$BIN_DIR/.$name.bak
    rm -f "$bak.new" # of a run that was killed
    # Older versions of this script could leave empty binaries after a power
    # cut. Then the backup from before is the good one.
    if [ -s "$BIN_DIR/$name" ] && ! { [ "$KEEP_OLD_BACKUP" = true ] && [ -s "$bak" ]; }; then
      install -p -o 0 -g 0 -m 0755 "$BIN_DIR/$name" "$bak.new"
    elif [ -f "$bak" ]; then
      chown 0:0 "$bak"; chmod 0755 "$bak" # root owns the backups
    fi
  done
  # Complete, or not there: a later run may have nothing else to go back to.
  to_disk || die "could not back up rune and runed in $BIN_DIR"
  for name in rune runed; do
    bak=$BIN_DIR/.$name.bak
    if [ -e "$bak.new" ]; then mv -f "$bak.new" "$bak"; fi
  done
  # Of a version that is backed up already, runed was replaced by an earlier run.
  [ "$KEEP_OLD_BACKUP" = true ] || RUNED_INODE=$(inode "$BIN_DIR/runed")
  # Only now: cleanup would restore a half-written backup.
  BACKUP_RUNE=$BIN_DIR/.rune.bak BACKUP_RUNED=$BIN_DIR/.runed.bak
  [ "$KEEP_OLD_BACKUP" = true ] || log "Backed up current binaries to $BACKUP_RUNE / $BACKUP_RUNED"
}

swap_binaries() {
  # One after the other, so for a moment the two versions differ. That's fine:
  # neither binary needs the other to start. runed first: while it is the old
  # one, there is nothing to roll back.
  note_unfinished "$(checksum "$TMP_DIR/runed")" "$(checksum "$TMP_DIR/rune")"
  replace_binaries "$TMP_DIR/runed" "$TMP_DIR/rune" || die "could not write rune and runed to $BIN_DIR"
  log "Installed new binaries to $BIN_DIR"
}

warn_if_unit_missing_ambient() {
  if [ "$REFRESH_UNIT" = true ]; then
    # Caller is opting into the unit refresh already; no need to nag.
    return
  fi
  local unit
  for unit in /etc/systemd/system/runed.service /lib/systemd/system/runed.service; do
    if [ -f "$unit" ]; then
      if ! grep -q '^AmbientCapabilities=.*CAP_NET_BIND_SERVICE' "$unit"; then
        log "⚠️  $unit is missing 'AmbientCapabilities=CAP_NET_BIND_SERVICE'."
        log "    File caps cover this install today. To pick up newer unit"
        log "    directives, re-run with --refresh-unit (writes a fresh unit"
        log "    via 'runed print-systemd' from the upgraded binary)."
      elif ! grep -q '^AmbientCapabilities=.*CAP_NET_ADMIN' "$unit"; then
        log "⚠️  $unit is missing 'CAP_NET_ADMIN' on AmbientCapabilities."
        log "    Service VIPs won't work, so services can't reach each other by"
        log "    name. Re-run with --refresh-unit to pick up the newer unit."
      elif ! grep -q '^AmbientCapabilities=.*CAP_SYS_ADMIN' "$unit"; then
        log "⚠️  $unit is missing 'CAP_SYS_ADMIN' on AmbientCapabilities."
        log "    Cloud block-device volumes (do-volume + future) will fail"
        log "    to mount with 'must be superuser to use mount'. Re-run"
        log "    with --refresh-unit to pick up the newer unit directives."
      elif ! grep -q '^AmbientCapabilities=.*CAP_CHOWN' "$unit"; then
        log "⚠️  $unit is missing 'CAP_CHOWN' on AmbientCapabilities."
        log "    VolumeMount.fsUser / fsGroup / fsMode will fail with EPERM"
        log "    on the first chown. Re-run with --refresh-unit to pick up"
        log "    the newer unit directives."
      fi
      return
    fi
  done
}

# replace_unit makes $1 the unit file, the way replace_binaries does it: runed
# doesn't start from an empty unit either.
replace_unit() { cp -p "$1" "$UNIT_PATH.new" && into_place "$UNIT_PATH"; }

refresh_unit() {
  if [ "$REFRESH_UNIT" != true ]; then
    return
  fi
  if [ ! -x "$BIN_DIR/runed" ]; then
    die "--refresh-unit: $BIN_DIR/runed is not executable; cannot generate unit"
  fi
  # Probe by actually rendering the unit to /dev/null. `runed
  # print-systemd --help` exits non-zero on print-systemd-capable
  # builds (flag.ErrHelp returns rc=2), so an --help-based check
  # falsely concluded "not supported" on dev.53. The render-to-null
  # probe is cheap, side-effect-free, and gives a deterministic
  # zero/non-zero answer.
  if ! "$BIN_DIR/runed" print-systemd </dev/null >/dev/null 2>&1; then
    # Older runed without the subcommand. Skip rather than break the
    # upgrade — operators upgrading TO a print-systemd-capable build
    # for the first time will hit this once; the next upgrade refreshes
    # cleanly.
    log "⚠️  --refresh-unit: this runed build does not support 'print-systemd'."
    log "    The binary swap has already completed; the on-disk unit is unchanged."
    log "    Next upgrade with --refresh-unit will pick up the new unit shape."
    return
  fi

  local new_unit
  new_unit="$TMP_DIR/runed.service.new"
  # Render with the NEW binary so the unit matches what the new runed
  # expects (ExecStart points at it, any new directives ship cleanly).
  if ! "$BIN_DIR/runed" print-systemd --config "$RUNEFILE" > "$new_unit"; then
    die "--refresh-unit: 'runed print-systemd' failed"
  fi

  if [ -z "$BACKUP_UNIT" ] && [ -s "$UNIT_PATH" ]; then
    UNIT_INODE=$(inode "$UNIT_PATH")
    { cp -p "$UNIT_PATH" "$UNIT_PATH.bak.new" && into_place "$UNIT_PATH.bak"; } || die "could not back up $UNIT_PATH"
    BACKUP_UNIT="${UNIT_PATH}.bak"
    log "Backed up current unit to $BACKUP_UNIT"
  fi

  chmod 0644 "$new_unit"
  note_unfinished "$(checksum "$new_unit")"
  replace_unit "$new_unit"
  log "Installed refreshed unit at $UNIT_PATH"

  systemctl daemon-reload
}

start_service() {
  if [ "$SKIP_RESTART" = true ]; then
    log "Skipping restart (--skip-restart). Binaries are in place; restart $SERVICE_NAME manually when ready."
    return
  fi
  log "Restarting $SERVICE_NAME"
  STARTED=true
  start_runed
}

verify() {
  if [ "$SKIP_RESTART" = true ]; then
    RUNED_UP=true # as far as this script goes
    rm -f "$UNFINISHED"
    return
  fi

  require_runed_up

  # Spot-check the new binary actually got swapped in.
  local installed
  installed=$("$BIN_DIR/runed" --version 2>/dev/null | head -n1 || true)
  if [ -n "$installed" ]; then
    log "Installed version reports: $installed"
  fi
}

cleanup_backups() {
  if [ "$KEEP_BACKUP" = true ]; then
    log "Keeping rollback backups at $BACKUP_RUNE / $BACKUP_RUNED"
    if [ -n "$BACKUP_UNIT" ]; then
      log "  (previous unit at $BACKUP_UNIT)"
    fi
    log "Remove them when you're satisfied:  rm $BACKUP_RUNE $BACKUP_RUNED${BACKUP_UNIT:+ $BACKUP_UNIT}"
    return
  fi
  rm -f "$BACKUP_RUNE" "$BACKUP_RUNED"
  if [ -n "$BACKUP_UNIT" ]; then
    rm -f "$BACKUP_UNIT"
  fi
  log "Removed backup binaries (--no-keep-backup)"
}

main() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) RUNE_VERSION="$2"; shift 2 ;;
      --bin-dir) BIN_DIR="$2"; shift 2 ;;
      --skip-restart) SKIP_RESTART=true; shift ;;
      --skip-caps) SKIP_CAPS=true; shift ;;
      --no-keep-backup) KEEP_BACKUP=false; shift ;;
      --refresh-unit) REFRESH_UNIT=true; shift ;;
      --unit-path) UNIT_PATH="$2"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) die "Unknown argument: $1" ;;
    esac
  done

  [ -n "$RUNE_VERSION" ] || die "--version is required (e.g. --version v0.0.1-dev.43)"

  ensure_root
  lock_out_upgrade
  check_runefile

  log "Upgrading Rune server to $RUNE_VERSION"
  download_release
  OLD_PID=$(runed_pid)
  check_backups
  backup_binaries
  swap_binaries
  # The unit first: whether runed needs a file capability depends on it.
  refresh_unit
  if [ "$SKIP_CAPS" != true ]; then set_file_caps "$BIN_DIR/runed"; fi
  warn_if_unit_missing_ambient
  start_service
  verify
  install_upgrader "$BIN_DIR/runed"
  to_disk # before the backups go
  cleanup_backups

  log "✅ Upgrade to $RUNE_VERSION complete"
}

main "$@"
