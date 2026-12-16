#!/usr/bin/env bash
# FULL restore test, isolated from production (spec §4.9 / Stage 5 criteria):
#  1. restic restore (latest 'db' + 'files' snapshot) to a temporary folder in $BACKUP_DIR/drill-*;
#  2. separate container (no network, NEW Docker volume, never wa_db): wa-mcp restore → integrity_check, manifest sha256;
#  3. wa-mcp verify-restore: per-table counts == manifest, FTS (integrity-check + 20 searches), events_feed,
#     sample of 200 media files with SHA-256, + total count of restored files vs snapshot;
#  4. `wa-mcp migrate` on the restored copy (the current binary opens it); cleans up everything it created.
# Never touches the live archive or the wa_db volume. Prints only counts/metadata (never content).
set -uo pipefail
. "$(dirname "$0")/lib-backup.sh"
t0=$(date +%s)
STAMP="$(date +%Y%m%d-%H%M%S)"
DRILL_REL="drill-$STAMP"
VOL="wa-mcp-drill-db-$STAMP"
fail() { log "RESTORE DRILL FAILED: $*"; notify "restore test FAILED: $*"; cleanup; report drill 0 "$*" 0 "" $(( ($(date +%s)-t0)*1000 )); exit 1; }
cleanup() {
  docker volume rm -f "$VOL" >/dev/null 2>&1
  # only deletes the folder THIS script created (fixed name drill-<date>)
  case "$DRILL_REL" in drill-[0-9]*-[0-9]*)
    docker run --rm --network none --mount "type=bind,src=$BACKUP_DIR,dst=/b" --entrypoint sh "$RESTIC_IMAGE" -c "rm -rf /b/$DRILL_REL" >/dev/null 2>&1 ;; esac
}
take_lock drill; rc=$?; [ $rc -eq 2 ] && exit 0; [ $rc -ne 0 ] && exit 1
log "=== restore drill $STAMP start"
preflight || { report drill 0 "preflight failed" 0 "" 0; exit 1; }

# 1) full restic restore to a temporary folder on the data disk
D="type=bind,src=$BACKUP_DIR,dst=/b"
rr --mount "$D" --entrypoint sh "$RESTIC_IMAGE" -c "mkdir -p /b/$DRILL_REL" || fail "could not create the temporary folder"
RS() { rr --mount "$D" "$RESTIC_IMAGE" "$@"; }
DB_SNAP="$(restic_plain snapshots --tag db --latest 1 --json 2>>"$LOG" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d[-1]["short_id"] if d else "")')"
FILES_SNAP="$(restic_plain snapshots --tag files --latest 1 --json 2>>"$LOG" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d[-1]["short_id"] if d else "")')"
[ -n "$DB_SNAP" ] && [ -n "$FILES_SNAP" ] || fail "no db/files snapshots in restic"
log "restoring db=$DB_SNAP files=$FILES_SNAP"
RS restore "$DB_SNAP" --target "/b/$DRILL_REL/db" >>"$LOG" 2>&1 || fail "restic restore (db) failed"
RS restore "$FILES_SNAP" --target "/b/$DRILL_REL/files" >>"$LOG" 2>&1 || fail "restic restore (files) failed"

# file count: snapshot vs restored
SNAP_N="$(restic_plain ls "$FILES_SNAP" --json 2>>"$LOG" | python3 -c 'import json,sys
n=0
for l in sys.stdin:
    try: d=json.loads(l)
    except Exception: continue
    if d.get("type")=="file": n+=1
print(n)')"
REST_N="$(rr --mount "$D,ro" --entrypoint sh "$RESTIC_IMAGE" -c "find /b/$DRILL_REL/files -type f | wc -l" | tr -d ' ')"
log "files (media+raw): snapshot=$SNAP_N restored=$REST_N"
[ "$SNAP_N" = "$REST_N" ] || fail "file count differs ($SNAP_N != $REST_N)"

# the most recent database snapshot inside the restored copy
ZST="$(rr --mount "$D,ro" --entrypoint sh "$RESTIC_IMAGE" -c "ls /b/$DRILL_REL/db/data/snapshots/archive-*.db.zst | sort | tail -1" | tr -d '\r\n')"
[ -n "$ZST" ] || fail "snapshot .db.zst not found in the restored copy"
ZST_IN_APP="/restore/${ZST#/b/$DRILL_REL/}"

# 2/3) separate container, NEW volume, no network, same hardening as production
docker volume create "$VOL" >/dev/null || fail "temporary volume"
APP=(docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 10001:10001
     --tmpfs /tmp:size=256m,mode=1777 -v "$VOL:/data/db"
     --mount "type=bind,src=$BACKUP_DIR/$DRILL_REL,dst=/restore,ro"
     --mount "type=bind,src=$ROOT/config.toml,dst=/etc/wa-mcp/config.toml,ro"
     --entrypoint /wa-mcp "$APP_IMAGE")
"${APP[@]}" restore --from "$ZST_IN_APP" --to /data/db/archive.db >>"$LOG" 2>&1 || fail "wa-mcp restore failed"
REP="$("${APP[@]}" verify-restore --db /data/db/archive.db --media /restore/files/data/media --snapshot "$ZST_IN_APP" --sample 200 --fts 20 2>>"$LOG")"
vrc=$?
log "verify-restore: $REP"
[ $vrc -eq 0 ] || fail "verify-restore reported differences"
"${APP[@]}" migrate >>"$LOG" 2>&1 || fail "the current binary cannot open the restored database (migrate)"

cleanup
dur=$(( $(date +%s) - t0 ))
log "=== restore drill OK em ${dur} s (db=$DB_SNAP files=$FILES_SNAP)"
report drill 1 "db=$DB_SNAP files=$FILES_SNAP; $SNAP_N files" 0 "$DB_SNAP" $(( dur * 1000 ))
echo "$REP"
