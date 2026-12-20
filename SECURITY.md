# Security policy

## Reporting a vulnerability

Please report vulnerabilities privately through
[GitHub's private vulnerability reporting](https://github.com/bettalab-me/tasuki/security/advisories/new),
not in public issues. You should get an answer within a week.

Only the latest release is supported.

## What is not a vulnerability

tasuki gives every job a fresh VM, but it does not protect the host from the
workflows it runs. A job can run any code inside its VM, and the VM shares
Tart's NAT network, so it can reach the host and your local network. This is
why tasuki is meant for private repositories whose workflows you trust; see
"Security model" in [docs/architecture.md](docs/architecture.md).
