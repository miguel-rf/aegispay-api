# Security Policy — AegisPay (`aegispay-api`, `aegispay-cli`, `pkg/sdk`)

> **Laboratory scope:** AegisPay is a synthetic DevSecOps laboratory project using exclusively fictional accounts and synthetic data. No real funds, payment cards, or production customer data are processed.

## Supported Versions (CRA Product Simulation Model)

Under the simulated EU Cyber Resilience Act (CRA) product model for `aegispay-cli` and `pkg/sdk`:

| Version | Supported | Support Window (Simulated Policy) |
| :--- | :---: | :--- |
| `0.x` (active development) | ✅ | Rolling pre-release |
| `1.x` (simulated commercial release) | 📋 Planned | Minimum 5-year support period; security updates remain downloadable for at least 10 years or the remaining support period (CRA Art. 13.9) |

## Coordinated Vulnerability Disclosure (CVD)

Please **do not** open public GitHub issues with exploit details for suspected security vulnerabilities.

* **Primary reporting channel:** [GitHub Private Vulnerability Reporting](https://github.com/miguel-rf/aegispay-api/security/advisories/new) (Security tab → *Report a vulnerability*).
* **Backup channel (if Private Vulnerability Reporting is unavailable):** contact the repository maintainer via their [GitHub profile](https://github.com/miguel-rf) or open a minimal non-sensitive issue asking to establish a private security channel (without disclosing technical vulnerability details publicly).
* **CVD acknowledgement vs. regulatory clock:**
  * **Coordinated disclosure target:** initial human acknowledgement within **48 hours** for general vulnerability reports.
  * **Active exploitation / major incident trigger (simulated CRA Art. 14 & DORA Art. 19):** if a report indicates **active exploitation** in `aegispay-cli` / `pkg/sdk` or a **major operational incident** affecting regulated payment services, immediate triage starts upon awareness so the **24-hour** early-warning / CRA notice (and **4-hour** post-classification DORA initial notice) clock is never delayed by the 48-hour general CVD target.
* **Triage and remediation:** validated vulnerabilities are tracked with CVSS/EPSS/KEV context, fixed with regression tests, and documented in release notes / OpenVEX statements, including user notice where applicable (CRA Art. 14.8).
* **Upstream third-party notification (CRA Art. 13.6 due diligence):** if a vulnerability originates in an upstream open-source dependency, AegisPay's policy is to notify the upstream maintainer even when the vulnerability is not actively exploited within AegisPay itself.
