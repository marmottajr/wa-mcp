# Runbook (Etapas 0–1)

Todos os comandos a partir de `~/wa-mcp` no Mac Mini.

| Situação | Ação |
|---|---|
| Ver estado | `docker compose exec wa-mcp /wa-mcp status` ou `curl -s 127.0.0.1:8081/status` |
| Emparelhar | `docker compose exec wa-mcp /wa-mcp pairing-window 15m` → `~/wa-mcp-data/pair/qr.png` ou `http://127.0.0.1:8081/pair` |
| Código em vez de QR | `docker compose exec wa-mcp /wa-mcp pair-code +351…` (com janela aberta) → `~/wa-mcp-data/pair/code.txt` |
| Nova chave para a Donna | `docker compose exec -T wa-mcp /wa-mcp key create --name donna-prod > secrets/donna_api_key && chmod 600 secrets/donna_api_key` |
| Rodar chave | `docker compose exec -T wa-mcp /wa-mcp key rotate <key_id> > secrets/donna_api_key.new` (a antiga vale mais 7 dias) |
| Revogar (fuga) | `docker compose exec wa-mcp /wa-mcp key revoke <key_id> "motivo"` (efeito imediato) e `killswitch on halt` |
| Kill switch | ativar: `… /wa-mcp killswitch on [read_only|halt]` ou `touch ~/wa-mcp-data/control/KILL`; desativar (só local): `… /wa-mcp killswitch off` e apagar `control/KILL` |
| `logged_out` | o serviço para de reconectar e ativa `halt`; abrir nova janela de emparelhamento e emparelhar; depois `killswitch off` |
| `stream_replaced` | há outra instância com a mesma sessão: parar a outra; `docker compose restart wa-mcp` |
| `client_outdated` | atualizar whatsmeow (`go get go.mau.fi/whatsmeow@latest`, testes, rebuild); kill switch fica `read_only` até `off` |
| `temp_ban` | não fazer nada até expirar; o serviço espera sozinho; rever envios em `send_audit` |
| Logs | `docker compose logs -f wa-mcp` (sem conteúdo de mensagens nem segredos) |
| Atualizar | `git pull && docker compose build && docker compose up -d` |
| Túnel responde "Host não configurado" | É o Worker catch-all `mz-router` da zona: confirmar que existe a rota sem script `<hostname>/*` (Cloudflare → Workers Routes) |
| Disco de dados (`/Volumes/Dock`) | Arranque: `deploy/scripts/up.sh` (recusa se o disco/sentinela faltar). Se o disco desmontar, o contentor termina (exit 78) e não volta até o disco estar montado: montar o Dock e `deploy/scripts/up.sh`. Nunca criar `/Volumes/Dock/...` à mão com o disco ausente. |
