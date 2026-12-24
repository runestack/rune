#!/usr/bin/env bash
set -euo pipefail

# Rune Complete Server Installer
# - Installs Docker (Ubuntu/Debian/Amazon Linux)
# - Creates rune user and directories
# - Installs rune/runed (from release or source)
# - Installs and enables systemd unit
# - Complete server environment setup

RUNE_USER="rune"
RUNE_GROUP="rune"
DATA_DIR="/var/lib/rune"
BIN_DIR="/usr/local/bin"
GRPC_PORT=7863
HTTP_PORT=7861
RUNE_VERSION=""
FROM_SOURCE=false
BRANCH="dev"
SKIP_DOCKER=false
EDGE=false
ACME_EMAIL=""
CLUSTER_CIDR="10.96.0.0/16"
RUNEFILE=""
RUNEFILE_FLAGS=""
NEW_CLUSTER=false # runed had no store before this run, so nobody can log in yet

log() { echo "[install-server] $*"; }
die() { echo "[install-server] ERROR: $*" >&2; exit 1; }

usage() {
  cat <<USAGE
Usage: install-server.sh [--version vX.Y.Z | --from-source [--branch NAME]] [--grpc-port N] [--http-port N]
                         [--skip-docker] [--edge] [--acme-email EMAIL] [--cluster-cidr CIDR]
Options:
  --version vX.Y.Z      Release to install (default: the latest)
  --from-source         Build from source instead of installing a release
  --branch NAME         Git branch to build from source (default: dev)
  --grpc-port N         gRPC port (default: 7863)
  --http-port N         HTTP port (default: 7861)
  --skip-docker         Skip Docker installation (assume already installed)
  --edge                Configure as edge node: sets node.role=edge in runefile.toml,
                        so runed serves the ingress on :80/:443
  --acme-email EMAIL    ACME / Let's Encrypt contact email (writes [acme].email)
  --cluster-cidr CIDR   Cluster CIDR for the networking layer (default: 10.96.0.0/16)
  -h, --help            Show help

The ports, --edge, --acme-email and --cluster-cidr only shape a new runefile;
an existing one is left untouched.

This installs the whole server, Docker included. For the CLI only:
  curl -fsSL https://install-cli.runestack.io | sh

Example (edge node with ACME):
  curl -fsSL https://install.runestack.io | sudo sh -s -- --edge --acme-email you@example.com
USAGE
}

arch_normalize() {
  local m; m=$(uname -m)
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

detect_os() {
  . /etc/os-release || true
  case "${ID:-}" in
    ubuntu) echo ubuntu ;;
    debian) echo debian ;;
    amzn|al2023) echo amazon ;;
    rhel|centos) echo rhel ;;
    *) log "Unknown distro (${ID:-}); attempting Ubuntu-like path"; echo ubuntu ;;
  esac
}

install_docker() {
  if [ "$SKIP_DOCKER" = true ]; then
    log "Skipping Docker installation (--skip-docker flag used)"
    return
  fi

  if command -v docker >/dev/null 2>&1; then
    log "Docker already installed"
    return
  fi

  local os; os=$(detect_os)
  log "Installing Docker on $os"
  
  if [ "$os" = "amazon" ] || [ "$os" = "rhel" ]; then
    if command -v dnf >/dev/null 2>&1; then
      dnf update -y || true
      dnf install -y docker git make gcc openssl || dnf groupinstall -y "Development Tools"
    else
      yum update -y || true
      yum install -y docker git make gcc openssl || yum groupinstall -y "Development Tools"
    fi
    systemctl enable --now docker
    
    # Add common cloud users to docker group
    for user in ec2-user ubuntu admin; do
      if id -u "$user" >/dev/null 2>&1; then
        usermod -aG docker "$user" || true
      fi
    done
  else
    # Ubuntu/Debian
    apt-get update -y
    apt-get install -y ca-certificates curl gnupg lsb-release git build-essential make openssl
    
    # Import Docker's official GPG key
    if [ ! -f /usr/share/keyrings/docker.gpg ]; then
      curl -fsSL https://download.docker.com/linux/$os/gpg | gpg --dearmor -o /usr/share/keyrings/docker.gpg
    fi
    
    # Determine codename per distro
    if [ "$os" = "ubuntu" ]; then
      CODENAME=$(. /etc/os-release && echo "${UBUNTU_CODENAME:-jammy}")
      DIST="ubuntu"
    else
      CODENAME=$(. /etc/os-release && echo "$VERSION_CODENAME")
      DIST="debian"
    fi
    
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/docker.gpg] https://download.docker.com/linux/$DIST $CODENAME stable" > /etc/apt/sources.list.d/docker.list
    apt-get update -y
    apt-get install -y docker-ce docker-ce-cli containerd.io
    systemctl enable --now docker
    
    # Add common cloud users to docker group
    for user in ubuntu admin debian; do
      if id -u "$user" >/dev/null 2>&1; then
        usermod -aG docker "$user" || true
      fi
    done
  fi
  
  log "Docker installation completed"
}

