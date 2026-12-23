# Images

An image is a macOS VM that tasuki clones for every job of a pool. It is either
a local Tart VM or an OCI image that is already in Tart's cache: tasuki does not
pull images. Images belong to a user, so create or pull them as the user that
runs tasuki (`runner` in these docs).

To let people who cannot log in to the Mac make images, use
[recipes](recipes.md). They build on a base image that follows the same rules.

## Image contract

An image must:

1. Be macOS with SSH enabled ("Remote Login"), and let `host.ssh_user` (default
   `admin`) log in with tasuki's public key. Password logins should be off.
2. Have the [GitHub Actions runner](https://github.com/actions/runner) unpacked
   in `host.runner_dir` (default `~/actions-runner`), so that `run.sh` is there.
   Do not configure it: tasuki does that for every job.
3. Contain no secrets. Every job of the pool can read whatever is in the image;
   jobs get their secrets from GitHub.

It may also:

4. Allow `sudo` without a password for `ssh_user`. tasuki then names each VM
   after its runner (`host.set_hostname`), so that logs say where a job ran.
   Images that are the base of [recipes](recipes.md) must allow it.

`tasuki check` tells whether the images exist. It does not look inside them.

## Make an image from Cirrus Labs'

[Cirrus Labs](https://github.com/cirruslabs/macos-image-templates) publishes
macOS images for Tart. The `-base` and `-xcode` ones have SSH, `sudo` without a
password and the runner in `~/actions-runner`. (`-vanilla` has neither Xcode nor
the runner.) What is missing is tasuki's key, a ban on passwords, because user
and password are `admin`, and often a current runner.

As `runner`, clone one and boot it. The tags are the
[Xcode versions](https://github.com/cirruslabs/macos-image-templates/pkgs/container/macos-tahoe-xcode):

```sh
tart clone ghcr.io/cirruslabs/macos-tahoe-xcode:26.5 xcode-26.5
security unlock-keychain ~/Library/Keychains/login.keychain-db   # asks for runner's password
tart run xcode-26.5 --no-graphics &
ip=$(tart ip xcode-26.5 --wait 120)
```

Without the unlocked keychain, macOS 15 and later refuse to start the VM.

Put tasuki's key in (the password is `admin`), and log in with it:

```sh
ssh-copy-id -i ~/.config/tasuki/vm_ed25519.pub admin@$ip
ssh -i ~/.config/tasuki/vm_ed25519 admin@$ip
```

In the VM:

```sh
# No more password logins over SSH.
sudo tee /etc/ssh/sshd_config.d/000-tasuki.conf >/dev/null <<'EOF'
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin no
EOF
sudo /usr/sbin/sshd -t && echo "sshd configuration is valid"

# The latest runner.
v=$(curl -fsSL https://api.github.com/repos/actions/runner/releases/latest | jq -r .tag_name)
rm -rf ~/actions-runner && mkdir ~/actions-runner && cd ~/actions-runner
curl -fsSL "https://github.com/actions/runner/releases/download/$v/actions-runner-osx-arm64-${v#v}.tar.gz" | tar xz
./config.sh --version

# Anything else your jobs need: tools, simulators, caches.

sudo shutdown -h now
```

Back on the host, the image is ready for a `[[pool]]`. Boot it again whenever you
want to change something; take the pool out of use first, as described in
[Replace an image](#replace-an-image).

Any other way to make a VM works as well, for example
[Packer](https://tart.run/integrations/vm-management/) or Tart's
[macOS installation from scratch](https://tart.run/quick-start/#creating-a-macos-vm-image-from-scratch).

## Keep the runner current

**Update the runner in every image at least once a month.**

A runner normally updates itself, but a VM that lives for one job would do so
for every job. tasuki therefore turns self-updates off. In return, GitHub stops
sending jobs to a runner that is too far behind the latest release. The limit
has changed before; in December 2026 it was
[63 days](https://docs.github.com/en/actions/reference/runners/self-hosted-runners#runner-software-updates-on-self-hosted-runners)
after a newer version became available.

Images from [recipes](recipes.md) take the runner from their base. Updating the
base is enough; tasuki then rebuilds them.

## Replace an image

For a pool from the configuration file:

1. Make the new image under a new name, for example `xcode-26.5-2027-01`. A
   clone of the old one is a good start: `tart clone xcode-26.5 xcode-26.5-2027-01`.
   Booting it takes one of the host's two macOS VMs, so reserve a slot with
   [`tasuki hold`](operations.md#keep-a-slot-for-a-vm-of-your-own) meanwhile.
2. Change `image` in `config.toml`.
3. Let running jobs finish and restart:
   [Restart tasuki](operations.md#restart-tasuki).
4. When jobs run well on the new image, delete the old one with `tart delete`.

For the base of recipes, point its name under `[recipes.bases]` at the new
image and restart. tasuki rebuilds every recipe image on it, and the pools keep
their old images until the new ones are ready.

Image names must not start with `host.vm_name_prefix` and a dash (`tasuki-`):
tasuki deletes leftover VMs with such names.
