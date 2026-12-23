# Contributing

Bug reports and pull requests are welcome. For a larger change, please open an
issue first, so that we can agree on the direction before you spend time on it.
Vulnerabilities go through [SECURITY.md](SECURITY.md), not through issues.

## Reporting a bug

Include the output of `tasuki version`, `tasuki check` and `tasuki status`, the
versions of macOS and Tart, and the part of the log that shows the problem.
These name your organization, repositories and jobs: take out what should not
be public.

## Working on the code

You need Go 1.27.3 or later; with [mise](https://mise.jdx.dev/), `mise install`
sets it up. You do not need a Mac: the tests use fakes for Tart, SSH and GitHub,
and run on Linux too, without VMs or network access.

```sh
gofmt -l .                # must print nothing
go vet ./...
go test -race ./...
GOOS=darwin go vet ./...  # when you are not on a Mac
```

CI runs the first three on macOS, and
[govulncheck](https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck). If you
change a script, run [shellcheck](https://www.shellcheck.net/) on it.

[docs/architecture.md](docs/architecture.md) explains the design and has a
[table of the packages](docs/architecture.md#packages).

## What the tests cannot show

Tart, macOS and GitHub have the last word on much of what tasuki does. For a
change to VMs, SSH, the runner's life or the scripts, try it on a real host with
[examples/e2e-workflow.yml](examples/e2e-workflow.yml), started in a private
test repository. If you cannot, say so in the pull request; that is fine, but
good to know.

## Pull requests

- Add a test that fails without your change.
- Update the documentation in the same pull request. A new configuration key
  belongs in [docs/configuration.md](docs/configuration.md) (a test checks that)
  and usually in [examples/config.toml](examples/config.toml).
- Write comments and messages in plain English, and say *why* where it is not
  obvious.

By contributing, you agree that your work is licensed under the
[MIT license](LICENSE).
