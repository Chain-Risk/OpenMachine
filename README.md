# OpenMachine

**Minimal Cloud-Native Personal Linux Workstation Built on Wolfi OS, Firecracker MicroVMs, and Zero-Config Remote Tooling**

OpenMachine behaves like a personal computer accessible from anywhere—combining a reproducible, glibc-compatible Wolfi user space (`apko`), hardware-isolated Firecracker KVM microVMs, Snapshot-on-Idle lifecycle management, and both zero-config developer tooling (CLI & VS Code Remote-SSH) and an optional lightweight, translucent desktop UI.

---

## Core Architecture

- **Wolfi User Space (`apko` / `apk`):** Minimal, declarative root filesystems with full `glibc` compatibility, dynamic `apk add` package customization, and verifiable SPDX SBOMs.
- **Firecracker KVM MicroVMs:** Fast cold boot and full memory/CPU state snapshotting on an upstream Linux 6.6 LTS guest kernel (`vmlinux`), isolated via Jailer (`seccomp`, `cgroups`, network namespaces).
- **Persistent State Separation:** Immutable/layered OS root filesystems separated from a persistent `/home/dev` block volume that survives OS updates and freezes.
- **Zero-Config Developer Connectivity:** Automatic `~/.ssh/config` wildcard routing (`*.openmachine.dev`) over an authenticated TLS WebSocket-to-`AF_VSOCK` edge proxy with SSH agent forwarding and local port tunneling.
- **Snapshot-on-Idle Engine:** Multi-signal activity detection (PTY traffic, CPU baseline, background processes, listening ports) with a 60-second graceful countdown before pausing the microVM to disk and releasing host compute.
- **Dual Workspace Profiles:**
  - `wolfi-dev-base`: Ultra-slim CLI and VS Code Remote-SSH environment.
  - `wolfi-desktop-base`: Lightweight, translucent macOS-inspired Wayland desktop (`labwc` + `wayvnc`) streamed directly to any browser.

---

## Repository Structure

```text
OpenMachine/
├── cmd/
│   ├── openmachine-cli/       # Local CLI & SSH ProxyCommand
│   ├── openmachine-agent/     # Guest PID 1 supervisor & AF_VSOCK telemetry daemon
│   ├── openmachine-hostd/     # Bare-metal KVM host daemon (firecracker-go-sdk)
│   └── openmachine-edge/      # Edge Wake-on-Request WebSocket proxy
├── internal/
│   ├── config/                # .openmachine.yaml declarative policy parser
│   ├── vsock/                 # Host <-> Guest AF_VSOCK RPC protocol
│   ├── storage/               # Snapshot & Copy-on-Write overlay manager
│   └── desktop/               # Lightweight desktop session configuration
├── image/
│   ├── apko-dev.yaml          # Minimal developer rootfs manifest
│   ├── apko-desktop.yaml      # Minimal translucent desktop rootfs manifest
│   └── build-rootfs.sh        # Reproducible ext4 image & SPDX SBOM builder
└── deploy/
    └── firecracker/           # Kernel setup & Jailer configuration templates
