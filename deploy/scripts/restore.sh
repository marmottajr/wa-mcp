#!/usr/bin/env bash
# Restauro do arquivo a partir do restic local (/Volumes/Dock/wa-mcp-backup). NUNCA apaga: o archive.db existente é
# MOVIDO para <volume>/replaced-<data>/ e a média/bruto só são repostos se faltarem (--overwrite never).
# session.db não está no backup: se o volume for novo, é preciso emparelhar outra vez (QR); o archive.db continua válido.
#
#   restore.sh --apply [--db-snapshot ID] [--files-snapshot ID]
#
# Por defeito alvo = produção (volume <projeto compose>_wa_db, por omissão wa-mcp_wa_db, + $DATA_DIR) e exige o serviço PARADO (docker compose stop wa-mcp).
# Para ensaiar noutro sítio:  RESTORE_VOLUME=meu-volume-teste RESTORE_DATA_DIR=/Volumes/Dock/wa-mcp-backup/teste-xyz restore.sh --apply
set -uo pipefail
. "$(dirname "$0")/lib-backup.sh"
APPLY=0; DBS=latest; FS=latest
while [ $# -gt 0 ]; do case "$1" in
  --apply) APPLY=1 ;; --db-snapshot) DBS="$2"; shift ;; --files-snapshot) FS="$2"; shift ;;
  *) echo "uso: restore.sh --apply [--db-snapshot ID] [--files-snapshot ID]" >&2; exit 2 ;; esac; shift; done
[ $APPLY = 1 ] || { echo "Nada feito: acrescente --apply (ver o cabeçalho do script)." >&2; exit 2; }
LIVE_VOL="${PROJECT}_wa_db"
VOLN="${RESTORE_VOLUME:-$LIVE_VOL}"
TARGET_DATA="${RESTORE_DATA_DIR:-$DATA_DIR}"
STAMP="$(date +%Y%m%d-%H%M%S)"; TMPREL="restore-$STAMP"
cleanup_tmp() { case "$TMPREL" in restore-[0-9]*-[0-9]*) rr --mount "type=bind,src=$BACKUP_DIR,dst=/b" --entrypoint sh "$RESTIC_IMAGE" -c "rm -rf /b/$TMPREL" >/dev/null 2>&1 ;; esac; }
die() { log "RESTAURO FALHOU: $*"; cleanup_tmp; exit 1; }
if [ "$VOLN" = "$LIVE_VOL" ] && docker compose ps --status running --services 2>/dev/null | grep -qx wa-mcp; then
  die "o serviço wa-mcp está a correr: pare-o primeiro (docker compose stop wa-mcp cloudflared)"
fi
preflight || exit 1
B="type=bind,src=$BACKUP_DIR,dst=/b"
snap() { restic_plain snapshots --tag "$1" --latest 1 --json 2>>"$LOG" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d[-1]["short_id"] if d else "")'; }
[ "$DBS" = latest ] && DBS="$(snap db)"; [ "$FS" = latest ] && FS="$(snap files)"
[ -n "$DBS" ] && [ -n "$FS" ] || die "sem snapshots no restic"
log "=== restauro: db=$DBS files=$FS → volume=$VOLN data=$TARGET_DATA"

# 1) banco: restic → pasta temporária → wa-mcp restore para o volume (arquivo antigo é movido, não apagado)
rr --mount "$B" --entrypoint sh "$RESTIC_IMAGE" -c "mkdir -p /b/$TMPREL" || die "pasta temporária"
rr --mount "$B" "$RESTIC_IMAGE" restore "$DBS" --target "/b/$TMPREL" >>"$LOG" 2>&1 || die "restic restore (db)"
ZST="$(rr --mount "$B,ro" --entrypoint sh "$RESTIC_IMAGE" -c "ls /b/$TMPREL/data/snapshots/archive-*.db.zst | sort | tail -1" | tr -d '\r\n')"
[ -n "$ZST" ] || die "snapshot .db.zst não encontrado"
docker volume create "$VOLN" >/dev/null
docker run --rm --network none --mount "type=bind,src=$BACKUP_DIR,dst=/b,ro" -v "$VOLN:/d" --entrypoint sh "$RESTIC_IMAGE" -c \
  "chown 10001:10001 /d && chmod 700 /d; if ls /d/archive.db* >/dev/null 2>&1; then mkdir -p /d/replaced-$STAMP && mv /d/archive.db* /d/replaced-$STAMP/ && chown -R 10001:10001 /d/replaced-$STAMP && echo 'archive.db anterior movido para replaced-$STAMP'; fi" 2>&1 | tee -a "$LOG"
APP=(docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 10001:10001 --tmpfs /tmp:size=256m,mode=1777
     -v "$VOLN:/data/db" --mount "type=bind,src=$BACKUP_DIR/$TMPREL,dst=/restore,ro" --mount "type=bind,src=$ROOT/config.toml,dst=/etc/wa-mcp/config.toml,ro"
     --mount "type=bind,src=$TARGET_DATA,dst=/data/media-root,ro" --entrypoint /wa-mcp "$APP_IMAGE")
Z_IN="/restore/${ZST#/b/$TMPREL/}"
"${APP[@]}" restore --from "$Z_IN" --to /data/db/archive.db >>"$LOG" 2>&1 || die "wa-mcp restore"

# 2) média e bruto: só o que falta (nunca sobrescreve), diretamente em $TARGET_DATA
docker run --rm --network none --read-only --cap-drop ALL --cap-add CHOWN --cap-add DAC_OVERRIDE --cap-add FOWNER --security-opt no-new-privileges \
  --mount "type=bind,src=$BACKUP_DIR/$REPO_SUB,dst=/repo" --mount "type=bind,src=$PWFILE,dst=/run/restic_password,ro" \
  --mount "type=bind,src=$TARGET_DATA,dst=/data" -e RESTIC_REPOSITORY=/repo -e RESTIC_PASSWORD_FILE=/run/restic_password -e RESTIC_CACHE_DIR=/tmp/c --tmpfs /tmp:size=512m \
  "$RESTIC_IMAGE" restore "$FS" --target / --include /data/media --include /data/raw --overwrite never >>"$LOG" 2>&1 || die "restic restore (files)"

# 3) verificação do restaurado (sem iniciar o serviço)
REP="$("${APP[@]}" verify-restore --db /data/db/archive.db --media /data/media-root/media --snapshot "$Z_IN" --sample 200 --fts 20 2>>"$LOG")"; vrc=$?
log "verify-restore: $REP"
cleanup_tmp
[ $vrc -eq 0 ] || die "a verificação do restaurado falhou (o archive.db anterior está em replaced-$STAMP no volume)"
log "=== restauro concluído. Próximos passos: deploy/scripts/up.sh ; docker compose exec wa-mcp /wa-mcp status ; se o volume era novo: emparelhar (QR)."
echo "$REP"
