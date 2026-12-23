# Security policy

## Reporting a vulnerability

Please report vulnerabilities privately through
[GitHub's private vulnerability reporting](https://github.com/bettalab-me/tasuki/security/advisories/new),
not in public issues. You should get an answer within a week.

Fixes go into the `main` branch and the next release. Older releases are not
patched.

## What is a vulnerability

Anything that breaks what the
[security model](docs/architecture.md#security-model) promises. For example:

- a secret of the host (the GitHub App's key, an SSH key, the keychain password)
  or a runner's credentials ending up in a log, a command line or a VM;
- something left over from one job reaching the next, other than through a
  shared directory that is configured as writable;
- a recipe getting files from the host into an image, or running code on the
  host;
- a recipe's image that lets anything but tasuki's key log in after it was
  sealed;
- another user of the Mac controlling tasuki.

## What is not

tasuki gives every job a fresh VM, but it does not protect the host's network
from the workflows it runs. A job can run any code inside its VM, and the VM
shares Tart's NAT network, so it can reach the host and your local network. This
is why tasuki is meant for private repositories whose workflows you trust. The
same holds for image recipes: their `setup.sh` runs in a VM with the reach of a
job.
