#!/usr/bin/env bash
# Turns on "Start Docker Desktop when you sign in" in the user's settings-store.json.
# Does not use sudo, does not touch TCC/disk-encryption/power settings, does not restart Docker.
# Docker's official login item is only registered the next time the app is opened;
# the local.wa-mcp-up LaunchAgent covers startup (open -a Docker) in the meantime.
set -euo pipefail
STORE="${HOME}/Library/Group Containers/group.com.docker/settings-store.json"
[ -f "$STORE" ] || { echo "ERROR: $STORE does not exist — is Docker Desktop installed?" >&2; exit 1; }
python3 - "$STORE" <<'PY'
import json, os, sys, tempfile
path = sys.argv[1]
with open(path) as f:
    data = json.load(f)
old = data.get("AutoStart")
data["AutoStart"] = True
dirn = os.path.dirname(path)
fd, tmp = tempfile.mkstemp(prefix="settings-store.", suffix=".json", dir=dirn)
try:
    with os.fdopen(fd, "w") as f:
        json.dump(data, f, indent=2)
        f.write("\n")
    os.chmod(tmp, 0o644)
    os.replace(tmp, path)
except Exception:
    try:
        os.unlink(tmp)
    except OSError:
        pass
    raise
print("AutoStart: %s -> True (%s)" % (old, path))
PY
