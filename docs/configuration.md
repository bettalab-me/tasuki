# Configuration

tasuki reads one TOML file: the one given with `-config`, else `$TASUKI_CONFIG`,
else `~/.config/tasuki/config.toml`. [examples/config.toml](../examples/config.toml)
is a commented example.

- The file is read when tasuki starts. After a change,
  [restart tasuki](operations.md#restart-tasuki).
- Unknown keys are errors, so a typo never silently becomes a default.
- `tasuki check` validates the file and what it refers to.
- Host paths may start with `~/`.
- Durations are written like `"90s"`, `"15m"` or `"1h30m"`.
- A key that is left out, or set to `0` or `""`, has its default value.
- Secrets never go into this file, only the paths of files that hold them. Those
  files must be readable only by their owner (`chmod 600`).

## `[github]`

Where the pools are registered, and the GitHub App that does it. See
[Create the GitHub App](getting-started.md#2-create-the-github-app).

| Key | Default | Meaning |
|---|---|---|
| `url` | required | The organization: `"https://github.com/your-org"`. |
| `runner_group` | `"default"` | The runner group the pools join. It must exist. It decides which repositories may use them. |
| `app_client_id` | required | The App's client ID. |
| `app_installation_id` | required | The ID of the App's installation on the organization. |
| `app_private_key_path` | required | The App's private key, a PEM file. |

## `[host]`

Settings for the Mac and all its pools.

### VMs

| Key | Default | Meaning |
|---|---|---|
| `max_macos_vms` | `2` | How many VMs may run at once, 1 or 2. Apple allows no more than 2. |
| `vm_name_prefix` | `"tasuki"` | Start of every VM and runner name: 1 to 16 lowercase letters or digits, the first a letter. **tasuki deletes leftover VMs** named `<prefix>-<pool>-<6 hex digits>` and, with `[recipes]`, unused images named `<prefix>-recipe.…`. |
| `min_free_disk_gb` | `60` | No VM or build starts while Tart's volume has less free space. |
| `tart_path` | found | The `tart` binary. By default tasuki looks in `$PATH`, asks `mise which tart`, then looks where Homebrew installs it. |

### Access to VMs

These describe what is in your images; see the
[image contract](images.md#image-contract).

| Key | Default | Meaning |
|---|---|---|
| `ssh_private_key_path` | required | The SSH key tasuki logs in to VMs with. No passphrase. |
| `ssh_user` | `"admin"` | The user it logs in as. |
| `runner_dir` | `"~/actions-runner"` | Where the GitHub Actions runner is, in the VM. |
| `set_hostname` | `true` | Name each VM after its runner. Needs `sudo` without a password in the VM; without it, tasuki logs a warning and goes on. |

### Keychain

macOS 15 and later only start a VM while the user's login keychain is unlocked,
which a LaunchDaemon has to do by itself.

| Key | Default | Meaning |
|---|---|---|
| `keychain_password_path` | none | A file with the keychain's password. Without it, VMs only start if something else has unlocked the keychain. |
| `keychain_path` | `"~/Library/Keychains/login.keychain-db"` | The keychain to unlock. |

### State and logs

| Key | Default | Meaning |
|---|---|---|
| `state_dir` | `"~/.local/state/tasuki"` | The control socket, the instance lock and the checkout of the recipes. |
| `log_file` | stderr | The log file, which tasuki rotates itself. An absolute path, or one with `~/`. |
| `log_max_size_mb` | `10` | Size at which the log file is rotated. |
| `log_keep` | `5` | How many old log files are kept. |
| `log_format` | `"json"` | `"json"` or `"text"`. |
| `log_level` | `"info"` | `"debug"`, `"info"`, `"warn"` or `"error"`. |

### Timeouts

The defaults suit most hosts.

| Key | Default | Limit for |
|---|---|---|
| `clone_timeout` | `"5m"` | Cloning an image. |
| `boot_timeout` | `"5m"` | Booting, until an SSH login works. |
| `runner_start_timeout` | `"3m"` | The runner connecting to GitHub. |
| `idle_timeout` | `"10m"` | A connected runner that gets no job. Runners kept by `min_idle` are exempt. |
| `teardown_timeout` | `"2m"` | Stopping and deleting a VM. |

## `[[pool]]`

One per image. A configuration needs at least one, or a `[recipes]` section.

| Key | Default | Meaning |
|---|---|---|
| `name` | required | What workflows put in `runs-on:`, and the name of the scale set on GitHub. Up to 63 letters, digits, `.`, `_` and `-`. |
| `image` | required | The image to clone, as `tart list` shows it. |
| `labels` | none | More labels for `runs-on:`, besides the name. |
| `cpu` | the image's setting | CPUs per VM. |
| `memory_gb` | the image's setting | Memory per VM, in GB. |
| `max_runners` | `max_macos_vms` | How many VMs this pool may use at once. |
| `min_idle` | `0` | VMs kept booted for the next jobs, which then start within seconds. They hold slots all the time, so with several pools, or with recipes, the sum must be less than `max_macos_vms`. |
| `max_job_duration` | `"6h"` | A VM is stopped 15 minutes after its job has run this long. GitHub's own limit, `timeout-minutes` in the workflow, applies as well; it is 6 hours by default. |
| `head_start` | `"0s"` | See [Head start](#head-start). At most `"2h"`. |

If you rename or remove a pool, its old scale set stays on GitHub, offline.
Jobs that still ask for it stay queued.

### `[[pool.dir]]`

Shares a directory of the host with the pool's VMs, for example as a cache. Jobs
find it at `/Volumes/My Shared Files/<name>`.

| Key | Default | Meaning |
|---|---|---|
| `name` | required | Letters, digits, `_` and `-`. |
| `host_path` | required | An absolute path, or one with `~/`, without `:` and `,`. |
| `read_only` | `true` | Whether jobs can only read it. |

```toml
[[pool]]
name = "macos-26-xcode-26.6"
image = "xcode-26.6"

  [[pool.dir]]
  name = "spm-cache"
  host_path = "~/tasuki-cache/spm"
```

A directory with `read_only = false` lets one job change what the next one sees.
That gives up part of what a fresh VM per job is for.

## `[recipes]`

Optional: pools whose images tasuki builds from [recipes](recipes.md).

| Key | Default | Meaning |
|---|---|---|
| `git_url` | | The repository with the recipes. Set this or `local_dir`. |
| `git_branch` | `"main"` | Its branch. |
| `git_ssh_key_path` | none | A private key for it, such as a read-only deploy key. |
| `local_dir` | | A directory with the recipes, instead of a repository. |
| `subdir` | `"recipes"` | Where the recipes are in the repository or directory: `<subdir>/<name>/recipe.toml`. |
| `poll_interval` | `"2m"` | How often to look for changes. At least `"10s"`. |
| `max_build_time` | `"1h"` | Limit for a `setup.sh`. |
| `log_dir` | `builds`, next to `log_file` | Where build logs go; the last 10 of each recipe are kept. Without a `log_file`, they are in `state_dir/builds`. |
| `bases` | required | A table: the names recipes use in `base`, and the local Tart VMs they stand for. |
| `head_start` | none | A table: [head starts](#head-start) by recipe name. |

```toml
[recipes]
git_url = "git@github.com:your-org/ci-images.git"
git_ssh_key_path = "~/.config/tasuki/recipes-deploy-key"

[recipes.bases]
"xcode-26.6" = "xcode-26.6"

[recipes.head_start]
"app-foo" = "15m"
```

## Head start

All pools wait for the host's VM slots in one queue, first come, first served.
A pool with a head start is queued as if its jobs had arrived that much earlier,
so they start sooner on a busy host:

```toml
[[pool]]
name = "macos-26-xcode-26.6"
image = "xcode-26.6"
head_start = "15m"
```

A job is passed only by those that arrive within the head start after it, so
other pools' jobs still get their turn. A running job is never stopped for one
with a head start.

For pools made from recipes, head starts are set here, under
`[recipes.head_start]`, and not in `recipe.toml`: whoever may write a recipe
cannot put their own jobs first.
