# tasuki

tasuki runs GitHub Actions jobs in throwaway [Tart](https://tart.run/) macOS
VMs on a single Apple Silicon Mac, using GitHub's official
[runner scale set client](https://github.com/actions/scaleset).

*Tasuki* is the sash that relay runners in Japan hand to the next runner.

- Each **pool** (one VM image, such as "macOS 26 + Xcode 26.6") is registered
  as one scale set; workflows pick it with `runs-on: <pool name>`.
- Every job gets a fresh clone of the image, which is deleted after the job.
- Optionally, pools come from **image recipes** in a Git repository: a
  `recipe.toml` and a `setup.sh` on top of a base image. tasuki builds the
  image itself and creates the pool; pushing a change rebuilds it.
- A host-wide cap keeps the number of concurrent macOS VMs within Apple's
  limit of 2. Requests from all pools wait in one first-come, first-served
  queue, in which a pool may have a [head start](#head-start).
- It runs as a LaunchDaemon under an unprivileged user. Nobody has to log in,
  and nothing listens on the network: it only makes outbound HTTPS requests
  (long polling).

Status: early. It runs the CI of its author's iOS and macOS apps on one Mac
mini. Expect rough edges, and read [docs/architecture.md](docs/architecture.md)
before relying on it.

## How a job runs

1. A workflow job with `runs-on: macos-26-xcode-26.6` is queued. GitHub tells
   that pool's listener, which acquires the job.
2. The pool asks the host scheduler for a slot. It waits if both slots are in
   use.
3. It clones the image (`tart clone`, an APFS copy that takes well under a
   second). It gives the clone the slot's fixed MAC address, boots it
   headless, and waits until an SSH login works.
4. It generates a just-in-time runner configuration and starts the runner
   over SSH. The configuration travels on the SSH session's stdin, so it never
   shows up in a command line, on disk or in logs.
5. The ephemeral runner runs the one job and exits. tasuki deletes the VM,
   removes the runner registration if it is still there, and frees the slot.

A queued job starts running after about 20 to 40 seconds, most of it VM boot
time. With `min_idle = 1`, a booted VM waits for the next job, which then
starts within seconds.

## Requirements

- An Apple Silicon Mac with a newer macOS than the guests.
- [Tart](https://tart.run/), run by the same user as tasuki. Tart's own
  license applies to your use of it.
- A GitHub organization and a GitHub App installed on it with:
  - organization permission **Self-hosted runners: Read and write**
  - repository permission **Metadata: Read-only**

  Nothing else is needed.
- VM images that follow the image contract below.
- Go 1.27.3 or later to build tasuki.

**Only use this with private repositories whose workflows you trust.** Anybody
who can run a workflow on these runners can run code on the VM, and the VM can
reach the host and your LAN over Tart's NAT network. Keep public repositories
out of the runner group, and put the Mac on a network segment of its own. See
[SECURITY.md](SECURITY.md).

## Image contract

An image (a local Tart VM, or an OCI image already in Tart's cache) must:

1. Be macOS with SSH enabled, and let `ssh_user` (default `admin`) log in with
   tasuki's public key. Password logins should be disabled.
2. Have the GitHub Actions runner unpacked in `runner_dir` (default
   `~/actions-runner`), so that `run.sh` starts it when the
   `ACTIONS_RUNNER_INPUT_JITCONFIG` environment variable is set. tasuki turns
   runner self-updates off, so rebuild images at least monthly: GitHub stops
   sending jobs to runners that are more than 30 days behind the latest
   release.
3. Optionally allow `sudo -n scutil` for `ssh_user`, so tasuki can name the VM
   after its runner (`set_hostname`).
4. Contain no secrets. Jobs get their secrets from GitHub.

[cirruslabs/macos-image-templates](https://github.com/cirruslabs/macos-image-templates)
`vanilla` images, plus Xcode, the runner and the public key, meet this
contract.

## Image recipes

Recipes let people who cannot log in to the Mac get their own images. A
recipe is a directory in a Git repository (or a local directory):

```
recipes/
  app-foo/
    recipe.toml
    setup.sh
    Brewfile        # any other files are copied along
```

```toml
# recipe.toml
base = "xcode-26.6"       # one of recipes.bases in tasuki's config
cpu = 4                   # optional; default: the base image's setting
memory_gb = 8             # optional
max_runners = 1           # optional; default: host.max_macos_vms
max_job_duration = "2h"   # optional; default 6h
setup_timeout = "30m"     # optional; default and limit: recipes.max_build_time
```

`setup.sh` runs once, in a VM cloned from the base, as `ssh_user` (with
passwordless `sudo` in Cirrus Labs' images), from a directory holding the
recipe's files. Whatever it leaves behind is in every VM of the pool. The
directory name, here `app-foo`, becomes the pool: workflows use
`runs-on: app-foo`.

tasuki fetches the repository every `poll_interval` and for each recipe:

1. creates its scale set (and listens for jobs at once; they wait until the
   image is ready),
2. builds the image, one build at a time, taking a host slot like a job does:
   clone the base, copy the recipe in, run `setup.sh`, then **seal** the
   image (only `ssh_user` may log in over SSH, only with tasuki's key, never
   with a password; the runner is in `runner_dir`), shut it down, and check
   that a clone of it boots and answers. If `setup.sh` changed the SSH
   configuration in a way the seal cannot override, the build fails,
3. switches the pool to the new image.

It rebuilds when the recipe's files change, when the base image is rebuilt
(even under the same name), or when tasuki's key changes. Until a new image
is ready, the pool keeps the previous one. A failed build is retried after
10 minutes, then less and less often, or at once when the recipe changes;
`tasuki status` shows the error and the path of the build log (logs are in
`recipes.log_dir`). A recipe that becomes invalid keeps its last good image.
When a recipe is deleted, its pool takes no new jobs, goes away once its
running jobs are done, and its scale set is deleted. (A recipe that is
broken when tasuki starts gets no pool until it is fixed; its image is
kept.) Images nobody uses are
deleted after 15 minutes.

Images are named `<vm_name_prefix>-recipe.<recipe>.<hash>`, where
`<recipe>` is the recipe name in lowercase with `-` for other characters.
They are full local VMs, but APFS clones of the base, so they only take the
disk space their changes need.

`setup.sh` must not leave background processes running that keep its output
open: the build then waits until `setup_timeout` and fails.

Recipe names must not be used by other scale sets in the same runner group
(from another host or tool): tasuki takes over a scale set with the recipe's
name and deletes it when the recipe is removed.

**Trust.** A recipe runs code only inside a VM, like a job does, so anyone
you let run jobs can also be allowed to write recipes. Host-side work
(fetching, cloning, sealing, checking) is tasuki's own. Recipe files may not
be symbolic links, so a recipe cannot copy files from the host into an image.
Do not put secrets in recipes: images are shared by every job of the pool.
Bases must be local VMs that follow the image contract and allow
passwordless `sudo` for `ssh_user`; tasuki checks the contract again after
`setup.sh`. With `local_dir`, only trusted users may write to that
directory.

Fetching uses `git`. For a private repository, give tasuki a read-only
[deploy key](https://docs.github.com/en/authentication/connecting-to-github-with-ssh/managing-deploy-keys)
(`recipes.git_ssh_key_path`, `chmod 600`). The host key is trusted on first
use and kept in `state_dir/known_hosts` (`tasuki check` also records it
there). See the `[recipes]` section of
[examples/config.toml](examples/config.toml).

## Head start

By default every pool waits in the same queue, first come, first served. To
have one pool's jobs start sooner, give it a head start: its requests are
queued as if they had arrived that much earlier.

```toml
[[pool]]
name = "macos-26-xcode-26.6"
head_start = "15m"

[recipes.head_start]      # for pools made from recipes, by recipe name
"app-foo" = "15m"
```

A request is passed only by those that arrive within the head start after
it, so the other pools' jobs still get their turn. A job that runs is never
stopped for one with a head start: that one waits for the next VM to end. A
slot asked for with `tasuki hold` still comes before any job. The
longest head start is `2h`. Recipes cannot set it themselves (it is not a key
of `recipe.toml`), so that who may write a recipe cannot put their own jobs
first; and changing it builds no image again. `tasuki status` shows it.

tasuki reads it when it starts. A version of tasuki without head starts
refuses to start with these keys in its configuration: update tasuki first,
then add them, and take them out before going back.

## Setup

The examples use a dedicated standard user called `runner` that runs tasuki
and owns the Tart VMs. Any unprivileged user works.

1. As `runner`, put these files in `~/.config/tasuki/`, each `chmod 600`:
   - `github-app.pem`: the App's private key
   - `vm_ed25519`: the SSH key for VMs (no passphrase)
   - `keychain-password`: the password of `runner`'s login keychain
     (Virtualization.framework needs that keychain unlocked, and a
     LaunchDaemon has no login session that would unlock it)
   - `config.toml`: see [examples/config.toml](examples/config.toml)
2. Build and install the binary to `~runner/.local/bin/tasuki` with
   `scripts/install-binary.sh` (needs passwordless `sudo -u runner`), or
   build it yourself with `go build ./cmd/tasuki` and copy it there.
3. Check everything: `sudo -u runner -H ~runner/.local/bin/tasuki check`.
4. Install the LaunchDaemon: `sudo scripts/install-launchd.sh`.
5. Try it with [examples/e2e-workflow.yml](examples/e2e-workflow.yml) in a
   private test repository.

## Commands

| Command | What it does |
|---|---|
| `tasuki run` | Serves jobs in the foreground. launchd runs this. |
| `tasuki status [-json]` | Shows pools, runner VMs, slots, recipes and their builds, recent errors and free disk. |
| `tasuki drain [-wait]` | Stops starting VMs and stops idle ones; running jobs finish. |
| `tasuki resume` | Undoes `drain`. |
| `tasuki hold [-name NAME] [-retry]` | Keeps a slot for a macOS VM that tasuki does not run (for example one of another user), ahead of waiting jobs, until stdin closes or Ctrl-C. See [docs/architecture.md](docs/architecture.md#holding-a-slot-for-another-vm). |
| `tasuki check` | Checks the config, keys, keychain, Tart, images, recipes, disk and GitHub. Changes nothing (except remembering the recipes Git host's key). |
| `tasuki cleanup` | Deletes leftover runner VMs, but only while tasuki is stopped. tasuki also does this itself on every start. |
| `tasuki version` | Prints the version. |

`status`, `drain`, `resume` and `hold` talk to the running daemon over a Unix socket
in `state_dir` that only its owner can open. The config file defaults to
`$TASUKI_CONFIG` or `~/.config/tasuki/config.toml`.

## Operations

- **Logs**: set `log_file` (for example `~/Library/Logs/tasuki/tasuki.log`).
  tasuki rotates this file itself (10 MB, 5 old files kept). Runner output is
  included, one line per log record.
- **Update tasuki**: run `tasuki drain -wait`, then
  `scripts/install-binary.sh --restart`. The restart is a SIGTERM; launchd
  starts the new binary, and the script waits until it answers. Right after
  an update, macOS may refuse the first start with a "Launch Constraint
  Violation" (the binary is ad-hoc signed and has changed); launchd starts
  it again 30 seconds later, and that works.
- **Before a reboot or macOS update**: run `tasuki drain -wait`. With
  FileVault on, the disk must be unlocked after a reboot before anything
  starts; `sudo fdesetup authrestart` unlocks it once for a planned reboot.
- **New image**: build it, change `image` in the config, then restart tasuki
  (`drain -wait` first). For recipe bases, point `recipes.bases` at the new
  image and restart; recipe images are rebuilt on it.
- **Disk**: each image is a full VM. Keep an eye on `tasuki status` (free
  disk); no VM or build starts below `min_free_disk_gb`.
- **If tasuki dies**: launchd restarts it. On start, it deletes the runner VMs
  the previous process left behind and removes their runner registrations.
  Jobs that were running on those VMs fail and can be re-run.

How scaling, failures and security work is described in
[docs/architecture.md](docs/architecture.md).

## Development

```sh
go test -race ./...
go vet ./...
```

With [mise](https://mise.jdx.dev/), `mise install` sets up the Go version in
`mise.toml`. Tests use fakes for Tart, SSH and GitHub, so they need neither
VMs nor network access. For a test against GitHub and real VMs, use
[examples/e2e-workflow.yml](examples/e2e-workflow.yml).

## Related projects

- [Orchard](https://github.com/openai/orchard): orchestrator for running Tart
  VMs on a cluster of Apple Silicon devices.
- [Tartelet](https://github.com/framna-dk/tartelet): a macOS app that manages
  GitHub Actions runners in ephemeral Tart VMs on one host.
- [ekiden](https://github.com/mirego/ekiden): GitHub Actions self-hosted arm64
  macOS runners.

tasuki differs mainly in being a headless daemon built on GitHub's scale set
API, with one scale set per image and a host-wide slot queue.

## License

[MIT](LICENSE)
