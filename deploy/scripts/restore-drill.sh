#!/usr/bin/env bash
# Teste de restauro COMPLETO, isolado da produção (spec §4.9 / critérios da Etapa 5):
#  1. restic restore (último snapshot 'db' + 'files') para uma pasta temporária em $BACKUP_DIR/drill-*;
#  2. contentor à parte (sem rede, volume Docker NOVO, nunca o wa_db): wa-mcp restore → integrity_check, sha256 do manifesto;
#  3. wa-mcp verify-restore: contagens por tabela == manifesto, FTS (integrity-check + 20 pesquisas), events_feed,
#     amostra de 200 ficheiros de média com SHA-256, + contagem total de ficheiros restaurados vs snapshot;
#  4. `wa-mcp migrate` sobre o restaurado (o binário atual abre-o); limpa tudo o que criou.
# Nunca toca no arquivo vivo nem no volume wa_db. Imprime só contagens/metadados (nunca conteúdo).
set -uo pipefail
. "$(dirname "$0")/lib-backup.sh"
t0=$(date +%s)
STAMP="$(date +%Y%m%d-%H%M%S)"
DRILL_REL="drill-$STAMP"
VOL="${INSTANCE}-drill-db-$STAMP"
fail() { log "RESTORE DRILL FALHOU: $*"; notify "teste de restauro FALHOU: $*"; cleanup; report drill 0 "$*" 0 "" $(( ($(date +%s)-t0)*1000 )); exit 1; }
cleanup() {
  docker volume rm -f "$VOL" >/dev/null 2>&1
  # só apaga a pasta que ESTE script criou (nome fixo drill-<data>)
  case "$DRILL_REL" in drill-[0-9]*-[0-9]*)
    docker run --rm --network none --mount "type=bind,src=$BACKUP_DIR,dst=/b" --entrypoint sh "$RESTIC_IMAGE" -c "rm -rf /b/$DRILL_REL" >/dev/null 2>&1 ;; esac
}
take_lock drill; rc=$?; [ $rc -eq 2 ] && exit 0; [ $rc -ne 0 ] && exit 1
log "=== restore drill $STAMP início"
preflight || { report drill 0 "preflight falhou" 0 "" 0; exit 1; }

# 1) restic restore completo para uma pasta temporária no Dock
D="type=bind,src=$BACKUP_DIR,dst=/b"
rr --mount "$D" --entrypoint sh "$RESTIC_IMAGE" -c "mkdir -p /b/$DRILL_REL" || fail "não consegui criar a pasta temporária"
RS() { rr --mount "$D" "$RESTIC_IMAGE" "$@"; }
DB_SNAP="$(restic_plain snapshots --tag db --latest 1 --json 2>>"$LOG" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d[-1]["short_id"] if d else "")')"
FILES_SNAP="$(restic_plain snapshots --tag files --latest 1 --json 2>>"$LOG" | python3 -c 'import json,sys;d=json.load(sys.stdin);print(d[-1]["short_id"] if d else "")')"
[ -n "$DB_SNAP" ] && [ -n "$FILES_SNAP" ] || fail "não há snapshots db/files no restic"
log "a restaurar db=$DB_SNAP files=$FILES_SNAP"
RS restore "$DB_SNAP" --target "/b/$DRILL_REL/db" >>"$LOG" 2>&1 || fail "restic restore (db) falhou"
RS restore "$FILES_SNAP" --target "/b/$DRILL_REL/files" >>"$LOG" 2>&1 || fail "restic restore (files) falhou"

# contagem de ficheiros: snapshot vs restaurado
SNAP_N="$(restic_plain ls "$FILES_SNAP" --json 2>>"$LOG" | python3 -c 'import json,sys
n=0
for l in sys.stdin:
    try: d=json.loads(l)
    except Exception: continue
    if d.get("type")=="file": n+=1
print(n)')"
REST_N="$(rr --mount "$D,ro" --entrypoint sh "$RESTIC_IMAGE" -c "find /b/$DRILL_REL/files -type f | wc -l" | tr -d ' ')"
log "ficheiros (média+bruto): snapshot=$SNAP_N restaurados=$REST_N"
[ "$SNAP_N" = "$REST_N" ] || fail "contagem de ficheiros difere ($SNAP_N != $REST_N)"

# o snapshot do banco mais recente dentro do restaurado
ZST="$(rr --mount "$D,ro" --entrypoint sh "$RESTIC_IMAGE" -c "ls /b/$DRILL_REL/db/data/snapshots/archive-*.db.zst | sort | tail -1" | tr -d '\r\n')"
[ -n "$ZST" ] || fail "snapshot .db.zst não encontrado no restaurado"
ZST_IN_APP="/restore/${ZST#/b/$DRILL_REL/}"

# 2/3) contentor à parte, volume NOVO, sem rede, mesmo endurecimento da produção
docker volume create "$VOL" >/dev/null || fail "volume temporário"
APP=(docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 10001:10001
     --tmpfs /tmp:size=256m,mode=1777 -v "$VOL:/data/db"
     --mount "type=bind,src=$BACKUP_DIR/$DRILL_REL,dst=/restore,ro"
     --mount "type=bind,src=$ROOT/config.toml,dst=/etc/wa-mcp/config.toml,ro"
     --entrypoint /wa-mcp "$APP_IMAGE")
"${APP[@]}" restore --from "$ZST_IN_APP" --to /data/db/archive.db >>"$LOG" 2>&1 || fail "wa-mcp restore falhou"
REP="$("${APP[@]}" verify-restore --db /data/db/archive.db --media /restore/files/data/media --snapshot "$ZST_IN_APP" --sample 200 --fts 20 2>>"$LOG")"
vrc=$?
log "verify-restore: $REP"
[ $vrc -eq 0 ] || fail "verify-restore reportou diferenças"
"${APP[@]}" migrate >>"$LOG" 2>&1 || fail "o binário atual não abre o banco restaurado (migrate)"

cleanup
dur=$(( $(date +%s) - t0 ))
log "=== restore drill OK em ${dur} s (db=$DB_SNAP files=$FILES_SNAP)"
report drill 1 "db=$DB_SNAP files=$FILES_SNAP; $SNAP_N ficheiros" 0 "$DB_SNAP" $(( dur * 1000 ))
echo "$REP"
