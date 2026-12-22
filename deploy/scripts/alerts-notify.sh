#!/usr/bin/env bash
# Vigilante no anfitrião (independente da app): lê /status da porta de administração (Bearer, lib-admin.sh) e mostra uma notificação macOS
# por cada alerta NOVO (código+nível+texto fixo; nunca conteúdo de mensagens). Se o serviço não responder em
# duas execuções seguidas, avisa uma vez. Corre de 5 em 5 min por launchd (install-launchd.sh).
set -uo pipefail
export PATH="/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:$PATH"
. "$(dirname "$0")/lib-env.sh"
wa_load_env "$(cd "$(dirname "$0")/../.." && pwd)" || exit 78
. "$(dirname "$0")/lib-admin.sh"
wa_instance || exit 78
STATE="${WA_MCP_ALERTS_STATE:-$HOME/.${INSTANCE}-alerts-seen}"
FAILS="${WA_MCP_ALERTS_FAILS:-$HOME/.${INSTANCE}-alerts-fails}"
LOG="${WA_MCP_ALERTS_LOG:-$HOME/Library/Logs/${INSTANCE}-alerts.log}"
mkdir -p "$(dirname "$LOG")"
notify() { osascript -e "display notification \"$2\" with title \"${INSTANCE}: $1\"" >/dev/null 2>&1 || true; }
j="$(admin_get /status)" || {
  n=$(( $(cat "$FAILS" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$FAILS"
  [ "$n" = 2 ] && { notify "serviço sem resposta" "a porta de administração não responde ou recusou a chave (Docker/Mac?)"; echo "$(date '+%F %T') sem resposta" >> "$LOG"; }
  exit 0; }
[ "$(cat "$FAILS" 2>/dev/null || echo 0)" -ge 2 ] && { notify "serviço recuperado" "o estado voltou a responder"; echo "$(date '+%F %T') recuperado" >> "$LOG"; }
echo 0 > "$FAILS"
cur="$(printf '%s' "$j" | python3 -c 'import json,sys
for a in json.load(sys.stdin).get("alerts") or []: print(a["code"]+"|"+a["level"]+"|"+a["message"])')"
touch "$STATE"
printf '%s\n' "$cur" | while IFS='|' read -r code level msg; do
  [ -n "$code" ] || continue
  grep -qx "$code" "$STATE" || { notify "$level" "$msg"; echo "$(date '+%F %T') $level $code" >> "$LOG"; }
done
printf '%s\n' "$cur" | cut -d'|' -f1 | grep -v '^$' > "$STATE" || : > "$STATE"
