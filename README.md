# Rune

Rune is a lightweight, powerful orchestration platform designed to simplify the deployment and management of services across environments. It's inspired by Kubernetes and Nomad but focuses on developer simplicity and minimal operational complexity.

## Features

- **Simple deployment**: Deploy services with a single command
- **Multi-service deployments**: Runesets for complex application stacks with templating
- **Multi-environment**: Seamlessly run services across development, testing, and production
- **Lightweight**: Minimal resource footprint
- **Container-native**: First-class support for containerized applications
- **Process-aware**: Run and manage local processes when containers aren't needed
- **Dependency-aware**: Automatically manage service dependencies
- **Single-node today**: Multi-node clustering is planned, not yet implemented
- **Built-in security**: Authentication, authorization, and encryption
- **Web dashboard**: Embedded browser dashboard for live cluster ops — services, logs, exec, secrets, RBAC
- **Interactive debugging**: Exec into running services for real-time debugging
- **Health monitoring**: Built-in health checks and probes
- **Structured logging**: Comprehensive logging with multiple outputs

## Quick start

On a fresh Linux server (for example Ubuntu 24.04), as a user with `sudo`:

```bash
# 1. Install: Docker, runed (the server) and rune (the CLI)
curl -fsSL https://install.runestack.io | sudo sh

# 2. Log in
mkdir -p -m 700 ~/.rune
rune admin bootstrap --out-file ~/.rune/token
rune login local --server localhost:7863 --token-file ~/.rune/token

# 3. Deploy a service
cat > hello.yaml <<EOF
service:
  name: hello
  image: nginx:alpine
  scale: 1
  ports:
    - name: http
      port: 80
EOF
rune cast hello.yaml

# 4. See it running: hello shows Running, 1/1
rune get services
```

