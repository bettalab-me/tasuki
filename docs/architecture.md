# Architecture

This document explains how tasuki works and why. For setup and day-to-day
use, see the [README](../README.md).

## Goals and non-goals

Goals:

- Run GitHub Actions jobs for macOS and iOS builds on one Apple Silicon Mac.
- Give every job a fresh VM, so nothing leaks from one job to the next.
- Serve several VM images (say, two Xcode versions) from one host, within
  Apple's limit of two concurrently running macOS VMs.
- Run unattended: start at boot without anyone logging in, open no inbound
  ports, run as an unprivileged user, and clean up after crashes by itself.

Non-goals:

- Several hosts. [Orchard](https://github.com/openai/orchard) orchestrates
  Tart across a cluster.
- Building images. tasuki uses local Tart VMs that you build with any tool;
  see "Image contract" in the README.
- Isolating jobs from your network. See "Security model".

## Overview

```
                 GitHub Actions service
                   ^                 ^
       long poll   |                 |  long poll
       (HTTPS)     |                 |
   +---------------+-----------------+---------------------------+
   | tasuki (LaunchDaemon, unprivileged user)                     |
   |                                                              |
   |   pool "macos-26-xcode-26.6"     pool "macos-15-xcode-16.4"  |
   |   (one scale set each)           (one scale set each)        |
   |              \                     /                         |
   |               v                   v                          |
   |          host scheduler: 2 slots, first come, first served   |
   |                          |                                   |
   |                          v                                   |
   |   per runner: tart clone -> tart run -> SSH -> run.sh -> delete
   |                                                              |
   |   control socket (status / drain / resume)                   |
   +--------------------------------------------------------------+
```

Each **pool** is one VM image registered with GitHub as one
[runner scale set](https://github.com/actions/scaleset). Its name is the
`runs-on` label. A pool listens for job messages, decides how many runner VMs
it wants, and runs each VM through its life. All pools share one **host
scheduler** that hands out the two VM slots.

## Packages

| Package | Role |
|---|---|
| `cmd/tasuki` | Subcommands: `run`, `status`, `drain`, `resume`, `check`, `cleanup` |
| `internal/config` | TOML config: strict parsing, defaults, validation |
| `internal/daemon` | Wires everything together for `tasuki run`; instance lock |
| `internal/ghapi` | GitHub App client; creates or updates scale sets (never deletes them) |
| `internal/pool` | One scale set: listener, scaling decisions, runner lifecycle |
| `internal/scheduler` | Host-wide VM slots, FIFO queue, VMs started by others |
| `internal/machine` | Boots a VM ready for a runner and destroys it |
| `internal/vm` | Thin wrapper around the `tart` CLI |
| `internal/guest` | SSH into a VM; starts the runner |
| `internal/keychain` | Unlocks the login keychain (Virtualization.framework needs it) |
| `internal/names` | VM names, and the rule for which VMs tasuki may delete |
| `internal/reconcile` | Startup cleanup; the janitor that retries runner removals |
| `internal/control` | HTTP over a Unix socket for `status`, `drain`, `resume` |
| `internal/logfile` | Size-rotated log file |

## A runner's life

A runner is one VM for one job. Its states are:

```
waiting -> booting -> starting -> idle -> busy -> finishing -> stopping
 (slot)    (clone,     (runner    (wait    (job)   (runner       (delete VM,
           boot, SSH)  connects)   for a            exits)       remove
                                   job)                          registration)
                                    |
                                    +-> retiring -> stopping
                                        (deregister first; see "Scaling")
```

1. **waiting**: the pool asks the scheduler for a slot.
2. **booting**: `tart clone` (an APFS copy that takes well under a second),
   `tart set` for CPU, memory and the slot's MAC address, then a headless
   `tart run`. tasuki waits until an SSH login works and checks that the
   machine it reached has the slot's MAC address. It then names the VM after
   the runner (optional).
3. **starting**: only now does tasuki register a just-in-time (JIT) runner,
   so a VM that fails to boot leaves nothing behind on GitHub. It runs the
   runner's `run.sh` over SSH. The JIT configuration, a secret, is written to
   the SSH session's stdin and put into the environment by a tiny shell
   wrapper, so it never appears in a command line, a file or a log.
4. **idle**: the runner printed "Listening for Jobs".
5. **busy**: the runner printed "Running job", or GitHub sent `JobStarted`.
6. **finishing**: GitHub sent `JobCompleted`; the ephemeral runner exits.
7. **stopping**: tasuki stops and deletes the VM, then removes the runner
   registration if it is still there.

Timers guard each state: `runner_start_timeout` for starting, `idle_timeout`
for idle, `max_job_duration` plus 15 minutes for busy (so GitHub's own job
timeout fires first and reports a clean failure), and two minutes for the
runner to exit after its job.

## Scaling

A pool wants `min(max_runners, min_idle + jobs assigned to its scale set)`
runners, or none while draining. This is the rule of GitHub's reference
scaler. When it wants more, it starts more (subject to backoff, below).

Stopping runners is the delicate part. tasuki stops a surplus runner only if
it cannot have a job:

- **waiting** and **booting** runners are stopped first (newest first);
- **idle** runners only after they have been idle for a minute.

The minute is needed because GitHub's messages lag: a runner prints
"Running job" within a second of getting a job, but the `JobStarted` message
arrived about 30 seconds later in our measurements. Busy, starting and
finishing runners are never stopped by scaling.

Even an idle runner may be getting a job at the very moment tasuki decides to
stop it, because the statistics tasuki acts on were taken a moment earlier.
So, like GitHub's own controller (ARC), tasuki first **deregisters** the
runner (state `retiring`). If GitHub accepts, the runner can no longer get a
job and its VM is stopped. If GitHub answers that the runner already has a
job, the runner is kept as busy.

When a runner finishes its job before the `JobCompleted` message and fresh
statistics arrive, tasuki lowers its cached count of assigned jobs by one, so
it does not boot a second VM for the same job.

## Host scheduler

Apple's license and Virtualization.framework allow two macOS VMs at once.
The scheduler keeps that cap across all pools:

- Requests from every pool wait in one first-come, first-served queue.
- A freed slot goes to the request that has waited longest, whatever its
  pool.
- Running Tart VMs that are not tasuki's (for example, one you started by
  hand) take capacity too. tasuki counts them every 15 seconds.
- Slot *n* always uses the same MAC address, so each slot keeps getting the
  same DHCP lease instead of using up the lease pool.

With several pools, the pools' `min_idle` must add up to less than the number
of slots, or standby VMs could hold every slot while another pool's jobs wait.

## Failure handling

- **Boot failures**: when a VM fails to boot, or its runner never connects,
  the pool waits before starting another: 30 seconds, doubling up to 10
  minutes. A runner that connects resets this.
- **Lost connection to GitHub**: the listener reconnects with backoff (5
  seconds, doubling up to 5 minutes). Runner VMs keep running meanwhile.
- **Crash or kill**: launchd restarts tasuki. On start, tasuki deletes the
  VMs it left behind and removes their runner registrations, then starts
  listening. After an unclean stop GitHub may still hold the old message
  session; creating a new one fails with a conflict for up to a minute, and
  the listener simply retries.
- **Which VMs tasuki deletes**: only local VMs whose names match
  `<prefix>-<pool slug>-<6 hex digits>` exactly. Config validation rejects
  images whose names start with the prefix, so an image can never be taken
  for a leftover.
- **Runner registrations GitHub will not delete**: when a VM is lost in the
  middle of a job, GitHub keeps the job "in progress" until it notices that
  the runner is gone (about nine minutes in our tests), and refuses to remove
  the registration meanwhile. A janitor retries every two minutes for up to
  three hours. GitHub itself removes offline ephemeral runners after a day.
- **Shutdown**: on SIGTERM, tasuki stops every VM (jobs on them fail) and
  exits within 90 seconds. `tasuki drain -wait` beforehand lets jobs finish.
- **Disk**: tasuki refuses to clone when less than `min_free_disk_gb` is
  free, and passes `TART_NO_AUTO_PRUNE=1` so cloning never prunes Tart's OCI
  cache.

## Security model

What tasuki protects:

- **Secrets on the host** (the GitHub App key, the VM SSH key and the
  keychain password) live in files only the tasuki user can read. tasuki
  refuses to start if they are readable by others.
- **The JIT runner configuration** travels on stdin and never reaches argv,
  disk or logs. The same goes for the keychain password: `security` is
  started without a controlling terminal so that it reads the password from
  stdin.
- **Least privilege**: tasuki runs as a standard user with no sudo rights.
  The GitHub App needs only the organization permission "Self-hosted
  runners: Read and write" and the repository permission "Metadata:
  Read-only".
- **No inbound ports**: tasuki only makes outbound HTTPS requests. Its
  control socket is a Unix socket in a directory only its owner can open.
- **The right VM**: VMs are fresh clones, so their SSH host keys are new
  every time and cannot be pinned. Instead, tasuki checks that the machine it
  logged in to has the slot's MAC address, so a job never runs on some other
  VM that happens to accept the same key.

What it does not protect:

- **The host and your network from jobs.** A job runs arbitrary code in its
  VM. VMs use Tart's shared NAT network, so they can reach the host, each
  other and your LAN. Use tasuki only with private repositories whose
  workflows you trust, keep public repositories out of the runner group, and
  put the Mac on a network segment of its own.
- **Images**: anything in an image is visible to every job that uses it, so
  images must contain no secrets.

## Observed GitHub behaviour

These shaped the design; they were measured, not documented:

- `JobStarted` arrives about 30 seconds after the runner prints
  "Running job".
- After a VM is lost mid-job, the job stays "in progress" for about nine
  minutes, and `RemoveRunner` fails with "currently running a job" until
  then.
- After an unclean stop, creating a message session fails with a conflict
  for up to a minute.
- GitHub stops assigning jobs to runners more than 30 days behind the latest
  runner release. tasuki disables runner self-updates (a VM lives for one job
  anyway), so images must be rebuilt at least monthly.

## Limitations and ideas

- No network isolation between VMs. Tart's Softnet could restrict VM traffic
  but is not used yet.
- Images must exist locally; tasuki does not pull them.
- Replacing an image means changing the config and restarting tasuki.
- Persistent caches across jobs are possible only through shared directories
  (`[[pool.dirs]]`), which jobs can also write to unless they are read-only.
