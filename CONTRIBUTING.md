# Contributing to OpenMachine

Thank you for contributing to **OpenMachine**! We welcome code, tests, benchmarks, documentation, security research, UI polish, issue triage, and design reviews.

This guide aligns with the organization-wide standards in [Chain-Risk/.github/CONTRIBUTING.md](https://github.com/Chain-Risk/.github/blob/main/CONTRIBUTING.md) and CNCF Sandbox best practices.

---

## Contribution Workflow

```mermaid
flowchart LR
    FORK["1. Fork & Branch"] --> CODE["2. Code, Tests & Benchmarks"]
    CODE --> COMMIT["3. git commit -s -S"]
    COMMIT --> PR["4. Open Pull Request"]
    PR --> GATE["5. Prow Bot (/ok-to-test)"]
    GATE --> CI["6. Split CI + DCO + govulncheck"]
    CI --> REVIEW["7. Maintainer Review & Merge"]
```

1. **Search existing issues & PRs** before opening a new one. For substantial features, start an issue to align on design.
2. **Fork and create a focused branch** from `main`.
3. **Keep changes minimal and cohesive** — avoid mixing unrelated refactors with behavior changes.
4. **Add tests (and benchmarks for hot paths)** and update documentation when behavior, flags, or APIs change.
5. **Sign and DCO-sign every commit** (see below).
6. **External PR CI Approval:** Our Prow-style bot ([`.github/workflows/prow-bot.yml`](.github/workflows/prow-bot.yml)) pauses CI on external fork PRs with `needs-ok-to-test`. A maintainer will review the diff and comment `/ok-to-test` to unlock CI checks.

---

## Required Commit Standards: DCO + Signed Commits

Every commit proposed for merging must satisfy **both** Chain-Risk requirements:

1. **Developer Certificate of Origin (DCO 1.1):** Every commit must contain a `Signed-off-by: Full Name <email@example.com>` trailer attesting to [developercertificate.org](https://developercertificate.org/). Validated by the [CNCF DCO-2 GitHub App](https://github.com/cncf/dco2) and [`.github/workflows/dco.yml`](.github/workflows/dco.yml).
2. **Cryptographic signature:** Commits must be signed using SSH, GPG, or S/MIME and show as **Verified** on GitHub.

```bash
# Create a compliant commit
git commit -s -S -m "feat(lifecycle): describe the change"

# Amend while preserving both DCO and signature
git commit --amend -s -S --no-edit

# Sign off all commits on a branch
git rebase --signoff origin/main
git push --force-with-lease
```

---

## Local Development & Verification

### Prerequisites

- Go `1.24+` (CI uses latest patched `stable` Go for `govulncheck`)
- Rust toolchain with `x86_64-unknown-linux-musl` target
- `e2fsprogs` (`mkfs.ext4`), `bash`, `curl`, `jq`
- `apko` or `docker` (for building Wolfi OS images)
- `/dev/kvm` + Firecracker binary + `vmlinux.bin` (only for live KVM smoke tests)

### Standard Checks

Run these before opening a PR:

```bash
# Format, vet, and race-test all Go packages
gofmt -l cmd internal
go vet ./...
go test -race -v ./...

# Build Go binaries
make go-bins

# Run Rust guest agent tests
cargo test

# Validate shell scripts
bash -n deploy/smoke-test-kvm.sh image/build-rootfs.sh

# Run Go microbenchmarks
make bench
```

Live Firecracker smoke test (on KVM-capable Linux hosts):

```bash
./deploy/smoke-test-kvm.sh
```

---

## CI Checks Reference

All checks run as **independent jobs** in [`.github/workflows/ci.yml`](.github/workflows/ci.yml) so a single failure never masks passing suites:

| Check | Purpose |
| :--- | :--- |
| `DCO & Signed Commits` | Validates `Signed-off-by` trailers and reports cryptographic verification status |
| `Lint, Vet & Security Checks` | `gofmt`, `go vet`, `bash -n`, workflow/apko YAML syntax, `govulncheck` |
| `Rust Guest Agent Tests` | `cargo test --verbose` |
| `Go Race Tests` | `go test -race -v ./...` |
| `Build Binaries & Wolfi Images` | Builds all binaries + `dev` and `desktop` Wolfi images + SPDX SBOMs |
| `Live Firecracker KVM Smoke Test` | End-to-end cold boot, SSH, `keep-alive`, hibernate/restart, `upgrade`, `delete` |
| `CI Summary` | Publishes an aggregate Markdown pass/fail table |

---

## Slash Commands (Maintainers)

| Command | Effect |
| :--- | :--- |
| `/ok-to-test` | Approves CI execution on an external contributor PR |
| `/retest` | Re-applies `ok-to-test` to re-run gated checks |
| `/hold` / `/unhold` | Adds or removes `do-not-merge/hold` |
| `/lgtm` | Marks PR as approved with the `lgtm` label |

---

## Security-Sensitive Changes

Changes touching `openmachine-edge` auth, SSRF controls, `openmachine-agent` path/package handling, Jailer sandboxing, secret wiping, or GitHub Actions (`pull_request_target`) must include negative/malformed-input tests and clearly document trust boundaries. See [`SECURITY.md`](SECURITY.md) and [`docs/SECURITY.md`](docs/SECURITY.md).

## Code of Conduct

All participants must follow our [`CODE_OF_CONDUCT.md`](CODE_OF_CONDUCT.md).
