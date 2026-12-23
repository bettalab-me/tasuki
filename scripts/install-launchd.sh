#!/bin/bash
# Install, update or remove the LaunchDaemon that runs tasuki as the
# `runner` user. Needs root:
#
#   sudo scripts/install-launchd.sh            # install, or update and restart
#   sudo scripts/install-launchd.sh uninstall  # stop and remove the daemon
#
# Before installing, put the binary in place (scripts/install-binary.sh) and
# write ~runner/.config/tasuki/config.toml; `tasuki check` must pass.
# Stopping the daemon deletes running VMs (their jobs fail): run
# `tasuki drain -wait` first to let jobs finish.
set -euo pipefail

label=me.bettalab.tasuki
user=${TASUKI_USER:-runner}
plist=/Library/LaunchDaemons/${label}.plist

if [[ $EUID -ne 0 ]]; then
  echo "run this with sudo" >&2
  exit 1
fi
home=$(dscl . -read "/Users/${user}" NFSHomeDirectory | awk '{print $2}')
bin="${home}/.local/bin/tasuki"
config="${home}/.config/tasuki/config.toml"
logdir="${home}/Library/Logs/tasuki"
daemon_path=/usr/bin:/bin:/usr/sbin:/sbin
cd /

stop_daemon() {
  if launchctl print "system/${label}" >/dev/null 2>&1; then
    echo "stopping ${label} (running VMs are deleted)"
    launchctl bootout "system/${label}"
  fi
}

case ${1:-install} in
install)
  [[ -x $bin ]] || { echo "missing ${bin}: run scripts/install-binary.sh first" >&2; exit 1; }
  [[ -f $config ]] || { echo "missing ${config}" >&2; exit 1; }
  echo "== tasuki check (as ${user})"
  # With the daemon's PATH, so that what check finds, the daemon finds too.
  sudo -u "$user" -H /usr/bin/env PATH="$daemon_path" "$bin" check -config "$config" || { echo "tasuki check failed; fix that first" >&2; exit 1; }

  install -d -o "$user" -g staff -m 750 "$logdir"
  tmp=$(mktemp -t tasuki-plist)
  cat > "$tmp" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>${label}</string>
  <key>UserName</key>
  <string>${user}</string>
  <key>GroupName</key>
  <string>staff</string>
  <key>ProgramArguments</key>
  <array>
    <string>${bin}</string>
    <string>run</string>
    <string>-config</string>
    <string>${config}</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>HOME</key>
    <string>${home}</string>
    <key>PATH</key>
    <string>${daemon_path}</string>
  </dict>
  <key>WorkingDirectory</key>
  <string>${home}</string>
  <!-- tasuki writes its own (rotated) log, see host.log_file. This only
       catches output from before the config is read, such as a crash. -->
  <key>StandardOutPath</key>
  <string>${logdir}/launchd.log</string>
  <key>StandardErrorPath</key>
  <string>${logdir}/launchd.log</string>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>ThrottleInterval</key>
  <integer>30</integer>
  <!-- Time to delete running VMs on stop (tasuki allows itself 90 s). -->
  <key>ExitTimeOut</key>
  <integer>120</integer>
  <key>ProcessType</key>
  <string>Standard</string>
</dict>
</plist>
EOF
  plutil -lint "$tmp" >/dev/null
  stop_daemon
  install -o root -g wheel -m 644 "$tmp" "$plist"
  launchctl bootstrap system "$plist"
  sleep 2
  launchctl print "system/${label}" | grep -E '^\s+(state|pid|last exit code) =' || true
  echo "installed ${plist}"
  echo "status: sudo -u ${user} -H ${bin} status    log: ${logdir}/"
  ;;
uninstall)
  stop_daemon
  if [[ -f $plist ]]; then
    rm "$plist"
    echo "removed ${plist}"
  fi
  ;;
*)
  echo "usage: sudo $0 [install|uninstall]" >&2
  exit 2
  ;;
esac
