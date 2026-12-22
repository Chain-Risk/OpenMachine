# OpenMachine Security Model

This document summarizes the security boundaries, hardening flags, supply-chain controls, and operational recommendations for running **OpenMachine `v1.0`**. See also [`../SECURITY.md`](../SECURITY.md) for vulnerability disclosure instructions.

---

## 1. Host Isolation & Sandboxing

- **Hardware Virtualization:** Each workspace runs in its own Firecracker KVM microVM with a dedicated guest kernel (`vmlinux.bin`), a Copy-on-Write OS disk (`rootfs.ext4`), and an isolated persistent `/home/dev` volume (`home.ext4`).
- **Firecracker Jailer (Recommended for Multi-Tenant Hosts):** Enable the Jailer wrapper on `openmachine-hostd` to isolate each VMM process in a dedicated chroot, non-root UID/GID, seccomp policy, and optional network namespace:

  ```bash
  openmachine-hostd \
    -jailer=/usr/local/bin/jailer \
    -jailer-uid=10001 \
    -jailer-gid=10001 \
    -jailer-chroot-base=/srv/jailer
  ```

- **Admin Socket Permissions:** `openmachine-hostd` restricts its control Unix domain socket to mode `0600` by default (configurable via `-admin-sock-mode`). Run `openmachine-hostd` and `openmachine-edge` under dedicated service accounts.
- **Graceful Shutdown & Page-Cache Safety:** `ShutdownAll` and `Upgrade` invoke the guest `sync` RPC before terminating Firecracker to avoid dirty ext4 journals or data loss.

---

## 2. Edge Proxy Hardening (`openmachine-edge`)

- **Authentication:** Set `-auth-token` or `OPENMACHINE_EDGE_TOKEN` whenever exposing `openmachine-edge` beyond loopback. All endpoints except `/healthz` and static UI assets enforce constant-time comparison (`crypto/subtle.ConstantTimeCompare`) against either `Authorization: Bearer <token>` or the `om_session` `HttpOnly; SameSite=Lax` cookie issued by `POST /api/auth`.
- **Browser WebSocket Auth Without URL Tokens:** The embedded VNC canvas authenticates via the `om_session` cookie rather than query-string tokens, preventing secrets from leaking into proxy/browser access logs.
- **TLS Termination:** Terminate TLS in front of `openmachine-edge` (Caddy, nginx, Envoy) so bearer tokens, cookies (`Secure` flag auto-enabled when `r.TLS != nil` or `X-Forwarded-Proto: https`), and WebSocket tunnels are encrypted in transit (`wss://`).
- **SSRF Protection:** `X-Upstream-URL` reverse proxying is restricted to loopback addresses (`127.0.0.1`, `::1`, `localhost`) by default. Use `-allowed-upstreams` to explicitly allowlist additional hosts or URL prefixes.
- **Input Validation:** Workspace IDs and checkpoint names are validated against `^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$` across `storage`, `lifecycle`, `hostd`, and `edge`.

---

## 3. Guest & Ephemeral Secret Security

- **SSH Hardening:** Guest `sshd` disables root login and password authentication (`image/sshd_openmachine.conf`), accepting public keys only (`openmachine.pubkey=` bootarg or `/etc/openmachine/authorized_keys`). `openmachine ssh` defaults to `StrictHostKeyChecking=accept-new` (override via `OPENMACHINE_SSH_STRICT_HOST_KEY`).
- **Guest File Manager Boundaries:** `list_files`, `download_file`, and `delete_file` resolve paths strictly relative to `/home/dev` via `resolve_safe_rel_path`, rejecting `..`, absolute escapes, and root-home deletion. Downloads are capped at 4 MiB per request.
- **Ephemeral Secret Injection:** Secrets pushed via `PUT /v1/workspaces/{id}/secrets` are stored **only in host RAM** (never serialized to `workspace.json`), injected into guest `tmpfs` (`/run/openmachine/env`, mode `0600`, owned by `dev:dev`), validated against `^[A-Za-z_][A-Za-z0-9_]*$`, and wiped via `clear_secrets` before `CreateSnapshot`.
- **Declarative Package Validation:** `.openmachine.yaml` `packages` and live App Store RPCs validate package names against `^[a-zA-Z0-9][a-zA-Z0-9._+-]*$` on both host and guest, invoking `Command::new("apk")` directly with zero shell interpolation.
- **Desktop VNC Loopback Scope:** `x11vnc` / `wayvnc` binds strictly to guest `127.0.0.1:5900` (`-localhost`) and is reachable only through `AF_VSOCK:5900` behind `openmachine-edge` authentication.

---

## 4. Supply-Chain & CI Security

- **Zero External Go Dependencies:** `go.mod` contains only the Go standard library, eliminating third-party Go dependency risk.
- **Vulnerability Scanning:** CI runs `govulncheck ./...` on the latest patched `stable` Go toolchain (`Lint, Vet & Security Checks`).
- **SPDX SBOMs & Checksums:** Every Wolfi `dev` and `desktop` rootfs build emits `sbom-index.spdx.json`. Tagged releases include `SHA256SUMS.txt`.
- **DCO-2 & Signed Commits:** Every PR commit is validated for `Signed-off-by:` trailers (CNCF DCO-2 + `.github/workflows/dco.yml`) and cryptographic signature status is reported in the job summary.
- **Untrusted Fork PR Isolation:** `.github/workflows/prow-bot.yml` handles `pull_request_target` / `issue_comment` events **without ever checking out or executing untrusted fork code**. CI jobs require either same-repo origin, maintainer association, or explicit `/ok-to-test` approval.
