# OpenMachine Architecture

OpenMachine separates the **control plane** (Go host daemon, edge proxy, declarative policy, FinOps metering), the **hardware isolation layer** (Firecracker KVM microVMs with optional Jailer), and the **guest supervisor** (static Rust/musl PID 1 agent running inside Wolfi OS).

---

## 1. High-Level Topology

```mermaid
flowchart TB
    subgraph Clients
        BROWSER["Web Browser (macOS-style UI + RFB 3.8 VNC Canvas)"]
        CLI["openmachine CLI / SSH ProxyCommand"]
        VSC["VS Code / Cursor Remote-SSH"]
    end

    subgraph Host["Bare-Metal / KVM Linux Host"]
        EDGE["openmachine-edge (:8090)<br/>Auth · SSRF Guard · Subdomain/Port Routing · WS↔vsock · UI"]
        HOSTD["openmachine-hostd (UDS 0600)<br/>Lifecycle · Watchdog · Scheduler · FinOps · CoW Storage"]
        COLD["Cold Store<br/>(Local Dir / HTTP S3 / R2)"]

        subgraph VM["Firecracker MicroVM (Optional Jailer Chroot)"]
            AGENT["openmachine-agent (PID 1, Rust/musl)"]
            SSHD["sshd (127.0.0.1:22)"]
            CHRONY["chronyd"]
            DESK["Xvfb + openbox + x11vnc<br/>(or labwc + wayvnc on :5900)"]
            ROOT["/ (/dev/vda, CoW rootfs.ext4)"]
            HOME["/home/dev (/dev/vdb, persistent home.ext4)"]
        end
    end

    BROWSER -->|HTTP /api + WSS /ws| EDGE
    CLI -->|UDS or WSS| EDGE
    CLI -->|HTTP / Hijack UDS| HOSTD
    VSC -->|ProxyCommand| CLI
    EDGE -->|HTTP / Hijack UDS| HOSTD
    HOSTD -->|API Socket| VM
    HOSTD -->|Archive / Restore| COLD
    HOSTD <-->|"AF_VSOCK :5000 Control RPC"| AGENT
    EDGE <-->|"AF_VSOCK :2222 SSH / :5900 VNC"| AGENT
    AGENT --- SSHD
    AGENT --- CHRONY
    AGENT --- DESK
    AGENT --- HOME
    AGENT --- ROOT
```

---

## 2. `AF_VSOCK` Multiplexing Map

Guest connectivity works with **zero guest network interface required** via Firecracker's host-side `vsock.sock` multiplexer (`CONNECT <port>\n` → `OK <host_port>\n`):

| Port | Direction | Protocol | Purpose |
| ---: | :--- | :--- | :--- |
| `5000` | Host → Guest | Newline-delimited JSON | `heartbeat`, `telemetry`, `snapshot_wake`, `idle_countdown`, `keep_alive_ack`, `sync`, `inject_secrets`, `clear_secrets`, `upload_file`, `list_files`, `download_file`, `delete_file`, `install_packages`, `remove_packages` |
| `2222` | Host → Guest | Raw TCP bridge | Forwarded to guest `127.0.0.1:22` (`sshd`) |
| `5900` | Host → Guest | Raw TCP bridge | Forwarded to guest `127.0.0.1:5900` (`x11vnc` / `wayvnc`) |

---

## 3. On-Disk Storage Layout

```text
<data-dir>/
└── workspaces/
    └── <workspace-id>/
        ├── workspace.json          # Atomic metadata (state, guest_cid, archived, config, usage)
        ├── rootfs.ext4             # CoW clone of golden Wolfi image (swapped on `upgrade`)
        ├── home.ext4               # Persistent sparse ext4 mounted at /home/dev (survives upgrades)
        ├── firecracker.sock        # Firecracker HTTP API socket
        ├── firecracker.log         # Hypervisor & serial console log
        ├── vsock.sock              # Firecracker host-side vsock multiplexer socket
        └── snapshots/
            ├── latest/
            │   ├── vmstate.bin     # CPU/device state snapshot
            │   ├── mem.bin         # Guest memory snapshot
            │   ├── rootfs.ext4     # CoW backup of rootfs at hibernate time
            │   └── home.ext4       # CoW backup of /home/dev at hibernate time
            └── checkpoints/
                └── <name>/         # Named Time-Machine ring-buffer checkpoints
```

---

## 4. Snapshot-on-Idle & Graceful Countdown State Machine

```mermaid
stateDiagram-v2
    [*] --> stopped
    stopped --> booting : start / wake
    booting --> running : cold boot or snapshot restore
    running --> running : idle >= timeout → 60s countdown (abort on activity / keep-alive)
    running --> snapshotting : countdown elapsed / hibernate / SIGTERM / schedule
    snapshotting --> hibernated : clear_secrets + sync + snapshot + stop
    hibernated --> booting : wake (sub-second restore + chronyc makestep)
    hibernated --> archived : idle >= cold_after (upload tar.gz, drop local mem.bin)
    archived --> hibernated : unarchive (auto on wake)
    running --> stopped : upgrade (sync + swap rootfs, keep home.ext4)
```

---

## 5. Consumer Desktop Streaming Flow

1. User opens `/` or `/ui/` on `openmachine-edge` (zero external CDN assets; embedded via `//go:embed`).
2. If authentication is enabled, the UI exchanges the bearer token via `POST /api/auth` for an `HttpOnly; SameSite=Lax` `om_session` cookie.
3. Clicking **Wake & Connect** calls `POST /api/workspaces/{id}/start`, then opens a WebSocket to `/v1/workspaces/{id}/ws?service=desktop`.
4. `openmachine-edge` bridges binary RFC 6455 frames through `openmachine-hostd`'s hijacked `/v1/workspaces/{id}/tunnel?service=desktop` straight to `AF_VSOCK:5900` inside the microVM.
5. The embedded **RFB 3.8 canvas client** renders `Raw` and `CopyRect` updates and forwards mouse/keyboard events in real time.

---

## 6. Key Design Invariants

- **Zero external Go dependencies:** `go.mod` uses only the Go standard library (`net/http`, `archive/tar`, `compress/gzip`, `crypto/*`, `embed`, etc.).
- **No silent data loss on stop/upgrade:** `syncGuest` flushes guest ext4 dirty buffers over `AF_VSOCK:5000` before stopping Firecracker.
- **No secrets in snapshots:** Ephemeral secrets live strictly in host RAM and guest `/run/openmachine/env`, wiped before `CreateSnapshot`.
- **Single-byte vsock handshake read:** `readLineExact` reads Firecracker's `OK <port>\n` byte-by-byte so greeting bytes (heartbeat / SSH banner / RFB header) are never consumed prematurely.
