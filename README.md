# OpenMachine

**Minimal cloud-native personal Linux workstation built on Wolfi OS, Firecracker microVMs, and `AF_VSOCK` tooling.**

OpenMachine runs lightweight, hardware-isolated developer environments as Firecracker KVM microVMs on a bare-metal Linux host. Each workspace pairs a reproducible `glibc`-compatible Wolfi rootfs (`apko`) with a persistent `/home/dev` ext4 volume, full memory/CPU snapshotting, declarative `.openmachine.yaml` idle policies, and zero-network-config SSH tunneling over `AF_VSOCK`.

---

## Table of Contents

- [Capabilities & Status](#capabilities--status)
- [Architecture](#architecture)
- [Repository Structure](#repository-structure)
- [Prerequisites](#prerequisites)
- [Quick Start](#quick-start)
- [CLI Usage (`openmachine`)](#cli-usage-openmachine)
- [Configuration (`.openmachine.yaml`)](#configuration-openmachineyaml)
- [Daemon Flags & Environment Variables](#daemon-flags--environment-variables)
- [Host Daemon HTTP API](#host-daemon-http-api)
- [Testing & KVM Smoke Test](#testing--kvm-smoke-test)
- [Systemd Deployment](#systemd-deployment)
- [License](#license)

---

## Capabilities & Status

### Implemented

- **Reproducible Wolfi rootfs (`image/apko-dev.yaml`, `image/build-rootfs.sh`):** Builds a `glibc`-compatible ext4 rootfs image with `apk-tools`, `openssh-server`, `git`, `curl`, `chrony`, `sudo`, and an SPDX SBOM.
- **Firecracker microVM lifecycle (`internal/vmm`, `internal/storage`, `internal/lifecycle`):**
  - Cold boot from uncompressed Linux kernel (`vmlinux.bin`) and Copy-on-Write rootfs clones (`cp --reflink=auto --sparse=always`).
  - Persistent `/home/dev` ext4 volume attached at `/dev/vdb` (4 GiB sparse volume by default).
  - Full memory + CPU state snapshotting (`vmstate.bin` + `mem.bin`) and sub-second snapshot restore with guest clock resync (`chronyc makestep`).
  - Atomic workspace metadata persistence (`workspace.json`) with recovery across `openmachine-hostd` restarts (active states normalize to `hibernated` if a snapshot exists, otherwise `stopped`, and `guest_cid` assignments remain unique).
- **Guest PID 1 supervisor (`crates/openmachine-agent`):**
  - Static Rust/musl init process mounting `/proc`, `/sys`, `/dev`, `/tmp`, `/run`, `/dev/pts`, and `/dev/vdb` → `/home/dev`.
  - Configures loopback (`127.0.0.1/8`), injects SSH public keys from kernel boot arg `openmachine.pubkey=<base64>` and `/etc/openmachine/authorized_keys`, enforces permissions on SSH host keys and `sudo`, and reaps zombie processes.
  - Supervises `chronyd` and `sshd`, bridges `AF_VSOCK:2222` → `127.0.0.1:22` and `AF_VSOCK:5900` → `127.0.0.1:5900`, and serves newline-delimited JSON control RPC on `AF_VSOCK:5000` (`heartbeat`, `telemetry`, `snapshot_wake`, `idle_countdown`, `keep_alive_ack`).
- **Declarative `.openmachine.yaml` policy (`internal/config`):** Zero-dependency parser and validator supporting `version`, `profile`, `packages`, and `idle_policy`.
- **Snapshot-on-Idle engine (`internal/lifecycle/watchdog.go`):**
  - Deduplicated per-workspace watchdog polling guest telemetry every 15s.
  - Configurable graceful countdown (default `60s`) before hibernating, automatically aborted if activity resumes, keep-alive ports/processes appear, the guest reports activity during countdown acknowledgment, or `keep-alive` is invoked.
- **CLI & Host API (`cmd/openmachine-cli`, `cmd/openmachine-hostd`):** Full workspace management (`list`, `start`, `hibernate`, `keep-alive`, `status`, `config`, `delete`, `forward`, `ssh`) over Unix domain socket, plus automatic `.openmachine.yaml` discovery.
- **Wake-on-HTTP edge proxy (`cmd/openmachine-edge`):** Resolves workspace ID from `X-Workspace-ID` or URL path prefix, wakes the workspace via `hostd`, and optionally reverse-proxies to `X-Upstream-URL`.

### Planned / Partial

- **`wolfi-desktop-base` profile:** `image/apko-desktop.yaml` and headless `labwc` + `wayvnc` supervision exist, but `OPENMACHINE_PROFILE` bootarg wiring, `wayvnc` client telemetry, and browser streaming are not yet complete.
- **Zero-config remote SSH (`*.openmachine.dev`):** Authenticated TLS WebSocket-to-`AF_VSOCK` edge tunneling and automatic `~/.ssh/config` `ProxyCommand` setup.
- **Hardening & guest networking:** Firecracker Jailer sandboxing (`seccomp`, `cgroups`, chroot) and host TAP/NAT networking for outbound guest access.
- **Dynamic package provisioning:** Automatic `apk add` application of `.openmachine.yaml` `packages` inside the guest.

---

## Architecture

```mermaid
flowchart LR
    CLI["openmachine CLI"] -->|HTTP over UDS| HOSTD["openmachine-hostd"]
    EDGE["openmachine-edge (:8090)"] -->|HTTP over UDS| HOSTD
    HOSTD -->|API Socket| FC["Firecracker VMM"]
    HOSTD -->|vsock.sock CONNECT| VSOCK["AF_VSOCK Multiplexer"]
    FC --- AGENT["openmachine-agent (PID 1)"]
    VSOCK -->|":5000 Control RPC"| AGENT
    VSOCK -->|":2222 SSH Tunnel"| SSHD["sshd (127.0.0.1:22)"]
    VSOCK -->|":5900 Desktop"| VNC["wayvnc (127.0.0.1:5900)"]
    AGENT --- HOME["/home/dev (/dev/vdb)"]
```

---

## Repository Structure

```text
OpenMachine/
├── cmd/
│   ├── openmachine-cli/       # Local CLI & SSH launcher (binary: bin/openmachine)
│   ├── openmachine-edge/      # Wake-on-HTTP reverse proxy
│   └── openmachine-hostd/     # Firecracker host orchestrator daemon (HTTP over UDS)
├── crates/
│   └── openmachine-agent/     # Rust/musl guest PID 1 supervisor & AF_VSOCK RPC agent
├── internal/
│   ├── config/                # .openmachine.yaml parser, defaults & validator
│   ├── lifecycle/             # MicroVM lifecycle, persistence, watchdog & TCP↔vsock bridge
│   ├── storage/               # CoW rootfs clones, sparse /home/dev, metadata & snapshots
│   ├── vmm/                   # Firecracker HTTP-over-UDS client
│   └── vsock/                 # Shared AF_VSOCK ports & control message types
├── image/
│   ├── apko-dev.yaml          # Minimal Wolfi developer rootfs manifest
│   ├── apko-desktop.yaml      # Wolfi desktop rootfs manifest (partial)
│   ├── build-rootfs.sh        # Reproducible ext4 image & SPDX SBOM builder
│   └── sshd_openmachine.conf  # Hardened sshd drop-in configuration
├── deploy/
│   ├── smoke-test-kvm.sh      # End-to-end live Firecracker KVM smoke test
│   └── systemd/               # openmachine-hostd & openmachine-edge systemd units
├── Makefile
├── Cargo.toml
└── go.mod
```

---

## Prerequisites

- **Build host:** Linux with Go `1.24+`, Rust toolchain with target `x86_64-unknown-linux-musl`, `e2fsprogs` (`mkfs.ext4`), and either `apko` or `docker`.
- **Runtime host (live microVMs):** Bare-metal or nested-virtualization Linux with readable/writable `/dev/kvm`, a Firecracker release binary, and an uncompressed Linux guest kernel (`vmlinux.bin`).
- **SSH access:** OpenSSH client (`ssh`) and an Ed25519/RSA key pair (configured via `OPENMACHINE_SSH_PUBKEY` / `OPENMACHINE_SSH_IDENTITY` or `~/.ssh/id_ed25519{,.pub}`).

---

## Quick Start

### 1. Build binaries and Wolfi rootfs

```bash
# Build Rust guest agent (musl) and Go binaries into bin/
make build

# Build the Wolfi dev ext4 rootfs image and SPDX SBOM into image/out/dev-x86_64/
make image
```

Supported `make` variables:

| Variable | Default | Description |
| :--- | :--- | :--- |
| `PROFILE` | `dev` | Rootfs manifest selector (`image/apko-${PROFILE}.yaml`) |
| `ARCH` | `$(uname -m)` | Target architecture (`x86_64` or `aarch64`) |
| `BIN_DIR` | `bin` | Output directory for compiled binaries |

Supported `image/build-rootfs.sh` environment variables:

| Variable | Default | Description |
| :--- | :--- | :--- |
| `PROFILE` | `dev` | Manifest profile (`dev` or `desktop`) |
| `ARCH` | `$(uname -m)` | Architecture (`x86_64`/`amd64` or `aarch64`/`arm64`) |
| `OUT_DIR` | `image/out/${PROFILE}-${ARCH}` | Output directory for `rootfs.tar`, `rootfs.ext4`, and SPDX SBOM |
| `IMAGE_SIZE_MB` | `2048` | ext4 rootfs image size in MiB |

### 2. Start `openmachine-hostd`

```bash
export OPENMACHINE_SSH_PUBKEY="$(cat ~/.ssh/id_ed25519.pub)"

./bin/openmachine-hostd \
  -data-dir=/var/lib/openmachine \
  -rootfs=image/out/dev-x86_64/rootfs.ext4 \
  -kernel=image/out/vmlinux.bin \
  -firecracker=bin/firecracker \
  -admin-sock=/tmp/openmachine-hostd.sock
```

### 3. Boot, inspect, SSH, and hibernate a workspace

```bash
./bin/openmachine start demo
./bin/openmachine status demo
./bin/openmachine ssh demo
./bin/openmachine hibernate demo
./bin/openmachine list
```

---

## CLI Usage (`openmachine`)

```text
usage: openmachine <list|start|hibernate|keep-alive|status|config|delete|forward|ssh> [workspace-id] [args...]
```

| Command | Description |
| :--- | :--- |
| `openmachine list` | List all known workspaces and their state, CID, policy, and telemetry. |
| `openmachine start <id> [--config <path>]` | Cold-boot or snapshot-wake workspace `<id>`. Auto-loads `.openmachine.yaml` (or `.openmachine.yml`) from the current directory if `--config` is omitted. Supports `.yaml`, `.yml`, and `.json`. |
| `openmachine status <id>` | Fetch runtime status, telemetry, config, and any active idle countdown. |
| `openmachine keep-alive <id>` | Cancel any active idle countdown and send `keep_alive_ack` to reset the guest idle timer. |
| `openmachine hibernate <id>` | Pause the microVM, snapshot memory/CPU + CoW disks, and stop Firecracker. |
| `openmachine config <id> [--file <path>]` | Print the workspace's active policy, or upload/persist a new YAML/JSON policy file when `--file` is supplied. |
| `openmachine delete <id>` | Stop the VM (if running), cancel its watchdog, and remove all disks, snapshots, and metadata. |
| `openmachine forward <id> [local-addr]` | Forward a local TCP address (default `127.0.0.1:2222`) to guest `AF_VSOCK:2222` (SSH). |
| `openmachine ssh <id> [ssh-args...]` | Start/wake the workspace (honoring local `.openmachine.yaml`), open an ephemeral SSH tunnel, and `exec ssh` as `dev@127.0.0.1` (`BatchMode=yes`). |

### CLI Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `OPENMACHINE_HOSTD_SOCK` | `<tmp>/openmachine-hostd.sock` | Unix domain socket path for `openmachine-hostd`. |
| `OPENMACHINE_SSH_IDENTITY` | _(SSH default)_ | Path to private SSH key passed via `-i` by `openmachine ssh`. |

### Examples

```bash
# Start with an explicit policy file
./bin/openmachine start api --config ./my-policy.yaml

# Update and inspect persisted policy
./bin/openmachine config api --file .openmachine.yaml
./bin/openmachine config api

# Run a single remote command (auto-wakes from snapshot if hibernated)
./bin/openmachine ssh api -- "uname -a && mountpoint /home/dev"

# Prevent an active idle countdown from hibernating
./bin/openmachine keep-alive api

# Point CLI at a systemd-managed daemon socket
OPENMACHINE_HOSTD_SOCK=/run/openmachine/hostd.sock ./bin/openmachine list
```

---

## Configuration (`.openmachine.yaml`)

Workspace IDs must match `^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`. Any omitted field in `.openmachine.yaml` falls back to its built-in default; explicitly setting `timeout_minutes: 0`, `countdown_seconds: 0`, `keep_alive_ports: []`, or `auto_wake_on_http: false` overrides defaults.

```yaml
version: "1"
profile: wolfi-dev-base # "wolfi-dev-base" or "wolfi-desktop-base"
packages:
  - go
  - ripgrep

idle_policy:
  timeout_minutes: 15       # 0 disables automatic hibernation
  countdown_seconds: 60     # 0 hibernates immediately once idle timeout elapses
  keep_alive_ports:         # Listening TCP ports that block hibernation (1..65535)
    - 3000
    - 8080
  keep_alive_processes:     # Running process names (/proc/*/comm) that block hibernation
    - python3
  auto_wake_on_http: true
```

| Field | Default | Validation |
| :--- | :--- | :--- |
| `version` | `"1"` | Must be `"1"`. |
| `profile` | `"wolfi-dev-base"` | `"wolfi-dev-base"` or `"wolfi-desktop-base"`. |
| `packages` | `[]` | Non-empty strings. |
| `idle_policy.timeout_minutes` | `15` | Integer `>= 0` (`0` disables auto-hibernate). |
| `idle_policy.countdown_seconds` | `60` | Integer `>= 0` (`0` skips countdown). |
| `idle_policy.keep_alive_ports` | `[3000, 8080]` | Integers `1..65535`. |
| `idle_policy.keep_alive_processes` | `[]` | Non-empty strings. |
| `idle_policy.auto_wake_on_http` | `true` | Boolean (`true`/`false`/`yes`/`no`). |

---

## Daemon Flags & Environment Variables

### `openmachine-hostd`

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-data-dir` | `<tmp>/openmachine-data` | Base directory for workspace CoW disks, snapshots, and `workspace.json` metadata. |
| `-rootfs` | `image/out/dev-x86_64/rootfs.ext4` | Path to the golden Wolfi ext4 rootfs image. |
| `-kernel` | `image/out/vmlinux.bin` | Path to the uncompressed Linux kernel for Firecracker. |
| `-firecracker` | `bin/firecracker` | Path to the `firecracker` binary. |
| `-admin-sock` | `<tmp>/openmachine-hostd.sock` | Control HTTP Unix domain socket path. |

| Environment Variable | Default | Description |
| :--- | :--- | :--- |
| `OPENMACHINE_SSH_PUBKEY` | `~/.ssh/id_ed25519.pub` or `id_rsa.pub` | Public SSH key injected into the guest via `openmachine.pubkey=` kernel bootarg. |

### `openmachine-edge`

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-listen` | `:8090` | HTTP listen address for Wake-on-HTTP requests. |
| `-admin-sock` | `<tmp>/openmachine-hostd.sock` | Unix domain socket path for `openmachine-hostd`. |

Request routing headers and endpoints:

- `GET /healthz` — returns `200 OK` (`ok`).
- `X-Workspace-ID` header (or first URL path segment `/{workspace-id}`) — identifies the workspace to wake via `hostd`.
- `X-Upstream-URL` header (optional) — reverse-proxies the request to the given URL after waking the workspace; when omitted, returns JSON status (`workspace_id`, `state`, `status`).

### `openmachine-agent` (Guest PID 1)

| Variable / Boot Arg | Default | Description |
| :--- | :--- | :--- |
| `OPENMACHINE_PROFILE` | `wolfi-dev-base` | Starts headless `labwc` + `wayvnc` on `127.0.0.1:5900` when set to `wolfi-desktop-base`. |
| `openmachine.pubkey=<base64>` | _(none)_ | Kernel cmdline parameter decoded and appended to `/home/dev/.ssh/authorized_keys`. |
| `/etc/openmachine/authorized_keys` | _(none)_ | Optional baked-in authorized keys merged on boot. |

Control & forwarding ports: `AF_VSOCK:5000` (control/telemetry; falls back to `/tmp/openmachine-agent.sock` outside a microVM), `AF_VSOCK:2222` (SSH → `127.0.0.1:22`), `AF_VSOCK:5900` (WayVNC → `127.0.0.1:5900`).

---

## Host Daemon HTTP API

Served over the Unix domain socket configured by `-admin-sock`. All JSON payloads use `Content-Type: application/json`; `start` and `config` also accept YAML (`Content-Type: application/x-yaml` or `text/yaml`).

| Method | Path | Description | Status Codes |
| :--- | :--- | :--- | :--- |
| `GET` | `/v1/workspaces` | List all persisted and active workspaces (`{"workspaces": [...]}`). | `200` |
| `GET` | `/v1/workspaces/{id}` | Get workspace state, `guest_cid`, `config`, `telemetry`, and idle countdown fields. | `200`, `400`, `404` |
| `POST` | `/v1/workspaces/{id}/start` | Cold-boot or snapshot-wake workspace (optional JSON/YAML policy override body). Starts deduplicated idle watchdog. | `200`, `400`, `500` |
| `POST` | `/v1/workspaces/{id}/hibernate` | Pause, snapshot memory/CPU + CoW disks, and stop Firecracker. | `200`, `400`, `404`, `409`, `500` |
| `POST` | `/v1/workspaces/{id}/keep-alive` | Cancel active idle countdown and send `keep_alive_ack` to the guest agent. | `200`, `400`, `404`, `409` |
| `GET` | `/v1/workspaces/{id}/config` | Return the workspace's active `WorkspaceConfig`. | `200`, `400`, `404` |
| `PUT` | `/v1/workspaces/{id}/config` | Validate and persist a YAML/JSON `WorkspaceConfig` (creates a stopped record if new). | `200`, `400`, `500` |
| `DELETE` | `/v1/workspaces/{id}` | Stop VM if running, cancel watchdog, and delete disks, snapshots, and metadata. | `200`, `400`, `404`, `500` |
| `POST` | `/v1/workspaces/{id}/forward` | Bind host TCP address (`{"local_addr":"127.0.0.1:0","service":"ssh"\|"desktop"}`) and bridge to guest `AF_VSOCK`. | `200`, `400`, `500` |

---

## Testing & KVM Smoke Test

Run unit and race tests (no KVM required):

```bash
make test
# Or individually:
cargo test
go vet ./...
go test -race -v ./...
```

Run the end-to-end live Firecracker smoke test on a host with `/dev/kvm`, `bin/firecracker`, `image/out/vmlinux.bin`, and `image/out/dev-x86_64/rootfs.ext4`:

```bash
./deploy/smoke-test-kvm.sh
```

The smoke test cold-boots workspace `demo`, verifies SSH login, `id`, `/home/dev` mount, and passwordless `sudo`, hibernates to snapshot, and verifies snapshot wake + SSH reconnect.

---

## Systemd Deployment

Unit files are provided in `deploy/systemd/`:

- `openmachine-hostd.service` — runs `openmachine-hostd` with `-data-dir=/var/lib/openmachine` and `-admin-sock=/run/openmachine/hostd.sock`.
- `openmachine-edge.service` — runs `openmachine-edge` on `:8090` pointing at `/run/openmachine/hostd.sock`.

```bash
sudo install -m 0755 bin/openmachine bin/openmachine-hostd bin/openmachine-edge /usr/local/bin/
sudo install -m 0644 deploy/systemd/openmachine-hostd.service deploy/systemd/openmachine-edge.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now openmachine-hostd openmachine-edge
```

---

## License

Licensed under the [Apache License 2.0](LICENSE).
