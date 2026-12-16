#!/usr/bin/env bash
# After login: waits for Docker and for the data disk (sentinel) and brings wa-mcp up if it is not
# healthy yet. Does not restart containers that are already fine. No sudo.
# Called by launchd (RunAtLoad + every 2 min) — if the data disk is not mounted yet, exits 0 and retries at the
# next interval. Never creates folders on the internal disk (reuses up.sh).
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
LOG="${HOME}/Library/Logs/wa-mcp-up.log"
log() { echo "$(date '+%F %T') $*" >> "$LOG"; }

docker_ok() { docker info >/dev/null 2>&1; }

already_up() {
  docker_ok || return 1
  local st
  st="$(docker compose ps wa-mcp --format '{{.Status}}' 2>/dev/null || true)"
  case "$st" in
    *healthy*) return 0 ;;
    *) return 1 ;;
  esac
}

if already_up; then
  exit 0
fi

if ! docker_ok; then
  if [ -d /Applications/Docker.app ]; then
    open -a Docker >/dev/null 2>&1 || true
    i=0
    while [ "$i" -lt 15 ]; do
      docker_ok && break
      sleep 4
      i=$((i + 1))
    done
  fi
fi

if ! docker_ok; then
  log "Docker not responding yet; retrying at the next interval"
  exit 0
fi

set -a
# shellcheck disable=SC1091
. ./.env
set +a
if [ ! -r "${DATA_DIR:-}/control/.wa-mcp-volume" ]; then
  log "data disk not mounted or sentinel missing (${DATA_DIR:-?}); retrying at the next interval"
  exit 0
fi

if "$ROOT/deploy/scripts/up.sh"; then
  log "compose up ok"
else
  log "up.sh failed (code $?)"
fi
exit 0
