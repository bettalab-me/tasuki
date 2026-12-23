# Image recipes

A recipe is a small directory with a `setup.sh`. tasuki runs the script in a VM
cloned from a base image, keeps the result as a new image, and serves it as a
pool. Pushing a change rebuilds the image. People who cannot log in to the Mac
can get their own images this way.

## Write a recipe

Recipes live in a Git repository, or in a local directory:

```
recipes/
  app-foo/
    recipe.toml
    setup.sh
    Brewfile        # any other files are copied along
```

```toml
# recipe.toml
base = "xcode-26.6"
cpu = 4
memory_gb = 8
```

```bash
#!/bin/bash
# setup.sh
set -euo pipefail
brew bundle --file=Brewfile
```

The directory name becomes the pool, so workflows use `runs-on: app-foo`.
[examples/recipes/app-foo](../examples/recipes/app-foo) is a complete example.

### `recipe.toml`

| Key | Default | Meaning |
|---|---|---|
| `base` | required | The image to start from: a name under `[recipes.bases]` in tasuki's configuration. |
| `cpu` | the base's setting | Number of CPUs, for the build and for jobs. |
| `memory_gb` | the base's setting | Memory in GB, for the build and for jobs. |
| `max_runners` | `host.max_macos_vms` | How many jobs of this pool may run at once. |
| `max_job_duration` | `"6h"` | A VM is stopped 15 minutes after its job has run this long. |
| `setup_timeout` | `recipes.max_build_time` | Time limit for `setup.sh`. It cannot be longer than the default. |

Unknown keys are errors.

### `setup.sh`

- It runs once per build, as `ssh_user`, in a login shell, from a directory with
  the recipe's files. `TASUKI_RECIPE` holds the recipe's name. `sudo` works
  without a password.
- Whatever it leaves behind is in every VM of the pool. The directory with the
  recipe's files is deleted.
- If it exits with an error, the build fails and the pool keeps its old image.
  Use `set -e`.
- It must not leave background processes running that keep its output open: the
  build would wait for them until `setup_timeout`, and then fail.
- It must not contain secrets. Every job of the pool can read the image, and the
  output of `setup.sh` is in the build log.

### Rules for names and files

- A name has lowercase letters, digits, `.`, `_` and `-`, starts with a letter
  or digit, and is at most 63 characters long.
- **The name must not be used by another scale set in the same runner group**,
  whether it belongs to another host or another tool. tasuki takes over a scale
  set that has the recipe's name, and deletes it when the recipe is removed.
- Nor may it be the name or a label of a `[[pool]]` in the configuration.
- A recipe has at most 1000 files and 32 MB. Larger things belong in `setup.sh`,
  as downloads.
- Symbolic links, hard links and special files are refused, so that a recipe
  cannot copy files from the host into an image.

## Set it up on the host

1. Have at least one base image: a local Tart VM that follows the
   [image contract](images.md#image-contract) and allows `sudo` without a
   password.
2. For a private repository, create a key as the user that runs tasuki, and add
   the public half to the repository as a read-only
   [deploy key](https://docs.github.com/en/authentication/connecting-to-github-with-ssh/managing-deploy-keys):

   ```sh
   ssh-keygen -t ed25519 -N '' -C tasuki-recipes -f ~/.config/tasuki/recipes-deploy-key
   ```

3. Add to `config.toml`:

   ```toml
   [recipes]
   git_url = "git@github.com:your-org/ci-images.git"
   git_ssh_key_path = "~/.config/tasuki/recipes-deploy-key"

   [recipes.bases]
   "xcode-26.6" = "xcode-26.6"     # name in recipe.toml = local Tart VM
   ```

4. Run `tasuki check`, then [restart tasuki](operations.md#restart-tasuki).

The Git host's SSH key is trusted on first use and kept in
`state_dir/known_hosts`. All keys are described in
[configuration.md](configuration.md#recipes).

## What tasuki does with it

It fetches the repository every `poll_interval`. For each recipe it

1. creates the pool, which accepts jobs at once. They wait until there is an
   image.
2. builds the image. A build takes one of the host's two VM slots, waiting for it
   like a job does, and only one build runs at a time. tasuki clones the base,
   runs `setup.sh`, and **seals** the image: only `ssh_user` can log in over SSH,
   only with tasuki's key, never with a password. Then it shuts the VM down and
   checks that a clone of it boots and answers.
3. switches the pool to the new image.

An image is rebuilt when the recipe's files change, when the base changes (even
under the same name), and when tasuki's SSH key, `ssh_user` or `runner_dir`
change. The pool keeps its previous image until the new one is ready.

**When a build fails**, tasuki tries again after 10 minutes, then less and less
often, up to every 6 hours. A change to the recipe is tried at once.
`tasuki status` shows the error and where the build log is.

**When a recipe becomes invalid**, its pool keeps the last good image. After a
restart of tasuki, it has no pool until it is fixed; its image is kept.

**When a recipe is deleted**, its pool takes no new jobs, goes away when its
running jobs are done, and its scale set is deleted.

Images are named `<vm_name_prefix>-recipe.<recipe>.<hash>`. They are APFS clones
of the base, so they only take the disk space of what they changed. Those that
nothing uses any more are deleted after 15 minutes.

## Who may write recipes

A recipe runs code only inside a VM, like a job does. So anyone you let run
jobs can also be allowed to write recipes. What happens on the host (fetching,
cloning, sealing, checking) is tasuki's own code.

Two things stay in tasuki's configuration on purpose: the base images, and the
[head start](configuration.md#head-start), so that nobody can put their own jobs
first.

With `local_dir` instead of `git_url`, whoever can write to that directory is
trusted.
