#!/usr/bin/env bash
# Runs the real server installers and the upgrade script under systemd, against
# binaries built from this tree.
#
#   sudo RUNE_INSTALL_TEST=1 scripts/test_install.sh <dir with rune and runed> [part]
#
# Without a part it runs all of them, one after the other. CI runs them in
# parallel, each on a host of its own.
#
# It wipes /etc/rune, /var/lib/rune and the runed unit, so it only runs on a
# disposable host (a CI runner) and only with RUNE_INSTALL_TEST=1. The release
# download is the one thing faked: its URL points at a local tarball.
set -uo pipefail

[ "${RUNE_INSTALL_TEST:-}" = 1 ] || { echo "refusing: this wipes the host's Rune install; set RUNE_INSTALL_TEST=1" >&2; exit 2; }
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 2; }

parts="install upgrade power-cut rollback"
part() { # part <name>: whether to run it
  case " $parts " in *" $1 "*) ;; *) echo "no such part: $1" >&2; exit 2 ;; esac
  [ -z "$want" ] || [ "$want" = "$1" ]
}
want=${2:-}; [ -z "$want" ] || part "$want"

here=$(cd "$(dirname "$0")" && pwd)
bins=$(cd "$1" && pwd)
version=v0.0.1-dev.900
work=$(mktemp -d)
out=$work/out
runefile=/etc/rune/runefile.toml

case $(uname -m) in x86_64) arch=amd64 ;; *) arch=arm64 ;; esac
broken=v0.0.1-dev.901 # a release whose runed exits
release() { # release <version> <dir with rune and runed>
  mkdir -p "$work/rel/$1"
  # The installer sets the owner and mode itself.
  tar -C "$2" --owner=nobody:65534 --group=nogroup:65534 --mode=4775 -czf "$work/rel/$1/rune_linux_$arch.tar.gz" rune runed
  tar -C "$2" -czf "$work/rel/$1/rune-cli_linux_$arch.tar.gz" rune
  (cd "$work/rel/$1" && sha256sum -- *.tar.gz | sed 's#  #  dist/#' > checksums.txt) # release.yml writes dist/ too
}
release "$version" "$bins"
mkdir "$work/brokenbins" && cp "$bins/rune" "$work/brokenbins/"
printf '#!/bin/sh\necho "ERR this build is broken" >&2; sleep 2; exit 1\n' > "$work/brokenbins/runed"
chmod +x "$work/brokenbins/runed"
release "$broken" "$work/brokenbins"; cp "$work/brokenbins/runed" "$work/broken-runed"
silent=v0.0.1-dev.902 # a release whose runed exits without a word
printf '#!/bin/sh\n[ "$1" = --version ] || { sleep 2; exit 1; }\n' > "$work/brokenbins/runed"
release "$silent" "$work/brokenbins"
chatty=v0.0.1-dev.903 # a release whose runed logs a lot before it says why it exits
printf '#!/bin/sh\n[ "$1" = --version ] || { sleep 2; seq -f "line %%.0f" 600; echo "ERR the reason"; exit 1; }\n' > "$work/brokenbins/runed"
release "$chatty" "$work/brokenbins"
noisy=v0.0.1-dev.904 # a release whose runed logs another error after the one about the port
printf '#!/bin/sh\n[ "$1" = --version ] || { sleep 2; echo "ERR Failed to start agent error=\\"listen tcp :80: bind: address already in use\\""; echo "ERR Instance watch channel closed, restarting watch"; exit 1; }\n' > "$work/brokenbins/runed"
release "$noisy" "$work/brokenbins"
broken_unit=v0.0.1-dev.905 # a release whose runed prints a unit, but doesn't start
unit=/etc/systemd/system/runed.service
cat > "$work/brokenbins/runed" <<EOF
#!/bin/sh
case "\$1" in --version) ;; print-systemd) grep -v '^# older' $unit ;; *) sleep 2; exit 1 ;; esac
EOF
release "$broken_unit" "$work/brokenbins"
rel=$work/rel/$version
marker=$(sed -n "s/.*\(rune-upgrade-applier-[0-9a-f]*\).*/\1/p" "$here/upgrade-server.sh")
older=v0.0.1-dev.899 # a release from before `rune upgrade`
mkdir "$work/olderbins" && cp "$bins/rune" "$work/olderbins/"
sed "s/$marker/${marker//[a-z]/x}/g" "$bins/runed" > "$work/olderbins/runed"; chmod +x "$work/olderbins/runed"
release "$older" "$work/olderbins"
# Docker lowers this inside containers, which hides a runed without
# CAP_NET_BIND_SERVICE. Real hosts have 1024.
sysctl -qw net.ipv4.ip_unprivileged_port_start=1024
# GitHub's runners let every user write here, and the installers rightly don't set
# up `rune upgrade` on such a host.
chmod go-w /usr/local /usr/local/bin /usr/local/lib
for s in install-server.sh install.sh install-cli.sh upgrade-server.sh; do
  sed -E -e "s#https://github.com/(runestack/rune|\\$\{REPO\})/releases/download/#file://$work/rel/#" \
    -e "s#https://raw.githubusercontent.com/runestack/rune/released/scripts/#file://$work/#" \
    -e 's/ -lt 60 \]/ -lt "${RUNE_TEST_WAIT:-60}" ]/' "$here/$s" > "$work/$s"
  grep -q "file://$work/" "$work/$s" || { echo "$s: download URL not found; the test would hit GitHub" >&2; exit 2; }
done

pass=0 fail=0 began=$(date +%s) shown=""
: > "$out"
check() { # check <name> <command...>
  local name=$1; shift
  if "$@"; then echo "  ok   $name"; pass=$((pass + 1)); return; fi
  echo "  FAIL $name"; fail=$((fail + 1))
  [ -z "$shown" ] || return 0
  shown=1
  { cat "$out"; echo "--- runed's log"; journalctl -u runed --no-pager -o cat --since "@$began"
    echo "--- who is listening"; "${ns[@]}" ss -Hltnp; } 2>&1 | sed 's/^/       | /'
}
not() { ! "$@"; }
quiet() { "$@" > /dev/null 2>&1; }
said() { grep -qF -- "$1" "$out"; }

sum() { sha256sum "$1" | cut -d' ' -f1; }
follow_advice() { grep '^    ' "$out" | sh; }

