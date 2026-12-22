#!/usr/bin/env bash
# Depois do login: espera pelo Docker e pelo Dock (sentinela) e sobe o wa-mcp se ainda não
# estiver saudável. Não reinicia contentores que já estão bem. Sem sudo.
# Chamado por launchd (RunAtLoad + a cada 2 min) — se o Dock ainda não montou, sai 0 e tenta no
# intervalo seguinte. Nunca cria pastas no disco interno (reusa up.sh).
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT"
. "$ROOT/deploy/scripts/lib-env.sh"
wa_load_env "$ROOT"
wa_instance
LOG="${WA_MCP_UP_LOG:-$HOME/Library/Logs/${INSTANCE}-up.log}"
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
  log "Docker ainda não responde; nova tentativa no próximo intervalo"
  exit 0
fi

if [ ! -r "${DATA_DIR:-}/control/.wa-mcp-volume" ]; then
  log "Dock não montado ou sentinela ausente (${DATA_DIR:-?}); nova tentativa no próximo intervalo"
  exit 0
fi

if "$ROOT/deploy/scripts/up.sh"; then
  log "compose up ok"
else
  log "up.sh falhou (código $?)"
fi
exit 0
