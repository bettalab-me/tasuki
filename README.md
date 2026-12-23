# tasuki

[![ci](https://github.com/bettalab-me/tasuki/actions/workflows/ci.yml/badge.svg)](https://github.com/bettalab-me/tasuki/actions/workflows/ci.yml)
[![license: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/how-a-job-runs-dark.svg">
    <img src="docs/assets/how-a-job-runs-light.svg" width="600" alt="How tasuki runs a job. Jobs wait on GitHub. tasuki, on one Mac, takes them and lines them up, first come, first served. For each job it clones an image into a new VM, runs that one job in it, and deletes the VM, which makes room for the next job. Up to 2 VMs run at once.">
  </picture>
</p>

tasuki turns one Apple Silicon Mac into a GitHub Actions runner host for macOS
and iOS builds. Every job runs in a fresh [Tart](https://tart.run/) macOS VM
that is deleted afterwards.

*Tasuki* is the sash that relay runners in Japan hand to the next runner.

- **A clean VM for every job.** Cloning an image takes well under a second,
  and nothing leaks from one job to the next.
- **Several images on one Mac.** Each image, such as "macOS 26 + Xcode 26.6",
  is a **pool** that workflows pick with `runs-on: <pool name>`. All pools
  share the two macOS VMs that Apple allows per host, first come, first served.
- **Images from Git.** Put a `setup.sh` in a repository and tasuki builds the
  image, serves it as a pool, and rebuilds it when you push. See
  [image recipes](docs/recipes.md).
- **Runs unattended.** It is a LaunchDaemon under an unprivileged user: nobody
  has to log in, and it cleans up after crashes by itself.
- **Nothing listens on the network.** It only makes outbound HTTPS requests,
  using GitHub's official
  [runner scale set client](https://github.com/actions/scaleset).

> [!WARNING]
> **Only use tasuki with private repositories whose workflows you trust.**
> A job can run any code in its VM, and the VM can reach the host and your LAN.
> See [Security](#security).

**Status: early.** tasuki runs the CI of its author's iOS and macOS apps on one
Mac mini. Expect rough edges and changes to the configuration. The GitHub API
client it builds on is itself in public preview.

## What it looks like

```yaml
jobs:
  test:
    runs-on: macos-26-xcode-26.6   # the pool's name
    steps:
      - uses: actions/checkout@v7
      - run: xcodebuild test -scheme App -destination 'platform=macOS'
```

```console
$ tasuki status
tasuki v0.1.0 (pid 812), up 75h00m, draining: no
slots: 2 of 2 in use, 1 waiting; disk: 412 GB free (minimum 60 GB)

POOL / VM                            STATE                        FOR    SLOT  JOB
macos-26-xcode-26.6                  listening                                 jobs: 2 assigned, 1 running
  tasuki-macos-26-xcode-26-6-a1b2c3  busy                         4m12s  0     your-org/app: test
  tasuki-macos-26-xcode-26-6-d4e5f6  waiting                      20s    -
app-foo                              listening, head start 15m0s               jobs: 1 assigned, 0 running
  tasuki-app-foo-0718ab              booting                      9s     1
```

## How a job runs

1. A job with `runs-on: macos-26-xcode-26.6` is queued. GitHub tells the pool
   of that name, which asks for one of the host's two VM slots and waits if
   both are in use.
2. tasuki clones the pool's image, boots the clone headless, and waits until
   it can log in over SSH.
3. It registers a just-in-time runner and starts it in the VM. The runner's
   credentials travel over the SSH session's stdin, so they never show up in a
   command line, on disk or in a log.
4. The runner runs the one job and exits. tasuki deletes the VM and frees the
   slot.

A queued job starts after about 20 to 40 seconds, most of it VM boot time. With
`min_idle = 1`, a booted VM waits for the next job, which then starts within
seconds.

## Requirements

- An Apple Silicon Mac, with a macOS at least as new as that of the VMs.
- [Tart](https://tart.run/). It is not open source in the strict sense: its
  [license](https://github.com/openai/tart/blob/main/LICENSE) (FSL-1.1-ALv2)
  applies to your use of it.
- Disk space for the images. Plan for 100 GB or more for one with Xcode; the
  clones for jobs only take what a job writes.
- A GitHub organization, and a GitHub App installed on it.
- Go 1.27.3 or later, to build tasuki.

## Getting started

[docs/getting-started.md](docs/getting-started.md) goes from a bare Mac to the
first job. In short:

1. Create a standard user, here `runner`, and install Tart.
2. Create a GitHub App that may manage the organization's self-hosted runners.
3. [Prepare an image](docs/images.md): a macOS VM with tasuki's SSH key and
   GitHub's runner in it.
4. Write [`config.toml`](examples/config.toml).
5. Install and start tasuki:

   ```sh
   scripts/install-binary.sh                         # build, and install for `runner`
   sudo -u runner -H ~runner/.local/bin/tasuki check # is everything in place?
   sudo scripts/install-launchd.sh                   # start it, now and at every boot
   ```

## Documentation

| Document | What is in it |
|---|---|
| [Getting started](docs/getting-started.md) | Setting up a Mac, step by step |
| [Images](docs/images.md) | What an image must contain; making and updating one |
| [Image recipes](docs/recipes.md) | Images and pools built from a Git repository |
| [Configuration](docs/configuration.md) | Every key of `config.toml` |
| [Operations](docs/operations.md) | Commands, updates, reboots, logs, troubleshooting |
| [Architecture](docs/architecture.md) | How it works and why; security model; limitations |

## Security

Every job gets a fresh VM, so jobs cannot tamper with each other's machine. The
VM is not a wall around your network, though. It uses Tart's shared NAT
network, from which a job can reach the host, the other VM and your LAN. So:

- Use tasuki only for private repositories whose workflows you trust. Anybody
  who can run a workflow can run code on the VM.
- Keep public repositories out of the runner group. (GitHub keeps them out
  unless you allow them.)
- Put the Mac on a network segment of its own.
- Put no secrets into images: every job of the pool can read them.

The [security model](docs/architecture.md#security-model) says what tasuki
protects and what it does not. Report vulnerabilities as described in
[SECURITY.md](SECURITY.md), not in public issues.

## Related projects

- [Orchard](https://github.com/openai/orchard): orchestrates Tart VMs on a
  cluster of Apple Silicon Macs.
- [Tartelet](https://github.com/framna-dk/tartelet): a macOS app that manages
  GitHub Actions runners in ephemeral Tart VMs on one host.
- [ekiden](https://github.com/mirego/ekiden): GitHub Actions self-hosted arm64
  macOS runners.

tasuki differs mainly in being a headless daemon built on GitHub's scale set
API, with one scale set per image and one queue for the whole host. If you have
several Macs to manage as one, look at Orchard.

## Contributing

Bug reports and pull requests are welcome. See
[CONTRIBUTING.md](CONTRIBUTING.md); the tests need neither a Mac nor network
access.

## License

[MIT](LICENSE). tasuki is not affiliated with GitHub, Apple or the makers of
Tart.