wipe() {
  rm -rf /opt/elsewhere
  systemctl disable --now runed >/dev/null 2>&1
  systemctl reset-failed runed 2>/dev/null
  rm -rf /etc/rune /var/lib/rune /etc/systemd/system/runed.service* /usr/local/bin/rune /usr/local/bin/runed /usr/local/bin/.rune*.bak
  systemctl disable --now runed-upgrade.path runed-upgrade-resume.service >/dev/null 2>&1
  rm -rf /etc/systemd/system/runed-upgrade* /usr/local/lib/rune /var/lib/rune-upgrade
  systemctl daemon-reload
}
# own_network gives runed and the scripts a network of their own, because the host
# may use :80 or :443 itself: GitHub's runners sometimes do.
ns=()
own_network() {
  ns=(nsenter --net=/run/netns/rune-test)
  ip netns add rune-test
  "${ns[@]}" ip link set lo up
  "${ns[@]}" ip link add docker0 type dummy # runed serves DNS on Docker's address
  "${ns[@]}" ip addr add 172.17.0.1/16 dev docker0
  "${ns[@]}" ip link set docker0 up
  "${ns[@]}" sysctl -qw net.ipv4.ip_unprivileged_port_start=1024
  mkdir -p /run/systemd/system/runed.service.d
  printf '[Service]\nNetworkNamespacePath=/run/netns/rune-test\n' > /run/systemd/system/runed.service.d/net.conf
}
host_network() {
  wipe
  rm -r /run/systemd/system/runed.service.d; systemctl daemon-reload
  ip netns del rune-test; ns=()
}
run() { # run <script> [args...]; sets rc
  local script=$work/$1 wait=60; shift
  # Builds that never start needn't take a minute to show it: by then they are
  # started twice. For any other, a slow host gets the full time.
  case "${use:-}" in "$broken"|"$silent"|"$chatty"|"$noisy"|"$broken_unit") wait=15 ;; esac
  local -x RUNE_TEST_WAIT=${patience:-$wait}
  began=$(date +%s) shown=""
  if head -n 1 "$script" | grep -q '^#!/bin/sh'; then
    # As users run it: piped, into the shell Debian and Ubuntu call sh.
    cat "$script" | "${ns[@]}" dash -s -- --version "${use:-$version}" "$@" > "$out" 2>&1
  else
    "${ns[@]}" bash "$script" --version "${use:-$version}" "$@" > "$out" 2>&1
  fi
  rc=$?
}
has_net_admin() { # what runed needs to create service VIPs
  local eff; eff=$(awk '/^CapEff/ { print $2 }' "/proc/$(pid)/status" 2>/dev/null)
  [ $((0x${eff:-0} >> 12 & 1)) -eq 1 ]
}
pid() { pgrep -x runed || echo 0; }
dest=/usr/local/bin
roots() { [ "$(stat -c '%u:%g %a' "$@" | sort -u)" = "0:0 755" ]; }
change_owner() { chown 65534:65534 "$@" && chmod 0775 "$@"; }
change_owners() { # of the binaries and their backups
  for b in rune runed; do cp "$dest/$b" "$dest/.$b.bak"; done
  change_owner "$dest"/{rune,runed,.rune.bak,.runed.bak}
}
ready_for_upgrade() { # `rune upgrade` can work here, with the installed release
  cmp -s /usr/local/lib/rune/apply-upgrade "$dest/runed" && roots /usr/local/lib/rune{,/apply-upgrade} &&
    systemctl is-active --quiet runed-upgrade.path && systemctl is-enabled --quiet runed-upgrade.path runed-upgrade-resume.service
}
lints() { /usr/local/bin/rune lint "$1" > "$out" 2>&1; }
stays_up() { # the same process for longer than RestartSec
  local before
  for _ in 1 2 3 4 5; do # right after a start, systemd hasn't executed it yet
    before=$(pid); [ "$before" = 0 ] || break; sleep 1
  done
  sleep 7
  [ "$before" != 0 ] && [ "$(pid)" = "$before" ] && systemctl is-active --quiet runed
}

