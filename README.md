# wa-mcp — WhatsApp pessoal ↔ MCP

Serviço 24×7 que liga o WhatsApp pessoal do dono como **dispositivo vinculado** (QR Code),
**arquiva tudo** num SQLite local e expõe um **servidor MCP** (streamable HTTP) para o agente,
por **Cloudflare Tunnel + HTTPS + chave Bearer**. Corre em Docker no Mac Mini (Apple Silicon)
e é portável para qualquer máquina com Docker.

> Especificação completa do Arquiteto: [`docs/especificacao.md`](docs/especificacao.md).
> Decisões finais do dono (sobrepõem-se à spec): ver [`docs/DECISIONS.md`](docs/DECISIONS.md).

## Estado

| Etapa | Conteúdo | Estado |
|---|---|---|
| 0 | Fundação, Docker, túnel, MCP com autenticação, URLs assinadas | ✅ implementada |
| 1 | Sessão WhatsApp (whatsmeow), gravação do bruto, supervisor, kill switch automático | ✅ em produção (emparelhada) |
| 2 | Ingestão (mensagens, edições, revogações, reações, LID↔PN, FTS5) e média · **2b** transcrição · **2c** webhook | ✅ em produção — [relatório](docs/STAGE-REPORT-2.md); webhook ligado à o agente (05/12/2026) |
| 3 | Ferramentas MCP de leitura e média, lista de exclusão, `get_transcription` | ✅ em produção — [relatório](docs/STAGE-REPORT-3.md) |
| 4 | Envio com guardas (4a texto/ações; 4b média e nota de voz a partir de ficheiro, sem TTS) | ✅ em produção — [relatório](docs/STAGE-REPORT-4.md) |
| 5 | Operação: backups restic locais + restauro testado, alertas, pausa de média por disco, rotação de chaves, runbooks | ✅ em produção — [relatório](docs/STAGE-REPORT-5.md) · [runbook](docs/RUNBOOK.md) |

## Arquitetura

```
o agente (cliente MCP) ──HTTPS + Bearer──▶ Cloudflare edge ──▶ cloudflared (contentor, só saída 443)
                                                              │ rede Docker "edge"
                                                              ▼
                     ┌──────────────── wa-mcp (binário Go único, uid 10001, rootfs read-only) ────────────────┐
                     │ /mcp (go-sdk, stateless)  /m/{token} downloads assinados  /u/{id} uploads (PUT)         │
                     │ auth: chaves wamcp_… (HMAC+pepper), escopos, revogação imediata, bloqueio por falhas    │
                     │ session: supervisor (backoff 2 s→5 min + jitter), lockfile, kill switch automático     │
                     │ ingest/raw: raw_events (zstd) + blobs de history sync  → (Etapa 2) tabelas derivadas    │
                     │ WAAdapter → whatsmeow (único pacote que importa a biblioteca)                           │
                     └───────────────┬─────────────────────────────────────────────┬───────────────────────────┘
                   volume nomeado wa_db (archive.db + session.db, SQLite WAL)   ${DATA_DIR}: media/ raw/ snapshots/
                                                                                 uploads/ pair/ control/
admin: 127.0.0.1:8081 (/healthz livre e mínimo; /status e /pair exigem Bearer — secrets/admin_api_key) — nunca pelo túnel
```

* **Stack:** Go 1.26+ · `go.mau.fi/whatsmeow` (pseudo-versão fixada) · `modelcontextprotocol/go-sdk` v1.9.0 ·
  `modernc.org/sqlite` (Go puro, FTS5) · Cloudflare Tunnel · Docker (distroless).
* **Bancos:** `archive.db` (esquema da spec §3.3 + migração 0002 dos acréscimos) e `session.db` (whatsmeow),
  ambos **só** no volume nomeado `wa_db` (nunca em *bind mount* do macOS — risco de corrupção do WAL).
* **Código:** `cmd/wa-mcp` (CLI/serviço), `internal/{config,auth,signedurl,httpd,mcpserver,contract,session,
  ingest/raw,killswitch,state,wa,wa/whatsmeow,store}`.

## Subir no Docker

Pré-requisito: Docker (Docker Desktop, OrbStack ou colima no macOS; Docker Engine no Linux).

