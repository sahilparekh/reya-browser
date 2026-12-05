# Security policy

## Reporting a vulnerability

Please do not open a public issue for a security problem.

Report it privately through GitHub: on the repository page, open the **Security** tab and choose **Report a vulnerability** (GitHub's private vulnerability reporting). Include what you found, the version (`reya-browser version`) and OS, and the steps to reproduce it. If you have a proof of concept, attach it to the report rather than publishing it.

The report stays private between you and the maintainers while it is looked at. Once a fix is ready it is released and described in [CHANGELOG.md](CHANGELOG.md), and you are credited if you wish.

Issues that are in scope include, for example: a secret value reaching an agent, a log, a recording or an event; a way for a web page, an agent or an API key to reach operator routes or another key's sessions; bypasses of the `Host`, `Origin` or token checks of the local API; and weaknesses in the vault or in update verification.

## Supported versions

Reya Browser has not had a release yet. Once it has, security fixes go into the latest release; before 1.0 there are no back-ported fixes for older minor versions.

## Security model

How the service protects your sign-ins and secrets, the trust boundaries between agents, the operator and web pages, what is not covered, and a hardening checklist: see [docs/security.md](docs/security.md).
