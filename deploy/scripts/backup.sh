#!/usr/bin/env bash
# Local backup with restic (encrypted) ONLY to $BACKUP_DIR (e.g. /Volumes/<data-disk>/wa-mcp-backup) — no cloud.
#   backup.sh [full]   consistent database snapshot + restic (database, config, media, raw) + retention (+ check on day 1)
#   backup.sh files    media and raw only (immutable → cheap incremental)
#   backup.sh check    restic check --read-data-subset=5%
# The database is NEVER copied live: `wa-mcp snapshot` (inside the service) does VACUUM INTO + integrity_check + zstd.
# session.db (equivalent to the account), secrets, uploads and pair/ stay OUT of the backup.
set -uo pipefail
. "$(dirname "$0")/lib-backup.sh"
MODE="${1:-full}"
RET="--keep-daily 7 --keep-weekly 8 --keep-monthly 24 --keep-yearly 5"
t0=$(date +%s)
fail() { log "FAILED: $*"; notify "failed: $*"; exit 1; }

take_lock backup; rc=$?; [ $rc -eq 2 ] && exit 0; [ $rc -ne 0 ] && exit 1
log "=== backup ($MODE) start"
preflight || { report "$([ "$MODE" = files ] && echo files || echo db)" 0 "preflight failed" 0 "" 0; notify "preflight failed (Docker/disk)"; exit 1; }

do_db() {
  local s0=$(date +%s) out
  docker compose ps --status running --services 2>/dev/null | grep -qx wa-mcp || { report db 0 "wa-mcp container stopped" 0 "" 0; fail "wa-mcp container stopped"; }
  out="$(docker compose exec -T wa-mcp /wa-mcp snapshot --keep 14 2>>"$LOG" | tail -1)"
  echo "$out" | grep -q '"ok":true' || { report db 0 "wa-mcp snapshot failed" 0 "" 0; fail "wa-mcp snapshot failed"; }
  log "snapshot: $(echo "$out" | python3 -c 'import json,sys;d=json.load(sys.stdin);print({k:d[k] for k in ("file","db_bytes","zst_bytes","messages","integrity_ok","seconds")})')"
  local j id added
  j="$(rrdata backup --json --tag db --host wa-mcp --exclude '*.db' --exclude '*.db-*' --exclude '.tmp-*' --exclude '*.part' /data/snapshots /cfg/config.toml 2>>"$LOG")" \
    || { report db 0 "restic backup (db) failed" 0 "" 0; fail "restic backup (db) failed"; }
  id="$(echo "$j" | json_field snapshot_id)"; id="${id:0:8}"; added="$(echo "$j" | json_field data_added)"
  log "restic db: snapshot ${id:-?}, +${added:-0} bytes"
  report db 1 "restic db ok" "${added:-0}" "${id:-}" $(( ($(date +%s) - s0) * 1000 ))
  rrdata forget --tag db --group-by host,tags $RET --prune >>"$LOG" 2>&1 || log "warning: forget/prune (db) failed"
}
do_files() {
  local s0=$(date +%s) j id added
  j="$(rrdata backup --json --tag files --host wa-mcp /data/media /data/raw 2>>"$LOG")" \
    || { report files 0 "restic backup (files) failed" 0 "" 0; fail "restic backup (files) failed"; }
  id="$(echo "$j" | json_field snapshot_id)"; id="${id:0:8}"; added="$(echo "$j" | json_field data_added)"
  log "restic files: snapshot ${id:-?}, +${added:-0} bytes"
  report files 1 "restic files ok" "${added:-0}" "${id:-}" $(( ($(date +%s) - s0) * 1000 ))
  rrdata forget --tag files --group-by host,tags --keep-hourly 24 $RET --prune >>"$LOG" 2>&1 || log "warning: forget/prune (files) failed"
}
do_check() {
  local s0=$(date +%s)
  if restic_plain check --read-data-subset=5% >>"$LOG" 2>&1; then
    report check 1 "restic check 5% ok" 0 "" $(( ($(date +%s) - s0) * 1000 )); log "restic check ok"
  else
    report check 0 "restic check failed" 0 "" 0; fail "restic check failed (repository has problems!)"
  fi
}

case "$MODE" in
  full)  do_db; do_files; [ "$(date +%d)" = "01" ] && do_check ;;
  files) do_files ;;
  check) do_check ;;
  *) echo "usage: backup.sh [full|files|check]" >&2; exit 2 ;;
esac
log "=== backup ($MODE) finished in $(( $(date +%s) - t0 )) s"
