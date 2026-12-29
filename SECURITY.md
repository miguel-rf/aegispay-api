# Security Policy — AegisPay (`aegispay-api`, `aegispay-cli`, `pkg/sdk`)

> **Laboratory scope:** AegisPay is a synthetic DevSecOps laboratory project using exclusively fictional accounts and synthetic data. No real funds, payment cards, or production customer data are processed.

## Supported Versions (CRA Product Simulation Model)

Under the simulated EU Cyber Resilience Act (CRA) product model for `aegispay-cli` and `pkg/sdk`:

| Version | Supported | Support Window (Simulated Policy) |
| :--- | :---: | :--- |
| `0.x` (active development) | ✅ | Rolling pre-release |
| `1.x` (simulated commercial release) | 📋 Planned | Minimum 5-year security update window per CRA baseline |

## Coordinated Vulnerability Disclosure (CVD)

Please **do not** open public GitHub issues for suspected security vulnerabilities.

* **Preferred reporting channel:** [GitHub Private Vulnerability Reporting](https://github.com/miguel-rf/aegispay-api/security/advisories/new) (Security tab → *Report a vulnerability*).
* **Target initial acknowledgement:** within 48 hours.
* **Triage and remediation:** validated vulnerabilities are tracked with CVSS/EPSS/KEV context, fixed with regression tests, and documented in release notes / OpenVEX statements.
* **Upstream third-party notification (CRA due diligence):** if a vulnerability originates in an upstream open-source dependency, AegisPay's policy is to notify the upstream maintainer even when the vulnerability is not actively exploited within AegisPay itself.
