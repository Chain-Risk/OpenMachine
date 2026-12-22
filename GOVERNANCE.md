# Governance

**OpenMachine** is an open-source project under the **Chain-Risk** organization. Its governance is designed to align with **CNCF Sandbox** project expectations and [Chain-Risk/.github/GOVERNANCE.md](https://github.com/Chain-Risk/.github/blob/main/GOVERNANCE.md).

> Note: OpenMachine is *aligned with* CNCF Sandbox best practices and is not currently an official CNCF project.

## Principles

1. **Security First:** Isolation, least privilege, and supply-chain integrity take priority over convenience.
2. **Vendor Neutrality:** OpenMachine favors open standards (OCI/apko, SPDX, RFB, `AF_VSOCK`, Firecracker, RFC 6455 WebSockets) and avoids hard lock-in to any single cloud vendor.
3. **Open & Merit-Based:** Technical decisions are documented openly in issues and pull requests and evaluated on evidence, benchmarks, and maintainability.
4. **Honest Maturity:** Documentation clearly distinguishes implemented capabilities, experimental features, and roadmap items.

## Roles

- **Contributors:** Anyone participating via issues, PRs, reviews, docs, benchmarks, or security reports.
- **Maintainers ([`MAINTAINERS.md`](MAINTAINERS.md)):** Stewards with write access responsible for technical direction, PR reviews, `/ok-to-test` CI approval, releases, and security response.
- **Organization Owners:** Administer GitHub org settings, rulesets, DCO-2 enforcement, and access controls across `Chain-Risk`.

## Decision Making

- **Routine changes:** Approved via PR review, passing independent CI checks, DCO-2 sign-off, and maintainer merge.
- **Architectural / breaking changes:** Proposed via a GitHub Issue or RFC-style PR using **lazy consensus** (minimum 72-hour comment period once multiple maintainers are active).
- **Disagreements:** Resolved constructively through technical evidence and benchmarks; if unresolved, maintainers record a documented decision in the tracking issue.

## Maintainer Lifecycle

- **Adding maintainers:** Any current maintainer may nominate a contributor with sustained, high-trust contributions; approval requires consensus of existing maintainers.
- **Stepping down / inactivity:** Maintainers may transition to Emeritus status at any time or after prolonged inactivity with notice.
