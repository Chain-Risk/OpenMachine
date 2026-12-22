# Roadmap

OpenMachine follows a transparent, milestone-based roadmap aligned with **CNCF Sandbox** stewardship.

## Completed

### v0.1 – v0.5 (Foundation & Policy Engine)
- Reproducible Wolfi `dev` rootfs (`apko`) with `glibc`, `openssh-server`, `sudo`, `chrony`, and SPDX SBOMs.
- Firecracker KVM microVM cold boot, CoW rootfs clones, persistent `/home/dev` (`/dev/vdb`), full memory/CPU snapshot & restore.
- Rust/musl PID 1 guest agent (`openmachine-agent`) with zombie reaper, `lo` bring-up, SSH key injection, and `AF_VSOCK` bridges (`5000`, `2222`, `5900`).
- Zero-dependency `.openmachine.yaml` parser, atomic `workspace.json` persistence, CID reuse, deduplicated idle watchdog, 60s countdown + `keep-alive`.

### v1.0 (Hardened Release, DX, FinOps & Consumer Web Desktop)
- Optional Firecracker **Jailer** sandboxing, hostd `0600` UDS, and TAP/NAT guest networking (`-net-tap`).
- Hardened `openmachine-edge` (constant-time bearer auth, `HttpOnly` cookie exchange, SSRF allowlist, `<workspace>.<domain>` and `<port>-<workspace>.<domain>` routing, RFC 6455 WebSocket-to-`AF_VSOCK` tunnel).
- CLI `proxy`, `ssh-config`, `upgrade` (OS rootfs swap preserving `/home/dev` with pre-stop guest `sync`), `fork`, `checkpoint`, `secrets` (RAM-only `/run/openmachine/env`), `upload`, `code`, `finops`, `archive`/`unarchive`, and `drain`.
- Cloud cost-cutting: FinOps savings meter, right-sizing advisor, office-hours schedules, Firecracker `Diff` snapshot mode, cold archive offloading (local/HTTP S3/R2), pre-warmed golden snapshots, and spot eviction watcher.
- Verified Wolfi `desktop` image (`Xvfb`, `openbox`, `x11vnc`, `xterm`, `ttf-dejavu`, `fontconfig`, `mesa`) + embedded macOS-style Web UI with RFB 3.8 VNC canvas, Simple/Pro mode, glassmorphic modals, File Manager, and live App Store.
- Granular split CI jobs, `govulncheck`, free open-source DCO + signature check, Prow-style `ok-to-test` approval bot, and `v*` release workflow.

## Planned

### v1.1 (Multi-User & Dynamic Scaling)
- [ ] OIDC / OAuth2 user authentication with per-user workspace isolation.
- [ ] `virtio-balloon` dynamic memory reclamation driven by guest telemetry.
- [ ] Full `aarch64` CI build, rootfs verification, and release artifacts.
- [ ] In-browser terminal window (`xterm.js` / lightweight PTY over WebSocket-to-`AF_VSOCK`).
- [ ] Dedicated bare-metal NVMe benchmark suite & regression tracking.

### v1.2+ (Incubation / Graduation Readiness)
- [ ] Multi-host scheduling control plane & distributed snapshot placement.
- [ ] OpenTelemetry / Prometheus metrics endpoint on `openmachine-hostd` and `openmachine-edge`.
- [ ] Independent third-party security audit and OpenSSF Best Practices badge.
