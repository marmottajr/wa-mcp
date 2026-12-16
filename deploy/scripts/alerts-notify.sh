#!/usr/bin/env bash
# Watcher on the host (independent of the app): reads /status from the admin port (Bearer, lib-admin.sh) and shows a macOS notification
# for each NEW alert (code+level+fixed text; never message content). If the service does not respond in
# two consecutive runs, it warns once. Runs every 5 min via launchd (install-launchd.sh).
set -uo pipefail
export PATH="/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:$PATH"
. "$(dirname "$0")/lib-admin.sh"
STATE="$HOME/.wa-mcp-alerts-seen"; FAILS="$HOME/.wa-mcp-alerts-fails"; LOG="$HOME/Library/Logs/wa-mcp-alerts.log"
mkdir -p "$(dirname "$LOG")"
notify() { osascript -e "display notification \"$2\" with title \"wa-mcp: $1\"" >/dev/null 2>&1 || true; }
j="$(admin_get /status)" || {
  n=$(( $(cat "$FAILS" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$FAILS"
  [ "$n" = 2 ] && { notify "service not responding" "the admin port is not responding or rejected the key (Docker/Mac?)"; echo "$(date '+%F %T') no response" >> "$LOG"; }
  exit 0; }
[ "$(cat "$FAILS" 2>/dev/null || echo 0)" -ge 2 ] && { notify "service recovered" "status is responding again"; echo "$(date '+%F %T') recovered" >> "$LOG"; }
echo 0 > "$FAILS"
cur="$(printf '%s' "$j" | python3 -c 'import json,sys
for a in json.load(sys.stdin).get("alerts") or []: print(a["code"]+"|"+a["level"]+"|"+a["message"])')"
touch "$STATE"
printf '%s\n' "$cur" | while IFS='|' read -r code level msg; do
  [ -n "$code" ] || continue
  grep -qx "$code" "$STATE" || { notify "$level" "$msg"; echo "$(date '+%F %T') $level $code" >> "$LOG"; }
done
printf '%s\n' "$cur" | cut -d'|' -f1 | grep -v '^$' > "$STATE" || : > "$STATE"
