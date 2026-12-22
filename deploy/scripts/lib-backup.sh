# Funções comuns de backup/restauro (importado por backup.sh e restore-drill.sh). Nunca imprime segredos.
# Tudo o que toca no disco Dock passa por contentores (o daemon do Docker já tem acesso ao volume):
# o anfitrião (e o launchd) nunca precisa de ler /Volumes/Dock diretamente.
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"
export PATH="/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin:$PATH"
. "$ROOT/deploy/scripts/lib-env.sh"
wa_load_env "$ROOT" || exit 78
wa_instance || exit 78   # INSTANCE (locks, logs, host do restic) e PROJECT (prefixo dos volumes)
: "${DATA_DIR:?DATA_DIR em falta no .env}"
: "${BACKUP_DIR:?BACKUP_DIR em falta no .env}"
# Guarda: o repositório de backup é LOCAL (sem nuvem), num disco externo (/Volumes/...) montado. Outro caminho
# (ex.: Linux) só com WA_MCP_BACKUP_ALLOW_ANY_PATH=1; nunca um destino remoto (rclone:, s3:, sftp: ...).
case "$BACKUP_DIR" in
  /Volumes/*/*) ;;
  /*) [ "${WA_MCP_BACKUP_ALLOW_ANY_PATH:-}" = 1 ] || { echo "ERRO: BACKUP_DIR ($BACKUP_DIR) tem de estar num disco externo montado em /Volumes/<disco>/... (ou WA_MCP_BACKUP_ALLOW_ANY_PATH=1 para outro caminho local)" >&2; exit 78; } ;;
  *) echo "ERRO: BACKUP_DIR tem de ser um caminho local absoluto (sem destinos remotos/nuvem)" >&2; exit 78 ;;
esac
RESTIC_IMAGE="${RESTIC_IMAGE:-restic/restic:0.20.0}"
APP_IMAGE="${WA_MCP_IMAGE:-wa-mcp}:${TAG:-dev}"
REPO_SUB="${REPO_SUB:-restic-repo}"   # $BACKUP_DIR/restic-repo (REPO_SUB só se altera em ensaios)
PWFILE="${PWFILE:-$ROOT/secrets/restic_password}"
LOG="${WA_MCP_BACKUP_LOG:-$HOME/Library/Logs/${INSTANCE}-backup.log}"
mkdir -p "$(dirname "$LOG")"

log() { printf '%s %s\n' "$(date '+%Y-%m-%d %H:%M:%S %Z')" "$*" | tee -a "$LOG" >&2; }
notify() { osascript -e "display notification \"$1\" with title \"${INSTANCE} backup\"" >/dev/null 2>&1 || true; }

# restic em contentor: sem rede; repo e dados montados com --mount (falha se o caminho não existir,
# nunca cria pastas no disco interno). Uso: rr <args restic>
rr() {
  docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
    --mount "type=bind,src=$BACKUP_DIR/$REPO_SUB,dst=/repo" \
    --mount "type=bind,src=$PWFILE,dst=/run/restic_password,ro" \
    -e RESTIC_REPOSITORY=/repo -e RESTIC_PASSWORD_FILE=/run/restic_password -e RESTIC_CACHE_DIR=/tmp/restic-cache \
    --tmpfs /tmp:size=512m \
    "$@"
}
# rrdata: com os dados montados só de leitura em /data e a config em /cfg. Uso: rrdata <args restic> (após a imagem)
rrdata() {
  rr --mount "type=bind,src=$DATA_DIR,dst=/data,ro" --mount "type=bind,src=$ROOT/config.toml,dst=/cfg/config.toml,ro" "$RESTIC_IMAGE" "$@"
}
restic_plain() { rr "$RESTIC_IMAGE" "$@"; }

# Garante: Docker acessível, disco montado com o sentinela certo (dentro de um contentor), repo cifrado inicializado.
preflight() {
  command -v docker >/dev/null || { log "ERRO: docker não encontrado"; return 1; }
  docker info >/dev/null 2>&1 || { log "ERRO: o Docker não está a correr (Docker Desktop fechado?)"; return 1; }
  [ -s "$PWFILE" ] || { log "ERRO: falta $PWFILE (ver docs/RUNBOOK.md, 'Backups')"; return 1; }
  local got
  got="$(docker run --rm --network none --read-only --mount "type=bind,src=$DATA_DIR/control,dst=/c,ro" --entrypoint cat "$RESTIC_IMAGE" /c/.wa-mcp-volume 2>/dev/null | tr -d '\n')" \
    || { log "ERRO: não consegui ler o sentinela em $DATA_DIR (disco Dock desmontado?)"; return 1; }
  [ "$got" = "${WA_MCP_VOLUME_ID:-}" ] || { log "ERRO: sentinela do disco diferente de WA_MCP_VOLUME_ID (disco errado?)"; return 1; }
  docker run --rm --network none --read-only --mount "type=bind,src=$BACKUP_DIR,dst=/b" --entrypoint sh "$RESTIC_IMAGE" -c 'test -d /b' \
    || { log "ERRO: $BACKUP_DIR inacessível"; return 1; }
  if ! docker run --rm --network none --read-only --mount "type=bind,src=$BACKUP_DIR,dst=/b,ro" --entrypoint sh "$RESTIC_IMAGE" -c "test -f /b/$REPO_SUB/config"; then
    log "repositório restic inexistente: a criar em $BACKUP_DIR/$REPO_SUB"
    docker run --rm --network none --mount "type=bind,src=$BACKUP_DIR,dst=/b" --entrypoint sh "$RESTIC_IMAGE" -c "mkdir -p /b/$REPO_SUB" || return 1
    restic_plain init >>"$LOG" 2>&1 || { log "ERRO: restic init falhou"; return 1; }
  fi
  return 0
}

# Regista no serviço (tabela backup_runs → get_connection_status). Falhar aqui não é fatal.
report() { # kind ok(0|1) detail bytes snapshot duration_ms
  docker compose exec -T wa-mcp /wa-mcp backup-report --kind "$1" $( [ "$2" = 1 ] && echo --ok ) --detail "$3" --bytes "${4:-0}" --snapshot "${5:-}" --duration-ms "${6:-0}" >/dev/null 2>&1 \
    || log "aviso: não consegui registar a execução ($1) no serviço"
}

# Extrai campos do resumo JSON do restic (uma linha message_type=summary).
json_field() { python3 -c 'import json,sys
f=sys.argv[1]
for l in sys.stdin:
    try: d=json.loads(l)
    except Exception: continue
    if d.get("message_type")=="summary": print(d.get(f,"")); break' "$1"; }

lock_path() { echo "${WA_MCP_LOCK_DIR:-/tmp}/${INSTANCE}-$1.lock"; }
take_lock() { # nome
  LOCKDIR="$(lock_path "$1")"
  # sem a pasta-mãe, o mkdir do lock falharia e pareceria "outra execução em curso"
  mkdir -p "$(dirname "$LOCKDIR")" || { log "ERRO: não consegui criar $(dirname "$LOCKDIR")"; return 1; }
  if ! mkdir "$LOCKDIR" 2>/dev/null; then
    if [ -n "$(find "$LOCKDIR" -maxdepth 0 -mmin +360 2>/dev/null)" ]; then rm -rf "$LOCKDIR"; mkdir "$LOCKDIR" || return 1
    else log "outra execução em curso ($1): a sair"; return 2; fi
  fi
  trap 'rm -rf "$LOCKDIR"' EXIT
}
