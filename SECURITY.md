# Security Policy

Security and hardware isolation are core design goals of **OpenMachine**. This policy aligns with [Chain-Risk/.github/SECURITY.md](https://github.com/Chain-Risk/.github/blob/main/SECURITY.md).

## Reporting a Vulnerability

**Do not report suspected vulnerabilities in public issues, pull requests, or discussions.**

Preferred private disclosure channel:

1. Open [Chain-Risk/OpenMachine](https://github.com/Chain-Risk/OpenMachine) on GitHub.
2. Go to the **Security** tab and choose **Report a vulnerability** (GitHub Security Advisory).
3. If private vulnerability reporting is unavailable, contact the Chain-Risk organization owners via [github.com/Chain-Risk](https://github.com/Chain-Risk) to request a private channel.

Do not include real secrets, private keys, or customer data in reports.

## Supported Versions

| Version | Supported |
| :--- | :--- |
| `main` / `v1.0.x` | Yes |
| `< v1.0.0` | No (upgrade to latest `main` / `v1.0.x`) |

## Security Architecture & Hardening

For our full threat model, Jailer invocation, edge authentication, SSRF allowlist, `HttpOnly` cookie WebSocket authentication, RAM-only secret wiping, DCO-2 / signed commit controls, and Prow `pull_request_target` safety guarantees, see [`docs/SECURITY.md`](docs/SECURITY.md).
