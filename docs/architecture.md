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
- Building images from scratch. tasuki uses local Tart VMs that you build
  with any tool (see "Image contract" in the README). It only builds images
  *on top of* such a base, from recipes (see "Image recipes" below).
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
   |          host scheduler: 2 slots, first come, first served(*)|
   |                          |                                   |
   |                          v                                   |
   |   per runner: tart clone -> tart run -> SSH -> run.sh -> delete
   |                                                              |
   |   control socket (status / drain / resume / hold)            |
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
| `cmd/tasuki` | Subcommands: `run`, `status`, `drain`, `resume`, `hold`, `check`, `cleanup` |
| `internal/config` | TOML config: strict parsing, defaults, validation |
| `internal/daemon` | Wires everything together for `tasuki run`; instance lock; the recipe manager |
| `internal/ghapi` | GitHub App client; creates or updates scale sets |
| `internal/recipe` | Reads recipe directories; hashes their files |
| `internal/gitsync` | Keeps a checkout of the recipes branch with `git` |
| `internal/builder` | Builds one image from a recipe and seals it |
| `internal/pool` | One scale set: listener, scaling decisions, runner lifecycle |
| `internal/scheduler` | Host-wide VM slots, their queue (holds first, then FIFO with head starts), VMs started by others |
| `internal/machine` | Boots a VM ready for a runner and destroys it |
| `internal/vm` | Thin wrapper around the `tart` CLI |
| `internal/guest` | SSH into a VM; starts the runner |
| `internal/keychain` | Unlocks the login keychain (Virtualization.framework needs it) |
| `internal/names` | VM names, and the rule for which VMs tasuki may delete |
| `internal/reconcile` | Startup cleanup; the janitor that retries runner removals |
| `internal/control` | HTTP over a Unix socket for `status`, `drain`, `resume`, `hold` |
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

Stopping runners is the delicate part. When there are more runners than jobs,
tasuki first waits 5 seconds, because the job may come back: GitHub takes back
a job that no runner picked up within 5 minutes (it reports it as completed,
`canceled`, with no runner) and assigns it again, under a new ID, about a
second later. Stopping its runner at once would send a job that waits for a
slot to the end of the scheduler's queue every 5 minutes. Draining does not
wait.

Then tasuki stops a surplus runner only if it cannot have a job:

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
- (*) A pool with a `head_start` is queued as if its requests had arrived that
  much earlier: the queue is ordered by arrival minus head start. So such a
  request passes those that arrived less than the head start before it, and
  none that has waited longer. That is also the guard against starving: only
  what arrives within one head start after a request can pass it, however busy
  the favoured pool is. Requests with the same head start keep their order of
  arrival, so without any `head_start` the queue is plain first come, first
  served. Slots in use are never taken away. Image builds have no head start,
  and a [hold](#holding-a-slot-for-another-vm) stays ahead of any.
- A pool asks for at most `max_runners` slots at a time. Its further jobs join
  the queue only when one of its VMs is done, so a pool with many jobs does
  not fill the queue ahead of the others.
- Running Tart VMs that are not tasuki's (for example, one you started by
  hand) take capacity too. tasuki counts them every 15 seconds, but it can
  only see the VMs of its own user (`tart list`).
- Slot *n* always uses the same MAC address, so each slot keeps getting the
  same DHCP lease instead of using up the lease pool.

With several pools, the pools' `min_idle` must add up to less than the number
of slots, or standby VMs could hold every slot while another pool's jobs wait.

### Holding a slot for another VM

A macOS VM started by another user, such as an interactive VM for trying
apps, is invisible to tasuki but still counts against the host's limit: if
tasuki then boots a VM into what it thinks is a free slot, that VM fails to
start. `tasuki hold` keeps a slot for such a VM:

```
sudo -u runner -H ~runner/.local/bin/tasuki hold -name lab -retry
```

- The request waits ahead of every waiting job, even ones that came earlier
  or have a `head_start`, but behind earlier holds. It never takes a slot away from a running job: it gets the
  next one that is freed.
- `held slot N` on stdout says the slot is held; start the VM then. The hold
  lasts as long as the command runs, and ends when its stdin reaches end of
  file or it gets SIGINT, SIGTERM or SIGHUP. A script that runs the VM can
  feed it a pipe, so the slot comes back even if the script is killed.
- A hold is the connection to the control socket. If tasuki stops or
  restarts, the hold ends (`lost`); with `-retry` the command asks again
  until it gets a slot, and while tasuki is not running it prints
  `not running` and keeps trying.
- Holds are not affected by `drain`, and `tasuki status` lists them.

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

## Image recipes

The recipe manager (`internal/daemon/recipes.go`) runs one loop: fetch the
recipes, compare them with what it has, then start at most one build.

