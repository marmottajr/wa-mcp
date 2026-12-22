#!/usr/bin/env bash
# Arranque seguro: só sobe os serviços se o disco de dados estiver montado e o sentinela coincidir.
# (O compose e o binário também recusam; isto dá uma mensagem clara e é o ponto de entrada do launchd.)
set -euo pipefail
cd "$(dirname "$0")/../.."
. deploy/scripts/lib-env.sh
wa_load_env "$PWD"
: "${DATA_DIR:?DATA_DIR em falta no .env}"
[ -r "$DATA_DIR/control/.wa-mcp-volume" ] || { echo "ERRO: $DATA_DIR/control/.wa-mcp-volume inexistente — disco de dados não montado? Nada foi iniciado." >&2; exit 78; }
[ "$(tr -d '\n' < "$DATA_DIR/control/.wa-mcp-volume")" = "${WA_MCP_VOLUME_ID:-}" ] || { echo "ERRO: sentinela diferente de WA_MCP_VOLUME_ID (disco errado?)" >&2; exit 78; }
exec docker compose up -d "$@"