ensure_user() {
  if ! id -u "$RUNE_USER" >/dev/null 2>&1; then
    useradd --system --home "$DATA_DIR" --shell /usr/sbin/nologin "$RUNE_USER"
  fi
  
  mkdir -p "$DATA_DIR"
  # runed's own files, by name: the rest are volumes, which belong to the
  # services using them. A live runed may remove one meanwhile, hence "|| true".
  chown "$RUNE_USER:" "$DATA_DIR"
  local own
  for own in store kek.b64 tls node-identity.json observe observe-spool.jsonl .rune; do
    if [ -e "$DATA_DIR/$own" ]; then chown -Rh "$RUNE_USER:" "$DATA_DIR/$own" || true; fi
  done
  # The folders volumes are created in, if root made them, but no volume: older
  # versions mounted disks directly in mounts/. find, not a glob: rune could make
  # one of these a link to /etc. Its -execdir refuses a PATH with relative entries.
  PATH=/usr/sbin:/usr/bin:/sbin:/bin find "$DATA_DIR/volumes" "$DATA_DIR/mounts" -maxdepth 1 -user root \
    \( -type d -o -name .parked.json \) ! \( -path "$DATA_DIR/mounts/*" -execdir mountpoint -q {} \; \) \
    -execdir chown -h "$RUNE_USER:" {} + 2>/dev/null || true
  
  # Add rune user to docker group if Docker is installed
  if command -v docker >/dev/null 2>&1 && getent group docker >/dev/null 2>&1; then
    usermod -aG docker "$RUNE_USER" || true
  fi
}

# resolve_latest prints the newest release tag, prereleases included: every
# release so far is one, so GitHub's releases/latest has nothing to return.
resolve_latest() {
  local tag
  tag=$(curl -fsSL "https://api.github.com/repos/runestack/rune/releases?per_page=1" 2>/dev/null |
    sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1) || true
  [ -n "$tag" ] || die "could not resolve the latest release (GitHub API unreachable or rate-limited). Pass --version vX.Y.Z."
  echo "$tag"
}

# place_binaries installs rune and runed from directory $1. root owns them, and
# the backups upgrade-server.sh keeps beside them.
place_binaries() {
  local bak
  replace_binaries "$1/rune" "$1/runed" || die "could not write rune and runed to $BIN_DIR"
  for bak in "$BIN_DIR/.rune.bak" "$BIN_DIR/.runed.bak"; do
    if [ -f "$bak" ]; then chown 0:0 "$bak"; chmod 0755 "$bak"; fi
  done
}

install_from_release() {
  TMP=$(mktemp -d)
  trap 'rm -rf "$TMP"' EXIT
  fetch_release "$TMP"
  tar -C "$TMP" -xzf "$TMP/rune.tgz" rune runed
  place_binaries "$TMP"
  rm -rf "$TMP"
  log "Installed Rune binaries from release ${RUNE_VERSION}"
}

install_from_source() {
  # sudo's PATH usually leaves out /usr/local/go, so look before installing.
  if ! command -v go >/dev/null 2>&1 && [ -x /usr/local/go/bin/go ]; then
    export PATH="/usr/local/go/bin:$PATH"
  fi
  if ! command -v go >/dev/null 2>&1; then
    install_go
  fi
  
  # Ensure module cache env in non-interactive root shells
  if [ -z "${HOME:-}" ]; then
    export HOME=/root
  fi
  export GOPATH="${GOPATH:-$HOME/go}"
  export GOMODCACHE="${GOMODCACHE:-$GOPATH/pkg/mod}"
  go env -w GOPATH="$GOPATH" >/dev/null 2>&1 || true
  go env -w GOMODCACHE="$GOMODCACHE" >/dev/null 2>&1 || true
  
  log "Building Rune from source (branch: $BRANCH)"
  local src=/opt/rune
  rm -rf "$src" && git clone --branch "$BRANCH" --single-branch https://github.com/runestack/rune.git "$src"
  (cd "$src" && make build)
  place_binaries "$src/bin"
  rm -rf "$src"
  log "Built and installed Rune binaries from source"
}

