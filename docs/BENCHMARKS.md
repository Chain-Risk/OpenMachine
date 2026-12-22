# Benchmarks

This document records **measured, reproducible** benchmarks for OpenMachine — separating local Go microbenchmarks from live Firecracker KVM CI measurements. We never publish synthetic or estimated performance numbers as measured results.

---

## 1. Go Control-Plane Microbenchmarks

**Environment:**
- **CPU:** `Intel(R) Xeon(R) CPU @ 2.00GHz` (`4` cores, `linux/amd64`)
- **Go:** `go1.24.3`
- **Command:** `make bench` (runs `go test -run='^$' -bench=. -benchmem -benchtime=1s ./internal/config ./internal/finops ./internal/storage`)

| Benchmark | Operations | Time / op | Memory / op | Allocs / op | Notes |
| :--- | ---: | ---: | ---: | ---: | :--- |
| `BenchmarkUsageAccumulate-4` | 16,945,225 | **69.71 ns** | 0 B | 0 | Zero-alloc FinOps state transition accounting |
| `BenchmarkValidateWorkspaceID-4` | 2,361,346 | **505.3 ns** | 0 B | 0 | Strict single-segment ID & path-traversal check |
| `BenchmarkAdvise-4` | 784,770 | **1.44 µs** | 288 B | 8 | Right-sizing recommendation evaluation |
| `BenchmarkValidateConfig-4` | 91,969 | **13.22 µs** | 800 B | 12 | Full `.openmachine.yaml` schema + regex validation |
| `BenchmarkParseYAML-4` | 42,399 | **27.24 µs** | 2,312 B | 37 | Zero-dependency YAML subset parse + validate |
| `BenchmarkSaveAndLoadMetadata-4` | 2,198 | **641.68 µs** | 6,571 B | 46 | Atomic temp write + `rename` + JSON read/decode |

---

## 2. Live Firecracker KVM Lifecycle Timings (CI)

Measured on GitHub Actions `ubuntu-latest` (`x86_64`, nested `/dev/kvm`, Linux guest kernel `6.1.102`, `2 vCPU` / `1024 MiB` workspace `demo`, Wolfi `dev` rootfs) in CI run [`51087016600`](https://github.com/Chain-Risk/OpenMachine/actions/runs/51087016600):

| Stage | Measured Wall Time | Details |
| :--- | ---: | :--- |
| Cold boot (`config` → `start` → SSH ready) | **1.11 s** | CoW rootfs provision + Firecracker boot + `openmachine-agent` PID 1 init |
| Initial SSH handshake & `uname -a` | **1.25 s** | Includes `sshd` start and `AF_VSOCK:2222` bridge readiness |
| **Snapshot wake + SSH reconnect** | **0.33 s** | Sub-second restore from `vmstate.bin` + `mem.bin` + clock resync (`snapshot-wake-ok`) |
| OS rootfs `upgrade` + cold boot + verify | **2.21 s** | Guest `sync`, rootfs swap, reboot, `/home/dev/persist.txt` preserved |
| Workspace `delete` | **0.03 s** | Stop VMM, cancel watchdog, remove workspace directory |
| **Total end-to-end smoke test (all 6 stages)** | **14.7 s** | Includes graceful `SIGTERM` hibernate + `hostd` restart recovery |

### CI Pipeline Job Durations (`51087016600`)

| Job | Duration |
| :--- | ---: |
| `DCO & Signed Commits` | ~4 s |
| `Lint, Vet & Security Checks` (`gofmt`, `go vet`, `bash -n`, YAML, `govulncheck`) | 31 s |
| `Rust Guest Agent Tests` (`7/7`) | 32 s |
| `Go Race Tests` (`-race`) | 45 s |
| `Build Binaries & Wolfi Images` (`dev` + `desktop` + SPDX SBOMs) | 2 m 18 s |
| `Live Firecracker KVM Smoke Test` | 27 s |

---

## 3. Reproducing Benchmarks

```bash
# Control-plane Go microbenchmarks
make bench

# Compare before/after with benchstat (optional external tool)
go test -run='^$' -bench=. -benchmem -count=5 ./internal/config ./internal/finops ./internal/storage > bench.txt

# End-to-end live KVM smoke test timing (requires /dev/kvm)
time ./deploy/smoke-test-kvm.sh
```

## 4. Planned Bare-Metal Benchmarks (`v1.1`)

- Concurrent multi-VM density (50 / 100 / 200 hibernated vs active microVMs per 64 GiB host)
- `Full` vs `Diff` snapshot size & cold-archive compression ratios on NVMe + S3/R2
- `AF_VSOCK` vs virtio-net SSH/WebSocket throughput and tail latency (`p50`/`p95`/`p99`)
- `Xvfb` + `x11vnc` RFB 3.8 frame latency over browser WebSockets
