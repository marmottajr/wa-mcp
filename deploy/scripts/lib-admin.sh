# Cliente da porta de administração (127.0.0.1:${WA_MCP_ADMIN_PORT:-8081}), que exige Bearer. Para `source` pelos scripts do anfitrião.
# A chave vem de secrets/admin_api_key (600; ou ADMIN_KEY_FILE) e NUNCA vai nos argumentos do curl (ficaria
# visível em `ps`): é passada por stdin (`curl -K -`). Não imprime a chave.
#   admin_get /status        → corpo JSON em stdout; falha (≠0) se a chave faltar, a porta não responder ou o HTTP não for 2xx
#   admin_healthz            → 0 se /healthz (sem autenticação, só "ok") responde
_ADM_ROOT="${WA_MCP_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/../.." && pwd)}"
ADMIN_KEY_FILE="${ADMIN_KEY_FILE:-$_ADM_ROOT/secrets/admin_api_key}"
# Porta e nome da instância: ambiente > .env > omissão. O .env é lido num bash à parte: este ficheiro também é usado em
# shells interativas (incl. zsh), que não devem ficar com as variáveis e chaves do .env exportadas.
_ADM_LIB="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)/lib-env.sh"
_adm_cfg() { bash -c '. "$1" && wa_load_env "$2" >/dev/null && wa_instance && printf "%s" "${!3-}"' _ "$_ADM_LIB" "$_ADM_ROOT" "$1"; }
INSTANCE="$(_adm_cfg INSTANCE)" || return 78   # configuração inválida: não cair na porta da instância por omissão
WA_MCP_ADMIN_PORT="${WA_MCP_ADMIN_PORT:-$(_adm_cfg WA_MCP_ADMIN_PORT)}"
ADMIN_BASE="${ADMIN_BASE:-http://127.0.0.1:${WA_MCP_ADMIN_PORT:-8081}}"
admin_get() {
  [ -s "$ADMIN_KEY_FILE" ] || { echo "chave de administração em falta ($ADMIN_KEY_FILE)" >&2; return 78; }
  printf 'header = "Authorization: Bearer %s"\n' "$(tr -d '\n' < "$ADMIN_KEY_FILE")" | curl -s -m 10 -f -K - "$ADMIN_BASE$1"
}
admin_healthz() { curl -s -m 5 -f "$ADMIN_BASE/healthz" >/dev/null; }