install_go() {
  local version="1.22.5"
  local arch tmp
  
  log "Installing Go ${version}"
  
  arch=$(arch_normalize)
  tmp=$(mktemp -d)
  
  # Download Go
  local url="https://go.dev/dl/go${version}.linux-${arch}.tar.gz"
  log "Downloading Go ${version} from $url"
  
  if ! curl -fsSL -o "$tmp/go.tgz" "$url"; then
    # Fallback to amd64 if specific arch fails
    url="https://go.dev/dl/go${version}.linux-amd64.tar.gz"
    log "Falling back to amd64: $url"
    if ! curl -fsSL -o "$tmp/go.tgz" "$url"; then
      die "Failed to download Go ${version}"
    fi
  fi
  
  # Extract to /usr/local
  tar -C /usr/local -xzf "$tmp/go.tgz"
  
  # Add Go to PATH for current session
  export PATH="/usr/local/go/bin:$PATH"
  
  # Add Go to PATH permanently for server installations
  echo 'export PATH=/usr/local/go/bin:$PATH' >> /etc/profile
  echo 'export PATH=/usr/local/go/bin:$PATH' >> /etc/bash.bashrc
  
  # Verify installation
  if ! /usr/local/go/bin/go version >/dev/null 2>&1; then
    die "Go installation failed"
  fi
  
  log "Go ${version} installed successfully"
  rm -rf "$tmp"
}

setup_cli_access() {
  # Detect a primary non-system user (prefer common cloud users, then first UID >= 1000)
  TARGET_USER=""
  for candidate in admin ubuntu ec2-user debian; do
    if id -u "$candidate" >/dev/null 2>&1; then
      TARGET_USER="$candidate"
      break
    fi
  done
  
  if [ -z "$TARGET_USER" ]; then
    TARGET_USER=$(awk -F: '$3>=1000 && $1!="nobody" {print $1; exit}' /etc/passwd || true)
  fi
  
  if [ -n "$TARGET_USER" ]; then
    TARGET_HOME=$(getent passwd "$TARGET_USER" | cut -d: -f6)
    CLI_CONFIG_PATH="${DATA_DIR}/.rune/config.yaml"
    
    if [ -f "$CLI_CONFIG_PATH" ]; then
      mkdir -p "$TARGET_HOME/.rune"
      cp "$CLI_CONFIG_PATH" "$TARGET_HOME/.rune/config.yaml"
      chown -R "$TARGET_USER":"$TARGET_USER" "$TARGET_HOME/.rune"
      chmod 700 "$TARGET_HOME/.rune"
      chmod 600 "$TARGET_HOME/.rune/config.yaml"
      log "✅ Copied CLI config to $TARGET_HOME/.rune/config.yaml for user $TARGET_USER"
      log "   User can now run: rune status"
    fi
  fi
}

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

# require_free_ports dies if something else has a port that a new runefile will
# name. With an existing one, the ports may be set elsewhere.
require_free_ports() {
  local ports="$HTTP_PORT $GRPC_PORT" port who addresses
  [ -z "$RUNEFILE" ] || return 0
  [ "$EDGE" != true ] || ports="$ports 80 443"
  # Without TLS, HTTP stays on 127.0.0.1. The others take every address.
  addresses=" (127\.0\.0\.1|0\.0\.0\.0|\*):$HTTP_PORT "
  for port in $ports; do
    who=$(holder t "$port" "$addresses")
    addresses=""
    case "$who" in
      ""|"runed "*) ;;
      *) die "port $port is already in use by $who, and runed needs it. Nothing was installed." ;;
    esac
  done
}

