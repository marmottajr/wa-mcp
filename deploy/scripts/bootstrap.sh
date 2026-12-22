#!/usr/bin/env bash
# Prepara um host para correr o wa-mcp (Mac Mini ou Linux). Idempotente. Não mexe em
# definições do sistema (energia, segurança, FileVault). Não imprime segredos.
set -euo pipefail
cd "$(dirname "$0")/../.."
umask 077
# DATA_DIR: ambiente > .env existente > omissão (numa 2.ª instância não pode cair na pasta de dados da primeira)
. deploy/scripts/lib-env.sh
WA_MCP_ENV_FILE= wa_load_env "$PWD"   # sempre o ./.env, que é o que este script escreve
wa_instance
DATA_DIR="${DATA_DIR:-$HOME/${INSTANCE}-data}"
mkdir -p secrets && chmod 700 secrets
gen() { [ -s "secrets/$1" ] || { openssl rand -base64 48 | tr -d '\n' > "secrets/$1"; chmod 600 "secrets/$1"; echo "gerado secrets/$1"; }; }
gen api_key_pepper
gen webhook_secret
gen url_signing_key
# chave Bearer da porta de administração (127.0.0.1:8081): própria, 600, só em secrets/ (→ /run/secrets/admin_api_key)
[ -s secrets/admin_api_key ] || { openssl rand -hex 32 | tr -d '\n' > secrets/admin_api_key; chmod 600 secrets/admin_api_key; echo "gerado secrets/admin_api_key"; }
[ -e secrets/cf_tunnel_token ] || { : > secrets/cf_tunnel_token; chmod 600 secrets/cf_tunnel_token; echo "AVISO: secrets/cf_tunnel_token vazio — colocar o token do túnel (ver README)"; }
umask 027
# Disco externo: DATA_DIR=/Volumes/Dock/wa-mcp-data. Recusa criar a pasta se o volume não estiver montado.
case "$DATA_DIR" in
  /Volumes/*) vol="/Volumes/$(echo "$DATA_DIR" | cut -d/ -f3)"
    mount | grep -q " on $vol " || { echo "ERRO: $vol não está montado — a recusar escrever no disco interno" >&2; exit 1; } ;;
esac
for d in media raw snapshots uploads pair control; do mkdir -p "$DATA_DIR/$d"; done
# Sentinela: ID aleatório gravado no disco e em .env (WA_MCP_VOLUME_ID); o serviço só corre se coincidirem.
[ -s "$DATA_DIR/control/.wa-mcp-volume" ] || { openssl rand -hex 16 > "$DATA_DIR/control/.wa-mcp-volume"; echo "criado sentinela em $DATA_DIR"; }
vid="$(tr -d '\n' < "$DATA_DIR/control/.wa-mcp-volume")"
[ -e config.toml ] || { cp config.example.toml config.toml; echo "criado config.toml (editar public_base_url/allowed_hosts)"; }
[ -e .env ] || { sed "s#^DATA_DIR=.*#DATA_DIR=$DATA_DIR#" .env.example > .env; echo "criado .env"; }
grep -q '^WA_MCP_VOLUME_ID=' .env && sed -i.bak "s#^WA_MCP_VOLUME_ID=.*#WA_MCP_VOLUME_ID=$vid#" .env && rm -f .env.bak || echo "WA_MCP_VOLUME_ID=$vid" >> .env
sed -i.bak "s#^DATA_DIR=.*#DATA_DIR=$DATA_DIR#" .env && rm -f .env.bak
echo "ok: DATA_DIR=$DATA_DIR"
