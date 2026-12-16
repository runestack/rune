#!/bin/sh
set -eu

# Rune server installer — the script behind
#   curl -fsSL https://install.runestack.io | sudo sh
# - Installs Docker (if missing)
# - Creates the rune user and directories
# - Installs rune/runed (latest release by default; --version to pin)
# - Installs and enables the systemd unit
# Building from source is opt-in (--from-source). Requires root.

REPO="runestack/rune"
RUNE_USER="rune"
RUNE_GROUP="rune"
DATA_DIR="/var/lib/rune"
GRPC_PORT=7863
HTTP_PORT=7861
RUNE_VERSION=""
FROM_SOURCE=false
BRANCH="master"

log() { echo "[install] $*"; }
die() { echo "[install] ERROR: $*" >&2; exit 1; }

# resolve_latest returns the newest release tag (currently includes prereleases
# — every release today is v0.0.1-dev.*, so releases/latest 404s).
# TODO(stable): switch to the releases/latest endpoint once a stable tag exists.
resolve_latest() {
  tag=$(curl -fsSL "https://api.github.com/repos/$REPO/releases?per_page=1" 2>/dev/null \
    | grep -m1 '"tag_name"' \
    | sed -E 's/.*"tag_name"[[:space:]]*:[[:space:]]*"([^"]+)".*/\1/')
  [ -n "$tag" ] || die "could not resolve the latest release (GitHub API unreachable or rate-limited). Pass --version vX.Y.Z."
  echo "$tag"
}

# sha256 prints the hex digest of a file, or "" if no tool is available.
sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | awk '{print $1}'
  else echo ""; fi
}

usage() {
  cat <<USAGE
Usage: $0 [--version vX.Y.Z | --from-source] [--branch NAME] [--grpc-port N] [--http-port N]
Options:
  --version vX.Y.Z   Install from GitHub release tag (preferred)
  --from-source      Build from source if no release is specified
  --branch NAME      Git branch to clone when building from source (default: master)
  --grpc-port N      gRPC port (default: 7863)
  --http-port N      HTTP port (default: 7861)
  -h, --help         Show help

This installer sets up the full Rune server stack (API, Agent, CLI) and requires root.
  curl -fsSL https://install.runestack.io | sudo sh
For the CLI only (no root, no server), use: curl -fsSL https://get.runestack.io | sh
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
  if [ "$(id -u)" -ne 0 ]; then
    die "the server installer must run as root — pipe into sudo, e.g.:
  curl -fsSL https://install.runestack.io | sudo sh
(to install just the CLI without root, use https://get.runestack.io instead)"
  fi
}

detect_os() {
  . /etc/os-release || true
  case "${ID:-}" in
    ubuntu) echo ubuntu ;;
    amzn|al2023) echo amazon ;;
    *) log "Unknown distro (${ID:-}); attempting Ubuntu-like path"; echo ubuntu ;;
  esac
}

install_docker() {
  local os; os=$(detect_os)
  if command -v docker >/dev/null 2>&1; then
    log "Docker already installed"
    return
  fi
  log "Installing Docker on $os"
  if [ "$os" = "amazon" ]; then
    if command -v dnf >/dev/null 2>&1; then
      dnf update -y || true
      dnf install -y docker
    else
      yum update -y || true
      yum install -y docker
    fi
    systemctl enable --now docker
  else
    apt-get update -y
    apt-get install -y ca-certificates curl gnupg lsb-release
    curl -fsSL https://download.docker.com/linux/ubuntu/gpg | gpg --dearmor -o /usr/share/keyrings/docker.gpg
    echo "deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu $(. /etc/os-release && echo $UBUNTU_CODENAME) stable" > /etc/apt/sources.list.d/docker.list
    apt-get update -y
    apt-get install -y docker-ce docker-ce-cli containerd.io
    systemctl enable --now docker
  fi
}

ensure_user() {
  if ! id -u "$RUNE_USER" >/dev/null 2>&1; then
    useradd --system --home "$DATA_DIR" --shell /usr/sbin/nologin "$RUNE_USER"
  fi
  mkdir -p "$DATA_DIR"
  chown -R "$RUNE_USER":"$RUNE_GROUP" "$DATA_DIR" || chown -R "$RUNE_USER":"$RUNE_USER" "$DATA_DIR" || true
}