# write_runefile writes a default runefile if there is none: runed exits
# without one.
write_runefile() {
  if [ -n "$RUNEFILE" ]; then
    log "Existing runefile found at $RUNEFILE; leaving untouched"
    if [ -n "$RUNEFILE_FLAGS" ]; then
      log "⚠️  Ignored, because they only shape a new runefile:$RUNEFILE_FLAGS. Edit $RUNEFILE and restart runed instead."
    fi
    return
  fi

  # "worker" is what Terraform and the docs call a node without the ingress.
  local role="worker"
  [ "$EDGE" = true ] && role="edge"

  RUNEFILE=/etc/rune/runefile.toml
  install -d -m 0755 /etc/rune # runed reads it as the rune user
  cat > "$RUNEFILE.new" <<EOF || die "could not write $RUNEFILE"
data_dir = "$DATA_DIR"

[server]
grpc_address = ":$GRPC_PORT"
http_address = ":$HTTP_PORT"

[log]
level = "info"
format = "text"

[networking]
cluster_cidr = "$CLUSTER_CIDR"

[telemetry]
metrics_addr = "127.0.0.1:9100"

[node]
role = "$role"

[acme]
email = "${ACME_EMAIL}"
EOF
  chown "$RUNE_USER":"$RUNE_GROUP" "$RUNEFILE.new" 2>/dev/null || true
  chmod 0640 "$RUNEFILE.new"
  into_place "$RUNEFILE"
  log "Wrote $RUNEFILE (role=$role, cluster_cidr=$CLUSTER_CIDR${ACME_EMAIL:+, acme_email=$ACME_EMAIL})"
}

warn_if_no_vips() {
  case "$(systemctl show -p User runed | cut -d= -f2)" in ''|root) return 0 ;; esac
  systemctl show -p AmbientCapabilities runed | grep cap_net_admin >/dev/null ||
    log "⚠️  Your runed unit doesn't grant CAP_NET_ADMIN, so service VIPs won't work. 'runed print-systemd' prints the current unit."
}

# ours_without_caps: the unit is, byte for byte, one an installer wrote before
# it granted capabilities. runed can't run under those, so they are replaced;
# one that someone edited, or changed with a drop-in, is not.
ours_without_caps() {
  [ -z "$(systemctl show -p DropInPaths runed | cut -d= -f2)" ] || return 1
  case "$(sha256sum "$1" | cut -c 1-12)" in
    410380b78b02) ;; # from install.sh
    c040e05fa768) ;; # from install-server.sh
    *) return 1 ;;
  esac
}

install_systemd() {
  local unit=/etc/systemd/system/runed.service
  # Older versions of this script could leave an empty unit after a power cut.
  if [ -s "$unit" ] && ! ours_without_caps "$unit"; then
    log "Systemd unit exists: $unit"
  else
    log "Installing systemd unit: $unit"
    cat >"$unit.new" <<UNIT || die "could not write $unit"
[Unit]
Description=Rune Server
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=simple
User=${RUNE_USER}
Group=${RUNE_GROUP}
# Grants access to /var/run/docker.sock without putting docker as
# the primary group of the rune user. Required for the Docker runner.
SupplementaryGroups=docker
# Ensure non-interactive stdin under systemd
StandardInput=null
# --config makes the runefile path visible in 'systemctl status runed'.
# The file is required: runed exits if it is missing.
ExecStart=/usr/local/bin/runed --config ${RUNEFILE}
Restart=on-failure
RestartSec=5
LimitNOFILE=65536
# Capabilities the agent needs while running as the rune user:
#   - CAP_NET_BIND_SERVICE — bind :80 / :443 for the ingress.
#   - CAP_SYS_ADMIN        — mount(2) for cloud block-device drivers
#     (do-volume + future) which attach a device and mount it under
#     /var/lib/rune/mounts/. Without it, /bin/mount fails with
#     "must be superuser to use mount" and every cloud volume gets
#     stuck post-Attach.
#   - CAP_NET_ADMIN        — netlink AddrAdd to host each service's
#     cluster VIP as a /32 on loopback (dataplane). Without it VIP
#     listeners cannot bind and service-to-service traffic has no path.
AmbientCapabilities=CAP_NET_BIND_SERVICE CAP_SYS_ADMIN CAP_CHOWN CAP_FOWNER CAP_NET_ADMIN
CapabilityBoundingSet=CAP_NET_BIND_SERVICE CAP_SYS_ADMIN CAP_CHOWN CAP_FOWNER CAP_NET_ADMIN

[Install]
WantedBy=multi-user.target
UNIT
    into_place "$unit"
  fi

  # SupplementaryGroups=docker is baked into the canonical unit
  # above; no drop-in override is needed.


  systemctl daemon-reload
  set_file_caps /usr/local/bin/runed
  warn_if_no_vips
  systemctl enable runed
  start_runed
  log "Systemd service installed and enabled"
}

