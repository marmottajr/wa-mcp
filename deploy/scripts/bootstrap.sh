#!/usr/bin/env bash
# Prepara um host para correr o wa-mcp (Mac Mini ou Linux). Idempotente. Não mexe em
# definições do sistema (energia, segurança, FileVault). Não imprime segredos.
set -euo pipefail
cd "$(dirname "$0")/../.."
umask 077
DATA_DIR="${DATA_DIR:-$HOME/wa-mcp-data}"
mkdir -p secrets && chmod 700 secrets
gen() { [ -s "secrets/$1" ] || { openssl rand -base64 48 | tr -d '\n' > "secrets/$1"; chmod 600 "secrets/$1"; echo "gerado secrets/$1"; }; }
gen api_key_pepper
gen url_signing_key
[ -e secrets/cf_tunnel_token ] || { : > secrets/cf_tunnel_token; chmod 600 secrets/cf_tunnel_token; echo "AVISO: secrets/cf_tunnel_token vazio — colocar o token do túnel (ver README)"; }
umask 027
for d in media raw snapshots uploads pair control; do mkdir -p "$DATA_DIR/$d"; done
[ -e config.toml ] || { cp config.example.toml config.toml; echo "criado config.toml (editar public_base_url/allowed_hosts)"; }
[ -e .env ] || { sed "s#^DATA_DIR=.*#DATA_DIR=$DATA_DIR#" .env.example > .env; echo "criado .env"; }
echo "ok: DATA_DIR=$DATA_DIR"