install_from_release() {
  local arch asset url tmp have want
  arch=$(arch_normalize)
  asset="rune_linux_${arch}.tar.gz"
  tmp=$(mktemp -d)
  url="https://github.com/${REPO}/releases/download/${RUNE_VERSION}/${asset}"
  log "Downloading $asset (${RUNE_VERSION})"
  curl -fsSL -o "$tmp/$asset" "$url" || { rm -rf "$tmp"; die "download failed: $url"; }

  # Verify against the release checksums.txt (best-effort; a real mismatch aborts).
  if curl -fsSL -o "$tmp/checksums.txt" "https://github.com/${REPO}/releases/download/${RUNE_VERSION}/checksums.txt" 2>/dev/null; then
    have=$(sha256 "$tmp/$asset")
    want=$(grep "$asset" "$tmp/checksums.txt" | awk '{print $1}' | head -1)
    if [ -n "$have" ] && [ -n "$want" ]; then
      [ "$have" = "$want" ] || { rm -rf "$tmp"; die "checksum mismatch for $asset (expected $want, got $have)"; }
      log "checksum verified"
    fi
  fi

  tar -C /usr/local/bin -xzf "$tmp/$asset" rune runed
  rm -rf "$tmp"
}

install_from_source() {
  if ! command -v go >/dev/null 2>&1; then
    install_go
  fi
  log "Building Rune from source"
  local src=/opt/rune
  rm -rf "$src" && git clone --branch "$BRANCH" --single-branch https://github.com/runestack/rune.git "$src"
  (cd "$src" && make build)
  install -m 0755 "$src/bin/rune" /usr/local/bin/rune
  install -m 0755 "$src/bin/runed" /usr/local/bin/runed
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
  rm -rf /usr/local/go && tar -C /usr/local -xzf "$tmp/go.tgz"
  
  # Add Go to PATH for current session
  export PATH="/usr/local/go/bin:$PATH"
  
  # Verify installation
  if ! /usr/local/go/bin/go version >/dev/null 2>&1; then
    die "Go installation failed"
  fi
  
  log "Go ${version} installed successfully"
  rm -rf "$tmp"
}

# >>> runed checks: identical in install.sh, install-server.sh and
# upgrade-server.sh, which are each fetched on their own.
# scripts/test_install.sh fails if they differ.

# unit_config prints the --config path the installed unit passes, if any.
unit_config() {
  systemctl show -p ExecStart runed 2>/dev/null | sed -n 's/.*--config[= ]\([^ ;]*\).*/\1/p' | head -n 1
}

# find_runefile prints the runefile runed will load, or nothing if there is
# none: the unit's --config path, else the first one in /etc/rune.
find_runefile() {
  local path ext
  path=$(unit_config)
  if [ -n "$path" ]; then
    if [ -f "$path" ]; then echo "$path"; fi
    return 0
  fi
  for ext in toml yaml yml; do
    if [ -f "/etc/rune/runefile.$ext" ]; then
      echo "/etc/rune/runefile.$ext"
      return 0
    fi
  done
}

# grpc_port prints the port runed will serve gRPC on, resolved in runed's
# order: --grpc-addr, then the environment, then the runefile ($1).
grpc_port() {
  local addr
  addr=$(systemctl show -p ExecStart runed 2>/dev/null | sed -n 's/.*--grpc-addr[= ]\([^ ;]*\).*/\1/p' | head -n 1)
  [ -n "$addr" ] || addr=$(systemctl show -p Environment runed 2>/dev/null | tr ' ' '\n' | sed -n 's/.*RUNE_SERVER_GRPC_ADDRESS=//p' | head -n 1)
  [ -n "$addr" ] || addr=$(sed -n "s/^[[:space:]]*\(server\.\)\{0,1\}grpc_address[[:space:]]*[:=][[:space:]]*[\"']\{0,1\}\([^\"'#[:space:]]*\).*/\2/p" "$1" 2>/dev/null | head -n 1)
  addr=${addr##*:}
  case "$addr" in
    ''|*[!0-9]*) echo 7863 ;;
    *) echo "$addr" ;;
  esac
}

# port_listening reads /proc because minimal images ship neither netstat nor ss.
port_listening() {
  { cat /proc/net/tcp /proc/net/tcp6 2>/dev/null || true; } |
    awk -v port="$(printf ':%04X' "$1")" '$4 == "0A" && substr($2, length($2) - 4) == port { found = 1 } END { exit !found }'
}