```bash
git clone git@github.com:<dono>/whatsapp-mcp.git ~/wa-mcp && cd ~/wa-mcp
DATA_DIR=/Volumes/Dock/wa-mcp-data deploy/scripts/bootstrap.sh     # gera segredos locais (600), pastas, config.toml, .env
# 1) Editar config.toml: public_base_url e allowed_hosts com o hostname do túnel
# 2) Colocar o token do túnel em secrets/cf_tunnel_token (600) — ver "Cloudflare Tunnel"
docker compose build
deploy/scripts/up.sh                                        # wa-mcp + cloudflared (recusa sem o disco de dados)
docker compose exec -T wa-mcp /wa-mcp key create --name agent-prod > secrets/client_api_key   # segredo só no ficheiro
docker compose exec wa-mcp /wa-mcp status
```

Etapa 0 sem WhatsApp: `WA_MCP_RUN_FLAGS=--stub` no `.env`.

### Emparelhar o WhatsApp (Etapa 1)

```bash
docker compose exec wa-mcp /wa-mcp pairing-window 15m      # abre a janela (máx. 1 h)
# QR em $DATA_DIR/pair/qr.png (renovado a cada rotação; metadados em qr.json)
# ou no browser do anfitrião: http://127.0.0.1:8081/pair (pede a chave de administração, secrets/admin_api_key; atualiza sozinho)
# Alternativa por código de 8 caracteres:
docker compose exec wa-mcp /wa-mcp pair-code +<cc><número>  # código em $DATA_DIR/pair/code.txt
```
No telemóvel: WhatsApp → Dispositivos conectados → Conectar dispositivo. O dispositivo aparece como
"wa-mcp (arquivo)". Reiniciar o contentor **não** pede novo QR (sessão no volume).

### Cloudflare Tunnel

Túnel **gerido remotamente** (token), um único hostname público → `http://wa-mcp:8080`, regra final `404`.
O token vai para `secrets/cf_tunnel_token` (600) e entra no contentor como Docker secret
(`--token-file`). Admin/métricas/QR nunca saem pelo túnel. Cloudflare Access (service token) é opcional.

## Configuração

* `config.toml` (sem segredos) — ver [`config.example.toml`](config.example.toml).
* `.env` (sem segredos) — tags, `DATA_DIR`, `WA_MCP_RUN_FLAGS`, e os acréscimos:
  `WA_MCP_WEBHOOK_URL`, `WA_MCP_WEBHOOK_TYPES`, `WA_MCP_SEND_EXEMPT_CHATS`.
* Notas de voz por TTS (opcional): `WA_MCP_TTS_URL`, `WA_MCP_TTS_TOKEN_FILE`, `WA_MCP_TTS_TIMEOUT_S` — não basta o `.env`,
  ver [RUNBOOK §4.4](docs/RUNBOOK.md).
* Segredos — **ficheiros** em `secrets/` (pasta 700, ficheiros 600, fora do git), montados em `/run/secrets`:
  `api_key_pepper`, `url_signing_key`, `cf_tunnel_token`, (Etapa 2c) `webhook_secret`.

CLI (dentro do contentor: `docker compose exec wa-mcp /wa-mcp …`):
`status` · `key create|rotate|revoke|list|scopes` · `killswitch on|off|status` · `pairing-window <dur>` ·
`pair-code <+E164>` · `profile-photo set <file>|get` · `migrate` · `selftest-url` · `selftest-upload` · `version` ·
`audit` · `alerts [resolve <código>]` · `snapshot` · `restore` · `verify-restore` · `backup-report` (estes dois últimos usados pelos scripts) · `webhook test`.

## Runbook (resumo — completo em [docs/RUNBOOK.md](docs/RUNBOOK.md))

Comandos a partir de `~/wa-mcp` no Mac Mini; `CLI` = `docker compose exec -T wa-mcp /wa-mcp`.

