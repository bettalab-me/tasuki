# Getting started

This guide goes from a bare Mac to a first job that runs in a VM. The longest
wait is for the download of an image with Xcode, about 70 GB.

It uses these names; any others work too:

| What | Here |
|---|---|
| The user that runs tasuki and owns the VMs | `runner` |
| Your GitHub organization | `your-org` |
| The local image | `xcode-26.5` |
| The pool, which workflows use in `runs-on:` | `macos-26-xcode-26.5` |

"As `runner`" means in a shell of that user, which you get from an admin
account with:

```sh
sudo -iu runner
```

## 1. Prepare the Mac

**Create the user.** Add a *standard* user called `runner` in System Settings >
Users & Groups. tasuki needs no admin rights, so it should not have any.

**Log in as `runner` once**, at the Mac or with Screen Sharing, then log out.
This creates the user's login keychain, which macOS 15 and later need in order
to start a VM. If you cannot log in graphically, Tart's FAQ describes how to
[create the keychain from the terminal](https://tart.run/faq/#headless-machines).

**Install Tart**, from your admin account. With Homebrew:

```sh
brew install openai/tools/tart
```

tasuki finds Tart in `$PATH`, through [mise](https://mise.jdx.dev/), and where
Homebrew installs it. For any other place, set `host.tart_path`.

**Keep the Mac awake.** Turn off automatic sleep in System Settings > Energy
(on a laptop, Battery > Options).

## 2. Create the GitHub App

tasuki signs in to GitHub as a GitHub App. An organization owner
[registers one](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app)
under the organization's Settings > Developer settings > GitHub Apps:

- **Homepage URL**: anything, for example this repository.
- **Webhook**: turn *Active* off. tasuki polls and needs no webhook.
- **Organization permissions**: *Self-hosted runners*: **Read and write**.
- **Repository permissions**: *Metadata*: **Read-only**.

Nothing else is needed. Then:

1. On the App's page, note the **Client ID** (it starts with `Iv`).
2. Under *Private keys*, generate a key. The browser downloads a `.pem` file.
3. Under *Install App*, install it on the organization. The address of the page
   you land on ends in the **installation ID**:
   `https://github.com/organizations/your-org/settings/installations/12345678`.

**Check the runner group.** Under the organization's Settings > Actions >
Runner groups, choose which repositories may use the runners, and leave public
repositories disallowed. The configuration below uses the group `default`; a
group of its own, with only the repositories you select, is better.

## 3. Put the secrets in place

As `runner`:

```sh
umask 077
mkdir -p ~/.config/tasuki
cd ~/.config/tasuki

# The SSH key tasuki logs in to VMs with. It must not have a passphrase.
ssh-keygen -t ed25519 -N '' -C tasuki -f vm_ed25519

# The password of runner's login keychain, which is the user's password.
# A LaunchDaemon has no login session that would unlock the keychain.
read -rs 'p?Password of runner: ' && printf '%s\n' "$p" > keychain-password; unset p
```

(`read` with a prompt is written for zsh, the default shell of macOS.)

Then copy the App's private key there, from the admin account that downloaded
it, and delete the download:

```sh
sudo install -o runner -g staff -m 600 ~/Downloads/your-app.*.pem ~runner/.config/tasuki/github-app.pem
rm ~/Downloads/your-app.*.pem
```

tasuki refuses to start if anyone but `runner` can read one of these files.

## 4. Prepare an image

A pool needs a local macOS VM with GitHub's runner and tasuki's public key in
it. The quickest way is one of Cirrus Labs' images. As `runner`:

```sh
tart clone ghcr.io/cirruslabs/macos-tahoe-xcode:26.5 xcode-26.5   # about 70 GB
```

Now follow [Make an image from Cirrus Labs'](images.md#make-an-image-from-cirrus-labs)
to put the key in, turn password logins off and update the runner. Do not skip
the runner: GitHub gives no jobs to one that is too old.

## 5. Write the configuration

As `runner`, create `~/.config/tasuki/config.toml`:

```toml
[github]
url = "https://github.com/your-org"
runner_group = "default"
app_client_id = "Iv23xxxxxxxxxxxxxxxx"
app_installation_id = 12345678
app_private_key_path = "~/.config/tasuki/github-app.pem"

[host]
ssh_private_key_path = "~/.config/tasuki/vm_ed25519"
keychain_password_path = "~/.config/tasuki/keychain-password"
log_file = "~/Library/Logs/tasuki/tasuki.log"
log_format = "text"

[[pool]]
name = "macos-26-xcode-26.5"
image = "xcode-26.5"
cpu = 4
memory_gb = 8
```

Two VMs can run at once, so give each at most half of what the Mac can spare.
[configuration.md](configuration.md) describes every key, and
[examples/config.toml](../examples/config.toml) shows them in use.

## 6. Install tasuki

From your admin account, in a checkout of this repository:

```sh
sudo -v                       # so that the script does not have to ask
scripts/install-binary.sh     # builds, and installs to ~runner/.local/bin/tasuki
```

This needs Go 1.27.3 or later, or [mise](https://mise.jdx.dev/), which fetches
it. For a user with another name, set `TASUKI_USER`, for this script and for
the one below (`sudo TASUKI_USER=name scripts/install-launchd.sh`).

Then check that everything is in place:

```sh
sudo -u runner -H ~runner/.local/bin/tasuki check
```

```console
ok    config /Users/runner/.config/tasuki/config.toml (1 pool(s), up to 2 VMs at once)
ok    GitHub App key /Users/runner/.config/tasuki/github-app.pem
ok    SSH key /Users/runner/.config/tasuki/vm_ed25519 (user admin)
ok    login keychain unlocked (/Users/runner/Library/Keychains/login.keychain-db)
ok    tart 2.43.0 (/opt/homebrew/bin/tart)
ok    pool macos-26-xcode-26.5: image xcode-26.5
ok    disk: 412 GB free (minimum 60 GB)
ok    GitHub: https://github.com/your-org, runner group "default" (id 1)
warn  pool macos-26-xcode-26.5: scale set does not exist yet (created when tasuki starts)
warn  tasuki is not running
```

These two warnings are expected now. Fix every `FAIL`; see
[Troubleshooting](operations.md#troubleshooting).

## 7. Start it

```sh
sudo scripts/install-launchd.sh
```

This runs `tasuki check` once more, then installs a LaunchDaemon that starts
tasuki now and at every boot. See how it is doing with:

```sh
sudo -u runner -H ~runner/.local/bin/tasuki status
```

The pool should be `listening`.

## 8. Run a job

In a private repository that may use the runner group, add
`.github/workflows/tasuki.yml`:

```yaml
name: tasuki
on: workflow_dispatch
permissions:
  contents: read
jobs:
  hello:
    runs-on: macos-26-xcode-26.5
    timeout-minutes: 10
    steps:
      - run: |
          hostname
          sw_vers
          xcodebuild -version
```

Start it from the repository's Actions tab. `tasuki status` shows its VM go
from `booting` to `busy`, and then disappear.

[examples/e2e-workflow.yml](../examples/e2e-workflow.yml) is a more thorough
check: it builds a Swift package, on several pools, with more jobs than there
are slots.

## What next

- Several images, standby VMs, shared directories:
  [configuration.md](configuration.md)
- Let others define images in a Git repository: [recipes.md](recipes.md)
- Updating tasuki and images, rebooting, and what to do when something fails:
  [operations.md](operations.md)
