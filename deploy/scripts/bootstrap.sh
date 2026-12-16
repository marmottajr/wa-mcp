#!/usr/bin/env bash
# Prepares a host to run wa-mcp (macOS or Linux). Idempotent. Does not touch
# system settings (power, security, disk encryption). Does not print secrets.
set -euo pipefail
cd "$(dirname "$0")/../.."
umask 077
DATA_DIR="${DATA_DIR:-$HOME/wa-mcp-data}"
mkdir -p secrets && chmod 700 secrets
gen() { [ -s "secrets/$1" ] || { openssl rand -base64 48 | tr -d '\n' > "secrets/$1"; chmod 600 "secrets/$1"; echo "generated secrets/$1"; }; }
gen api_key_pepper
gen webhook_secret
gen url_signing_key
# Bearer key for the admin port (127.0.0.1:8081): dedicated, 600, only in secrets/ (→ /run/secrets/admin_api_key)
[ -s secrets/admin_api_key ] || { openssl rand -hex 32 | tr -d '\n' > secrets/admin_api_key; chmod 600 secrets/admin_api_key; echo "generated secrets/admin_api_key"; }
[ -e secrets/cf_tunnel_token ] || { : > secrets/cf_tunnel_token; chmod 600 secrets/cf_tunnel_token; echo "WARNING: secrets/cf_tunnel_token empty — put the tunnel token there (see README)"; }
umask 027
# External disk: DATA_DIR=/Volumes/<data-disk>/wa-mcp-data. Refuses to create the folder if the volume is not mounted.
case "$DATA_DIR" in
  /Volumes/*) vol="/Volumes/$(echo "$DATA_DIR" | cut -d/ -f3)"
    mount | grep -q " on $vol " || { echo "ERROR: $vol is not mounted — refusing to write to the internal disk" >&2; exit 1; } ;;
esac
for d in media raw snapshots uploads pair control; do mkdir -p "$DATA_DIR/$d"; done
# Sentinel: random ID written to the disk and to .env (WA_MCP_VOLUME_ID); the service only runs if they match.
[ -s "$DATA_DIR/control/.wa-mcp-volume" ] || { openssl rand -hex 16 > "$DATA_DIR/control/.wa-mcp-volume"; echo "created sentinel in $DATA_DIR"; }
vid="$(tr -d '\n' < "$DATA_DIR/control/.wa-mcp-volume")"
[ -e config.toml ] || { cp config.example.toml config.toml; echo "created config.toml (edit public_base_url/allowed_hosts)"; }
[ -e .env ] || { sed "s#^DATA_DIR=.*#DATA_DIR=$DATA_DIR#" .env.example > .env; echo "created .env"; }
grep -q '^WA_MCP_VOLUME_ID=' .env && sed -i.bak "s#^WA_MCP_VOLUME_ID=.*#WA_MCP_VOLUME_ID=$vid#" .env && rm -f .env.bak || echo "WA_MCP_VOLUME_ID=$vid" >> .env
sed -i.bak "s#^DATA_DIR=.*#DATA_DIR=$DATA_DIR#" .env && rm -f .env.bak
echo "ok: DATA_DIR=$DATA_DIR"
