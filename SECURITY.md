# Security Policy

## Supported Versions

We provide security updates for the latest released version of `dbtile_serve`.

| Version | Supported          |
| ------- | ------------------ |
| latest  | :white_check_mark: |
| < 1.0   | :x:                |

## Reporting a Vulnerability

If you discover a potential security vulnerability within `dbtile_serve`, please do **not** report it via a public GitHub issue.

Instead, please report security vulnerabilities responsibly:

1. Send an email describing the vulnerability, affected components, and reproduction steps to the project maintainers or open a private GitHub Security Advisory.
2. Please allow up to 48 hours for an acknowledgment and assessment of the report.
3. Coordinate with the maintainers prior to any public disclosure to ensure users have time to apply necessary patches.

### Best Practices for Deploying `dbtile_serve`
- Never deploy the application with default credentials from `.env.example`.
- Restrict admin and configuration endpoints (`/settings`, `/api/connections`) behind firewall or VPN if possible.
- Ensure API keys (`API_KEY`) and admin passwords (`ADMIN_PASSWORD`) are strong and rotated periodically.
