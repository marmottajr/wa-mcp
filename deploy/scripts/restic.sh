#!/usr/bin/env bash
# Atalho para o restic do repositório local (só /Volumes/Dock/wa-mcp-backup), em contentor sem rede.
#   restic.sh snapshots | stats | check | key list | ls <id> …
# Rotação da senha: NEWPW=secrets/restic_password.new restic.sh key add --new-password-file /run/new_password
# (para repor dados use restore.sh; forget/prune à mão: pense duas vezes.)
set -uo pipefail
. "$(dirname "$0")/lib-backup.sh"
preflight || exit 1
extra=()
if [ -n "${NEWPW:-}" ]; then
  [ -s "$NEWPW" ] || { echo "NEWPW não existe: $NEWPW" >&2; exit 1; }
  extra=(--mount "type=bind,src=$(cd "$(dirname "$NEWPW")" && pwd)/$(basename "$NEWPW"),dst=/run/new_password,ro")
fi
rr ${extra[@]+"${extra[@]}"} "$RESTIC_IMAGE" "$@"
