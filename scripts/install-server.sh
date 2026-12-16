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
GRPC_PORT=7863
HTTP_PORT=7861
RUNE_VERSION=""
FROM_SOURCE=false
BRANCH="dev"
SKIP_DOCKER=false
EDGE=false
ACME_EMAIL=""
CLUSTER_CIDR="10.96.0.0/16"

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
  curl -fsSL https://get.runestack.io | sh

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
  chown -R "$RUNE_USER":"$RUNE_GROUP" "$DATA_DIR" || chown -R "$RUNE_USER":"$RUNE_USER" "$DATA_DIR" || true
  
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

install_from_release() {
  local arch asset base tmp want have
  arch=$(arch_normalize)
  asset="rune_linux_${arch}.tar.gz"
  base="https://github.com/runestack/rune/releases/download/${RUNE_VERSION}"
  tmp=$(mktemp -d)
  log "Downloading $base/$asset"
  curl -fsSL -o "$tmp/rune.tgz" "$base/$asset" || die "Failed to download $base/$asset"
  curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt" || die "Failed to download $base/checksums.txt"
  want=$(awk -v asset="$asset" '$2 ~ ("(^|/|[*])" asset "$") { print $1; exit }' "$tmp/checksums.txt")
  have=$(sha256sum "$tmp/rune.tgz" | awk '{ print $1 }')
  [ -n "$want" ] || die "checksums.txt for ${RUNE_VERSION} does not list $asset"
  [ "$have" = "$want" ] || die "checksum mismatch for $asset (expected $want, got $have)"

  tar -C /usr/local/bin -xzf "$tmp/rune.tgz" rune runed
  rm -rf "$tmp"
  log "Installed Rune binaries from release ${RUNE_VERSION}"
}

install_from_source() {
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
  install -m 0755 "$src/bin/rune" /usr/local/bin/rune
  install -m 0755 "$src/bin/runed" /usr/local/bin/runed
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
  rm -rf /usr/local/go && tar -C /usr/local -xzf "$tmp/go.tgz"
  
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
  log "Setting up CLI access for primary users..."
  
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
    else
      log "⚠️  CLI config not found at $CLI_CONFIG_PATH; user will need to run 'rune login' manually"
    fi
  else
    log "⚠️  No primary user detected; CLI config will need to be set up manually"
  fi
}

# >>> runed checks: identical in install-server.sh and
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
  # The errors first: runed logs dozens of shutdown lines after the one that
  # says why it is stopping.
  echo "--- runed's last errors" >&2
  journalctl -u runed --no-pager -o cat -n 400 | grep -E 'ERR|ERROR|FATAL|panic:' | tail -n 5 >&2 || true
  echo "--- last journal lines (journalctl -u runed for more)" >&2
  journalctl -u runed --no-pager -n 15 >&2 || true
  die "runed did not stay up on gRPC port $port (runefile: $1). See its log lines above."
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

  # "worker" is what Terraform and the docs call a node without the ingress.
  local role="worker"
  [ "$EDGE" = true ] && role="edge"

  RUNEFILE=$target
  mkdir -p /etc/rune
  cat > "$RUNEFILE" <<EOF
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
  chown "$RUNE_USER":"$RUNE_GROUP" "$RUNEFILE" 2>/dev/null || true
  chmod 0640 "$RUNEFILE"
  log "Wrote $RUNEFILE (role=$role, cluster_cidr=$CLUSTER_CIDR${ACME_EMAIL:+, acme_email=$ACME_EMAIL})"
}

# set_file_caps gives runed a file capability for :80/:443 only under a unit
# from before AmbientCapabilities. Under any other unit a file capability makes
# the kernel drop the ambient ones, and runed can no longer create service VIPs.
set_file_caps() {
  command -v setcap >/dev/null 2>&1 || return 0
  if systemctl cat runed | grep -q '^AmbientCapabilities='; then
    setcap -r /usr/local/bin/runed 2>/dev/null || true
  elif [ "$EDGE" = true ]; then
    setcap 'cap_net_bind_service=+ep' /usr/local/bin/runed
    log "Granted cap_net_bind_service to runed: its unit has no AmbientCapabilities"
  fi
}

install_systemd() {
  local unit=/etc/systemd/system/runed.service
  if [ -f "$unit" ]; then
    log "Systemd unit exists: $unit"
  else
    log "Installing systemd unit: $unit"
    cat >"$unit" <<UNIT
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
  fi

  # SupplementaryGroups=docker is baked into the canonical unit
  # above; no drop-in override is needed.


  systemctl daemon-reload
  set_file_caps
  systemctl enable runed
  # restart, not "enable --now", which leaves an already running runed on the
  # old binary. require_runed_up reports a failed start.
  systemctl restart runed || true
  log "Systemd service installed and enabled"
}

verify_installation() {
  log "Verifying installation..."
  
  # Check binaries
  if command -v rune >/dev/null 2>&1 && command -v runed >/dev/null 2>&1; then
    log "✅ Rune binaries installed successfully"
    rune version
    runed --version
  else
    die "❌ Rune binaries not found in PATH"
  fi
  
  require_runed_up "$RUNEFILE"

  # Check Docker
  if command -v docker >/dev/null 2>&1; then
    log "✅ Docker is installed"
    docker --version
  else
    log "⚠️  Docker is not installed"
  fi
  
}

main() {
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) RUNE_VERSION="$2"; shift 2 ;;
      --from-source) FROM_SOURCE=true; shift ;;
      --branch) BRANCH="$2"; shift 2 ;;
      --grpc-port) GRPC_PORT="$2"; shift 2 ;;
      --http-port) HTTP_PORT="$2"; shift 2 ;;
      --skip-docker) SKIP_DOCKER=true; shift ;;
      --edge) EDGE=true; shift ;;
      --acme-email) ACME_EMAIL="$2"; shift 2 ;;
      --cluster-cidr) CLUSTER_CIDR="$2"; shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) die "Unknown argument: $1" ;;
    esac
  done

  log "Starting Rune Complete Server Installation..."
  ensure_root
  install_docker
  ensure_user
  # Before the binaries: it can refuse, and must leave a working host alone.
  ensure_runefile

  if [ "$FROM_SOURCE" = true ]; then
    install_from_source
  else
    [ -n "$RUNE_VERSION" ] || RUNE_VERSION=$(resolve_latest)
    install_from_release
  fi

  install_systemd
  verify_installation
  
  # Set up CLI access for primary users
  setup_cli_access

  log "🎉 Rune Complete Server Installation completed successfully!"
  log "Check service status with: systemctl status runed --no-pager"
  log "View logs with: journalctl -u runed -f"
  log "Test endpoints:"
  log "  - gRPC: localhost:${GRPC_PORT}"
  log "  - HTTP: localhost:${HTTP_PORT}"
}

main "$@"