mkdir "$work/next"; cp "$bins"/rune{,d} "$work/next/"; printf y | tee -a "$work/next"/rune{,d} > /dev/null
next=v0.0.1-dev.906; release "$next" "$work/next"
mkdir "$work/old"; cp "$bins"/rune{,d} "$work/old/"; printf x | tee -a "$work/old"/rune{,d} > /dev/null
old_build() { # as a host with an older build, running
  wipe; run install-server.sh; systemctl stop runed
  install -m 0755 "$work/old"/rune{,d} "$dest/" # a rune that is still exiting couldn't be written to
  echo '# older' >> "$unit"; systemctl daemon-reload; systemctl start runed; sleep 2
}
is_old() { cmp -s "$dest/rune" "$work/old/rune" && cmp -s "$dest/runed" "$work/old/runed" && grep -q '^# older' "$unit"; }
no_leftovers() { [ -z "$(ls -d "$dest"/.rune{,d}{,.bak}.new "$unit"{,.bak}.new 2>/dev/null)" ]; }
mkdir "$work/signal"
interrupt() { # interrupt <signal> <command> <its arguments> [option]: runs it with a signal each time it calls that
  rm -f "$work/signal"/*
  # After KILL, the command would go on, and hold the script's lock.
  printf '#!/bin/sh\ncase "$*" in %s) kill -%s $PPID; [ %s != KILL ] || exit ;; esac\nexec %s "$@"\n' "$3" "$1" "$1" "$(command -v "$2")" > "$work/signal/$2"
  chmod +x "$work/signal/$2"; PATH=$work/signal:$PATH run upgrade-server.sh --refresh-unit ${4:-}
}

if part install; then
echo "--- the shared checks are identical in both scripts"
for s in install-server.sh upgrade-server.sh; do
  sed -n '/^# >>> runed checks/,/^# <<< runed checks/p' "$here/$s" > "$work/$s.block"
done
check "upgrade-server.sh matches" cmp -s "$work/install-server.sh.block" "$work/upgrade-server.sh.block"
check "the block is not empty" test -s "$work/install-server.sh.block"
check "CI runs every part" grep -qF "part: [${parts// /, }]" "$here/../.github/workflows/ci.yml"

echo "--- install-server.sh with no flags leaves a running server"
wipe; run install-server.sh
check "exits zero" test "$rc" -eq 0
cp "$out" "$work/first-install.out"
check "wrote $runefile" test -s "$runefile"
check "this build knows every key and value" lints "$runefile"
check "role is worker" grep -q '^role = "worker"' "$runefile"
check "root owns the binaries" roots "$dest"/{rune,runed}
check "runed stays up" stays_up
check "runed can create service VIPs" has_net_admin
check "the host is ready for rune upgrade" ready_for_upgrade
check "says how to log in" grep -qF "rune admin bootstrap --api-server grpc://localhost:7863 --out-file ~/.rune/token" "$work/first-install.out"
check "doesn't warn about the CLI config" not grep -qE "CLI config not found|No primary user" "$work/first-install.out"
# The lines as printed, run by a user who isn't root, then a call that needs the token.
id -u op >/dev/null 2>&1 || useradd -m op
sed -n '/To log in, run this/{n;p;n;p;n;p;}' "$work/first-install.out" | sed 's/^  //' > ~op/login.sh; chown op ~op/login.sh
check "prints three login lines" test "$(wc -l < ~op/login.sh)" -eq 3
check "its login lines work" "${ns[@]}" su - op -c "sh -e login.sh && rune admin token list" > /dev/null
check "the token is the user's alone" test "$(stat -c '%U %a' ~op/.rune/token)" = "op 600"

echo "--- install-server.sh re-run keeps the runefile and restarts runed"
echo '# operator edit' >> "$runefile"
data=/var/lib/rune
mkdir -p "$data/volumes/default/db" "$data/mounts/default/v1"; touch "$data/volumes/default/db/PG_VERSION" "$data/mounts/default/v1/f"
chown -R 999:999 "$data/volumes" "$data/mounts"
install -m 0600 /dev/null "$data/kek.b64" # there only if secrets use a key file
systemctl stop runed; chown -R root:root "$data/store" "$data/node-identity.json" # as if once run by root
touch "$data/mounts/.parked.json"; chown root:root "$data"/volumes{,/default} "$data"/mounts{,/default,/.parked.json}
systemctl start runed; sleep 2
check "runed can't start on root's files" not stays_up
mkdir "$data/mounts/disk" "$work/disk"; mount --bind "$work/disk" "$data/mounts/disk" # as older versions did
before=$(pid); change_owners; PATH=.:$PATH run install-server.sh
check "exits zero" test "$rc" -eq 0
check "doesn't repeat the login steps" not said "rune admin bootstrap"
check "left a mounted disk to root" test "$(stat -c %U "$data/mounts/disk")" = root
umount "$data/mounts/disk"; rmdir "$data/mounts/disk"
check "root owns the binaries and backups" roots "$dest"/{rune,runed,.rune.bak,.runed.bak}
check "gave runed its own files back" test -z "$(find "$data/store" "$data/kek.b64" "$data/node-identity.json" ! -user rune)"
check "runed can create volumes" test -z "$(find "$data/volumes" "$data/mounts" -maxdepth 1 ! -user rune)"
check "left volumes to their owner" test -z "$(find "$data/volumes" "$data/mounts" -mindepth 2 ! -user 999)"
mkdir -p "$work/etc/d"; mv "$data/volumes" "$work/v"; ln -s "$work/etc" "$data/volumes"; ln -s "$work/etc" "$data/tls"
run install-server.sh
check "follows no link rune put there" test -z "$(find "$work/etc" ! -user root)"
rm "$data/volumes" "$data/tls"; mv "$work/v" "$data/volumes"
before=$(pid); run install-server.sh
check "runefile untouched" grep -q '^# operator edit' "$runefile"
check "runed restarted" test "$(pid)" != "$before"
run install-server.sh --edge
check "says which flags it ignored" said "only shape a new runefile: --edge."

echo "--- install-server.sh says how to log in after a first try that failed, on runed's port"
# The port is in the runefile the first try wrote; the retry doesn't name it.
wipe; use=$silent run install-server.sh --grpc-port 7870
check "the first try fails" test "$rc" -ne 0
run install-server.sh
check "the retry exits zero" test "$rc" -eq 0
check "bootstrap goes to runed's port" said "rune admin bootstrap --api-server grpc://localhost:7870 --out-file ~/.rune/token"
check "and the login" said "rune login local --server localhost:7870 --token-file ~/.rune/token"
rm -rf ~op/.rune; sed -n '/To log in, run this/{n;p;n;p;n;p;}' "$out" | sed 's/^  //' > ~op/login.sh
check "its login lines work for a user whose CLI asks for TLS elsewhere" "${ns[@]}" su - op -c \
  "mkdir -p ~/.rune && printf 'current-context: far\ncontexts:\n  far:\n    server: grpcs://far.invalid:7863\n    tls: true\n' > ~/.rune/config.yaml && sh -e login.sh && rune admin token list" > /dev/null

echo "--- install-server.sh sends a server with TLS to the docs instead"
wipe; mkdir -p /etc/rune; printf 'data_dir = "/var/lib/rune"\n[server.tls]\nenabled = true\n' > "$runefile"
run install-server.sh
check "exits zero" test "$rc" -eq 0
check "says it serves TLS" said "runed serves gRPC over TLS"
check "prints no plaintext login steps" not said "rune admin bootstrap"

echo "--- install-server.sh fails when runed cannot start"
wipe; mkdir -p /etc/rune; echo '[server' > "$runefile"; run install-server.sh
check "exits non-zero" test "$rc" -ne 0
check "prints the error" said "Failed to read runefile"
check "does not claim success" not said "completed successfully"

echo "--- install-server.sh says who has a port that runed needs"
hold() { # hold <address> <port>; sets holder
  "${ns[@]}" python3 -c 'import signal, socket, sys; s = socket.create_server((sys.argv[1], int(sys.argv[2]))); signal.pause()' "$@" &
  holder=$!; sleep 1
}
release_port() { kill "$holder"; wait "$holder" 2>/dev/null; }
wipe; own_network; hold "" 80; run install-server.sh --edge
check "exits non-zero" test "$rc" -ne 0
check "names the process" said "port 80 is already in use by python3 (pid $holder)"
check "installed nothing" not test -e /usr/local/bin/runed -o -e /etc/rune
mkdir -p /etc/rune; printf 'data_dir = "/var/lib/rune"\n[node]\nrole = "edge"\n' > "$runefile"; patience=15 run install-server.sh
release_port
check "exits non-zero, with an existing runefile" test "$rc" -ne 0
check "names the process in the last line" eval 'tail -n 1 "$out" | grep -qF "Port 80 is already in use by python3 (pid $holder)."'
use=$silent run install-server.sh
check "exits non-zero, when a later build doesn't start" test "$rc" -ne 0
check "doesn't blame a port that is free by now" not said "already in use"
hold "" 80; use=$noisy run install-server.sh; release_port
check "names the process, with another error after the port's" eval 'tail -n 1 "$out" | grep -qF "Port 80 is already in use by python3 (pid $holder)."'
host_network
wipe; hold 127.0.0.1 7861; run install-server.sh; release_port
check "refuses a taken HTTP port" said "port 7861 is already in use by python3 (pid $holder)"
hold "$(hostname -I | cut -d' ' -f1)" 7861; run install-server.sh; release_port
check "exits zero when only another address has it" test "$rc" -eq 0
for p in "" 0 07963 65536 127.0.0.1:7963; do
  run install-server.sh --http-port "$p"
  check "refuses port '$p'" said "--http-port takes a port from 1 to 65535"
done
run install-server.sh --grpc-port ""
check "refuses an empty gRPC port" said "--grpc-port takes a port from 1 to 65535"

echo "--- both scripts show the end of a long log, not its start"
for s in install-server.sh upgrade-server.sh; do
  wipe; run install-server.sh; use=$chatty run $s
  check "$s shows the error" said "ERR the reason"
  check "$s shows the last lines" said "line 600"
  check "$s doesn't show the first ones" not said "line 15"
done

echo "--- both scripts, killed just before they start runed, leave it running"
wipe; run install-server.sh
mkdir "$work/interrupt"; printf '#!/bin/sh\nkill -KILL $PPID\n' > "$work/interrupt/journalctl"; chmod +x "$work/interrupt/journalctl"
for s in install-server.sh upgrade-server.sh; do
  PATH=$work/interrupt:$PATH run $s
  check "$s was interrupted" test "$rc" -eq 137
  check "runed is running" stays_up
done
systemctl stop runed; : > /etc/systemd/system/runed.service; run install-server.sh
check "install-server.sh replaces an empty unit" test "$rc" -eq 0 -a -s /etc/systemd/system/runed.service
check "runed is running" stays_up

echo "--- install-server.sh uses an existing runefile.yaml"
wipe; mkdir -p /etc/rune
printf 'data_dir: /var/lib/rune\nserver:\n  grpc_address: ":7963"\n  http_address: ":7961"\n' > /etc/rune/runefile.yaml
run install-server.sh
check "exits zero, on that runefile's port" test "$rc" -eq 0
check "found the port" said "gRPC port 7963"
check "wrote no runefile.toml beside it" not test -e "$runefile"

echo "--- install-server.sh refuses a runefile runed would not read"
wipe; mkdir -p /var/lib/rune; echo 'data_dir: /var/lib/rune' > /var/lib/rune/runefile.yaml; run install-server.sh
check "exits non-zero" test "$rc" -ne 0
check "names the file" said "/var/lib/rune/runefile.yaml exists"
check "installed nothing" not test -e /usr/local/bin/runed
follow_advice; run install-server.sh
check "works after following its advice" test "$rc" -eq 0
check "kept that runefile" not test -e "$runefile"

echo "--- install-server.sh under a strict umask"
wipe; (umask 077; run install-server.sh; exit "$rc")
check "exits zero" test $? -eq 0
check "the host is ready for rune upgrade" ready_for_upgrade

echo "--- install.sh, piped into dash, does the same"
wipe; run install.sh
check "exits zero" test "$rc" -eq 0
check "wrote $runefile" test -s "$runefile"
check "runed stays up" stays_up
check "runed can create service VIPs" has_net_admin

echo "--- install.sh repairs a host the old install.sh left crash-looping"
wipe; useradd --system rune 2>/dev/null
cat > "$work/old.service" <<'UNIT'
[Unit]
Description=Rune Server
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=simple
User=rune
Group=rune
ExecStart=/usr/local/bin/runed
Restart=on-failure
RestartSec=5
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
UNIT
cp "$work/old.service" /etc/systemd/system/runed.service
run install.sh
check "exits zero" test "$rc" -eq 0
check "runed can create service VIPs" has_net_admin

echo "--- install-server.sh keeps that old unit if a drop-in made it work"
cp "$work/old.service" /etc/systemd/system/runed.service; mkdir -p /etc/systemd/system/runed.service.d
printf '[Service]\nUser=root\nGroup=root\n' > /etc/systemd/system/runed.service.d/root.conf
systemctl daemon-reload; run install-server.sh
check "exits zero" test "$rc" -eq 0
check "kept the unit" cmp -s "$work/old.service" /etc/systemd/system/runed.service
check "doesn't warn about a root unit" not said "AmbientCapabilities"
rm -r /etc/systemd/system/runed.service.d; systemctl daemon-reload; run install-server.sh # replaces it

echo "--- install-server.sh keeps an edited unit, and gets runed up under it"
systemctl stop runed; sed -i -e '/Capabilit.*=/d' -e 's/^RestartSec=.*/RestartSec=4/' /etc/systemd/system/runed.service
run install-server.sh
check "exits zero" test "$rc" -eq 0
check "kept the edit" grep -q '^RestartSec=4' /etc/systemd/system/runed.service
check "says VIPs won't work" said "service VIPs won't work"

echo "--- install.sh fails when install-server.sh does"
wipe; mkdir -p /etc/rune; echo '[server' > "$runefile"; patience=15 run install.sh
check "exits non-zero" test "$rc" -ne 0
check "prints the error" said "Failed to read runefile"
check "does not claim success" not said "completed successfully"

echo "--- install.sh passes its flags on"
wipe; own_network; run install.sh --edge --acme-email ops@example.com --grpc-port 7873
check "exits zero" test "$rc" -eq 0
check "role is edge" grep -q '^role = "edge"' "$runefile"
check "email is written" grep -q '^email = "ops@example.com"' "$runefile"
check "checked the requested port" said "gRPC port 7873"
check "runed can create service VIPs" has_net_admin

echo "--- re-install strips a file capability left by an older installer"
setcap cap_net_bind_service=+ep /usr/local/bin/runed; systemctl restart runed; sleep 1
check "it did cost runed its capabilities" not has_net_admin
run install-server.sh --edge
check "exits zero" test "$rc" -eq 0
check "runed can create service VIPs" has_net_admin
host_network

echo "--- a corrupt download installs nothing"
wipe; cp "$rel/checksums.txt" "$work/good"; sed -i 's/^[0-9a-f]\{8\}/00000000/' "$rel/checksums.txt"; mkdir "$work/tmp"; TMPDIR=$work/tmp run install-server.sh
check "exits non-zero" test "$rc" -ne 0
check "says why" said "checksum mismatch"
check "left no download behind" test -z "$(ls "$work/tmp")"
check "installed nothing" not test -e /usr/local/bin/runed
cp "$work/good" "$rel/checksums.txt"

echo "--- install-cli.sh, piped into dash"
run install-cli.sh --install-dir "$work/cli"
check "exits zero" test "$rc" -eq 0
check "verified the checksum" said "checksum verified"
check "installed a working CLI" quiet "$work/cli/rune" --help
printf old > "$work/cli/rune"; run install-cli.sh --install-dir "$work/cli"
check "replaces an existing binary" quiet "$work/cli/rune" --help

mkdir "$work/clisync"
cat > "$work/clisync/sync" <<EOF
#!/bin/sh
grep -qx old "$work/cli/rune" && cmp -s "\$1" "$bins/rune" && touch "$work/clisync/ok"
[ ! -e "$work/clisync/fail" ]
EOF
chmod +x "$work/clisync/sync"
echo old > "$work/cli/rune"; touch "$work/clisync/fail"; PATH=$work/clisync:$PATH run install-cli.sh --install-dir "$work/cli"
check "syncs the new one before it replaces the old one" test -e "$work/clisync/ok"
check "a write error: exits non-zero" test "$rc" -ne 0
check "a write error: keeps the old one, and nothing else" test "$(ls -A "$work/cli") $(cat "$work/cli/rune")" = "rune old"

echo "--- install-cli.sh won't install what it can't verify"
mv "$rel/checksums.txt" "$work/good"; run install-cli.sh --install-dir "$work/cli2"
check "exits non-zero with no checksums.txt" test "$rc" -ne 0
grep -v rune-cli "$work/good" > "$rel/checksums.txt"; run install-cli.sh --install-dir "$work/cli2"
check "exits non-zero if it isn't listed" test "$rc" -ne 0
check "installed nothing" not test -e "$work/cli2/rune"
mv "$work/good" "$rel/checksums.txt"

echo "--- --from-source leaves the user's Go alone"
mkdir -p "$work/stubs" /usr/local/go/bin; echo mine > /usr/local/go/test-marker
[ -x /usr/local/go/bin/go ] || ln -s /bin/true /usr/local/go/bin/go
printf '#!/bin/sh\nfor d; do :; done; mkdir -p "$d"\n' > "$work/stubs/git"
printf '#!/bin/sh\nmkdir -p bin && cp %s/rune %s/runed bin/\n' "$bins" "$bins" > "$work/stubs/make"
chmod +x "$work/stubs"/*
path=$PATH; PATH=$work/stubs:/usr/sbin:/usr/bin:/sbin:/bin
run install-cli.sh --from-source --install-dir "$work/cli3"
check "install-cli.sh exits zero" test "$rc" -eq 0
check "install-cli.sh kept it" grep -q mine /usr/local/go/test-marker
PATH=/usr/local/bin:$PATH run install-server.sh --from-source
check "install-server.sh exits zero" test "$rc" -eq 0
check "install-server.sh kept it" grep -q mine /usr/local/go/test-marker
PATH=$path; rm -f /usr/local/go/test-marker
fi

if part upgrade; then
echo "--- upgrade-server.sh changes nothing if it can't verify the download"
wipe; run install-server.sh; systemctl stop runed # a running binary can't be written to
printf x >> /usr/local/bin/runed; systemctl start runed; sleep 3 # an older build
before=$(pid) bin=$(sum /usr/local/bin/runed)
check "this host runs an older build" test "$bin" != "$(sum "$bins/runed")"
untouched() {
  [ "$before" != 0 ] && [ "$(pid)" = "$before" ] && [ "$(sum /usr/local/bin/runed)" = "$bin" ] &&
    [ ! -e /usr/local/bin/.runed.bak ]
}
refuses() { # refuses <case> <message> [PATH for the script]
  PATH=${3:-$PATH} run upgrade-server.sh
  check "$1: exits non-zero" test "$rc" -ne 0
  check "$1: says why" said "$2"
  check "$1: the old version is still running" untouched
}
cp "$rel/checksums.txt" "$work/good"; cp "$rel/rune_linux_$arch.tar.gz" "$work/good.tgz"
truncate -s -1000 "$rel/rune_linux_$arch.tar.gz"; refuses "truncated tarball" "checksum mismatch"
mv "$work/good.tgz" "$rel/rune_linux_$arch.tar.gz"
rm "$rel/checksums.txt"; refuses "no checksums.txt" "can't be verified"
grep -v "rune_linux_$arch" "$work/good" > "$rel/checksums.txt"; refuses "not listed" "does not list"
mv "$work/good" "$rel/checksums.txt"
mkdir "$work/nosum"; ln -sf /usr/sbin/* /usr/bin/* "$work/nosum/"; rm "$work/nosum/sha256sum"
refuses "no sha256sum" "sha256sum is needed" "$work/nosum"

echo "--- upgrade-server.sh on a healthy host"
change_owners; run upgrade-server.sh --refresh-unit
check "exits zero" test "$rc" -eq 0
check "root owns the binaries and backups" roots "$dest"/{rune,runed,.rune.bak,.runed.bak}
check "installed the new build" test "$(sum /usr/local/bin/runed)" = "$(sum "$bins/runed")"
check "runed stays up" stays_up

check "the host is ready for rune upgrade" ready_for_upgrade

echo "--- upgrade-server.sh and rune upgrade don't work at the same time"
mkdir -p /run/systemd/system/runed-upgrade.service.d
printf '[Unit]\nConditionPathExists=\n[Service]\nExecStart=\nExecStart=/usr/bin/flock /var/lib/rune-upgrade/lock sleep 600\n' > /run/systemd/system/runed-upgrade.service.d/busy.conf
systemctl daemon-reload; systemctl start --no-block runed-upgrade.service; sleep 1
before=$(pid); bin=$(sum /usr/local/bin/runed); run upgrade-server.sh
check "exits non-zero" test "$rc" -ne 0
check "says why" said "is working on this host right now"
check "left runed running" test "$(pid)" = "$before"
systemctl stop runed-upgrade.service; rm -r /run/systemd/system/runed-upgrade.service.d; systemctl daemon-reload

echo "--- both scripts leave nothing to resume of an upgrade that was killed"
result=/run/runed-upgrade/result.json
for s in upgrade-server.sh install-server.sh; do
  mkdir -p /var/lib/rune-upgrade/work; echo '{}' > /var/lib/rune-upgrade/pending.json; rm -f "$result"
  run $s
  check "$s exits zero" test "$rc" -eq 0
  systemctl start runed-upgrade-resume.service; cat "$result" > "$out" 2>/dev/null
  check "$s: the resume reports no failed upgrade" not test -e "$result"
done

echo "--- upgrade-server.sh to a release without rune upgrade, and back"
mkdir -p /var/lib/rune-upgrade; echo '{}' > /var/lib/rune-upgrade/pending.json
use=$older run upgrade-server.sh
check "exits zero" test "$rc" -eq 0
check "removed the units" test -z "$(ls -d /etc/systemd/system/runed-upgrade* /etc/systemd/system/*.wants/runed-upgrade* /usr/local/lib/rune/* 2>/dev/null)"
check "dropped the unfinished upgrade" not test -e /var/lib/rune-upgrade/pending.json
run upgrade-server.sh
check "back: the host is ready for rune upgrade" ready_for_upgrade

echo "--- upgrade-server.sh on a Terraform-style unit: env file, root, no --config"
systemctl stop runed; echo 'RUNE_SERVER_GRPC_ADDRESS=:7999' > /etc/rune/runed.env
printf '[Service]\nEnvironmentFile=-/etc/rune/runed.env\nExecStart=/usr/local/bin/runed\nRestart=on-failure\nRestartSec=5s\n' > /etc/systemd/system/runed.service
systemctl daemon-reload; systemctl start runed; change_owners; rm "$dest/rune"; run upgrade-server.sh
check "exits zero" test "$rc" -eq 0
check "root owns the backups, with rune missing before" roots "$dest"/{rune,runed,.rune.bak,.runed.bak}
check "checked the env file's port" said "gRPC port 7999"

echo "--- upgrade-server.sh on a unit that wraps runed and uses a variable"
systemctl stop runed; sed -i 's#^ExecStart=.*#Environment=F=/etc/rune/runefile.toml\nExecStart=/bin/sh -c "/usr/local/bin/runed --config ${F} 2>\&1 | cat"#' /etc/systemd/system/runed.service
systemctl daemon-reload; systemctl start runed; sleep 3; run upgrade-server.sh
check "exits zero" test "$rc" -eq 0

echo "--- upgrade-server.sh finds a runefile passed as -config"
systemctl stop runed; mkdir -p /opt/elsewhere; mv "$runefile" /opt/elsewhere/r.toml
sed -i 's#^ExecStart=.*#ExecStart=/usr/local/bin/runed -config /opt/elsewhere/r.toml#' /etc/systemd/system/runed.service
systemctl daemon-reload; systemctl start runed; run upgrade-server.sh
check "exits zero" test "$rc" -eq 0

echo "--- both scripts find the runefile when a script starts runed"
wipe; run install-server.sh; rm "$runefile"; mkdir /opt/elsewhere
printf 'data_dir = "/var/lib/rune"\n[server]\ngrpc_address = ":7963"\n' > /opt/elsewhere/r.toml; chmod 644 /opt/elsewhere/r.toml
printf '#!/bin/sh\ncd /opt/elsewhere; exec /usr/local/bin/runed --config r.toml\n' > /opt/elsewhere/start; chmod 755 /opt/elsewhere/start
systemctl stop runed; sed -i 's#^ExecStart=.*#ExecStart=/opt/elsewhere/start#' /etc/systemd/system/runed.service
systemctl daemon-reload; systemctl start runed; sleep 3
for s in upgrade-server.sh install-server.sh; do
  run $s
  check "$s exits zero" test "$rc" -eq 0
  check "$s checked that runefile's port" said "gRPC port 7963"
done
systemctl stop runed; sed -i 's#^ExecStart=.*#ExecStart=/usr/local/bin/runed --config r.toml\nWorkingDirectory=/opt/elsewhere#' /etc/systemd/system/runed.service
for s in upgrade-server.sh install-server.sh; do
  systemctl stop runed; run $s
  check "$s finds a relative --config with runed stopped" said "gRPC port 7963"
done
check "wrote no second runefile" not test -e "$runefile"

echo "--- both scripts warn about a unit that can't create service VIPs"
wipe; run install-server.sh; sed -i 's/ CAP_NET_ADMIN//' /etc/systemd/system/runed.service; systemctl daemon-reload
for s in upgrade-server.sh install-server.sh; do
  run $s
  check "$s exits zero" test "$rc" -eq 0
  check "$s warns" said "VIPs won't work"
done

echo "--- upgrade-server.sh --refresh-unit on a unit from before AmbientCapabilities"
wipe; run install-server.sh; systemctl stop runed
sed -i '/Capabilit.*=/d' /etc/systemd/system/runed.service; systemctl daemon-reload
setcap cap_net_bind_service=+ep /usr/local/bin/runed; systemctl start runed
mkdir "$work/nosetcap"; printf '#!/bin/sh\nexit 1\n' > "$work/nosetcap/setcap"; chmod +x "$work/nosetcap/setcap"
PATH=$work/nosetcap:$PATH run upgrade-server.sh --refresh-unit
check "exits zero" test "$rc" -eq 0
check "runed can create service VIPs" has_net_admin
check "no warning about ports: the new unit grants them" not said "can't use ports below 1024"

echo "--- upgrade-server.sh gives runed a lost file capability back"
wipe; run install-server.sh; systemctl stop runed
sed -i '/Capabilit.*=/d' /etc/systemd/system/runed.service; systemctl daemon-reload
mkdir "$work/capmv"
printf '#!/bin/sh\ncase "$*" in *.runed.new*) getcap %s/.runed.new > %s/capmv/caps ;; esac\nexec /usr/bin/mv "$@"\n' "$dest" "$work" > "$work/capmv/mv"
chmod +x "$work/capmv/mv"
for use in "$version" "$broken"; do # also when it rolls back
  setcap -r /usr/local/bin/runed 2>/dev/null; PATH=$work/capmv:$PATH run upgrade-server.sh
  check "$use: runed got it before it was in place" grep -q cap_net_bind_service "$work/capmv/caps"
  check "$use: runed has it" quiet sh -c 'getcap /usr/local/bin/runed | grep cap_net_bind_service'
  check "$use: runed stays up" stays_up
done
unset use

echo "--- both scripts respect a unit that rules out ports below 1024"
wipe; run install-server.sh; systemctl stop runed
sed -i -e '/^Ambient/d' -e 's/^CapabilityBoundingSet=.*/CapabilityBoundingSet=CAP_CHOWN/' /etc/systemd/system/runed.service
sysctl -qw net.ipv4.ip_unprivileged_port_start=0; systemctl daemon-reload; systemctl start runed
run upgrade-server.sh; check "upgrade: exits zero" test "$rc" -eq 0
check "upgrade: runed stays up" stays_up
use=$broken run upgrade-server.sh; check "rollback: runed stays up" stays_up
run install-server.sh; check "install: exits zero" test "$rc" -eq 0
check "install: runed stays up" stays_up
sysctl -qw net.ipv4.ip_unprivileged_port_start=1024

echo "--- upgrade-server.sh --refresh-unit keeps a runefile.yaml host working"
wipe; run install-server.sh
systemctl stop runed; rm "$runefile"
printf 'data_dir: /var/lib/rune\nserver:\n  grpc_address: ":7863"\n  http_address: ":7861"\n' > /etc/rune/runefile.yaml
sed -i 's/ --config .*//' /etc/systemd/system/runed.service; systemctl daemon-reload; systemctl start runed
run upgrade-server.sh --refresh-unit
check "exits zero" test "$rc" -eq 0
check "unit points at runefile.yaml" grep -q -- '--config /etc/rune/runefile.yaml' /etc/systemd/system/runed.service

echo "--- upgrade-server.sh on a host whose runefile runed would not read"
mv /etc/rune/runefile.yaml /var/lib/rune/; before=$(pid); bin=$(sum /usr/local/bin/runed); run upgrade-server.sh
check "exits non-zero" test "$rc" -ne 0
check "left runed running" test "$(pid)" = "$before"
# As an old install-server.sh left it, its --config in a drop-in, and running.
wipe; run install-server.sh; mkdir -p /etc/systemd/system/runed.service.d
printf '[Service]\nExecStart=\nExecStart=/usr/local/bin/runed --config /etc/rune/runefile.toml\n' > /etc/systemd/system/runed.service.d/config.conf
systemctl daemon-reload; systemctl restart runed; sleep 1; rm "$runefile"
printf 'data_dir: /var/lib/rune\nserver:\n  grpc_address: ":7863"\n' > /var/lib/rune/runefile.yaml; chown rune /var/lib/rune/runefile.yaml
run upgrade-server.sh; follow_advice; run upgrade-server.sh
check "works after following its advice" test "$rc" -eq 0

echo "--- upgrade-server.sh on a host with no runefile"
rm /etc/rune/runefile.*; before=$(pid); run upgrade-server.sh
check "exits non-zero" test "$rc" -ne 0
check "says nothing was changed" said "Nothing was changed"
check "left runed running" test "$(pid)" = "$before"
fi

if part power-cut; then
echo "--- a power cut at any moment leaves complete binaries"
# It can undo or empty whatever was written since the last sync, so look at what
# is there at each one. The builds are told apart by a byte added to the old ones.
mkdir "$work/sync"
cat > "$work/sync/sync" <<EOF
#!/bin/sh
if [ "\$1" = --help ]; then [ -e "$work/sync/old-coreutils" ] || echo "  -f, --file-system"; exit; fi
runefile=" $runefile"; [ -e "$runefile" ] || runefile=""
want="-f $dest /etc/systemd/system\$runefile /var/lib/rune /var/lib/rune-upgrade"
[ ! -e "$work/sync/old-coreutils" ] || want=""
[ "\$*" = "\$want" ] || echo "called as: sync \$*" >> "$work/sync/log"
[ ! -e "$runefile" ] || grep -q '^email' "$runefile" || echo "incomplete runefile" >> "$work/sync/log"
is() {
  if [ ! -e "$dest/\$1" ]; then echo none
  elif cmp -s "$dest/\$1" "$work/new/\$2"; then echo new
  elif cmp -s "$dest/\$1" "$work/old/\$2"; then echo old
  else echo broken; fi
}
unit() {
  if [ ! -e "$unit\$1" ]; then echo none
  elif grep -q '^# older' "$unit\$1"; then echo old
  elif grep -q '^ExecStart' "$unit\$1"; then echo new
  else echo broken; fi
}
echo "\$(is rune rune) \$(is runed runed), backups \$(is .rune.bak rune) \$(is .runed.bak runed)," \
  "beside \$(is .rune.new rune) \$(is .runed.new runed), unit \$(unit) \$(unit .new), \$(pgrep -x runed > /dev/null && echo up || echo down)" >> "$work/sync/log"
EOF
chmod +x "$work/sync/sync"
synced() { # synced <name> <state at each sync...>
  local name=$1; shift
  printf '%s\n' "$@" > "$work/sync/want"
  check "$name" quiet diff "$work/sync/want" "$work/sync/log"
  cmp -s "$work/sync/want" "$work/sync/log" || diff "$work/sync/want" "$work/sync/log" | sed 's/^/       | /'
  rm -f "$work/sync/log"
}
mkdir "$work/new"; cp "$bins"/rune{,d} "$work/new/"
wipe; PATH=$work/sync:$PATH run install-server.sh
synced "install-server.sh on a new host" \
  "none none, backups none none, beside none none, unit none none, down" \
  "none none, backups none none, beside new new, unit none none, down" \
  "new new, backups none none, beside none none, unit none new, down" \
  "new new, backups none none, beside none none, unit new none, down" \
  "new new, backups none none, beside none none, unit new none, up"
old_build; touch "$work/sync/old-coreutils"; PATH=$work/sync:$PATH run install-server.sh; rm "$work/sync/old-coreutils"
synced "install-server.sh again, with a sync that has no -f" \
  "old old, backups none none, beside new new, unit old none, up" \
  "new new, backups none none, beside none none, unit old none, up" \
  "new new, backups none none, beside none none, unit old none, up"
old_build; PATH=$work/sync:$PATH run upgrade-server.sh --refresh-unit --no-keep-backup
synced "upgrade-server.sh" \
  "old old, backups none none, beside none none, unit old none, up" \
  "old old, backups old old, beside new new, unit old none, up" \
  "new new, backups old old, beside none none, unit old none, up" \
  "new new, backups old old, beside none none, unit old new, up" \
  "new new, backups old old, beside none none, unit new none, up" \
  "new new, backups old old, beside none none, unit new none, up"
cp "$work/brokenbins"/rune{,d} "$work/new/"
old_build; use=$broken_unit PATH=$work/sync:$PATH run upgrade-server.sh --refresh-unit
systemctl stop runed; sed -i '6,$s/, up$/, down/' "$work/sync/log" # it may be between two crashes
synced "upgrade-server.sh, rolling back" \
  "old old, backups none none, beside none none, unit old none, up" \
  "old old, backups old old, beside new new, unit old none, up" \
  "new new, backups old old, beside none none, unit old none, up" \
  "new new, backups old old, beside none none, unit old new, up" \
  "new new, backups old old, beside none none, unit new none, up" \
  "new new, backups old old, beside none none, unit new old, down" \
  "new new, backups old old, beside old none, unit old none, down" \
  "old new, backups old old, beside none old, unit old none, down" \
  "old old, backups old old, beside none none, unit old none, down"

echo "--- a write error stops both scripts before they change anything"
mkdir "$work/eio"
# Once the new files are beside the old ones. The backups don't reach the disk either.
cat > "$work/eio/sync" <<EOF
#!/bin/sh
[ "\$1" = -f ] && [ -e "$dest/.runed.new" ] || exec /usr/bin/sync "\$@"
for b in "$dest/.rune.bak" "$dest/.runed.bak"; do [ ! -e "\$b" ] || echo damaged > "\$b"; done
echo "sync: error syncing: Input/output error" >&2; exit 1
EOF
chmod +x "$work/eio/sync"; old_build; before=$(pid); inodes=$(stat -c %i "$dest"/rune{,d})
for s in install-server.sh upgrade-server.sh; do
  PATH=$work/eio:$PATH run $s
  check "$s exits non-zero" test "$rc" -ne 0
  check "$s shows it" said "ERROR: could not write everything to the disk: $dest"
  check "$s left the old files in place" is_old
  check "$s didn't touch them" test "$(stat -c %i "$dest"/rune{,d})" = "$inodes"
  check "$s left nothing beside them" no_leftovers
  check "$s didn't stop runed" test "$(pid)" = "$before"
done
run install-server.sh; PATH=$work/eio:$PATH run upgrade-server.sh
check "reinstalling the same version: exits non-zero" test "$rc" -ne 0
check "it left the files in place" eval 'cmp -s "$dest/rune" "$bins/rune" && cmp -s "$dest/runed" "$bins/runed"'

echo "--- upgrade-server.sh leaves runed alone if there is no room for its backup"
old_build; mkdir "$work/full"
cat > "$work/full/install" <<EOF
#!/bin/sh
case "\$*" in *"$dest/.runed.bak.new") echo half > "$dest/.runed.bak.new"; exit 1 ;; esac
exec /usr/bin/install "\$@"
EOF
chmod +x "$work/full/install"; before=$(pid); PATH=$work/full:$PATH run upgrade-server.sh
check "exits non-zero" test "$rc" -ne 0
check "runed is still the old one" cmp -s "$dest/runed" "$work/old/runed"
check "and still running" test "$(pid)" = "$before"

