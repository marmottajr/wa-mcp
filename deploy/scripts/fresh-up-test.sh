#!/usr/bin/env bash
# "compose up do zero": clona o que está COMMITADO, corre bootstrap.sh, constrói a imagem e sobe o serviço
# num projeto compose isolado (wa-fresh; imagem wa-mcp:fresh; volume, portas e dados próprios em /tmp), em modo
# --stub (sem WhatsApp, sem túnel). Verifica healthcheck, MCP autenticado, snapshot→restore→verify, e remove tudo.
# NÃO toca na produção (outro projeto, outro volume, outras portas) nem em /Volumes/Dock.
set -euo pipefail
export PATH="/usr/local/bin:/opt/homebrew/bin:$PATH"
SRC="$(cd "$(dirname "$0")/../.." && pwd)"
T="$(mktemp -d /tmp/wa-fresh.XXXXXX)"
P=wa-fresh
# o ambiente tem precedência sobre o .env: não herdar a identidade de uma instância real
unset COMPOSE_FILE COMPOSE_PROJECT_NAME COMPOSE_PROFILES TAG WA_MCP_IMAGE WA_MCP_INSTANCE_NAME WA_MCP_ADMIN_PORT WA_MCP_ENV_FILE
cleanup() { (cd "$T/repo" 2>/dev/null && docker compose -p $P down -v --remove-orphans >/dev/null 2>&1) || true
            docker rmi wa-mcp:fresh >/dev/null 2>&1 || true; rm -rf "$T"; }
trap cleanup EXIT
git clone -q "$SRC" "$T/repo" && cd "$T/repo"
echo "commit: $(git log --oneline -1 | cut -c1-60)"
export DATA_DIR="$T/data"
./deploy/scripts/bootstrap.sh >/dev/null
sed -i.bak -e 's#^TAG=.*#TAG=fresh#' -e 's#^WA_MCP_RUN_FLAGS=.*#WA_MCP_RUN_FLAGS=--stub#' .env && rm -f .env.bak
cat > compose.override.yaml <<'YAML'
services:
  wa-mcp:
    ports: !override ["127.0.0.1:18081:8081", "127.0.0.1:18080:8080"]
YAML
echo "== build"; docker compose -p $P build wa-mcp >/dev/null
echo "== up"; docker compose -p $P up -d --no-deps wa-mcp >/dev/null
for i in $(seq 1 40); do
  s="$(docker compose -p $P ps --format '{{.Health}}' wa-mcp 2>/dev/null | head -1)"; [ "$s" = healthy ] && break; sleep 2
done
[ "$s" = healthy ] || { echo "FALHOU: não ficou healthy ($s)"; docker compose -p $P logs --tail 20 wa-mcp | sed 's/"time":"[^"]*",//' ; exit 1; }
echo "healthy ✔"
ADM="$T/repo/secrets/admin_api_key"
[ "$(curl -s -o /dev/null -w '%{http_code}' localhost:18081/status)" = 401 ] || { echo "FALHOU: /status sem chave devia ser 401"; exit 1; }
curl -sf localhost:18081/healthz >/dev/null || { echo "FALHOU: /healthz"; exit 1; }
echo "admin: 401 sem chave ✔, /healthz livre ✔"
echo "/status: $(printf 'header = "Authorization: Bearer %s"\n' "$(cat "$ADM")" | curl -sf -K - localhost:18081/status | python3 -c 'import json,sys;d=json.load(sys.stdin);print({k:d[k] for k in ("state",) if k in d}, "alerts=",len(d.get("alerts",[])))')"
TOK="$(docker compose -p $P exec -T wa-mcp /wa-mcp key create --name fresh --expiry-days 1 2>/dev/null)"
python3 - "$TOK" <<'PY'
import json, sys, urllib.request
tok = sys.argv[1].strip()
def rpc(m, p=None, i=1):
    r = urllib.request.Request("http://127.0.0.1:18080/mcp", method="POST", data=json.dumps({"jsonrpc": "2.0", "id": i, "method": m, "params": p or {}}).encode(),
        headers={"Authorization": "Bearer " + tok, "Content-Type": "application/json", "Accept": "application/json, text/event-stream",
                 "MCP-Protocol-Version": "2025-06-18", "Host": "wa-XXXXXXXX.example.com", "CF-Connecting-IP": "203.0.113.9"})
    return json.loads(urllib.request.urlopen(r, timeout=30).read())
rpc("initialize", {"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "fresh", "version": "1"}})
n = len(rpc("tools/list")["result"]["tools"])
st = rpc("tools/call", {"name": "get_connection_status", "arguments": {}}, 3)["result"]["structuredContent"]
assert n >= 17, n  # modo --stub: só as ferramentas de leitura (o envio exige WhatsApp)
print(f"MCP autenticado ✔ ({n} ferramentas; estado={st['state']}; alerts={len(st['alerts'])}; backup.never_ran={st['backup']['never_ran']})")
PY
echo "== snapshot → restore → verify (volume separado)"
docker compose -p $P exec -T wa-mcp /wa-mcp snapshot --keep 3 | python3 -c 'import json,sys;d=json.loads(sys.stdin.readlines()[-1]);print("snapshot ✔", d["file"], "integrity_ok=",d["integrity_ok"])'
Z="$(docker compose -p $P exec -T wa-mcp sh -c 'ls /data/snapshots/archive-*.db.zst' 2>/dev/null || true)"
docker run --rm --network none --read-only --user 10001:10001 -v wa-fresh-restore:/data/db --mount "type=bind,src=$DATA_DIR/snapshots,dst=/s,ro" \
  --mount "type=bind,src=$T/repo/config.toml,dst=/etc/wa-mcp/config.toml,ro" --entrypoint /wa-mcp wa-mcp:fresh \
  restore --from "/s/$(ls "$DATA_DIR/snapshots" | grep '\.db\.zst$' | head -1)" --to /data/db/archive.db >/dev/null
docker run --rm --network none --read-only --user 10001:10001 -v wa-fresh-restore:/data/db --mount "type=bind,src=$DATA_DIR/snapshots,dst=/s,ro" \
  --mount "type=bind,src=$T/repo/config.toml,dst=/etc/wa-mcp/config.toml,ro" --entrypoint /wa-mcp wa-mcp:fresh \
  verify-restore --snapshot "/s/$(ls "$DATA_DIR/snapshots" | grep '\.db\.zst$' | head -1)" --sample 0 --fts 0 | python3 -c 'import json,sys;d=json.load(sys.stdin);print("restore+verify ✔ ok=",d["ok"],"tabelas=",d["tables_checked"])'
docker volume rm -f wa-fresh-restore >/dev/null
echo "OK: do zero → healthy → MCP → snapshot/restore. A limpar…"
