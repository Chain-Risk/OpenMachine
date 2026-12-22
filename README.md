# OpenMachine

[![CI & KVM Smoke Test](https://github.com/Chain-Risk/OpenMachine/actions/workflows/ci.yml/badge.svg)](https://github.com/Chain-Risk/OpenMachine/actions/workflows/ci.yml)
[![DCO & Signed Commits](https://github.com/Chain-Risk/OpenMachine/actions/workflows/dco.yml/badge.svg)](https://github.com/Chain-Risk/OpenMachine/actions/workflows/dco.yml)
[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Go: stdlib-only](https://img.shields.io/badge/Go-zero--external--deps-00ADD8.svg)](go.mod)

**Cloud-native personal Linux workstation built on Wolfi OS, Firecracker KVM microVMs, `AF_VSOCK`, and a consumer-ready interactive OS-style Web Desktop.**

OpenMachine runs hardware-isolated developer and desktop environments as Firecracker microVMs on Linux hosts. Each workspace combines a reproducible `glibc`-compatible Wolfi rootfs (`apko` + SPDX SBOM), a persistent `/home/dev` volume (`/dev/vdb`), sub-second snapshot-on-idle hibernation, declarative `.openmachine.yaml` policies, FinOps cost-cutting, optional Jailer sandboxing, and zero-config remote access over `AF_VSOCK` and RFC 6455 WebSockets.

> **Project Maturity:** `v1.0.x` — maintained under [Chain-Risk](https://github.com/Chain-Risk) and **aligned with CNCF Sandbox standards** (open governance, Apache-2.0, DCO-2 + signed commits, SPDX SBOMs, Prow-style CI gating, reproducible benchmarks). OpenMachine is *not* currently an official CNCF project.

---

## Table of Contents

- [Key Capabilities](#key-capabilities)
- [Performance Highlights](#performance-highlights)
- [Architecture](#architecture)
- [Quick Start](#quick-start)
- [CLI Reference (`openmachine`)](#cli-reference-openmachine)
- [Configuration (`.openmachine.yaml`)](#configuration-openmachineyaml)
- [Daemon Flags & Environment Variables](#daemon-flags--environment-variables)
- [Host Daemon HTTP API](#host-daemon-http-api)
- [Web Desktop & Remote Access](#web-desktop--remote-access)
- [Security & Supply Chain](#security--supply-chain)
- [Testing, Benchmarks & Releases](#testing-benchmarks--releases)
- [Community, Governance & Contributing](#community-governance--contributing)
- [License](#license)

---

## Key Capabilities

| Area | Capabilities |
| :--- | :--- |
| **Isolation & Guest OS** | Firecracker KVM microVMs, optional **Jailer** (`chroot`, `seccomp`, UID/GID), `0600` admin UDS, Wolfi `dev` & `desktop` rootfs (`Xvfb`, `openbox`, `x11vnc`, `xterm`, `ttf-dejavu`, `fontconfig`, `mesa`) with SPDX SBOMs, static Rust/musl PID 1 agent. |
| **Lifecycle & Storage** | Cold boot, CoW rootfs clones, persistent `/home/dev` ext4 (`/dev/vdb`), `upgrade` OS swap preserving `/home/dev` (with pre-stop guest `sync`), atomic `workspace.json` restart recovery, graceful `SIGINT`/`SIGTERM` shutdown. |
| **Developer DX** | Instant CoW `fork`, Time-Machine `checkpoint` ring buffer, RAM-only `secrets` injection (`/run/openmachine/env`, wiped before snapshot), `upload`/browse/download/delete File Manager, live `apk` App Store, `code` VS Code Remote-SSH launch, `--ephemeral` sandboxes, `<port>-<id>.<domain>` live previews. |
| **Cloud Cost-Cutting** | Snapshot-on-Idle engine (deduplicated watchdog, 60s countdown + `keep-alive`), FinOps savings meter & right-sizing advisor (`openmachine finops`), office-hours `schedule:` policy, `Diff` snapshots, cold archive offloading (local/HTTP S3/R2), golden snapshot pool, spot eviction drain. |
| **Consumer Web Desktop** | Embedded zero-dependency macOS-style UI (`internal/ui/`) served by `openmachine-edge`: live **RFB 3.8 VNC canvas**, Simple/Pro mode toggle, glassmorphic modals, swipeable Spaces, floating Dock, `⌘K` Spotlight palette, countdown ring, File Manager, live App Store, and FinOps dashboard. |
| **CI & Governance** | Granular split CI jobs (`gofmt`, `go vet`, `bash -n`, YAML, `govulncheck`, Rust tests, Go `-race` tests, `dev`+`desktop` builds, live KVM smoke test, aggregate summary), free open-source DCO + signature check, and Prow-style `/ok-to-test` approval bot. |

---

## Performance Highlights

Measured on real hardware — see [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md) for full methodology, environment specs, and reproduction commands.

| Metric | Measured Result | Source |
| :--- | ---: | :--- |
| Snapshot wake + SSH reconnect (`demo`, `1024 MiB`) | **0.33 s** | Live Firecracker KVM CI ([`51087016600`](https://github.com/Chain-Risk/OpenMachine/actions/runs/51087016600)) |
| Cold boot (`config` → `start` → SSH ready) | **1.11 s** | Live Firecracker KVM CI |
| OS rootfs `upgrade` + verify `/home/dev` | **2.21 s** | Live Firecracker KVM CI |
| Workspace `delete` | **0.03 s** | Live Firecracker KVM CI |
| `BenchmarkUsageAccumulate` (FinOps meter) | **69.71 ns/op** (`0 allocs`) | `make bench` (Xeon 2.0 GHz, Go 1.24.3) |
| `BenchmarkValidateWorkspaceID` | **505.3 ns/op** (`0 allocs`) | `make bench` |
| `BenchmarkParseYAML` (`.openmachine.yaml`) | **27.24 µs/op** (`37 allocs`) | `make bench` |

---

## Architecture

```mermaid
flowchart LR
    UI["Web Desktop (RFB 3.8 Canvas)"] -->|HTTP /api + WSS /ws| EDGE["openmachine-edge (:8090)"]
    CLI["openmachine CLI / ProxyCommand"] -->|UDS or WSS| EDGE
    CLI -->|HTTP / Hijack UDS| HOSTD["openmachine-hostd (0600 UDS)"]
    EDGE -->|HTTP / Hijack UDS| HOSTD
    HOSTD -->|API Socket / Jailer| FC["Firecracker MicroVM"]
    HOSTD <-->|"AF_VSOCK :5000 Control"| AGENT["openmachine-agent (PID 1)"]
    EDGE <-->|"AF_VSOCK :2222 / :5900"| AGENT
    AGENT --- HOME["/home/dev (/dev/vdb)"]
```

Deep dive: [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) (`AF_VSOCK` map, storage layout, idle state machine, desktop streaming flow).

---

## Quick Start

### Prerequisites

- **Build:** Linux, Go `1.24+`, Rust (`x86_64-unknown-linux-musl`), `e2fsprogs`, and `apko` or `docker`.
- **Runtime (microVMs):** `/dev/kvm` (readable/writable), Firecracker binary (optional `jailer`), uncompressed kernel (`vmlinux.bin`).

### 1. Build binaries and Wolfi images

```bash
make build                   # builds Rust agent + Go binaries into bin/
PROFILE=dev make image       # builds image/out/dev-x86_64/rootfs.ext4 + SPDX SBOM
PROFILE=desktop make image   # builds image/out/desktop-x86_64/rootfs.ext4 + SPDX SBOM
```

### 2. Start `openmachine-hostd` and `openmachine-edge`

```bash
export OPENMACHINE_SSH_PUBKEY="$(cat ~/.ssh/id_ed25519.pub)"

./bin/openmachine-hostd \
  -data-dir=/var/lib/openmachine \
  -rootfs=image/out/dev-x86_64/rootfs.ext4 \
  -kernel=image/out/vmlinux.bin \
  -firecracker=bin/firecracker \
  -admin-sock=/tmp/openmachine-hostd.sock \
  -admin-sock-mode=0600

# Optional: start the Web Desktop & authenticated Wake-on-HTTP proxy
./bin/openmachine-edge -listen=127.0.0.1:8090 -admin-sock=/tmp/openmachine-hostd.sock
```

### 3. Manage workspaces

```bash
./bin/openmachine start demo
./bin/openmachine ssh demo
./bin/openmachine fork demo demo-pr
./bin/openmachine checkpoint create demo clean-state
./bin/openmachine finops
./bin/openmachine upgrade demo
./bin/openmachine hibernate demo
```

---

## CLI Reference (`openmachine`)

```text
openmachine <list|finops|drain|start|hibernate|keep-alive|status|config|upgrade|fork|checkpoint|secrets|upload|archive|unarchive|delete|forward|desktop|proxy|ssh|ssh-config|code> [args...]
```

| Command | Description |
| :--- | :--- |
| `list` / `finops` / `drain` | List workspaces; view USD savings & right-sizing advice; gracefully hibernate all live VMs. |
| `start <id> [--config <path>] [--ephemeral]` | Boot or wake workspace (auto-loads `.openmachine.yaml`); `--ephemeral` auto-deletes on sleep. |
| `status <id>` / `keep-alive <id>` | Inspect runtime state, telemetry, countdown, and FinOps stats; cancel idle countdown. |
| `hibernate <id>` / `upgrade <id>` / `delete <id>` | Snapshot & stop; swap OS rootfs preserving `/home/dev`; destroy workspace. |
| `config <id> [--file <path>]` | View or validate/persist a YAML or JSON policy file. |
| `fork <src> <dst>` | Instant CoW clone (OS rootfs, `/home/dev`, and memory snapshot if present). |
| `checkpoint <create\|list\|restore\|delete> <id> [name]` | Manage named Time-Machine CoW checkpoints (`-max-checkpoints` ring buffer). |
| `secrets <id> --file <.env>` | Store secrets in host RAM and inject to guest `/run/openmachine/env` (wiped on snapshot). |
| `upload <id> <file>` | Upload a file into `/home/dev/Downloads` over `AF_VSOCK:5000`. |
| `archive <id>` / `unarchive <id>` | Offload or restore snapshots via cold storage (`-cold-store-dir` / `-cold-store-url`). |
| `forward <id> [addr]` / `desktop <id> [addr]` | Forward local TCP to guest `AF_VSOCK:2222` (SSH) or `5900` (VNC). |
| `proxy <id> [--service ssh\|desktop] [--edge-url <url>]` | Stdio-to-`AF_VSOCK` SSH `ProxyCommand` (local UDS or remote WebSocket). |
| `ssh <id> [args...]` / `code <id>` / `ssh-config [--write]` | One-command SSH, VS Code Remote-SSH attach, and idempotent `~/.ssh/config` wildcard setup. |

Key CLI env vars: `OPENMACHINE_HOSTD_SOCK`, `OPENMACHINE_SSH_IDENTITY`, `OPENMACHINE_SSH_STRICT_HOST_KEY` (default `accept-new`), `OPENMACHINE_EDGE_URL`, `OPENMACHINE_EDGE_TOKEN`.

---

## Configuration (`.openmachine.yaml`)

```yaml
version: "1"
profile: wolfi-desktop-base # "wolfi-dev-base" or "wolfi-desktop-base"
vcpu_count: 2               # 1..32
mem_size_mib: 2048          # 256..65536
home_size_mb: 4096          # 256..1048576
ephemeral: false
packages: [go, ripgrep]

idle_policy:
  timeout_minutes: 15       # 0 disables auto-hibernate
  countdown_seconds: 60     # 0 hibernates immediately
  keep_alive_ports: [3000, 8080]
  keep_alive_processes: [python3]
  auto_wake_on_http: true

schedule:
  sleep_at: "19:00"
  wake_at: "09:00"
  timezone: "Asia/Kolkata"
  weekends_off: true
```

---

## Daemon Flags & Environment Variables

### `openmachine-hostd`

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-data-dir` | `<tmp>/openmachine-data` | Workspace disks, snapshots, and `workspace.json` metadata root. |
| `-rootfs` / `-kernel` / `-firecracker` | `image/out/...`, `bin/firecracker` | Golden Wolfi rootfs, guest kernel, Firecracker binary. |
| `-admin-sock` / `-admin-sock-mode` | `<tmp>/openmachine-hostd.sock`, `0600` | Control UDS path and octal permissions. |
| `-jailer`, `-jailer-uid`, `-jailer-gid`, `-jailer-chroot-base` | _(disabled)_, `0`, `0`, `/srv/jailer` | Optional Firecracker Jailer sandboxing. |
| `-net-tap`, `-net-guest-ip`, `-net-gateway`, `-net-dns` | _(disabled)_, `1.1.1.1` | Optional host TAP device & guest `eth0` network config. |
| `-shutdown-mode` | `hibernate` | `SIGINT`/`SIGTERM` action for live VMs (`hibernate` or `stop`). |
| `-diff-snapshots` / `-golden-snapshot-dir` | `false`, _(none)_ | Differential snapshots; pre-warmed base snapshot pool. |
| `-cold-store-dir` / `-cold-store-url` / `-cold-after` | _(disabled)_, `24h` | Warm-to-cold snapshot archive destination & threshold. |
| `-max-checkpoints` | `5` | Named checkpoint ring-buffer retention limit. |
| `-hourly-vcpu-rate` / `-hourly-gib-rate` | `0.035`, `0.004` | FinOps pricing rates for USD savings estimates. |
| `-spot-metadata-url` | _(disabled)_ | Spot-termination webhook triggering hibernate drain on HTTP `200`. |

Env: `OPENMACHINE_SSH_PUBKEY`.

### `openmachine-edge`

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-listen` / `-admin-sock` | `:8090`, `<tmp>/openmachine-hostd.sock` | Listen address and `hostd` UDS path. |
| `-auth-token` | `$OPENMACHINE_EDGE_TOKEN` | Bearer token (also exchangeable via `POST /api/auth` for `HttpOnly` cookie). |
| `-domain` | `openmachine.dev` | Base domain for `<id>.<domain>` and `<port>-<id>.<domain>` previews. |
| `-allowed-upstreams` | _(loopback only)_ | Explicit SSRF allowlist for `X-Upstream-URL`. |

---

## Host Daemon HTTP API

Served over `-admin-sock`: `GET /v1/workspaces`, `GET /v1/finops`, `POST /v1/host/drain`, `GET /v1/workspaces/{id}`, `POST /v1/workspaces/{id}/{start,hibernate,keep-alive,upgrade,fork,archive,unarchive}`, `GET|PUT /v1/workspaces/{id}/config`, `DELETE /v1/workspaces/{id}`, `GET|POST /v1/workspaces/{id}/checkpoints`, `POST /v1/workspaces/{id}/checkpoints/{name}/restore`, `DELETE /v1/workspaces/{id}/checkpoints/{name}`, `PUT /v1/workspaces/{id}/secrets`, `GET|POST|DELETE /v1/workspaces/{id}/files`, `GET /v1/workspaces/{id}/files/download`, `POST /v1/workspaces/{id}/packages`, `POST /v1/workspaces/{id}/forward`, and `GET /v1/workspaces/{id}/tunnel?service=ssh|desktop`.

---

## Web Desktop & Remote Access

- **Open in Browser:** Visit `http://127.0.0.1:8090/` (or `/ui/`) for the embedded macOS-style desktop: live **RFB 3.8 VNC canvas** (`/v1/workspaces/{id}/ws?service=desktop`), **Simple Mode / Pro Mode**, glassmorphic modals, File Manager (browse, drag-and-drop upload, download, delete), live App Store (`apk add`/`del`), Time-Machine backups, `⌘K` Spotlight, swipeable Spaces, and FinOps savings panel.
- **Zero-Config Remote SSH:**

  ```bash
  openmachine ssh-config --domain openmachine.dev --edge-url https://edge.openmachine.dev --write
  export OPENMACHINE_EDGE_TOKEN="<token>"
  ssh demo.openmachine.dev
  ```

---

## Security & Supply Chain

- Threat model & hardening guide: [`docs/SECURITY.md`](docs/SECURITY.md)
- Private vulnerability reporting: [`SECURITY.md`](SECURITY.md)
- Zero external Go dependencies (`go.mod`), `govulncheck` in CI, SPDX SBOMs per Wolfi image, `SHA256SUMS.txt` on releases, DCO-2 + cryptographic commit signing, and Prow-style `/ok-to-test` isolation for external fork PRs.

---

## Testing, Benchmarks & Releases

```bash
make test                    # cargo test + go test -race ./...
make bench                   # reproducible Go microbenchmarks
gofmt -l cmd internal        # formatting check
go vet ./...                 # static checks
./deploy/smoke-test-kvm.sh   # live Firecracker KVM end-to-end test (requires /dev/kvm)
```

Systemd units live in [`deploy/systemd/`](deploy/systemd/). Tagging `v*` triggers [`.github/workflows/release.yml`](.github/workflows/release.yml) to publish binaries, `dev` + `desktop` Wolfi rootfs images, SPDX SBOMs, and `SHA256SUMS.txt`.

---

## Community, Governance & Contributing

- [`CONTRIBUTING.md`](CONTRIBUTING.md) — developer guide, DCO-2 + signed commits (`git commit -s -S`), Prow `/ok-to-test` workflow
- [`CONTRIBUTORS.md`](CONTRIBUTORS.md) — contributor recognition & onboarding
- [`MAINTAINERS.md`](MAINTAINERS.md) — current maintainers & responsibilities
- [`GOVERNANCE.md`](GOVERNANCE.md) — CNCF Sandbox-aligned roles & decision making
- [`CODE_OF_CONDUCT.md`](CODE_OF_CONDUCT.md) — community expectations & reporting
- [`ROADMAP.md`](ROADMAP.md) — completed milestones & planned releases
- [`ADOPTERS.md`](ADOPTERS.md) — adopters roster
- [`SUPPORT.md`](SUPPORT.md) — support channels & diagnostics checklist
- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) · [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md) · [`docs/SECURITY.md`](docs/SECURITY.md)

---

## License

Licensed under the [Apache License 2.0](LICENSE).
