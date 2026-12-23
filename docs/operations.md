# Operations

tasuki's commands talk to the running daemon through a socket that only its user
can open, so run them as that user:

```sh
sudo -u runner -H ~runner/.local/bin/tasuki status
```

An alias saves typing:
`alias tasuki='sudo -u runner -H ~runner/.local/bin/tasuki'`. The examples below
assume it.

## Commands

| Command | What it does |
|---|---|
| `tasuki status [-json]` | Shows slots, pools, VMs, recipes and their builds, recent errors and free disk space. |
| `tasuki check` | Checks the configuration, keys, keychain, Tart, images, recipes, disk and GitHub access. It changes nothing, except that it unlocks the keychain and remembers the SSH host key of the recipes' Git host. |
| `tasuki drain [-wait]` | Starts no new VMs and stops idle ones; running jobs finish. `-wait` returns when no VM and no image build is left. |
| `tasuki resume` | Undoes `drain`. |
| `tasuki hold [-name NAME] [-retry]` | [Keeps a slot](#keep-a-slot-for-a-vm-of-your-own) for a VM that tasuki does not run. |
| `tasuki cleanup` | Deletes leftover runner VMs while tasuki is stopped. tasuki also does this whenever it starts. |
| `tasuki run` | Serves jobs in the foreground. launchd runs this. |
| `tasuki version` | Prints the version. |

All but `version` accept `-config FILE`.

## Restart tasuki

**A restart ends running jobs**, because tasuki deletes its VMs when it stops.
Let them finish first. Jobs that arrive meanwhile wait on GitHub.

```sh
tasuki drain -wait
sudo launchctl kill SIGTERM system/me.bettalab.tasuki
```

launchd starts it again by itself. A restarted tasuki is no longer draining.

## Update tasuki

```sh
git pull
tasuki drain -wait
sudo -v && scripts/install-binary.sh --restart
```

The script builds and installs the new version, asks the old one to stop, and
waits until the new one answers.

Right after an update, macOS may refuse the first start with a "Launch
Constraint Violation", because the binary has changed and is only ad-hoc signed.
launchd tries again 30 seconds later, and that works.

tasuki refuses to start with configuration keys it does not know. So update
first and add new keys afterwards. To go back to an older version, take them out
first.

If `scripts/install-launchd.sh` changed, run it again too:
`sudo scripts/install-launchd.sh`. It restarts tasuki.

## Reboot or update macOS

Run `tasuki drain -wait` first. tasuki starts again by itself after the reboot.

With FileVault on, somebody has to unlock the disk after a reboot before
anything starts. For a planned reboot, `sudo fdesetup authrestart` unlocks it
once.

## Every month: update the images

GitHub gives no jobs to a runner that is too old. See
[Keep the runner current](images.md#keep-the-runner-current).

## Keep a slot for a VM of your own

macOS runs at most two macOS VMs at once. tasuki notices VMs that its own user
runs with Tart, and starts fewer. It cannot see those of another user or another
program: if you start one while tasuki uses both slots, or tasuki starts a second
one while yours runs, the later one fails.

`tasuki hold` reserves a slot for such a VM:

```sh
tasuki hold -name lab -retry
```

It waits ahead of all jobs for the next free slot, without stopping a running
job. When it prints `held slot N`, start your VM. The slot is yours until you
press Ctrl-C or the command's stdin closes, so a script can feed it a pipe and
the slot comes back even if the script is killed.

For scripts, stdout has only these lines:

| Line | Meaning |
|---|---|
| `held slot N` | The slot is held. |
| `lost` | tasuki stopped or restarted, and the slot is gone. With `-retry`, the command asks again. |
| `not running` | tasuki does not answer. With `-retry`, the command keeps trying. |

Without `-retry`, the last two end the command with exit status 1. `drain` does
not affect holds.

## Logs

| What | Where |
|---|---|
| tasuki's log, with the output of every runner | `host.log_file` |
| Output from before the configuration is read, and crashes | `~runner/Library/Logs/tasuki/launchd.log` |
| Builds of recipe images | `recipes.log_dir`, by default `builds/` next to the log file |

`log_level = "debug"` adds the runners' state changes and every poll of GitHub.

A log contains names of repositories, jobs and hosts. Look through it before you
post it somewhere.

## Disk space

Every image is a full VM, of 100 GB or more with Xcode. The images of recipes and
the VMs of jobs are APFS clones and only take what they changed. `tasuki status`
shows the free space; below `min_free_disk_gb`, no VM or build starts.

tasuki never deletes your images or Tart's cache of pulled images. To clear the
cache, run `tart prune` as `runner`; see its `--help` for what it deletes.

## When tasuki or the Mac crashes

launchd starts tasuki again. It then deletes the VMs of its predecessor and
removes their runners from GitHub. Jobs that ran on them fail and can be run
again; GitHub may take about ten minutes to notice.

## Troubleshooting

Start with `tasuki check` and `tasuki status`, then look at the log.

### A job stays queued

- **Does `runs-on` name a pool in `tasuki status`?** GitHub does not complain
  about unknown names; the job just waits.
- **Is the pool `listening`?** `reconnecting` means that GitHub cannot be
  reached. After a crash this is normal for about a minute, until GitHub gives
  up the old session. `draining` means somebody ran `tasuki drain`.
- **May the repository use the runner group?** See the organization's Settings >
  Actions > Runner groups. Public repositories are not allowed by default.
- **Are all slots in use?** Then the job is `waiting`. "Taken by other VMs"
  counts VMs that you started.
- **Is it a recipe's pool with `no image yet`?** `tasuki status` shows whether
  the build is waiting, running or has failed.
- **Is the runner in the image too old?** See
  [Keep the runner current](images.md#keep-the-runner-current).

### Messages

| Message | What to do |
|---|---|
| `tasuki is not running (no answer on its control socket)` | Run the command as the user that runs tasuki. If it still says so, look at `launchd.log` and `sudo launchctl print system/me.bettalab.tasuki`. |
| `unknown keys: …` | A typo in the configuration, or a key that is newer than your tasuki. |
| `… must be readable only by its owner` | `chmod 600` the file. |
| `tart not found` | Set `host.tart_path`. |
| `image … not found in 'tart list'` | Images belong to a user. Run `tart list` as `runner`. |
| `unlock …/login.keychain-db: …` | The password in `keychain_password_path` is wrong, for example because the user's password changed, or the user has never logged in and has no keychain. |
| `Interaction is not allowed with the Security Server` or `SecKeyCreateRandomKey_ios failed`, in the output of `tart run` | The keychain is locked. Set `keychain_password_path`. |
| `VM did not accept SSH logins at … in time` | tasuki's public key is not in the image, or `ssh_user` is wrong, or Remote Login is off. Boot the image by hand and try `ssh -i ~/.config/tasuki/vm_ed25519 admin@$(tart ip NAME)`. |
| `runner exited before connecting` or `runner did not connect in time` | The runner is missing from `runner_dir`, is too old, or cannot reach GitHub from the VM. Its output is in the log, as `runner output`. |
| `not enough free disk space` | Free some, or lower `min_free_disk_gb`. |
| `another tasuki process is running` | `cleanup` and a second `run` need the daemon to be stopped. |
| `could not set the VM's hostname` | Harmless. Allow `sudo` without a password in the image, or set `set_hostname = false`. |
| `sshd does not use "…"` in a build | The recipe's `setup.sh` changed the SSH configuration in a way tasuki cannot override. Take that out. |

After failed VM starts, a pool waits before it tries again: 30 seconds at first,
up to 10 minutes. `tasuki status` shows `backoff until …`. A restart skips the
wait.

## Uninstall

```sh
tasuki drain -wait
sudo scripts/install-launchd.sh uninstall
```

This leaves the images, `~runner/.config/tasuki`, `~runner/.local/state/tasuki`,
the logs and the binary; delete them if you like. The scale sets stay registered
with the organization, offline. Finally, delete the GitHub App, or at least its
private key.
