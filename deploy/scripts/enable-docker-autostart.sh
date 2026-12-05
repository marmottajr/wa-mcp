#!/usr/bin/env bash
# Liga "Start Docker Desktop when you sign in" no settings-store.json do utilizador.
# Não usa sudo, não mexe em TCC/FileVault/energia, não reinicia o Docker.
# O login item oficial do Docker só fica registado na próxima abertura da app;
# o LaunchAgent pt.motta.wa-mcp-up cobre o arranque (open -a Docker) entretanto.
set -euo pipefail
STORE="${HOME}/Library/Group Containers/group.com.docker/settings-store.json"
[ -f "$STORE" ] || { echo "ERRO: $STORE inexistente — Docker Desktop instalado?" >&2; exit 1; }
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
