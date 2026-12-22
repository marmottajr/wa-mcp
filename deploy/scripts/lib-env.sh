# Shared by the host scripts (bash only, meant to be sourced): loads the instance's .env and derives INSTANCE.
#
#   wa_load_env ROOT   Sources ${WA_MCP_ENV_FILE:-ROOT/.env} and exports its variables. Variables that were already
#                      exported keep their value (same precedence as docker compose: environment > .env).
#                      A missing default .env is fine; a missing explicit WA_MCP_ENV_FILE is an error, because
#                      falling back to the defaults would silently target the default instance.
#   wa_instance        Sets INSTANCE (locks, logs, state files, launchd labels, restic host) and PROJECT (the
#                      Compose project, which is what prefixes volume and network names). Both default to wa-mcp.
wa_load_env() {
  local _wa_f="${WA_MCP_ENV_FILE:-$1/.env}" _wa_k _wa_n=0 _wa_i=0
  local -a _wa_keys _wa_vals
  case "$_wa_f" in /*) ;; *) _wa_f="$1/$_wa_f" ;; esac
  if [ ! -e "$_wa_f" ]; then
    [ -z "${WA_MCP_ENV_FILE:-}" ] && return 0
    echo "ERRO: WA_MCP_ENV_FILE inexistente: $_wa_f" >&2; return 78
  fi
  while IFS= read -r _wa_k; do
    if printenv "$_wa_k" >/dev/null; then
      _wa_keys[$_wa_n]="$_wa_k"; _wa_vals[$_wa_n]="${!_wa_k}"; _wa_n=$((_wa_n + 1))
    fi
  done < <(sed -nE 's/^[[:space:]]*(export[[:space:]]+)?([A-Za-z_][A-Za-z0-9_]*)=.*/\2/p' "$_wa_f" | sort -u)
  set -a
  # shellcheck disable=SC1090
  . "$_wa_f"
  set +a
  while [ "$_wa_i" -lt "$_wa_n" ]; do
    export "${_wa_keys[$_wa_i]}=${_wa_vals[$_wa_i]}"; _wa_i=$((_wa_i + 1))
  done
}

wa_instance() {
  PROJECT="${COMPOSE_PROJECT_NAME:-wa-mcp}"
  INSTANCE="${WA_MCP_INSTANCE_NAME:-$PROJECT}"
  # INSTANCE ends up in file names (including a lock directory that is removed), so no slashes or odd characters.
  case "$INSTANCE" in
    [!A-Za-z0-9]*|*[!A-Za-z0-9._-]*) echo "ERRO: nome de instância inválido: $INSTANCE (usar A-Z a-z 0-9 . _ -)" >&2; return 78 ;;
  esac
}
