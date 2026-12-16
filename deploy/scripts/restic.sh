#!/usr/bin/env bash
# Shortcut to restic for the local repository (only $BACKUP_DIR, e.g. /Volumes/<data-disk>/wa-mcp-backup), in a container without network.
#   restic.sh snapshots | stats | check | key list | ls <id> …
# Password rotation: NEWPW=secrets/restic_password.new restic.sh key add --new-password-file /run/new_password
# (to restore data use restore.sh; forget/prune by hand: think twice.)
set -uo pipefail
. "$(dirname "$0")/lib-backup.sh"
preflight || exit 1
extra=()
if [ -n "${NEWPW:-}" ]; then
  [ -s "$NEWPW" ] || { echo "NEWPW does not exist: $NEWPW" >&2; exit 1; }
  extra=(--mount "type=bind,src=$(cd "$(dirname "$NEWPW")" && pwd)/$(basename "$NEWPW"),dst=/run/new_password,ro")
fi
rr ${extra[@]+"${extra[@]}"} "$RESTIC_IMAGE" "$@"