echo "--- upgrade-server.sh rolls back without room for copies, and says so if it can't"
mkdir "$work/stuck"
printf '#!/bin/sh\ncase "$*" in *".bak %s/"*.new) exit 1 ;; esac\nexec /usr/bin/install "$@"\n' "$dest" > "$work/stuck/install"
printf '#!/bin/sh\ncase "$*" in *.bak.new*) ;; *.rune.new*) exit 1 ;; *.bak*) [ ! -e %s/stuck/all ] || exit 1 ;; esac\nexec /usr/bin/mv "$@"\n' "$work" > "$work/stuck/mv"
chmod +x "$work/stuck"/*; before=$(pid)
PATH=$work/stuck:$PATH run upgrade-server.sh # fails with the new runed already in place
check "exits non-zero" test "$rc" -ne 0
check "put the old binaries back" eval 'cmp -s "$work/old/rune" "$dest/rune" && cmp -s "$work/old/runed" "$dest/runed"'
check "says so" said "Rolled back to previous state"
check "never stopped runed" test "$(pid)" = "$before"
touch "$work/stuck/all"; PATH=$work/stuck:$PATH run upgrade-server.sh
check "says that it failed, and where the backups are" said "The rollback failed. What is left of the previous version is in: $dest/.runed.bak $dest/.rune.bak"
check "doesn't claim it worked" not said "Rolled back to previous state"

echo "--- upgrade-server.sh, interrupted, puts the old version back"
while read -r signal status when command args; do
  old_build; before=$(pid)
  interrupt "$signal" "$command" "$args"
  check "$signal $when: exits with $status" test "$rc" -eq "$status"
  check "$signal $when: the old files are in place" is_old
  check "$signal $when: nothing is left beside them" no_leftovers
  if [ "$when" = waiting ]; then
    check "$signal $when: the old build runs again" stays_up
    check "$signal $when: and not the new one" cmp -s "/proc/$(pid)/exe" "$work/old/runed"
  else
    check "$signal $when: runed never stopped" test "$(pid)" = "$before"
  fi
done <<'EOF'
HUP 129 downloading curl *checksums.txt*
INT 130 writing sync *
INT 130 copying install *.runed.new*
HUP 129 swapping mv *.runed.new*
TERM 143 refreshing mv *.service.new*
INT 130 starting journalctl *--sync*
HUP 129 waiting sleep *
EOF
interrupt INT rm "*rune-upgrade/work*"
check "after the new runed is up: keeps it" cmp -s "/proc/$(pid)/exe" "$bins/runed"
check "and says to run it again" said "this script didn't finish. Run it again."
old_build; bash "$work/upgrade-server.sh" --version "$version" 2>&1 | sed '/Waiting for runed/q' > /dev/null
check "nobody reads its output any more once the new runed is up: keeps it" cmp -s "/proc/$(pid)/exe" "$bins/runed"

echo "--- upgrade-server.sh, without room for the new unit, puts the old version back"
old_build; before=$(pid)
printf '#!/bin/sh\ncase "$*" in *.service.new) echo half > %s.new; exit 1 ;; esac\nexec /usr/bin/cp "$@"\n' "$unit" > "$work/stuck/cp"
chmod +x "$work/stuck/cp"; rm "$work/stuck/install" "$work/stuck/mv"; PATH=$work/stuck:$PATH run upgrade-server.sh --refresh-unit
check "exits non-zero" test "$rc" -ne 0
check "the old files are in place" is_old
check "nothing is left beside them" no_leftovers
check "says so, and that runed kept running" said "Rolled back to previous state. runed kept running."
check "it did" test "$(pid)" = "$before"
fi

if part rollback; then
echo "--- upgrade-server.sh, after a run that was killed, still goes back to the version before it"
for after in "is still running" "was replaced by the new one, which crashes"; do
  old_build; use=$broken_unit interrupt KILL journalctl "*--sync*"
  check "the killed run left the new files" cmp -s "$dest/runed" "$work/brokenbins/runed"
  [ "$after" = "is still running" ] || { systemctl restart runed; sleep 3; }
  use=$broken_unit run upgrade-server.sh --refresh-unit
  check "the old runed $after: exits non-zero" test "$rc" -ne 0
  check "the old files are back" is_old
  check "the old build runs" stays_up
done
# "on" marks that the script is about to restart runed; what moves files after that is the rollback.
mkdir "$work/half"
printf '#!/bin/sh\ntouch "%s"\nexec "%s" "$@"\n' "$work/half/on" "$(command -v journalctl)" > "$work/half/journalctl"
half() { # half <what the fake mv does with the file $f in a rollback> <what the fake sleep does> [no room for copies then]
  rm -f "$work/half"/{on,mv,sleep,install}
  printf '#!/bin/sh\n[ ! -e %s ] || { for f in "$@"; do :; done; f=${f##*/}; %s; }\nexec /usr/bin/mv "$@"\n' "$work/half/on" "$1" > "$work/half/mv"
  [ -z "$2" ] || printf '#!/bin/sh\n%s\n' "$2" > "$work/half/sleep"
  [ -z "${3:-}" ] || printf '#!/bin/sh\n[ ! -e %s ] || case "$*" in *.new) exit 1 ;; esac\nexec /usr/bin/install "$@"\n' "$work/half/on" > "$work/half/install"
  chmod +x "$work/half"/*
  PATH=$work/half:$PATH run upgrade-server.sh --refresh-unit
}
killed_after() { echo "[ \$f != $1 ] || { /usr/bin/mv \"\$@\"; kill -KILL \$PPID; exit; }"; }
too_slow='/usr/bin/sleep 3; kill -TERM $PPID'
for v2 in crashes works; do
  for file in runed.service rune runed; do
    name="the new version $v2, and the rollback was killed after $file"
    old_build
    if [ "$v2" = crashes ]; then use=$broken_unit half "$(killed_after $file)" ""
    else half "$(killed_after $file)" "$too_slow"; fi
    check "$name: it was" test "$rc" -eq 137
    use=$broken_unit run upgrade-server.sh
    check "$name: the next one fails too" test "$rc" -ne 0
    check "the old files are back" is_old
    check "the old build runs" stays_up
  done
done
for case in runed.service rune "rune, without room for copies"; do
  old_build; use=$broken_unit half "[ \$f != ${case%%,*} ] || exit 1" "" "${case#"${case%%,*}"}"
  check "the rollback couldn't put back $case: says so" said "The rollback failed"
  check "but put runed back" cmp -s "$dest/runed" "$work/old/runed"
  use=$broken_unit run upgrade-server.sh
  check "the next one puts all of it back" is_old
  check "the old build runs" stays_up
done
mkdir "$work/cut"
cat > "$work/cut/install" <<EOF # kills the script in the middle of the backup of runed
#!/bin/sh
case "\$*" in *"$dest/.runed.bak"*) for f in "\$@"; do :; done; echo half > "\$f"; kill -KILL \$PPID; exit ;; esac
exec /usr/bin/install "\$@"
EOF
chmod +x "$work/cut/install"
old_build; use=$broken_unit half "[ \$f != rune ] || exit 1" "" "no room" # uses up the backup of runed
PATH=$work/cut:$PATH run upgrade-server.sh
check "the next one was killed while it backed up runed again" test "$rc" -eq 137
echo half > "$dest/.rune.bak.new"; use=$broken_unit run upgrade-server.sh
check "the one after that puts all of it back" is_old
check "nothing is left beside them" no_leftovers
check "the old build runs" stays_up
for skip in "" --skip-restart; do
  old_build; half "$(killed_after runed)" "$too_slow"
  use=$broken_unit interrupt HUP mv "*.runed.new*" $skip
  check "the next one fails before its restart, $skip: the old files are back" is_old
  if [ -n "$skip" ]; then
    check "it says that the new version still runs" said "runed still runs the version that failed"
    check "it does" cmp -s "/proc/$(pid)/exe" "$bins/runed"
  else
    check "the old build runs" stays_up
    check "and not the new one" cmp -s "/proc/$(pid)/exe" "$work/old/runed"
  fi
done
old_build; half "$(killed_after runed.service)" "$too_slow"; use=$next interrupt KILL rm "*/unfinished"
check "then another version works, and is killed before it forgets the rollback" cmp -s "/proc/$(pid)/exe" "$work/next/runed"
patience=60 use=$broken_unit run upgrade-server.sh
check "goes back to that version" cmp -s "$dest/runed" "$work/next/runed"
check "and it runs" stays_up
old_build; interrupt KILL journalctl "*--sync*"; systemctl restart runed; patience=60 use=$broken_unit run upgrade-server.sh
check "the new runed was started, and works: goes back to that one" cmp -s "$dest/runed" "$bins/runed"
check "and it runs" stays_up
fi