# wait_for_runed succeeds once one runed process has kept port $1 open for 10
# seconds, and gives up after 60. "active" alone proves nothing: a
# crash-looping unit reports it between restarts.
wait_for_runed() {
  local deadline now since pid current
  deadline=$(($(date +%s) + 60)) since=0 pid=""
  while now=$(date +%s) && [ "$now" -lt "$deadline" ]; do
    current=$(systemctl show -p MainPID runed | cut -d= -f2)
    if systemctl is-active --quiet runed && port_listening "$1"; then
      if [ "$current" != "$pid" ]; then pid=$current since=$now; fi
      if [ $((now - since)) -ge 10 ]; then return 0; fi
    else
      pid=""
    fi
    sleep 1
  done
  return 1
}

# require_runed_up dies with runed's last journal lines unless it stays up.
require_runed_up() {
  local port
  port=$(grpc_port "$1")
  log "Waiting for runed to come up on gRPC port $port"
  if wait_for_runed "$port"; then
    log "✅ runed is running and listening on gRPC port $port"
    return 0
  fi
  echo "--- last runed journal lines" >&2
  journalctl -u runed --no-pager -n 30 >&2 || true
  die "runed did not stay up on gRPC port $port (runefile: $1). See the journal lines above."
}
# <<< runed checks

# ensure_runefile sets RUNEFILE to the runefile runed will load, writing a
# default one if there is none. runed exits without a runefile.
ensure_runefile() {
  local target dir ext
  RUNEFILE=$(find_runefile)
  if [ -n "$RUNEFILE" ]; then
    log "Existing runefile found at $RUNEFILE; leaving untouched"
    return
  fi

  target=$(unit_config)
  target=${target:-/etc/rune/runefile.toml}
  # A runefile somewhere runed won't look is the operator's config. Writing
  # defaults beside it would quietly drop their settings.
  for dir in /etc/rune "$DATA_DIR"; do
    for ext in toml yaml yml; do
      if [ -f "$dir/runefile.$ext" ]; then
        die "$dir/runefile.$ext exists, but runed will not read it there. Nothing was installed. Move it to /etc/rune/ (and point the unit's --config at it, if it has one), or remove it to get a default runefile, then re-run."
      fi
    done
  done
  if [ "$target" != /etc/rune/runefile.toml ]; then
    die "the runed unit passes --config $target, which does not exist. Nothing was installed. Restore that file or fix the unit, then re-run."
  fi

  RUNEFILE=$target
  mkdir -p /etc/rune
  cat > "$RUNEFILE" <<EOF
data_dir = "$DATA_DIR"

[server]
grpc_address = ":$GRPC_PORT"
http_address = ":$HTTP_PORT"

[node]
role = "worker"
EOF
  chown "$RUNE_USER":"$RUNE_GROUP" "$RUNEFILE" 2>/dev/null || true
  chmod 0640 "$RUNEFILE"
  log "Wrote $RUNEFILE"
}

install_systemd() {
  local unit=/etc/systemd/system/runed.service
  if [ -f "$unit" ]; then
    log "Systemd unit exists"
  else
    log "Installing systemd unit"
    cat >"$unit" <<UNIT
[Unit]
Description=Rune Server
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=simple
User=${RUNE_USER}
Group=${RUNE_GROUP}
ExecStart=/usr/local/bin/runed
Restart=on-failure
RestartSec=5
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
UNIT
  fi
  systemctl daemon-reload
  systemctl enable runed
  # restart, not "enable --now", which leaves an already running runed on the
  # old binary. require_runed_up reports a failed start.
  systemctl restart runed || true
}

main() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) RUNE_VERSION="$2"; shift 2 ;;
      --from-source) FROM_SOURCE=true; shift ;;
      --branch) BRANCH="$2"; shift 2 ;;
      --grpc-port) GRPC_PORT="$2"; shift 2 ;;
      --http-port) HTTP_PORT="$2"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) die "Unknown argument: $1" ;;
    esac
  done

  ensure_root
  install_docker
  ensure_user
  # Before the binaries: it can refuse, and must leave a working host alone.
  ensure_runefile

  if [ "$FROM_SOURCE" = true ]; then
    install_from_source
  else
    [ -n "$RUNE_VERSION" ] || RUNE_VERSION=$(resolve_latest)
    log "Installing rune server $RUNE_VERSION"
    install_from_release
  fi

  install_systemd
  require_runed_up "$RUNEFILE"

  log "Done. Check status with: systemctl status runed --no-pager"
}

main "$@"


