# Client for the admin port (127.0.0.1:8081), which requires Bearer. To be `source`d by the host scripts.
# The key comes from secrets/admin_api_key (600; or ADMIN_KEY_FILE) and NEVER goes in the curl arguments (it would be
# visible in `ps`): it is passed via stdin (`curl -K -`). Does not print the key.
#   admin_get /status        → JSON body on stdout; fails (≠0) if the key is missing, the port does not respond or the HTTP status is not 2xx
#   admin_healthz            → 0 if /healthz (no authentication, just "ok") responds
_ADM_ROOT="${WA_MCP_ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")/../.." && pwd)}"
ADMIN_KEY_FILE="${ADMIN_KEY_FILE:-$_ADM_ROOT/secrets/admin_api_key}"
ADMIN_BASE="${ADMIN_BASE:-http://127.0.0.1:${WA_MCP_ADMIN_PORT:-8081}}"
admin_get() {
  [ -s "$ADMIN_KEY_FILE" ] || { echo "admin key missing ($ADMIN_KEY_FILE)" >&2; return 78; }
  printf 'header = "Authorization: Bearer %s"\n' "$(tr -d '\n' < "$ADMIN_KEY_FILE")" | curl -s -m 10 -f -K - "$ADMIN_BASE$1"
}
admin_healthz() { curl -s -m 5 -f "$ADMIN_BASE/healthz" >/dev/null; }