if part power-cut; then
echo "--- upgrade-server.sh goes back to the last version, not to an older backup"
old_build; systemctl stop runed; run upgrade-server.sh --skip-restart; systemctl start runed; sleep 2
systemctl stop runed; use=$next run upgrade-server.sh --skip-restart; systemctl start runed; sleep 2
systemctl stop runed; use=$broken_unit run upgrade-server.sh
check "twice with --skip-restart, while runed was stopped" cmp -s "$dest/runed" "$work/next/runed"
check "it runs" stays_up
old_build; run upgrade-server.sh --skip-restart; use=$broken_unit run upgrade-server.sh
check "with --skip-restart, and not restarted: to the one that still ran" cmp -s "$dest/runed" "$work/old/runed"
check "it runs" stays_up
old_build; use=$next run upgrade-server.sh --refresh-unit --skip-restart; systemctl restart runed; sleep 2
cp "$unit" "$work/next/unit"; run install-server.sh; systemctl stop runed; use=$broken_unit run upgrade-server.sh
check "after install-server.sh: to what that installed" cmp -s "$dest/runed" "$bins/runed"
check "and the unit stays the new one" cmp -s "$unit" "$work/next/unit"
check "it runs" stays_up

echo "--- upgrade-server.sh puts everything back even if the disk reports errors"
old_build
cat > "$work/eio/sync" <<EOF
#!/bin/sh
grep -q '^# older' "$unit" || touch "$work/eio/failing" # from then on
[ "\$1" != -f ] || [ ! -e "$work/eio/failing" ] || exit 1
exec /usr/bin/sync "\$@"
EOF
PATH=$work/eio:$PATH run upgrade-server.sh --refresh-unit
check "exits non-zero" test "$rc" -ne 0
check "it failed after the new unit was in place" said "Installed refreshed unit"
check "the old files are back" is_old
check "says so" said "Rolled back to previous state"

