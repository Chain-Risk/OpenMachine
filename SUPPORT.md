# Support

Thank you for using **OpenMachine**!

This policy aligns with [Chain-Risk/.github/SUPPORT.md](https://github.com/Chain-Risk/.github/blob/main/SUPPORT.md).

## Getting Help

- **Documentation:** Start with [`README.md`](README.md), [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md), [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md), and [`docs/SECURITY.md`](docs/SECURITY.md).
- **Bug reports:** Open a GitHub Issue in [Chain-Risk/OpenMachine](https://github.com/Chain-Risk/OpenMachine/issues) with reproduction steps, OS/kernel version, Go/Rust versions, and sanitized logs.
- **Feature requests:** Open a GitHub Issue describing the use case, proposed design, and alternatives considered.
- **Security vulnerabilities:** **Do not open public issues.** Follow [`SECURITY.md`](SECURITY.md).

## Diagnostics Checklist

Before filing a bug report, please collect (redacting tokens and private keys):

1. OpenMachine version / commit SHA
2. Host OS, kernel (`uname -a`), and `/dev/kvm` availability (`ls -l /dev/kvm`)
3. `openmachine-hostd` and `firecracker.log` output
4. Relevant `.openmachine.yaml` (with secrets removed)