The token in `~/.rune/token` has full admin rights. Next:
[quick start guide](https://docs.runestack.io/start/quick-start).

## Installation

`install.runestack.io` installs a server: Docker, `runed` and the CLI.

For an edge node, pass `--edge`, and `--acme-email you@example.com` for your
Let's Encrypt contact. Other server options (e.g. `--http-port 7861`) go after
`-s --` too:

```bash
curl -fsSL https://install.runestack.io | sudo sh -s -- --edge --acme-email you@example.com
```

`install-cli.runestack.io` installs only the CLI, for example on your own
machine: into `/usr/local/bin` with sudo, `~/.local/bin` without.

```bash
curl -fsSL https://install-cli.runestack.io | sh
```

Both addresses always install the newest release.

To install a fixed version, for example in CI, take the script of that release
(tags are on the [releases page](https://github.com/runestack/rune/releases)).
The server:

```bash
VER=v0.0.1-dev.154
curl -fsSL "https://raw.githubusercontent.com/runestack/rune/$VER/scripts/install-server.sh" \
  | sudo bash -s -- --version "$VER"
```

Only the CLI:

```bash
VER=v0.0.1-dev.154
curl -fsSL "https://raw.githubusercontent.com/runestack/rune/$VER/scripts/install-cli.sh" \
  | sudo bash -s -- --version "$VER"
```

### From source

Needs Go 1.25.8 or later.

```bash
git clone https://github.com/runestack/rune.git
cd rune
make setup
make build        # bin/rune and bin/runed
bin/rune version
```

`runed` needs a runefile to start: `bin/runed --config=/path/to/runefile.toml`
(see [Configuration](#configuration)).

### Upgrade

```bash
rune upgrade            # the server your CLI is connected to, then the CLI
```

It rolls back if the new server doesn't stay up: the old version is back, and what
services wrote meanwhile is kept. A server that was last installed or
upgraded with v0.0.1-dev.153 or older needs the script below first, once.
Going back to an older version needs root's permission on the host; the command is printed.

### Upgrade on the host

#### With the script
```bash
# Swaps the binaries, restarts runed, and rolls back if it doesn't stay up.
# Keeps config and data.
VER=v0.0.1-dev.154
curl -fsSL "https://raw.githubusercontent.com/runestack/rune/$VER/scripts/upgrade-server.sh" \
| sudo bash -s -- --version "$VER"
```

#### Manual binary swap
```bash
VER=v0.0.1-dev.154
ARCH=$(uname -m); case "$ARCH" in x86_64) ARCH=amd64 ;; aarch64|arm64) ARCH=arm64 ;; *) echo "Unsupported arch"; exit 1 ;; esac

sudo systemctl stop runed
curl -L -o /tmp/rune.tgz "https://github.com/runestack/rune/releases/download/$VER/rune_linux_${ARCH}.tar.gz"
sudo tar --no-same-owner -C /usr/local/bin -xzf /tmp/rune.tgz rune runed  # root owns the files
sync  # or a power cut could leave them empty
sudo systemctl start runed
```

#### Verify
```bash
runed --version
sudo systemctl status runed --no-pager | cat
```

## Dashboard

Runed ships an embedded **web dashboard** (enabled by default) for live cluster
operations — services, instances, logs, exec, secrets, networking and RBAC.
Open it, signed in with your CLI session and tunnelled over your authenticated
connection — no exposed port, no SSH:

```bash
rune ui
```

For ports, the `ui.*` config (`require_tls` and friends), accessing a remote
server, and `rune ui --url` for TLS-fronted deployments, see
**[The web dashboard](https://docs.runestack.io/guides/dashboard)**.

## Core Concepts

### Services
Services are the basic unit of deployment in Rune. They can be containers, processes, or any executable application.

```yaml
# service.yaml
service:
  name: "api"
  image: "my-api:latest"
  ports:
    - name: http
      port: 8080
  scale: 3
  health:
    liveness:
      type: http
      path: /healthz
      port: 8080
```

### Runesets
Runesets are multi-service deployment packages that allow you to deploy complex application stacks as a single unit.

```
runeset/
├── runeset.yaml          # Main manifest
├── casts/                # Service definitions
│   ├── api.yaml         # API service
│   ├── database.yaml    # Database service
│   └── cache.yaml       # Cache service
├── values/               # Environment values
│   ├── dev.yaml         # Development
│   └── prod.yaml        # Production
└── templates/            # Template files
```

### Namespaces
Rune supports namespaces for environment isolation and multi-tenancy.

```bash
# Deploy to specific namespace
rune cast service.yaml -n production

# List services in namespace
rune get services -n staging
```

## Usage Examples

### Basic Service Management

```bash
# Deploy a service
rune cast service.yaml

# Scale a service
rune scale api 5

# Check service health
rune health service api

# View logs
rune logs api --follow

# Delete a service
rune delete api
```

### Multi-Service Deployments

```bash
# Deploy entire runeset
rune cast runeset/

# Deploy with specific values
rune cast runeset/ --values=runeset/values/prod.yaml

# Preview rendered YAML
rune cast runeset/ --render
```

### Interactive Debugging

Rune writes CLI errors and configuration diagnostics to stderr. Redirecting
stdout keeps those messages out of the command output. When a remote command
exits with a non-zero status, `rune exec` passes that status through without
printing an extra error.

```bash
# Open an interactive shell (bash if present, else sh) — no command needed
rune exec api
rune exec -n prod web

# Simple commands inline
rune exec api ps aux

# Commands with flags: use '--' so rune doesn't try to parse them
rune exec api -- ls -la /app
rune exec api -- sh -c 'echo $HOSTNAME'

# Set working directory and environment
rune exec api --workdir=/app --env=DEBUG=true -- python debug.py
```

### Service Operations

```bash
# Restart service (bounce instances)
rune restart api

# Stop service (scale to 0)
rune stop api
```

To go back to an older version, cast it again. From v0.0.1-dev.153 you can also use
`rune release rollback <name>`; see what it would do first with `--dry-run`.
From v0.0.1-dev.154, `rune release cancel <name>` stops a cast that is still in progress.

### Validation and Quality

```bash
# Validate a YAML file
rune lint service.yaml

# Check service dependencies
rune deps validate api
rune deps graph api
```

## Authentication & Security

Every API call needs a token. Built-in policies are `admin`, `readwrite`, `cast`
and `readonly`.

**Turn on TLS before anything logs in over a network.** gRPC is plaintext by
default, so a token sent to a remote server can be read on the way. See
[Security](https://docs.runestack.io/operations/security#tls), then give the
address as `grpcs://<host>:7863`.

Then run `rune context trust local` on the server.

`rune admin user` and `rune admin policy` commands run on the server.

```bash
# On the server: a read-only token for a teammate. Use a new name, because
# --policy is ignored for a user that already exists.
rune admin token create --name alice --policy readonly --ttl 720h --out-file alice.token

# On their machine
rune login dev --server grpcs://<host>:7863 --token-file alice.token
rune whoami

# Manage users, tokens and policies
rune admin user list
rune admin token list
rune admin policy list
```

For narrower access, write a policy as JSON. Resource names are plural, and
`rune login` needs the `auth` rule:

```json
{
  "name": "default-viewer",
  "rules": [
    { "resource": "auth", "verbs": ["get"] },
    { "resource": "services", "verbs": ["get", "list"], "namespace": "default" }
  ]
}
```

```bash
rune admin policy create --file policy.json
rune admin token create --name viewer --policy default-viewer --ttl 720h --out-file viewer.token
```

## Configuration

### Server Configuration (`runefile.{toml,yaml}`)

The server configuration file contains registry authentication, Docker settings, and server options. Both TOML and YAML are supported; TOML is the canonical format for production deployments.

```bash
# Auto-discover the runefile from cwd or /etc/rune
runed

# Use an explicit config path
runed --config=/path/to/runefile.toml
```

**Configuration locations (in order of precedence):**
1. **`--config` flag** - Explicitly specified file
2. **`./runefile.{toml,yaml,yml}`** - Local development override
3. **`/etc/rune/runefile.{toml,yaml,yml}`** - System-wide production config

If none of these is found, `runed` exits with an error; production deployments must ship a runefile.

**Example server configuration:**
```yaml
# runefile.yaml
server:
  grpc_address: ":7863"
  http_address: ":7861"

docker:
  registries:
    - name: "ecr-prod"
      registry: "123456789012.dkr.ecr.us-west-2.amazonaws.com"
      auth:
        type: "ecr"
        region: "us-west-2"

log:
  level: "info"
  format: "json"
```

### Client configuration

`rune login` saves a context (server and token) in `~/.rune/config.yaml`;
`RUNE_CLI_CONFIG` points somewhere else.

```bash
rune login production --server grpcs://<host>:7863 --token-file token
rune context list
rune context use production
```

## CI/CD with GitHub Actions

**Turn on TLS first.** The runner sends the deploy token over the internet, and
gRPC is plaintext by default. Use a certificate the runner trusts
([Security](https://docs.runestack.io/operations/security#tls)).

Create a token for the pipeline:

```bash
rune admin service create ci --namespace production --permissions cast --ttl 2160h --out-file ci.token
```

Store it as the `RUNE_TOKEN` secret, then use
[`rune-cast-action`](https://github.com/runestack/rune-cast-action):

```yaml
# .github/workflows/rune-deploy.yml
name: Deploy to Rune
on:
  push:
    branches: [main]
jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: runestack/rune-cast-action@v1
        with:
          server: ${{ vars.RUNED_HOST }} # grpcs://host:7863
          token: ${{ secrets.RUNE_TOKEN }}
          source: runeset
          values: runeset/values/prod.yaml
          namespace: production
```

See the [CI/CD guide](https://docs.runestack.io/guides/ci-deployments) for the
whole setup.

## Development

### Setup Development Environment

```bash
# Clone the repository
git clone https://github.com/runestack/rune.git
cd rune

# Install development dependencies
make setup

# Build the project
make build

# Run tests
make test

# Run specific test types
make test-unit          # Unit tests only
make test-integration   # Integration tests only

# Code quality
make lint               # Run linting
make coverage-summary   # Test coverage report
```

### Key Development Commands

```bash
# Build binaries
make build              # Build rune and runed
make install            # Install to $GOPATH/bin

# Development
make proto              # Generate protobuf files

# Testing
make test               # All tests
make test-unit          # Unit tests
make test-integration   # Integration tests
make coverage-summary   # Coverage report

# Code quality
make lint               # Linting
```

### Project Structure

```
rune/
├── cmd/                # Main binaries
│   ├── rune/          # CLI tool
│   └── runed/         # Server daemon
├── pkg/                # Core packages
│   ├── cli/           # CLI framework and commands
│   ├── api/            # API server and client
│   ├── orchestrator/   # Service orchestration
│   ├── runner/         # Service runners (Docker/Process)
│   ├── store/          # State persistence
│   ├── types/          # Core types and YAML parsing
│   ├── crypto/         # Security and encryption
│   ├── log/            # Structured logging
│   └── worker/         # Task execution framework
├── examples/            # Example services and runesets
└── test/                # Integration tests
```

## Architecture

Rune follows a client-server architecture:

- **Control Plane** (`runed`): Manages state, orchestrates services, provides APIs
- **CLI** (`rune`): User interface for service management operations
- **Runners**: Execute services (Docker containers or local processes)
- **Store**: Persistent state using BadgerDB with future etcd support
- **Authentication**: Built-in user management and API security

### Data Flow
```
CLI → Client → API → Orchestrator → Store + Runner
```

## Documentation

User-facing documentation lives at **[docs.runestack.io](https://docs.runestack.io)** (source: [runestack/docs](https://github.com/runestack/docs)).

- [Quick start](https://docs.runestack.io/start/quick-start)
- [Service spec reference](https://docs.runestack.io/reference/service-spec)
- [Init steps](https://docs.runestack.io/guides/init-steps)
- [Identity & RBAC](https://docs.runestack.io/concepts/identity-rbac)
- [CLI reference](https://docs.runestack.io/cli/overview)

Repo-local references:

- [Examples](examples/README.md)
- [Contributing](CONTRIBUTING.md)

## Contributing

We welcome contributions! Please see [CONTRIBUTING.md](CONTRIBUTING.md) for details on:

- Setting up your development environment
- Code style and conventions
- Testing guidelines
- Pull request process

## License

Rune is licensed under the **Apache License, Version 2.0** — see [LICENSE](LICENSE)
for the full text and [NOTICE](NOTICE) for attribution and trademark terms.

Apache-2.0 was chosen over a shorter permissive licence for three reasons that
matter to anyone running this in production:

- **An explicit patent grant** (§3), with termination for anyone who sues over
  patents in the software. A permissive licence that is silent on patents leaves
  that exposure open for you and for us.
- **Clear contributor terms** (§5) — contributions are licensed under the same
  terms by default, so the provenance of the code you depend on is unambiguous.
- **Explicit trademark reservation** (§6). The code is yours to use, modify, fork
  and redistribute. The *name* is not: "Rune" and the Rune marks are reserved, so
  a fork is always distinguishable from the project.

It is also the licence the infrastructure Rune sits beside uses — Kubernetes,
containerd, Envoy, Prometheus, etcd — which keeps Rune inside the set of licences
enterprise procurement already accepts.

*Relicensed from MIT in 2026 while copyright was held solely by the author.
Prior releases remain available under the MIT terms they shipped with; the
change is not retroactive.* 