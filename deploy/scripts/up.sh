#!/usr/bin/env bash
# Safe startup: only brings the services up if the data disk is mounted and the sentinel matches.
# (compose and the binary also refuse; this gives a clear message and is the launchd entry point.)
set -euo pipefail
cd "$(dirname "$0")/../.."
set -a; . ./.env; set +a
[ -r "$DATA_DIR/control/.wa-mcp-volume" ] || { echo "ERROR: $DATA_DIR/control/.wa-mcp-volume does not exist — data disk not mounted? Nothing was started." >&2; exit 78; }
[ "$(tr -d '\n' < "$DATA_DIR/control/.wa-mcp-volume")" = "${WA_MCP_VOLUME_ID:-}" ] || { echo "ERROR: sentinel differs from WA_MCP_VOLUME_ID (wrong disk?)" >&2; exit 78; }
exec docker compose up -d "$@"
