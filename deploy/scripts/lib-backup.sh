# Common backup/restore functions (sourced by backup.sh and restore-drill.sh). Never prints secrets.
# Everything that touches the data disk goes through containers (the Docker daemon already has access to the volume):
# the host (and launchd) never needs to read /Volumes/<data-disk> directly.
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"
export PATH="/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin:$PATH"
set -a; . "${WA_MCP_ENV_FILE:-./.env}"; set +a
: "${DATA_DIR:?DATA_DIR missing from .env}"
: "${BACKUP_DIR:?BACKUP_DIR missing from .env}"
# Guard: the backup repository is LOCAL (no cloud), on a mounted external disk (/Volumes/...). Any other path
# (e.g. Linux) only with WA_MCP_BACKUP_ALLOW_ANY_PATH=1; never a remote destination (rclone:, s3:, sftp: ...).
case "$BACKUP_DIR" in
  /Volumes/*/*) ;;
  /*) [ "${WA_MCP_BACKUP_ALLOW_ANY_PATH:-}" = 1 ] || { echo "ERROR: BACKUP_DIR ($BACKUP_DIR) must be on an external disk mounted at /Volumes/<disk>/... (or WA_MCP_BACKUP_ALLOW_ANY_PATH=1 for another local path)" >&2; exit 78; } ;;
  *) echo "ERROR: BACKUP_DIR must be an absolute local path (no remote/cloud destinations)" >&2; exit 78 ;;
esac
RESTIC_IMAGE="${RESTIC_IMAGE:-restic/restic:0.20.0}"
APP_IMAGE="wa-mcp:${TAG:-dev}"
REPO_SUB="${REPO_SUB:-restic-repo}"   # $BACKUP_DIR/restic-repo (REPO_SUB is only changed in rehearsals)
PWFILE="${PWFILE:-$ROOT/secrets/restic_password}"
LOG="${WA_MCP_BACKUP_LOG:-$HOME/Library/Logs/wa-mcp-backup.log}"
mkdir -p "$(dirname "$LOG")"

log() { printf '%s %s\n' "$(date '+%Y-%m-%d %H:%M:%S %Z')" "$*" | tee -a "$LOG" >&2; }
notify() { osascript -e "display notification \"$1\" with title \"wa-mcp backup\"" >/dev/null 2>&1 || true; }

# restic in a container: no network; repo and data mounted with --mount (fails if the path does not exist,
# never creates folders on the internal disk). Usage: rr <restic args>
rr() {
  docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges \
    --mount "type=bind,src=$BACKUP_DIR/$REPO_SUB,dst=/repo" \
    --mount "type=bind,src=$PWFILE,dst=/run/restic_password,ro" \
    -e RESTIC_REPOSITORY=/repo -e RESTIC_PASSWORD_FILE=/run/restic_password -e RESTIC_CACHE_DIR=/tmp/restic-cache \
    --tmpfs /tmp:size=512m \
    "$@"
}
# rrdata: with the data mounted read-only at /data and the config at /cfg. Usage: rrdata <restic args> (after the image)
rrdata() {
  rr --mount "type=bind,src=$DATA_DIR,dst=/data,ro" --mount "type=bind,src=$ROOT/config.toml,dst=/cfg/config.toml,ro" "$RESTIC_IMAGE" "$@"
}
restic_plain() { rr "$RESTIC_IMAGE" "$@"; }

# Ensures: Docker reachable, disk mounted with the right sentinel (checked inside a container), encrypted repo initialised.
preflight() {
  command -v docker >/dev/null || { log "ERROR: docker not found"; return 1; }
  docker info >/dev/null 2>&1 || { log "ERROR: Docker is not running (Docker Desktop closed?)"; return 1; }
  [ -s "$PWFILE" ] || { log "ERROR: $PWFILE is missing (see docs/RUNBOOK.md, 'Backups')"; return 1; }
  local got
  got="$(docker run --rm --network none --read-only --mount "type=bind,src=$DATA_DIR/control,dst=/c,ro" --entrypoint cat "$RESTIC_IMAGE" /c/.wa-mcp-volume 2>/dev/null | tr -d '\n')" \
    || { log "ERROR: could not read the sentinel in $DATA_DIR (data disk unmounted?)"; return 1; }
  [ "$got" = "${WA_MCP_VOLUME_ID:-}" ] || { log "ERROR: disk sentinel differs from WA_MCP_VOLUME_ID (wrong disk?)"; return 1; }
  docker run --rm --network none --read-only --mount "type=bind,src=$BACKUP_DIR,dst=/b" --entrypoint sh "$RESTIC_IMAGE" -c 'test -d /b' \
    || { log "ERROR: $BACKUP_DIR inaccessible"; return 1; }
  if ! docker run --rm --network none --read-only --mount "type=bind,src=$BACKUP_DIR,dst=/b,ro" --entrypoint sh "$RESTIC_IMAGE" -c "test -f /b/$REPO_SUB/config"; then
    log "restic repository does not exist: creating it in $BACKUP_DIR/$REPO_SUB"
    docker run --rm --network none --mount "type=bind,src=$BACKUP_DIR,dst=/b" --entrypoint sh "$RESTIC_IMAGE" -c "mkdir -p /b/$REPO_SUB" || return 1
    restic_plain init >>"$LOG" 2>&1 || { log "ERROR: restic init failed"; return 1; }
  fi
  return 0
}

# Records in the service (backup_runs table → get_connection_status). Failing here is not fatal.
report() { # kind ok(0|1) detail bytes snapshot duration_ms
  docker compose exec -T wa-mcp /wa-mcp backup-report --kind "$1" $( [ "$2" = 1 ] && echo --ok ) --detail "$3" --bytes "${4:-0}" --snapshot "${5:-}" --duration-ms "${6:-0}" >/dev/null 2>&1 \
    || log "warning: could not record the run ($1) in the service"
}

# Extracts fields from restic's JSON summary (one message_type=summary line).
json_field() { python3 -c 'import json,sys
f=sys.argv[1]
for l in sys.stdin:
    try: d=json.loads(l)
    except Exception: continue
    if d.get("message_type")=="summary": print(d.get(f,"")); break' "$1"; }

take_lock() { # name
  LOCKDIR="/tmp/wa-mcp-$1.lock"
  if ! mkdir "$LOCKDIR" 2>/dev/null; then
    if [ -n "$(find "$LOCKDIR" -maxdepth 0 -mmin +360 2>/dev/null)" ]; then rm -rf "$LOCKDIR"; mkdir "$LOCKDIR" || return 1
    else log "another run in progress ($1): exiting"; return 2; fi
  fi
  trap 'rm -rf "$LOCKDIR"' EXIT
}