echo "--- upgrade-server.sh repairs a host with empty files, and keeps their backups"
empty() { # as a power cut could leave them
  systemctl stop runed; for b in "$@"; do : > "$b"; done; systemctl daemon-reload
}
old_build; cp "$work/old/rune" "$dest/.rune.bak"; cp "$work/old/runed" "$dest/.runed.bak"; cp "$unit" "$work/old/unit"; cp "$unit" "$unit.bak"
empty "$dest/rune" "$dest/runed" "$unit"; run upgrade-server.sh --refresh-unit
check "exits zero" test "$rc" -eq 0
check "runed stays up" stays_up
check "the backups are the old files" eval 'cmp -s "$work/old/rune" "$dest/.rune.bak" && cmp -s "$work/old/runed" "$dest/.runed.bak" && cmp -s "$work/old/unit" "$unit.bak"'
empty "$dest"/{rune,runed,.rune.bak,.runed.bak}; use=$silent run upgrade-server.sh
check "doesn't restore an empty backup" test -s "$dest/runed" -a -s "$dest/rune"
old_build; cp "$work/old/rune" "$dest/.rune.bak"; cp "$work/old/runed" "$dest/.runed.bak"; empty "$dest/rune" "$dest/runed"
mkdir "$work/noroom"; printf '#!/bin/sh\ncase "$*" in *.new) exit 1 ;; esac\nexec /usr/bin/install "$@"\n' > "$work/noroom/install"
chmod +x "$work/noroom/install"; PATH=$work/noroom:$PATH run upgrade-server.sh
check "no room for the new files: exits non-zero" test "$rc" -ne 0
check "it puts the backups back" eval 'cmp -s "$work/old/rune" "$dest/rune" && cmp -s "$work/old/runed" "$dest/runed"'
fi

