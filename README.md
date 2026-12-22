# OpenMachine

**Minimal cloud-native personal Linux workstation built on Wolfi OS, Firecracker microVMs, and `AF_VSOCK` tooling.**

OpenMachine runs lightweight, hardware-isolated developer environments as Firecracker KVM microVMs on a bare-metal Linux host. Each workspace pairs a reproducible `glibc`-compatible Wolfi rootfs (`apko`) with a persistent `/home/dev` ext4 volume, full memory/CPU snapshotting, declarative `.openmachine.yaml` sizing and idle policies, optional Jailer sandboxing & TAP networking, and zero-network-config SSH/desktop tunneling over `AF_VSOCK` and WebSockets.

---

## Table of Contents

- [Capabilities](#capabilities)
- [Architecture](#architecture)
- [Repository Structure](#repository-structure)
- [Prerequisites](#prerequisites)
- [Quick Start](#quick-start)
- [CLI Usage (`openmachine`)](#cli-usage-openmachine)
- [Configuration (`.openmachine.yaml`)](#configuration-openmachineyaml)
- [Daemon Flags & Environment Variables](#daemon-flags--environment-variables)
- [Host Daemon HTTP API](#host-daemon-http-api)
- [Remote SSH & WebSocket Tunneling](#remote-ssh--websocket-tunneling)
- [Security & Jailer](#security--jailer)
- [Testing & KVM Smoke Test](#testing--kvm-smoke-test)
- [Systemd Deployment & Releases](#systemd-deployment--releases)
- [License](#license)

---

## Capabilities

- **Dual Wolfi rootfs profiles (`image/apko-dev.yaml`, `image/apko-desktop.yaml`):** Reproducible `glibc`-compatible ext4 images with `apk-tools`, `openssh-server`, `git`, `curl`, `chrony`, `sudo`, and SPDX SBOMs. The `desktop` profile adds headless `labwc` + `wayvnc` with `openmachine.profile=` bootarg wiring and active VNC client telemetry.
- **Firecracker microVM lifecycle (`internal/vmm`, `internal/storage`, `internal/lifecycle`):**
  - Cold boot with configurable `vcpu_count`, `mem_size_mib`, and `home_size_mb` (`workspace.yaml` / `.openmachine.yaml`).
  - Copy-on-Write rootfs clones (`cp --reflink=auto --sparse=always`) separated from the persistent `/home/dev` ext4 volume (`/dev/vdb`), plus `openmachine upgrade <id>` to swap the OS rootfs while preserving `/home/dev`.
  - Full memory + CPU state snapshotting (`vmstate.bin` + `mem.bin`), sub-second restore with `chronyc makestep` clock resync, graceful `SIGINT`/`SIGTERM` shutdown (`-shutdown-mode=hibernate|stop`), and atomic `workspace.json` recovery across `openmachine-hostd` restarts.
  - Optional Firecracker **Jailer** sandboxing (`-jailer`, `-jailer-uid`, `-jailer-gid`, `-jailer-chroot-base`) and host **TAP/NAT** guest networking (`-net-tap`, `-net-guest-ip`, `-net-gateway`, `-net-dns`).
- **Guest PID 1 supervisor (`crates/openmachine-agent`):**
  - Static Rust/musl init mounting kernel filesystems, configuring `lo` (`127.0.0.1/8`) and optional `eth0` (`openmachine.net=`), mounting `/dev/vdb` → `/home/dev`, injecting SSH keys, validating and installing declarative `.openmachine.yaml` `packages` (`apk add --no-cache`), and reaping zombies.
  - Supervises `chronyd`, `sshd`, and (when `wolfi-desktop-base`) `labwc` + `wayvnc`; bridges `AF_VSOCK:2222` → `127.0.0.1:22` and `AF_VSOCK:5900` → `127.0.0.1:5900`; serves JSON control RPC on `AF_VSOCK:5000` (`heartbeat`, `telemetry`, `snapshot_wake`, `idle_countdown`, `keep_alive_ack`) including live `active_vnc_clients` tracking.
- **Snapshot-on-Idle engine (`internal/lifecycle/watchdog.go`):** Deduplicated per-workspace watchdog with configurable graceful countdown (default `60s`), automatic abort on local activity or guest ack, and manual `keep-alive`.
- **Hardened Edge & Remote SSH (`cmd/openmachine-edge`, `internal/wsutil`, `cmd/openmachine-cli`):**
  - Bearer-token authentication (constant-time comparison), `hostd` status error propagation, loopback-only SSRF protection with explicit `-allowed-upstreams` allowlist, and `<workspace-id>.<domain>` subdomain routing.
  - Zero-dependency RFC 6455 WebSocket-to-`AF_VSOCK` tunneling for SSH (`2222`) and desktop (`5900`), paired with `openmachine proxy` and `openmachine ssh-config`.

---

## Architecture

```mermaid
flowchart LR
    CLI["openmachine CLI / SSH ProxyCommand"] -->|UDS or WebSocket| EDGE["openmachine-edge (:8090)"]
    CLI -->|HTTP / Hijack over UDS| HOSTD["openmachine-hostd"]
    EDGE -->|HTTP / Hijack over UDS| HOSTD
    HOSTD -->|API Socket / Jailer| FC["Firecracker VMM"]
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
│   ├── openmachine-cli/       # Local CLI, SSH launcher, ProxyCommand & ssh-config
│   ├── openmachine-edge/      # Authenticated Wake-on-HTTP & WebSocket-to-vsock proxy
│   └── openmachine-hostd/     # Firecracker host orchestrator daemon (HTTP over UDS)
├── crates/
│   └── openmachine-agent/     # Rust/musl guest PID 1 supervisor & AF_VSOCK RPC agent
├── internal/
│   ├── config/                # .openmachine.yaml parser, sizing defaults & validator
│   ├── lifecycle/             # MicroVM lifecycle, persistence, upgrade, shutdown & watchdog
│   ├── storage/               # CoW rootfs clones, sparse /home/dev, metadata & snapshots
│   ├── vmm/                   # Firecracker HTTP client, Jailer & TAP network support
│   ├── vsock/                 # Shared AF_VSOCK ports & control message types
│   └── wsutil/                # Zero-dependency RFC 6455 WebSocket helper & stream bridge
├── image/
│   ├── apko-dev.yaml          # Minimal Wolfi developer rootfs manifest
│   ├── apko-desktop.yaml      # Wolfi desktop rootfs manifest (labwc + wayvnc)
│   ├── build-rootfs.sh        # Reproducible ext4 image & SPDX SBOM builder
│   └── sshd_openmachine.conf  # Hardened sshd drop-in configuration
├── deploy/
│   ├── smoke-test-kvm.sh      # End-to-end live Firecracker KVM smoke test
│   └── systemd/               # openmachine-hostd & openmachine-edge systemd units
├── docs/
│   └── SECURITY.md            # Isolation model, Jailer, edge hardening & SSH notes
├── .github/workflows/
│   ├── ci.yml                 # Race tests, rootfs build, SBOM & live KVM smoke test
│   └── release.yml            # Versioned v* release builder with SHA256SUMS
├── Makefile
├── Cargo.toml
└── go.mod
```

---

## Prerequisites

- **Build host:** Linux with Go `1.24+`, Rust toolchain with target `x86_64-unknown-linux-musl`, `e2fsprogs` (`mkfs.ext4`), and either `apko` or `docker`.
- **Runtime host (live microVMs):** Bare-metal or nested-virtualization Linux with readable/writable `/dev/kvm`, a Firecracker release binary (plus optional `jailer`), and an uncompressed Linux guest kernel (`vmlinux.bin`).
- **SSH access:** OpenSSH client (`ssh`) and an Ed25519/RSA key pair (`OPENMACHINE_SSH_PUBKEY` / `OPENMACHINE_SSH_IDENTITY` or `~/.ssh/id_ed25519{,.pub}`).

---

## Quick Start

### 1. Build binaries and Wolfi rootfs

```bash
make build          # builds bin/openmachine, bin/openmachine-hostd, bin/openmachine-edge, bin/openmachine-agent
make image          # builds image/out/dev-x86_64/rootfs.ext4 + SPDX SBOM
PROFILE=desktop make image  # builds the desktop rootfs image
```

Supported `make` variables: `PROFILE` (`dev`|`desktop`), `ARCH` (`x86_64`|`aarch64`), `BIN_DIR` (`bin`).
Supported `image/build-rootfs.sh` env vars: `PROFILE`, `ARCH`, `OUT_DIR`, `IMAGE_SIZE_MB` (default `2048`).

### 2. Start `openmachine-hostd`

```bash
export OPENMACHINE_SSH_PUBKEY="$(cat ~/.ssh/id_ed25519.pub)"

./bin/openmachine-hostd \
  -data-dir=/var/lib/openmachine \
  -rootfs=image/out/dev-x86_64/rootfs.ext4 \
  -kernel=image/out/vmlinux.bin \
  -firecracker=bin/firecracker \
  -admin-sock=/tmp/openmachine-hostd.sock \
  -admin-sock-mode=0600
```

### 3. Boot, SSH, upgrade, hibernate, and delete a workspace

```bash
./bin/openmachine start demo
./bin/openmachine status demo
./bin/openmachine ssh demo
./bin/openmachine upgrade demo     # swaps OS rootfs from golden image, keeps /home/dev
./bin/openmachine hibernate demo
./bin/openmachine list
```

---

## CLI Usage (`openmachine`)

```text
usage: openmachine <list|start|hibernate|keep-alive|status|config|upgrade|delete|forward|desktop|proxy|ssh|ssh-config> [workspace-id] [args...]
```

| Command | Description |
| :--- | :--- |
| `openmachine list` | List all known workspaces with state, CID, policy, and telemetry. |
| `openmachine start <id> [--config <path>]` | Cold-boot or snapshot-wake `<id>`. Auto-loads `.openmachine.yaml` (or `.openmachine.yml`) from cwd if `--config` is omitted. |
| `openmachine status <id>` | Fetch runtime status, telemetry, policy, and active idle countdown. |
| `openmachine keep-alive <id>` | Cancel any active idle countdown and send `keep_alive_ack` to reset the guest idle timer. |
| `openmachine hibernate <id>` | Pause VM, snapshot memory/CPU + CoW disks, and stop Firecracker. |
| `openmachine config <id> [--file <path>]` | Print active policy, or validate and persist a YAML/JSON policy file. |
| `openmachine upgrade <id>` | Replace `rootfs.ext4` with the golden image and invalidate old snapshots while preserving `/home/dev`. |
| `openmachine delete <id>` | Stop VM (if running), cancel watchdog, and remove all disks, snapshots, and metadata. |
| `openmachine forward <id> [local-addr]` | Forward local TCP (default `127.0.0.1:2222`) to guest `AF_VSOCK:2222` (SSH). |
| `openmachine desktop <id> [local-addr]` | Forward local TCP (default `127.0.0.1:5900`) to guest `AF_VSOCK:5900` (WayVNC). |
| `openmachine proxy <id> [--service ssh\|desktop] [--edge-url <url>] [--domain <domain>]` | Stdio-to-`AF_VSOCK` SSH `ProxyCommand` via local `hostd` UDS or remote `openmachine-edge` WebSocket. |
| `openmachine ssh <id> [ssh-args...]` | Start/wake workspace (honoring local `.openmachine.yaml`), open ephemeral tunnel, and `exec ssh` as `dev@127.0.0.1`. |
| `openmachine ssh-config [--domain <domain>] [--edge-url <url>] [--write]` | Print or idempotently install the managed `Host *.<domain>` block in `~/.ssh/config`. |

### CLI Environment Variables

| Variable | Default | Description |
| :--- | :--- | :--- |
| `OPENMACHINE_HOSTD_SOCK` | `<tmp>/openmachine-hostd.sock` | Unix domain socket path for `openmachine-hostd`. |
| `OPENMACHINE_SSH_IDENTITY` | _(SSH default)_ | Private SSH key passed via `-i` by `openmachine ssh`. |
| `OPENMACHINE_SSH_STRICT_HOST_KEY` | `accept-new` | Value passed to SSH `StrictHostKeyChecking`. |
| `OPENMACHINE_EDGE_URL` | _(none)_ | Remote `openmachine-edge` base URL (`http://`, `https://`, `ws://`, `wss://`) for `openmachine proxy`. |
| `OPENMACHINE_EDGE_TOKEN` | _(none)_ | Bearer token sent by `openmachine proxy` when connecting to `openmachine-edge`. |

---

## Configuration (`.openmachine.yaml`)

Workspace IDs must match `^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`. Omitted fields inherit defaults; explicit `timeout_minutes: 0`, `countdown_seconds: 0`, `keep_alive_ports: []`, or `auto_wake_on_http: false` override defaults.

```yaml
version: "1"
profile: wolfi-dev-base    # "wolfi-dev-base" or "wolfi-desktop-base"
vcpu_count: 2              # 1..32
mem_size_mib: 2048         # 256..65536
home_size_mb: 4096         # 256..1048576 (initial /home/dev volume size)
packages:
  - go
  - ripgrep

idle_policy:
  timeout_minutes: 15      # 0 disables automatic hibernation
  countdown_seconds: 60    # 0 hibernates immediately once timeout elapses
  keep_alive_ports:        # Listening TCP ports that block hibernation (1..65535)
    - 3000
    - 8080
  keep_alive_processes:    # Running process names (/proc/*/comm) that block hibernation
    - python3
  auto_wake_on_http: true
```

---

## Daemon Flags & Environment Variables

### `openmachine-hostd`

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-data-dir` | `<tmp>/openmachine-data` | Base directory for CoW disks, snapshots, and `workspace.json` metadata. |
| `-rootfs` | `image/out/dev-x86_64/rootfs.ext4` | Golden Wolfi ext4 rootfs image. |
| `-kernel` | `image/out/vmlinux.bin` | Uncompressed Linux guest kernel for Firecracker. |
| `-firecracker` | `bin/firecracker` | Path to Firecracker binary. |
| `-admin-sock` | `<tmp>/openmachine-hostd.sock` | Control HTTP Unix domain socket path. |
| `-admin-sock-mode` | `0600` | Octal permissions applied to `-admin-sock`. |
| `-jailer` | _(disabled)_ | Optional path to Firecracker `jailer` binary. |
| `-jailer-uid` | `0` | UID passed to Firecracker `jailer`. |
| `-jailer-gid` | `0` | GID passed to Firecracker `jailer`. |
| `-jailer-chroot-base` | `/srv/jailer` | Chroot base directory for Firecracker `jailer`. |
| `-net-tap` | _(disabled)_ | Optional host TAP device attached as guest `eth0`. |
| `-net-guest-ip` | _(none)_ | Guest IPv4 CIDR (e.g. `172.16.0.2/30`). |
| `-net-gateway` | _(none)_ | Guest default gateway IPv4 (e.g. `172.16.0.1`). |
| `-net-dns` | `1.1.1.1` | DNS server written to `/etc/resolv.conf` when networking is enabled. |
| `-shutdown-mode` | `hibernate` | Action for live VMs on `SIGINT`/`SIGTERM`: `hibernate` or `stop`. |

Env: `OPENMACHINE_SSH_PUBKEY` (falls back to `~/.ssh/id_ed25519.pub` or `~/.ssh/id_rsa.pub`).

### `openmachine-edge`

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-listen` | `:8090` | HTTP/WebSocket listen address. |
| `-admin-sock` | `<tmp>/openmachine-hostd.sock` | Unix domain socket path for `openmachine-hostd`. |
| `-auth-token` | `$OPENMACHINE_EDGE_TOKEN` | Bearer token required on all non-`/healthz` endpoints. |
| `-domain` | `openmachine.dev` | Base domain for `<workspace-id>.<domain>` subdomain routing. |
| `-allowed-upstreams` | _(loopback only)_ | Comma-separated allowlist of upstream hosts or URL prefixes for `X-Upstream-URL`. |

### `openmachine-agent` (Guest PID 1)

| Kernel Cmdline / Env | Default | Description |
| :--- | :--- | :--- |
| `openmachine.profile=<profile>` / `OPENMACHINE_PROFILE` | `wolfi-dev-base` | Starts headless `labwc` + `wayvnc` on `:5900` for `wolfi-desktop-base`. |
| `openmachine.pubkey=<base64>` | _(none)_ | Appended to `/home/dev/.ssh/authorized_keys`. |
| `openmachine.packages=<base64-csv>` | _(none)_ | Installed in background via `apk add --no-cache` (strictly validated). |
| `openmachine.net=<ip/cidr>,<gw>,<dns>` | _(none)_ | Configures `eth0`, default route, and `/etc/resolv.conf` when `eth0` exists. |

---

## Host Daemon HTTP API

Served over `-admin-sock`. `start` and `config` accept JSON (`application/json`) or YAML (`application/x-yaml`, `text/yaml`).

| Method | Path | Description | Status Codes |
| :--- | :--- | :--- | :--- |
| `GET` | `/v1/workspaces` | List all persisted and active workspaces. | `200` |
| `GET` | `/v1/workspaces/{id}` | Get state, `guest_cid`, `config`, `telemetry`, and idle countdown. | `200`, `400`, `404` |
| `POST` | `/v1/workspaces/{id}/start` | Cold-boot or snapshot-wake workspace (optional policy override body). | `200`, `400`, `500` |
| `POST` | `/v1/workspaces/{id}/hibernate` | Pause, snapshot memory/CPU + CoW disks, and stop Firecracker. | `200`, `400`, `404`, `409`, `500` |
| `POST` | `/v1/workspaces/{id}/keep-alive` | Cancel active idle countdown and send `keep_alive_ack` to guest. | `200`, `400`, `404`, `409` |
| `POST` | `/v1/workspaces/{id}/upgrade` | Swap OS `rootfs.ext4` from golden image while preserving `/home/dev`. | `200`, `400`, `404`, `500` |
| `GET` | `/v1/workspaces/{id}/config` | Return active `WorkspaceConfig`. | `200`, `400`, `404` |
| `PUT` | `/v1/workspaces/{id}/config` | Validate and persist a YAML/JSON `WorkspaceConfig`. | `200`, `400`, `500` |
| `DELETE` | `/v1/workspaces/{id}` | Stop VM if running, cancel watchdog, and remove all workspace files. | `200`, `400`, `404`, `500` |
| `POST` | `/v1/workspaces/{id}/forward` | Bind host TCP address (`{"local_addr":"...","service":"ssh"\|"desktop"}`) to guest `AF_VSOCK`. | `200`, `400`, `500` |
| `GET` | `/v1/workspaces/{id}/tunnel?service=ssh\|desktop` | HTTP-hijacked raw bidirectional stream to guest `AF_VSOCK`. | `200`, `400`, `409` |

---

## Remote SSH & WebSocket Tunneling

1. Start `openmachine-edge` behind a TLS reverse proxy with an authentication token:

   ```bash
   export OPENMACHINE_EDGE_TOKEN="$(openssl rand -hex 32)"
   openmachine-edge -listen=127.0.0.1:8090 -admin-sock=/run/openmachine/hostd.sock -domain=openmachine.dev
   ```

2. Configure `~/.ssh/config` on your workstation and connect directly with `ssh`:

   ```bash
   openmachine ssh-config --domain openmachine.dev --edge-url https://edge.openmachine.dev --write
   export OPENMACHINE_EDGE_TOKEN="<token>"
   ssh demo.openmachine.dev
   ```

WebSocket tunneling is also available at `GET /v1/workspaces/{id}/ws?service=ssh|desktop` and `GET /ws?service=...` (with `X-Workspace-ID` or `<id>.<domain>` `Host` header).

---

## Security & Jailer

See [docs/SECURITY.md](docs/SECURITY.md) for the full threat model, Jailer invocation flags, UDS permission guidance, edge bearer auth, SSRF protection defaults, and SSH/package hardening.

---

## Testing & KVM Smoke Test

```bash
make test
# Or individually:
cargo test
go vet ./...
go test -race -v ./...

# Live Firecracker KVM end-to-end test (requires /dev/kvm, bin/firecracker, vmlinux.bin, rootfs.ext4):
./deploy/smoke-test-kvm.sh
```

`deploy/smoke-test-kvm.sh` verifies policy config, cold boot, `list`, SSH, `/home/dev` mount, passwordless `sudo`, `keep-alive`, graceful `hostd` restart recovery into `hibernated`, snapshot wake, OS `upgrade` preserving `/home/dev`, and `delete`.

---

## Systemd Deployment & Releases

```bash
sudo install -m 0755 bin/openmachine bin/openmachine-hostd bin/openmachine-edge /usr/local/bin/
sudo install -m 0644 deploy/systemd/openmachine-hostd.service deploy/systemd/openmachine-edge.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now openmachine-hostd openmachine-edge
```

Tagging `v*` triggers `.github/workflows/release.yml`, which runs tests, builds the binaries plus both `dev` and `desktop` Wolfi rootfs images with SPDX SBOMs, writes `SHA256SUMS.txt`, and publishes a GitHub Release.

---

## Developer DX, FinOps & macOS-Style Web UI

- **Developer DX (`openmachine-cli` / `hostd`):**
  - `openmachine fork <src> <dst>` — instant CoW workspace fork (`rootfs.ext4`, `home.ext4`, and snapshot state).
  - `openmachine checkpoint <create|list|restore|delete> <id> [name]` — named Time-Machine snapshots with ring-buffer pruning (`-max-checkpoints`).
  - `openmachine secrets <id> --file .env` — RAM-only secret injection to `/run/openmachine/env` (never persisted to `workspace.json`, automatically cleared before snapshotting).
  - `openmachine upload <id> <file>` — streams files into `/home/dev/Downloads` over `AF_VSOCK:5000`.
  - `openmachine code <id>` — opens VS Code Remote-SSH directly (or prints the `vscode-remote://` URI).
  - `openmachine start <id> --ephemeral` — auto-deletes disposable sandboxes on hibernate.
  - Auto port previews in `openmachine-edge` via `<port>-<workspace-id>.<domain>` (e.g., `3000-demo.openmachine.dev`).
- **Cloud Cost-Cutting (`internal/finops`, `internal/storage/archive.go`):**
  - `openmachine finops` / `GET /v1/finops` — running vs hibernated hours, estimated USD saved (`-hourly-vcpu-rate`, `-hourly-gib-rate`), and telemetry-driven right-sizing recommendations.
  - Office-hours `schedule:` block in `.openmachine.yaml` (`sleep_at`, `wake_at`, `timezone`, `weekends_off`).
  - Optional Firecracker differential snapshots (`-diff-snapshots`), warm-to-cold snapshot archiving (`-cold-store-dir` / `-cold-store-url`, `-cold-after`, `openmachine archive|unarchive <id>`), pre-warmed base snapshot pool (`-golden-snapshot-dir`), and spot eviction drain (`-spot-metadata-url`, `openmachine drain`).
- **Embedded macOS-Style Web UI (`internal/ui/`):**
  - Served directly by `openmachine-edge` at `/` and `/ui/` with zero external dependencies.
  - Features translucent dark/light glassmorphic chrome, swipeable Workspace Spaces, floating bottom Dock, `⌘K` Spotlight command palette, animated idle countdown ring, drag-and-drop File Bridge, Time-Machine checkpoint manager, zero-terminal App Store, live FinOps savings & right-sizing panel, and authenticated `/api/*` proxy.

---

## License

Licensed under the [Apache License 2.0](LICENSE).
