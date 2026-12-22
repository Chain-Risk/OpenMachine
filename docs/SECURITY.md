# OpenMachine Security Model

This document summarizes the security boundaries, hardening flags, and operational recommendations for running OpenMachine `v1.0`.

## Host Isolation & Sandboxing

- **Hardware Virtualization:** Each workspace runs in its own Firecracker KVM microVM with a dedicated kernel and rootfs copy (`rootfs.ext4`) plus an isolated persistent `/home/dev` block volume (`home.ext4`).
- **Firecracker Jailer (Recommended for Multi-Tenant Hosts):** Enable the Jailer wrapper on `openmachine-hostd` to isolate each VMM process inside a dedicated chroot, UID/GID, seccomp policy, and optional network namespace:

  ```bash
  openmachine-hostd \
    -jailer=/usr/local/bin/jailer \
    -jailer-uid=10001 \
    -jailer-gid=10001 \
    -jailer-chroot-base=/srv/jailer
  ```

- **Admin Socket Permissions:** `openmachine-hostd` restricts its control Unix domain socket to mode `0600` by default (configurable via `-admin-sock-mode`). Run `openmachine-hostd` and `openmachine-edge` under dedicated service users or a tightly scoped group.

## Edge Proxy Hardening (`openmachine-edge`)

- **Authentication:** Set `-auth-token` or `OPENMACHINE_EDGE_TOKEN` whenever exposing `openmachine-edge` beyond loopback. All endpoints except `/healthz` enforce `Authorization: Bearer <token>` using constant-time comparison (`crypto/subtle.ConstantTimeCompare`).
- **TLS Termination:** Terminate TLS in front of `openmachine-edge` (e.g., Caddy, nginx, Envoy) so bearer tokens and WebSocket-to-`AF_VSOCK` SSH/desktop tunnels are encrypted in transit (`wss://`).
- **SSRF Protection:** `X-Upstream-URL` reverse proxying is restricted to loopback addresses (`127.0.0.1`, `::1`, `localhost`) by default. Pass `-allowed-upstreams` with an explicit comma-separated allowlist of hosts or URL prefixes if non-loopback targets are required.
- **Input Validation:** Workspace IDs are strictly validated against `^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$` across `storage`, `lifecycle`, `hostd`, and `edge` to prevent path traversal.

## Guest & Policy Security

- **SSH Hardening:** Guest `sshd` disables root login and password authentication (`image/sshd_openmachine.conf`), accepting public keys only (`openmachine.pubkey=` bootarg or `/etc/openmachine/authorized_keys`). `openmachine ssh` defaults to `StrictHostKeyChecking=accept-new` (override via `OPENMACHINE_SSH_STRICT_HOST_KEY`).
- **Declarative Package Validation:** `.openmachine.yaml` `packages` are validated against `^[a-zA-Z0-9][a-zA-Z0-9._+-]*$` on both the host and inside `openmachine-agent`, and executed directly via `Command::new("apk")` without invoking a shell.
- **Supply Chain Integrity:** Every Wolfi rootfs image build emits an SPDX SBOM (`sbom-index.spdx.json`), and tagged releases include `SHA256SUMS.txt`.