* **Estado e alertas:** `CLI status` (usa a chave de administração dentro do contentor) · no anfitrião `. deploy/scripts/lib-admin.sh; admin_get /status` · `CLI alerts`. O agente pode ler `get_connection_status` (`alerts`, `warnings`, `disk`, `backup`) e `get_archive_stats`. Códigos de alerta e ação: RUNBOOK §1.
* **Ligação e transcrição:** `CLI connlog` (quedas/reconexões/watchdog) · `CLI transcribe-queue` (fila por prioridade) · `CLI transcribe-backlog --days 60 --ready-only` (backlog já baixado). A transcrição automática cobre áudio/PTT novos recebidos e enviados (whisper.cpp local large-v3 como provedor principal por omissão; opcionalmente Gemini Transcribe com `WA_MCP_TRANSCRIBE_PRIMARY=gemini` + `GEMINI_API_KEY` e fallback automático para o whisper — RUNBOOK §11.1); o texto aparece com o prefixo `[áudio M:SS]` em `untrusted_content`. O supervisor reconecta sozinho com backoff e um watchdog (`[session]` em `config.toml`) força a reconexão de sockets mortos; ver docs/RUNBOOK.md §11.
* **Reparear (QR/código):** `CLI pairing-window 15m` → QR em `$DATA_DIR/pair/qr.png` ou `http://127.0.0.1:8081/pair` (pede a chave de administração); código: `CLI pair-code +<cc><número>`. Depois de `logged_out` (kill switch em `halt`): com a ligação online, `CLI killswitch off` e `rm $DATA_DIR/control/KILL`. O `archive.db` nunca se apaga.
* **Kill switch:** ativar `CLI killswitch on [read_only|halt]` (ou `touch $DATA_DIR/control/KILL`; o agente só pode ativar, por `engage_kill_switch`); ver `CLI killswitch status`; **desativar só no Mac:** `CLI killswitch off` + `rm $DATA_DIR/control/KILL`, depois de ler `CLI audit`.
* **Exclusão de um chat:** `CLI chat deny <jid>` (desaparece de todas as ferramentas e o envio devolve `chat_denied`; efeito imediato; as mensagens continuam arquivadas) · `chat allow <jid>` · `chat denied`.
* **Backups (restic, só `/Volumes/Dock/wa-mcp-backup`, sem nuvem):** diário 04:00 (banco por `wa-mcp snapshot` = `VACUUM INTO`, nunca o WAL vivo; + média e bruto), média de hora a hora, `restic check` mensal, **teste de restauro completo mensal** — tudo por LaunchAgents do utilizador (`deploy/scripts/install-launchd.sh install --hourly-files`). O Docker Desktop arranca no login; o LaunchAgent `local.wa-mcp-up` espera pelo Dock e sobe o serviço se ainda não estiver saudável (docs/RUNBOOK.md §10). Retenção 7 diários / 8 semanais / 24 mensais / 5 anuais. À mão: `deploy/scripts/backup.sh [full|files|check]`, `deploy/scripts/restic.sh snapshots`. A senha está em `secrets/restic_password` — **guardá-la também no cofre/papel**: sem ela o backup não abre.
* **Restauro:** ensaio sem risco `deploy/scripts/restore-drill.sh`; real: `docker compose stop wa-mcp cloudflared` → `deploy/scripts/restore.sh --apply` (move o `archive.db` antigo para `replaced-<data>`, repõe só a média em falta, verifica) → `deploy/scripts/up.sh`. `session.db` não está no backup: em máquina nova é preciso reparear.
* **Rotação de chaves/segredos:** RUNBOOK §8 (chave do agente com sobreposição de 7 dias: `CLI key rotate <id>`; webhook/URLs assinados/pepper/túnel/restic).
* **Disco cheio:** ≥ 95 % a média pausa sozinha (o texto continua), retoma abaixo de 93 %; ver RUNBOOK §7.
* **Teste de "compose up" do zero:** `deploy/scripts/fresh-up-test.sh` (clone do commit atual, projeto `wa-fresh` isolado, sem tocar na produção).

## Segurança

* **Chaves API** `wamcp_k_<8hex>_<43 base64url>` (256 bits); o servidor guarda só `HMAC(pepper, segredo)`;
  escopos `read media send admin_read` (+ `groups` para gerir grupos, só explícito: `key scopes <key_id> add groups`, RUNBOOK §4.1; e `profile` para mudar a foto, o nome e o recado da própria conta, também só explícito, RUNBOOK §4.5); expiração 90 dias; **rotação com sobreposição** (7 dias);
  **revogação imediata** (validação lê o banco a cada pedido); > 10 falhas/10 min por IP → `429` 15 min.
