#!/usr/bin/env bash
# Runs the real server installers and the upgrade script under systemd, against
# binaries built from this tree.
#
#   sudo RUNE_INSTALL_TEST=1 scripts/test_install.sh <dir with rune and runed>
#
# It wipes /etc/rune, /var/lib/rune and the runed unit, so it only runs on a
# disposable host (a CI runner) and only with RUNE_INSTALL_TEST=1. The release
# download is the one thing faked: its URL points at a local tarball.
set -uo pipefail

[ "${RUNE_INSTALL_TEST:-}" = 1 ] || { echo "refusing: this wipes the host's Rune install; set RUNE_INSTALL_TEST=1" >&2; exit 2; }
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 2; }

here=$(cd "$(dirname "$0")" && pwd)
bins=$(cd "$1" && pwd)
version=v0.0.1-dev.900
work=$(mktemp -d)
out=$work/out
runefile=/etc/rune/runefile.toml

case $(uname -m) in x86_64) arch=amd64 ;; *) arch=arm64 ;; esac
mkdir -p "$work/rel/$version"
tar -C "$bins" -czf "$work/rel/$version/rune_linux_$arch.tar.gz" rune runed
for s in install-server.sh install.sh upgrade-server.sh; do
  sed -E "s#https://github.com/(runestack/rune|\\$\{REPO\})/releases/download/#file://$work/rel/#" "$here/$s" > "$work/$s"
  grep -q "file://$work/rel/" "$work/$s" || { echo "$s: release URL not found; the test would hit GitHub" >&2; exit 2; }
done

pass=0 fail=0
check() { # check <name> <command...>
  local name=$1; shift
  if "$@"; then echo "  ok   $name"; pass=$((pass + 1)); return; fi
  echo "  FAIL $name"; fail=$((fail + 1))
  sed 's/^/       | /' "$out" 2>/dev/null | tail -15
}
not() { ! "$@"; }
said() { grep -qF -- "$1" "$out"; }

wipe() {
  systemctl disable --now runed >/dev/null 2>&1
  systemctl reset-failed runed 2>/dev/null
  rm -rf /etc/rune /var/lib/rune /etc/systemd/system/runed.service* /usr/local/bin/rune /usr/local/bin/runed /usr/local/bin/.rune*.bak
  systemctl daemon-reload
}
run() { # run <script> [args...]; sets rc
  local script=$work/$1 shell=bash; shift
  head -n 1 "$script" | grep -q '^#!/bin/sh' && shell=sh
  "$shell" "$script" --version "$version" "$@" > "$out" 2>&1
  rc=$?
}
pid() { systemctl show -p MainPID runed | cut -d= -f2; }
lints() { /usr/local/bin/rune lint "$1" > "$out" 2>&1; }
stays_up() { # the same process for longer than RestartSec
  local before; before=$(pid)
  sleep 7
  [ "$before" != 0 ] && [ "$(pid)" = "$before" ] && systemctl is-active --quiet runed
}

echo "--- the shared checks are identical in all three scripts"
for s in install-server.sh install.sh upgrade-server.sh; do
  sed -n '/^# >>> runed checks/,/^# <<< runed checks/p' "$here/$s" > "$work/$s.block"
done
check "install.sh matches" cmp -s "$work/install-server.sh.block" "$work/install.sh.block"
check "upgrade-server.sh matches" cmp -s "$work/install-server.sh.block" "$work/upgrade-server.sh.block"
check "the block is not empty" test -s "$work/install.sh.block"

for s in install-server.sh install.sh; do
  echo "--- $s with no flags leaves a running server"
  wipe; run "$s"
  check "exits zero" test "$rc" -eq 0
  check "wrote $runefile" test -s "$runefile"
  check "this build knows every key and value" lints "$runefile"
  check "role is worker" grep -q '^role = "worker"' "$runefile"
  check "runed stays up" stays_up

  echo "--- $s re-run keeps the runefile and restarts runed"
  echo '# operator edit' >> "$runefile"
  before=$(pid); run "$s"
  check "exits zero" test "$rc" -eq 0
  check "runefile untouched" grep -q '^# operator edit' "$runefile"
  check "runed restarted" test "$(pid)" != "$before"

  echo "--- $s fails when runed cannot start"
  wipe; mkdir -p /etc/rune; echo '[server' > "$runefile"; run "$s"
  check "exits non-zero" test "$rc" -ne 0
  check "prints the journal" said "Failed to read runefile"
  check "does not claim success" not grep -qE 'completed successfully|Done\.' "$out"

  echo "--- $s uses an existing runefile.yaml"
  wipe; mkdir -p /etc/rune
  printf 'data_dir: /var/lib/rune\nserver:\n  grpc_address: ":7963"\n  http_address: ":7961"\n' > /etc/rune/runefile.yaml
  run "$s"
  check "exits zero, on that runefile's port" test "$rc" -eq 0
  check "found the port" said "gRPC port 7963"
  check "wrote no runefile.toml beside it" not test -e "$runefile"

  echo "--- $s refuses a runefile runed would not read"
  wipe; mkdir -p /var/lib/rune; echo 'data_dir: /var/lib/rune' > /var/lib/rune/runefile.yaml; run "$s"
  check "exits non-zero" test "$rc" -ne 0
  check "names the file" said "/var/lib/rune/runefile.yaml exists"
  check "installed nothing" not test -e /usr/local/bin/runed
done

echo "--- install-server.sh --edge"
wipe; run install-server.sh --edge --acme-email ops@example.com --grpc-port 7873
check "exits zero" test "$rc" -eq 0
check "role is edge" grep -q '^role = "edge"' "$runefile"
check "checked the requested port" said "gRPC port 7873"

echo "--- upgrade-server.sh on a healthy host"
wipe; run install-server.sh; before=$(pid); run upgrade-server.sh --refresh-unit
check "exits zero" test "$rc" -eq 0
check "runed restarted" test "$(pid)" != "$before"
check "runed stays up" stays_up

echo "--- upgrade-server.sh --refresh-unit keeps a runefile.yaml host working"
wipe; run install-server.sh
systemctl stop runed; rm "$runefile"
printf 'data_dir: /var/lib/rune\nserver:\n  grpc_address: ":7863"\n  http_address: ":7861"\n' > /etc/rune/runefile.yaml
sed -i 's/ --config .*//' /etc/systemd/system/runed.service; systemctl daemon-reload; systemctl start runed
run upgrade-server.sh --refresh-unit
check "exits zero" test "$rc" -eq 0
check "unit points at runefile.yaml" grep -q -- '--config /etc/rune/runefile.yaml' /etc/systemd/system/runed.service

echo "--- upgrade-server.sh on a host with no runefile"
mv /etc/rune/runefile.yaml "$work/"; before=$(pid); run upgrade-server.sh
check "exits non-zero" test "$rc" -ne 0
check "says nothing was changed" said "Nothing was changed"
check "left runed running" test "$(pid)" = "$before"

echo "--- upgrade-server.sh rolls back a build that crash-loops"
wipe; run install-server.sh
echo '[server' > "$runefile"; run upgrade-server.sh
check "exits non-zero" test "$rc" -ne 0
check "rolled back" said "Rolled back"
check "does not claim success" not said "Upgrade to $version complete"

wipe; rm -rf "$work"
echo "=== $pass passed, $fail failed"
[ "$fail" -eq 0 ]