verify_installation() {
  log "Verifying installation..."
  
  # Check binaries
  if command -v rune >/dev/null 2>&1 && command -v runed >/dev/null 2>&1; then
    log "✅ Rune binaries installed successfully"
    rune --version
    runed --version
  else
    die "❌ Rune binaries not found in PATH"
  fi
  
  require_runed_up

  # Check Docker
  if command -v docker >/dev/null 2>&1; then
    log "✅ Docker is installed"
    docker --version
  else
    log "⚠️  Docker is not installed"
  fi
  
}

check_port() { # check_port <flag> <value>
  case "$2" in
    '' | 0* | *[!0-9]* | ??????*) ;;
    *) if [ "$2" -le 65535 ]; then return; fi ;;
  esac
  die "$1 takes a port from 1 to 65535, such as 7863"
}

main() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) RUNE_VERSION="$2"; shift 2 ;;
      --from-source) FROM_SOURCE=true; shift ;;
      --branch) BRANCH="$2"; shift 2 ;;
      --grpc-port) RUNEFILE_FLAGS="$RUNEFILE_FLAGS --grpc-port"; GRPC_PORT="$2"; shift 2 ;;
      --http-port) RUNEFILE_FLAGS="$RUNEFILE_FLAGS --http-port"; HTTP_PORT="$2"; shift 2 ;;
      --skip-docker) SKIP_DOCKER=true; shift ;;
      --edge) RUNEFILE_FLAGS="$RUNEFILE_FLAGS --edge"; EDGE=true; shift ;;
      --acme-email) RUNEFILE_FLAGS="$RUNEFILE_FLAGS --acme-email"; ACME_EMAIL="$2"; shift 2 ;;
      --cluster-cidr) RUNEFILE_FLAGS="$RUNEFILE_FLAGS --cluster-cidr"; CLUSTER_CIDR="$2"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) die "Unknown argument: $1" ;;
    esac
  done

  check_port --grpc-port "$GRPC_PORT"
  check_port --http-port "$HTTP_PORT"

  log "Starting Rune Complete Server Installation..."
  ensure_root
  lock_out_upgrade
  [ -e "$DATA_DIR/store" ] || NEW_CLUSTER=true
  # First: these two can refuse, and must leave the host alone.
  find_runefile
  require_free_ports
  install_docker
  ensure_user
  write_runefile

  if [ "$FROM_SOURCE" = true ]; then
    install_from_source
  else
    [ -n "$RUNE_VERSION" ] || RUNE_VERSION=$(resolve_latest)
    install_from_release
  fi

  install_systemd
  verify_installation
  install_upgrader /usr/local/bin/runed
  to_disk

  # Set up CLI access for primary users
  setup_cli_access

  log "🎉 Rune Complete Server Installation completed successfully!"
  log "Check service status with: systemctl status runed --no-pager"
  log "View logs with: journalctl -u runed -f"
  log "Configure it in: $RUNEFILE"
  if [ "$NEW_CLUSTER" = true ]; then
    print_login
  fi
}

# print_login prints how to log in. Commands only: the token goes into a file
# that only its user can read.
print_login() {
  local port server=""
  # Steps for TLS would need the certificate pinned first, which bootstrap
  # can't do; runed says at startup whether it serves TLS.
  if runed_log -o cat 2>/dev/null | grep -F "TLS enabled for gRPC" >/dev/null; then
    log "runed serves gRPC over TLS, so logging in starts with trusting its certificate: see https://docs.runestack.io/operations/security#tls"
    return 0
  fi
  port=$(grpc_port "$(systemctl show -p MainPID --value runed)" 2>/dev/null)
  port=${port:-$GRPC_PORT}
  # grpc:// keeps it plaintext even for a user whose CLI context asks for TLS
  # elsewhere. A release's CLI from before bootstrap took --api-server reaches
  # the current context, or 7863 without one.
  # Not grep -q: it stops reading, and the CLI could die of SIGPIPE under pipefail.
  if /usr/local/bin/rune admin bootstrap --help 2>/dev/null | grep -e --api-server >/dev/null; then
    server=" --api-server grpc://localhost:$port"
  fi
  log "To log in, run this as the user who will use rune:"
  echo "  mkdir -p -m 700 ~/.rune"
  echo "  rune admin bootstrap$server --out-file ~/.rune/token"
  echo "  rune login local --server localhost:$port --token-file ~/.rune/token"
}

main "$@"
