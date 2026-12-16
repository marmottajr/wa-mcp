#!/usr/bin/env bash
# Restores the archive from the local restic repository ($BACKUP_DIR, e.g. /Volumes/<data-disk>/wa-mcp-backup). NEVER deletes: the existing archive.db is
# MOVED to <volume>/replaced-<date>/ and media/raw are only restored if missing (--overwrite never).
# session.db is not in the backup: if the volume is new, you need to pair again (QR); archive.db remains valid.
#
#   restore.sh --apply [--db-snapshot ID] [--files-snapshot ID]
#
# By default target = production (volume wa-mcp_wa_db + $DATA_DIR) and requires the service STOPPED (docker compose stop wa-mcp).
# To rehearse elsewhere:  RESTORE_VOLUME=my-test-volume RESTORE_DATA_DIR=/Volumes/<data-disk>/wa-mcp-backup/test-xyz restore.sh --apply
set -uo pipefail
. "$(dirname "$0")/lib-backup.sh"
APPLY=0; DBS=latest; FS=latest
while [ $# -gt 0 ]; do case "$1" in
  --apply) APPLY=1 ;; --db-snapshot) DBS="$2"; shift ;; --files-snapshot) FS="$2"; shift ;;
  *) echo "usage: restore.sh --apply [--db-snapshot ID] [--files-snapshot ID]" >&2; exit 2 ;; esac; shift; done
[ $APPLY = 1 ] || { echo "Nothing done: add --apply (see the script header)." >&2; exit 2; }
VOLN="${RESTORE_VOLUME:-wa-mcp_wa_db}"
TARGET_DATA="${RESTORE_DATA_DIR:-$DATA_DIR}"
STAMP="$(date +%Y%m%d-%H%M%S)"; TMPREL="restore-$STAMP"
cleanup_tmp() { case "$TMPREL" in restore-[0-9]*-[0-9]*) rr --mount "type=bind,src=$BACKUP_DIR,dst=/b" --entrypoint sh "$RESTIC_IMAGE" -c "rm -rf /b/$TMPREL" >/dev/null 2>&1 ;; esac; }
die() { log "RESTORE FAILED: $*"; cleanup_tmp; exit 1; }
if [ "$VOLN" = "wa-mcp_wa_db" ] && docker compose ps --status running --services 2>/dev/null | grep -qx wa-mcp; then
  die "the wa-mcp service is running: stop it first (docker compose stop wa-mcp cloudflared)"
fi
preflight || exit 1
B="type=bind,src=$BACKUP_DIR,dst=/b"
snap() { restic_plain snapshots --tag "$1" --latest 1 --json 2>>"$LOG" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d[-1]["short_id"] if d else "")'; }
[ "$DBS" = latest ] && DBS="$(snap db)"; [ "$FS" = latest ] && FS="$(snap files)"
[ -n "$DBS" ] && [ -n "$FS" ] || die "no snapshots in restic"
log "=== restore: db=$DBS files=$FS → volume=$VOLN data=$TARGET_DATA"

# 1) database: restic → temporary folder → wa-mcp restore into the volume (old archive is moved, not deleted)
rr --mount "$B" --entrypoint sh "$RESTIC_IMAGE" -c "mkdir -p /b/$TMPREL" || die "temporary folder"
rr --mount "$B" "$RESTIC_IMAGE" restore "$DBS" --target "/b/$TMPREL" >>"$LOG" 2>&1 || die "restic restore (db)"
ZST="$(rr --mount "$B,ro" --entrypoint sh "$RESTIC_IMAGE" -c "ls /b/$TMPREL/data/snapshots/archive-*.db.zst | sort | tail -1" | tr -d '\r\n')"
[ -n "$ZST" ] || die "snapshot .db.zst not found"
docker volume create "$VOLN" >/dev/null
docker run --rm --network none --mount "type=bind,src=$BACKUP_DIR,dst=/b,ro" -v "$VOLN:/d" --entrypoint sh "$RESTIC_IMAGE" -c \
  "chown 10001:10001 /d && chmod 700 /d; if ls /d/archive.db* >/dev/null 2>&1; then mkdir -p /d/replaced-$STAMP && mv /d/archive.db* /d/replaced-$STAMP/ && chown -R 10001:10001 /d/replaced-$STAMP && echo 'previous archive.db moved to replaced-$STAMP'; fi" 2>&1 | tee -a "$LOG"
APP=(docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 10001:10001 --tmpfs /tmp:size=256m,mode=1777
     -v "$VOLN:/data/db" --mount "type=bind,src=$BACKUP_DIR/$TMPREL,dst=/restore,ro" --mount "type=bind,src=$ROOT/config.toml,dst=/etc/wa-mcp/config.toml,ro"
     --mount "type=bind,src=$TARGET_DATA,dst=/data/media-root,ro" --entrypoint /wa-mcp "$APP_IMAGE")
Z_IN="/restore/${ZST#/b/$TMPREL/}"
"${APP[@]}" restore --from "$Z_IN" --to /data/db/archive.db >>"$LOG" 2>&1 || die "wa-mcp restore"

# 2) media and raw: only what is missing (never overwrites), directly into $TARGET_DATA
docker run --rm --network none --read-only --cap-drop ALL --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --security-opt no-new-privileges \
  --mount "type=bind,src=$BACKUP_DIR/$REPO_SUB,dst=/repo" --mount "type=bind,src=$PWFILE,dst=/run/restic_password,ro" \
  --mount "type=bind,src=$TARGET_DATA,dst=/data" -e RESTIC_REPOSITORY=/repo -e RESTIC_PASSWORD_FILE=/run/restic_password -e RESTIC_CACHE_DIR=/tmp/c --tmpfs /tmp:size=512m \
  "$RESTIC_IMAGE" restore "$FS" --target / --include /data/media --include /data/raw --overwrite never >>"$LOG" 2>&1 || die "restic restore (files)"

# 3) verification of the restored data (without starting the service)
REP="$("${APP[@]}" verify-restore --db /data/db/archive.db --media /data/media-root/media --snapshot "$Z_IN" --sample 200 --fts 20 2>>"$LOG")"; vrc=$?
log "verify-restore: $REP"
cleanup_tmp
[ $vrc -eq 0 ] || die "verification of the restored data failed (the previous archive.db is in replaced-$STAMP in the volume)"
log "=== restore finished. Next steps: deploy/scripts/up.sh ; docker compose exec wa-mcp /wa-mcp status ; if the volume was new: pair (QR)."
echo "$REP"
