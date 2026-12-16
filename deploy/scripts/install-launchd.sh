#!/usr/bin/env bash
# Installs/removes the backup schedules as the USER's LaunchAgents (gui/<uid>), without sudo.
# Does not touch power, security, disk-encryption or TCC settings.
#   install-launchd.sh install [--hourly-files]   daily backup 04:00 (full) + monthly restore drill (day 2, 05:30)
#                                                 + alert watcher every 5 min + ensure-up (login + 2 min)
#                                                 [+ hourly media, :17]
#   install-launchd.sh uninstall | status
# Note: LaunchAgents only run while the user's session is logged in (like Docker Desktop). If the Mac was
# asleep at 04:00, launchd runs the job on wake.
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
AGENTS="$HOME/Library/LaunchAgents"
UIDN="$(id -u)"
PFX="${WA_MCP_LAUNCHD_PREFIX:-local.wa-mcp}"   # prefix for the launchd labels (e.g. org.example.wa-mcp)
cmd="${1:-status}"; shift || true
render() { # name label script args schedule [skey] [extra]
  sed -e "s#@LABEL@#$2#g" -e "s#@ROOT@#$ROOT#g" -e "s#@HOME@#$HOME#g" -e "s#@NAME@#$1#g" -e "s#@SCRIPT@#$3#g" \
      -e "s#@ARGS@#$4#" -e "s#@SCHEDULE@#$5#" -e "s#@SKEY@#${6:-StartCalendarInterval}#" \
      -e "s#@EXTRA@#${7:-}#" "$ROOT/deploy/launchd/agent.plist.in" > "$AGENTS/$2.plist"
  chmod 644 "$AGENTS/$2.plist"; plutil -lint "$AGENTS/$2.plist" >/dev/null
}
labels="${PFX}-backup ${PFX}-backup-files ${PFX}-restore-drill ${PFX}-alerts ${PFX}-up"
case "$cmd" in
  install)
    mkdir -p "$AGENTS"
    render backup ${PFX}-backup backup.sh "<string>full</string>" '<dict><key>Hour</key><integer>4</integer><key>Minute</key><integer>0</integer></dict>'
    render restore-drill ${PFX}-restore-drill restore-drill.sh "" '<dict><key>Day</key><integer>2</integer><key>Hour</key><integer>5</integer><key>Minute</key><integer>30</integer></dict>'
    render alerts ${PFX}-alerts alerts-notify.sh "" '<integer>300</integer>' StartInterval
    render up ${PFX}-up ensure-up.sh "" '<integer>120</integer>' StartInterval '<key>RunAtLoad</key><true/>'
    if [ "${1:-}" = "--hourly-files" ]; then
      render backup-files ${PFX}-backup-files backup.sh "<string>files</string>" '<dict><key>Minute</key><integer>17</integer></dict>'
    fi
    for l in $labels; do
      [ -f "$AGENTS/$l.plist" ] || continue
      launchctl bootout "gui/$UIDN/$l" 2>/dev/null || true
      launchctl bootstrap "gui/$UIDN" "$AGENTS/$l.plist"
      launchctl enable "gui/$UIDN/$l"
      echo "installed: $l"
    done ;;
  uninstall)
    for l in $labels; do
      launchctl bootout "gui/$UIDN/$l" 2>/dev/null || true
      rm -f "$AGENTS/$l.plist"; echo "removed: $l"
    done ;;
  status)
    for l in $labels; do
      if launchctl print "gui/$UIDN/$l" >/dev/null 2>&1; then
        echo "$l: loaded ($(launchctl print "gui/$UIDN/$l" | grep -E 'state =|last exit code' | tr -s ' ' | tr '\n' ';'))"
      else echo "$l: not installed"; fi
    done ;;
  *) echo "usage: $0 install [--hourly-files] | uninstall | status" >&2; exit 2 ;;
esac