- **Pools.** A new recipe gets a scale set and a pool at once, before its
  image exists. The pool acquires jobs but starts no VM while it has no
  image (`pool.Update` with an empty image), so jobs that arrive early simply
  wait. The pool reads its image when a runner gets its slot, so switching
  images never needs a restart.
- **Which image.** The image name ends in a hash of everything the image
  depends on: the recipe's files (content and executable bit), the base's
  local VM name and a stamp of its files (size and modification time of
  `config.json` and `disk.img`, which a rebuild changes and a clone does
  not), tasuki's public key, `ssh_user`, `runner_dir` and a build format
  version. If an image with that name exists, it is used; otherwise it is
  built. While the base is missing or running (being rebuilt by Packer, for
  example), nothing is built.
- **Builds** take a host slot through the normal scheduler, so they share the
  two VMs fairly with jobs. They run one at a time; recipes whose pool has no
  image at all go first. A build that waited for its slot checks again,
  once it has one, that tasuki is not draining and that the base has not
  changed; otherwise it is postponed, not failed. `drain` also cancels a
  build that is still waiting; a build that has started runs to its end, as
  a job would. The build VM keeps the base's hostname. The build VM is `<image>.build`, the check VM
  `<image>.verify`. Only after the check succeeds is the build VM renamed to
  the image name, so an image under its final name is always complete.
- **Sealing** happens after `setup.sh`, over SSH: tasuki rewrites
  `ssh_user`'s `authorized_keys` with its own key only and writes
  `/etc/ssh/sshd_config.d/000-tasuki.conf` (no password or
  keyboard-interactive logins, `AllowUsers ssh_user`, only
  `.ssh/authorized_keys`, no `AuthorizedKeysCommand`). sshd uses the first
  value it reads, and `setup.sh` runs with sudo, so it could have placed
  settings that sshd reads earlier. tasuki therefore asks sshd for the
  settings it would really use for `ssh_user` (`sshd -T -C ...`) and fails
  the build if any of them differ. It also checks that the runner is in
  `runner_dir`. The VM is then shut down from inside, so its disk is clean.
  Copying the recipe, sealing and the check have time limits of their own;
  `setup.sh` has `setup_timeout`.
- **Failures** back off per image: 10 minutes, doubling up to 6 hours. A
  change of the recipe or the base gives a new image name and is tried at
  once.
- **Cleanup.** Images that no pool serves and no build uses are deleted
  after 15 minutes, which covers a runner that read the old name just before
  a switch and is still cloning it. The newest image of every recipe
  directory is kept even when the recipe has no pool right now (it is
  broken, or its scale set cannot be created). Images that are running are
  left alone. `.build` and `.verify` VMs that no build uses are stopped and
  deleted at once. If the image a pool serves disappears, it is built again. Only names starting with
  `<vm_name_prefix>-recipe.` are ever touched; they contain dots, which
  runner VM names never do. Cleanup only runs after recipes were read
  successfully, so a fetch error never deletes images.
- **Removal.** A removed recipe's pool is drained; when its last VM is gone,
  the pool stops and its scale set is deleted. (Scale sets of pools from the
  config file are never deleted.) A recipe that is broken now keeps its pool
  and last image; `tasuki status` shows why it is broken. Recipe names may
  not be names, slugs or labels of pools from the config file.

The recipes are fetched with `git fetch --depth=1` into
`state_dir/recipes-checkout`, which tasuki owns: each fetch checks out the
branch head and throws away anything else in that directory. If a fetch
fails, tasuki keeps using the last checkout.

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
- **Recipes** are code that runs in a VM, with the same reach as a job. Their
  files are read into memory and sent to the VM over SSH. Symbolic links,
  hard links and other special files are refused (each file is opened
  without following links and checked on the open file), and the recipes
  directory must resolve to a place inside the checkout, so a recipe cannot
  pull host files into an image. With `local_dir`, whoever can write to the
  directory is trusted. The deploy key for the recipes repository should be
  read-only.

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
- Replacing the image of a pool from the config file means changing the
  config and restarting tasuki. Recipe pools switch images by themselves.
- Recipe build failures are only visible on the host (`tasuki status` and
  the build logs). Reporting them as commit statuses on the recipes
  repository would need more GitHub App permissions.
- Scale sets of recipes deleted while tasuki was not running are not
  deleted later; they stay offline and harmless.
- tasuki cannot tell scale sets it created from others with the same name:
  a recipe named like another host's scale set takes it over.
- A recipe that is broken when tasuki starts has no pool until it is fixed
  (its image is kept). A recipe that breaks while tasuki runs keeps its
  pool.
- Persistent caches across jobs are possible only through shared directories
  (`[[pool.dirs]]`), which jobs can also write to unless they are read-only.
