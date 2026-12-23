#!/bin/bash
# Build tasuki and install it for the user that runs it (default: runner,
# override with TASUKI_USER), at ~runner/.local/bin/tasuki. Needs Go (mise
# is used if it is installed) and a `sudo -u runner` that does not ask for a
# password: run `sudo -v` first if yours does.
#
#   scripts/install-binary.sh            # build and install
#   scripts/install-binary.sh --restart  # ... then ask the running tasuki to
#                                        # restart (launchd starts it again)
set -euo pipefail
cd "$(dirname "$0")/.."
user=${TASUKI_USER:-runner}
dest_dir=$(cd / && sudo -n -u "$user" -H /bin/sh -c 'printf %s "$HOME/.local/bin"')
version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
version="${version}+$(date +%Y%m%d%H%M)"

go=(go)
if command -v mise >/dev/null 2>&1; then
  go=(mise exec -- go)  # the Go version from mise.toml
fi
out=$(mktemp -d -t tasuki-build)/tasuki
"${go[@]}" build -trimpath -ldflags "-s -w -X main.version=${version}" -o "$out" ./cmd/tasuki
echo "built tasuki ${version}"
cd /  # the runner user cannot enter the repository's directory

# Write to a temporary name next to the target, then rename: a running
# tasuki keeps its old binary until it restarts.
# shellcheck disable=SC2024 # this user reads the new binary, on purpose
sudo -n -u "$user" -H /bin/sh -c '
  set -e
  mkdir -p "$1"
  umask 022
  cat > "$1/.tasuki.new"
  chmod 755 "$1/.tasuki.new"
  mv "$1/.tasuki.new" "$1/tasuki"
' _ "$dest_dir" < "$out"
echo "installed ${dest_dir}/tasuki"

if [[ ${1:-} == --restart ]]; then
  # SIGTERM makes tasuki stop its VMs and exit; launchd (KeepAlive) starts
  # the new binary. Use `tasuki drain -wait` first to let jobs finish.
  # Only the daemon: a `tasuki hold` of the same user must keep running.
  if pid=$(sudo -n -u "$user" -H pgrep -u "$user" -f "^$dest_dir/tasuki run( |\$)"); then
    # shellcheck disable=SC2086 # one word per process
    sudo -n -u "$user" -H kill -TERM $pid
    echo "sent SIGTERM to tasuki (pid $pid); waiting for launchd to start the new binary"
    # Right after an update, macOS may refuse the first start (the launch
    # constraint still names the previous binary; the log says "Launch
    # Constraint Violation"). launchd tries again after ThrottleInterval
    # (30 s) and that start works, so this can take a minute.
    for _ in $(seq 1 80); do
      sleep 3
      if line=$(sudo -n -u "$user" -H "$dest_dir/tasuki" status 2>/dev/null | head -1) &&
        [[ $line == *"$version"* ]]; then
        echo "running: $line"
        exit 0
      fi
    done
    echo "the new tasuki did not answer within 4 minutes; see its logs and \`launchctl print system/me.bettalab.tasuki\`" >&2
    exit 1
  else
    echo "tasuki is not running"
  fi
fi