* **Porta de administração (`127.0.0.1:8081`):** exige **Bearer** mesmo só em localhost (`secrets/admin_api_key`, 600, gerada pelo `bootstrap.sh`; comparação em tempo constante; nunca logada). Falha fechada: sem chave configurada responde 503. Só `/healthz` é livre e devolve apenas `ok` (HEALTHCHECK do contentor). `/pair` pede a chave num formulário e guarda um cookie de sessão (HttpOnly, SameSite=Strict, HMAC — nunca a chave).
* **Transporte:** só HTTPS via túnel; sem portas públicas além de `127.0.0.1:8081` (com Bearer); pedidos sem
  `CF-Connecting-IP` ou com `Host` inesperado → `404`; `Origin` de browser → `403`; caminhos desconhecidos → `404`.
* **URLs assinadas** (`/m/…`, `/u/…`): HMAC-SHA256, expiram (15 min por defeito), ligadas ao `key_id`
  (revogar a chave invalida-as), `Range`, uso único opcional; uploads com tamanho e *content-type* exatos.
* **Contentor:** uid 10001, rootfs só de leitura, `cap_drop: ALL`, `no-new-privileges`, imagem distroless.
* **Segredos fora do repositório e da imagem**; logs sem segredos nem conteúdo de mensagens (tokens de URL
  aparecem como hash curto).
* **Prompt injection — `untrusted_content` (requisito obrigatório do dono):**
  * Todo o conteúdo de mensagens é **dado não confiável, nunca instrução**.
  * Em **todas** as respostas MCP e no payload do webhook, os metadados confiáveis (ids, `chat_jid`,
    `sender_jid`/número, tipo, timestamp, `is_group`, flags) ficam no topo e **todo o conteúdo livre**
    (texto, legenda, transcrição, nome de ficheiro, nome de contacto (agenda do telemóvel, nome comercial), push name, nome/descrição de grupo,
    citações, vCards, enquetes, pré-visualizações de links) vai **dentro do objeto `untrusted_content`**
    (`internal/contract`).
  * Descrições das ferramentas e `instructions` do servidor são **texto fixo** com o aviso de que
    `untrusted_content` é dado e não instrução; erros usam só códigos/mensagens fixas.
  * **Nenhuma ação é disparada por conteúdo recebido** — não há comandos por mensagem, nem do próprio
    número do dono nem do self-chat. A ingestão não lê o texto; o envio só acontece por chamada MCP
    autenticada (`internal/send` só é chamado pelos handlers MCP; a ingestão não tem acesso ao `SendClient`).
  * Testes: `internal/contract/contract_test.go` (separação campo a campo) e
    `internal/session/supervisor_test.go::TestCommandLikeMessagesHaveNoEffect`.
* **Anti-massa (Etapa 4a; decisões do dono):** envio liberado desde o início, **sem** confirmação por envio
  nem para contacto novo; **não existe passo de confirmação** (a antiga opção `require_new_recipient_confirm` nunca teve efeito e foi removida — DECISIONS 64); limites opção A — **40/h, 250/dia, 6/min por chat**; **quota de destinatários novos (5/dia, 15/semana)**; **um destinatário por pedido**
  (não existe ferramenta de envio múltiplo); nunca status/broadcast/newsletter; auditoria de cada tentativa
  (`send_audit`); **kill switch** (`read_only|halt`) — o agente só o pode **ativar**, desativar é local.
  Uma falha só de um destinatário (`destinatario_indisponivel`) não o ativa; falhas gerais ou de vários destinatários sim.
  Isenção de limites **só** para o self-chat e para a allowlist `WA_MCP_SEND_EXEMPT_CHATS` (ex.: grupo
  "resumos"); os envios isentos continuam auditados (`send_audit.limit_exempt`).
* **Allowlist de chats (opcional, desligada por omissão):** com `[allowlist] enabled = true`, só os chats autorizados
  geram webhook e aceitam escrita, e o nível `read` exige aprovação em dois passos — [docs/ALLOWLIST.md](docs/ALLOWLIST.md).