if part upgrade; then
echo "--- upgrade-server.sh rolls back a build that crash-loops"
wipe; run install-server.sh; change_owners
# Change the backups too, once the broken build is in, to see what a rollback sets.
{ for _ in $(seq 150); do cmp -s "$work/broken-runed" "$dest/runed" && break; sleep 0.2; done; roots "$dest"/.rune{,d}.bak && touch "$work/backed-up"; change_owner "$dest"/.rune{,d}.bak; } &
use=$broken run upgrade-server.sh; wait
check "exits non-zero" test "$rc" -ne 0
check "shows the build's error" said "ERR this build is broken"
check "does not claim success" not grep -q 'Upgrade to .* complete' "$out"
check "put the old build back" test "$(sum /usr/local/bin/runed)" = "$(sum "$bins/runed")"
check "says to check on runed" said "Rolled back to previous state. Check that runed is up: systemctl status runed --no-pager"
check "root owned the backups" test -e "$work/backed-up"
check "root owns what it put back" roots "$dest"/{rune,runed}
check "runed stays up" stays_up
fi

if part install; then
echo "--- runed's unit can format and mount a cloud disk"
# The drivers' own code, run with the unit's user, groups and capabilities, on
# a device that is root:disk 0660 like a cloud disk. Built by CI next to the
# binaries: go test -c -o bin/dovolume.test ./pkg/storage/driver/dovolume, and
# the same for ./pkg/storage/driver/blockfs.
as_runed() { # as_runed <supplementary groups> <device> <command...>
  local groups=$1 dev=$2; shift 2
  systemd-run --quiet --wait --pipe --collect -p User=rune -p Group=rune -p "SupplementaryGroups=$groups" \
    -p "AmbientCapabilities=$(systemctl show -p AmbientCapabilities --value runed)" \
    -p "CapabilityBoundingSet=$(systemctl show -p CapabilityBoundingSet --value runed)" \
    -E RUNE_TEST_BLOCK_DEVICE="$dev" -E RUNE_TEST_MOUNT_DIR="$work/mnt" "$@"
}
mounts_disk() { # mounts_disk <supplementary groups>
  as_runed "$1" "$disk" "$work/dovolume.test" -test.run TestDevice_MountWithTheServiceRights -test.v > "$out" 2>&1 && said "--- PASS"
}
blank_disk() { # a new root:disk 0660 loop device in $disk
  truncate -s 64M "$work/disk.img"; disk=$(losetup -f --show "$work/disk.img")
  chown root:disk "$disk"; chmod 0660 "$disk"
}
owned_as_before() { test "$(stat -c %U:%G:%a "$disk")" = root:disk:660; }
wipe; run install-server.sh
groups=$(systemctl show -p SupplementaryGroups --value runed)
check "the unit gives runed no disk group" not grep -qw disk <<< "$groups"
cp "$bins/dovolume.test" "$bins/blockfs.test" "$work/" && chmod 0755 "$work" "$work"/{dovolume,blockfs}.test
mkdir -p "$work/mnt" && chown rune:rune "$work/mnt"
blank_disk
check "it formats and mounts a blank disk, and mounts it again" mounts_disk "$groups"
check "the disk is root's again" owned_as_before
check "with the disk group, as the workaround gave it, it still can" mounts_disk "$groups disk"
losetup -d "$disk"; rm -f "$work/disk.img"
blank_disk
check "it formats a disk whose owner is set back between two opens" eval 'as_runed "$groups" "$disk" "$work/blockfs.test" -test.run TestDevice_OwnerSetBack -test.v > "$out" 2>&1 && said "--- PASS"'
check "and gives that one back too" owned_as_before
losetup -d "$disk"; rm -f "$work/disk.img"
fi

wipe; rm -rf "$work"
echo "=== $pass passed, $fail failed"
[ "$fail" -eq 0 ]