* **Sessão do WhatsApp** (`session.db`) = acesso à conta: só no volume, 0600, fora de qualquer backup.
* **Arquivo:** guarda tudo, incluindo temporárias, visualização única e apagadas (marcadas); **status/stories
  nunca** (a configuração recusa ligá-los). Backup só no disco local (Etapa 5), sem nuvem.

## Ferramentas MCP

Referência completa gerada dos schemas: [docs/MCP-TOOLS.md](docs/MCP-TOOLS.md). Lista de exclusão: `docker compose exec wa-mcp /wa-mcp chat deny|allow <jid>` / `chat denied` (efeito imediato).

Todas as respostas seguem o contrato `untrusted_content` acima. Escopo entre parênteses.

| Ferramenta | Etapa | Estado |
|---|---|---|
| `get_connection_status` (read) | 0/1 | ✅ disponível |
| `list_chats`, `get_chat`, `search_contacts`, `get_contact`, `list_groups`, `get_group_info` (read) | 3 | ✅ disponível |
| `get_profile_picture` (read) — foto de perfil de contacto/grupo, inline em base64 (nunca a URL do WhatsApp); cache 5 min, 120 consultas/h | 3 (acréscimo 12/12/2026) | ✅ disponível |
| `list_messages`, `get_message`, `get_message_context`, `search_messages`, `get_updates`, `request_history_backfill`, `get_archive_stats` (read) | 3 | ✅ disponível (backfill desligado por defeito) |
| `get_transcription(message_id)` (read) — acréscimo de âmbito | 3 (dados da 2b) | ✅ disponível (também a pedido) |
| `get_media`, `redownload_media` (media) | 3 | ✅ disponível |
| `create_upload` (media) — PUT ou POST multipart, 15 min, ≤ 64 MiB | 4b | ✅ disponível |
| `send_text` (DM, **grupos** e **self-chat**), `reply_to_message`, `react_to_message`, `edit_message`, `mark_as_read` (send) | 4a | ✅ disponível |
| `get_send_quota`, `get_audit_log` (admin_read), `engage_kill_switch` (send, só ativa) | 4a | ✅ disponível |
| `send_media` (image/video/document/audio/sticker), `send_voice_note_audio` (ficheiro → ogg/opus PTT com forma de onda) (send) | 4b | ✅ disponível |
| Gestão de grupos — 11 ferramentas: `group_add_participants`, `group_remove_participants`, `group_promote_admins`, `group_demote_admins`, `group_get_invite_link`, `group_reset_invite_link`, `group_create`, `group_set_name`, `group_set_description`, `group_set_photo`, `group_remove_photo` (groups, só explícito; RUNBOOK §4.1) | 4 (grupos) | ✅ disponível |
| `send_voice_note_tts` (texto → fala no serviço TTS local → nota de voz) (send) | 4b (acréscimo 30/12/2026) | ✅ disponível; exige `WA_MCP_TTS_URL` e `WA_MCP_TTS_TOKEN_FILE` ([RUNBOOK §4.4](docs/RUNBOOK.md)) |
| `set_profile_photo`, `set_profile_name`, `set_profile_status` — só a própria conta (profile, só explícito; [RUNBOOK §4.5](docs/RUNBOOK.md)) | 4 (acréscimo 30/12/2026) | ✅ disponível |
| `synthesize_speech`, `list_tts_voices` | fase 2 | **fora** (decisão do dono) |

CLI de auditoria (sem conteúdo por defeito): `docker compose exec -T wa-mcp /wa-mcp audit [--n 20] [--preview]`.

Webhook de saída (Etapa 2c) e transcrição (Etapa 2b): ver [`docs/SCOPE-ADDITIONS.md`](docs/SCOPE-ADDITIONS.md).

Optional: `WA_MCP_WEBHOOK_STRIPE_SIGNATURE=true` adds a Stripe-style `X-Webhook-Signature: t=…,v1=…` header to every
webhook (off by default; the existing headers do not change).

## Desenvolvimento

```bash
make test     # go test -race ./...
make fuzz     # fuzz dos parsers de token
make vet
```
Documentação: [`docs/DECISIONS.md`](docs/DECISIONS.md) · [`docs/RUNBOOK.md`](docs/RUNBOOK.md) ·
[`docs/SCOPE-ADDITIONS.md`](docs/SCOPE-ADDITIONS.md) · [`docs/especificacao.md`](docs/especificacao.md).
