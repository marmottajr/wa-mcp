# Runbook — operação do wa-mcp (Mac Mini)

Todos os comandos a partir de `~/wa-mcp` no Mac Mini, salvo indicação. `docker compose exec -T wa-mcp /wa-mcp <cmd>` = **CLI** abaixo.
Fuso: o configurado em `config.toml` (`[server] timezone`; nesta instalação Europe/Lisbon). Nada aqui exige mexer em energia, segurança, FileVault ou TCC.

## 0. Primeiro socorro (30 segundos)

| Quero… | Faço… |
|---|---|
| Ver tudo | `docker compose exec -T wa-mcp /wa-mcp status` (ou no anfitrião: `. deploy/scripts/lib-admin.sh; admin_get /status`) (ou o agente: `get_connection_status` → `state`, `alerts`, `warnings`, `disk`, `backup`) |
| Histórico de quedas / reconexões | `docker compose exec -T wa-mcp /wa-mcp connlog --n 40` (resumo por evento + últimos eventos; números mascarados) |
| Fila de transcrição | `docker compose exec -T wa-mcp /wa-mcp transcribe-queue` (estado × prioridade, idade do mais antigo; transcrições por engine `gemini`/`whisper.cpp`; sem conteúdo) |
| Backlog de transcrição (média já baixada, últimos N dias) | `docker compose exec -T wa-mcp /wa-mcp transcribe-backlog --days 60 --ready-only` (`--dry-run` só conta; nunca pede redownload) |
| Ver alertas abertos | CLI `alerts` (ou `alerts resolve <código>` para fechar à mão um alerta já tratado) |
| Parar já qualquer envio | CLI `killswitch on read_only` · parar também a ligação: `killswitch on halt` · ficheiro `touch $DATA_DIR/control/KILL` |
| Logs | `docker compose logs -f wa-mcp` (mascarados: números/JIDs e ids de mensagem só com os 4 últimos dígitos, texto/nomes como `[texto len=N h=…]`; sem segredos) |
| Auditoria de envios | CLI `audit --n 20` (sem conteúdo; `--preview` mostra ≤ 80 car.) |

## 1. Alertas (como o serviço avisa)

Para já **não há canal externo** (decisão: ficheiro/estado). Os alertas ficam:
* na tabela `alerts` (persistem entre reinícios) e em `$DATA_DIR/control/alerts.jsonl` (eventos *raised/resolved*);
* em `get_connection_status` (`alerts[]` com código estável + `warnings: ["alert_<código>"]`) e `get_archive_stats` (`open_alerts`, `disk`, `backup`);
* no log do contentor (`ALERTA <nível>: …`);
* no Mac, pelo vigilante `local.wa-mcp-alerts` (de 5 em 5 min; notificação macOS por alerta novo e se o serviço não responder; log em `~/Library/Logs/wa-mcp-alerts.log`).

O agente deve ler `get_connection_status` no arranque de cada sessão e de hora a hora (watchdog) e avisar o dono se `alerts` não estiver vazio.

| Código | Nível | Significa | Ação |
|---|---|---|---|
| `session_ended` | CRÍTICO | WhatsApp terminou a sessão (`logged_out`); `halt` ativo | §5 Reparear; depois `killswitch off` |
| `stream_replaced` | CRÍTICO | outra instância usa a mesma sessão | parar a outra; `docker compose restart wa-mcp` |
| `temporary_ban` | CRÍTICO | banimento temporário | esperar; rever `audit`; só `killswitch off` com o dono a autorizar |
| `client_outdated` | ALTO | WhatsApp recusa a versão do cliente | §9 atualizar whatsmeow |
| `offline_10min` | ALTO | sem ligação > 10 min | ver `status`/logs; Docker/rede/telemóvel; resolve sozinho ao ligar |
| `kill_switch_on` / `kill_switch_auto` | ALTO / CRÍTICO | envio bloqueado (manual ou automático) | perceber a causa em `audit`/logs; `killswitch off` só na máquina |
| `new_recipient_blocks` | AVISO | ≥ 5 envios a contactos novos bloqueados em 1 h | rever `audit`; ≥ 10 ativa o kill switch |
| `media_paused_disk_full` | ALTO | disco de dados ≥ 95 %: downloads de média em pausa (**o texto continua**) | §7 disco; retoma sozinho abaixo de 93 % |
| `disk_media_high` / `disk_media_full` | AVISO / CRÍTICO | Dock ≥ 90 % / ≥ 95 % | §7 |
| `disk_db_high` / `disk_db_full` | AVISO / CRÍTICO | disco do volume `wa_db` ≥ 90 % / ≥ 97 % | §7 |
| `backup_stale` | ALTO | sem backup do banco concluído há > 30 h | §2 (Docker aberto? Dock montado? sessão iniciada?) |
| `backup_failed` | ALTO | a última execução falhou | `tail ~/Library/Logs/wa-mcp-backup.log`; corrigir e `deploy/scripts/backup.sh` |
| `restore_drill_failed` | ALTO | o último teste de restauro falhou | `tail ~/Library/Logs/wa-mcp-backup.log`; **o backup pode não ser restaurável** |
| `no_events_10d` | AVISO | sem eventos do WhatsApp há 10 dias | usar o telemóvel principal (aos 14 dias o WhatsApp desliga os vinculados) |
| `webhook_failed` | AVISO | entregas de webhook esgotaram as tentativas | ver o recetor do agente; `webhook_outbox` guarda as falhadas |
| `auth_ip_blocked` | AVISO | um IP foi bloqueado por falhas de autenticação | ver logs; se for ataque, rodar a chave (§8) |

## 2. Backups (restic local, só `/Volumes/Dock/wa-mcp-backup`, sem nuvem)

**O que entra:** `archive.db` (snapshot consistente `wa-mcp snapshot` = `VACUUM INTO` + `integrity_check` + zstd + manifesto com contagens/sha256 — nunca cópia do WAL vivo), `config.toml`, `media/` (CAS) e `raw/` (bruto + blobs de history sync).
**O que NÃO entra (de propósito):** `session.db` (equivale à conta), `secrets/`, `uploads/`, `pair/`, `control/`.

| Quando | O quê | Como |
|---|---|---|
| diário 04:00 | snapshot do banco + restic (db, média, bruto) + retenção | LaunchAgent `local.wa-mcp-backup` → `backup.sh full` |
| de hora a hora (:17) | só média e bruto (imutáveis, incremental ≈ 3 s) | `local.wa-mcp-backup-files` → `backup.sh files` |
| dia 1 de cada mês | `restic check --read-data-subset=5%` | dentro do `full` |
| dia 2 de cada mês, 05:30 | **teste de restauro completo** (ver §3) | `local.wa-mcp-restore-drill` |
| de 5 em 5 min | vigilante de alertas | `local.wa-mcp-alerts` |

**Retenção:** tag `db`: 7 diários, 8 semanais, 24 mensais, 5 anuais; tag `files`: + 24 horários; `forget --prune` a cada execução. O banco tem ainda os últimos 14 snapshots locais em `$DATA_DIR/snapshots/` (só `archive-*.db.zst`; nada mais é apagado).
**Objetivos:** RPO banco ≤ 24 h (+ `wa-mcp snapshot` à mão quando quiser), média ≤ 1 h; RTO ≈ minutos para o volume atual (centenas de MB), a medir com o drill.

**Instalar/remover agendamentos** (LaunchAgents do utilizador, sem sudo): `deploy/scripts/install-launchd.sh install --hourly-files` · `status` · `uninstall`. Só correm com a sessão do dono iniciada (como o Docker Desktop); se o Mac estava a dormir às 04:00, correm ao acordar. O Docker Desktop está configurado para arrancar no login; o LaunchAgent `local.wa-mcp-up` espera pelo Dock e chama `up.sh` se o serviço ainda não estiver saudável (ver §10).

**Senha do restic:** `secrets/restic_password` (600, só no disco interno). **Sem ela os backups são irrecuperáveis** e ela *não* está no Dock. O dono deve copiá-la **uma vez** para o gestor de palavras-passe/papel (`cat ~/wa-mcp/secrets/restic_password` na máquina; nunca por chat/e-mail).

**Estado:** `deploy/scripts/restic.sh snapshots`, `restic.sh stats`; log em `~/Library/Logs/wa-mcp-backup.log`; no MCP: `get_connection_status.backup` (`last_db`, `last_files`, `last_check`, `last_restore_drill`, `last_ok_age_hours`).
**À mão:** `deploy/scripts/backup.sh [full|files|check]`.

## 3. Restauro

### 3.1 Ensaio (o que o drill faz todos os meses, e pode correr quando quiser)
`deploy/scripts/restore-drill.sh` — restaura o último snapshot `db` + `files` do restic para uma pasta temporária no Dock, repõe o banco num **volume Docker novo** num **contentor à parte** (sem rede, mesmo endurecimento da produção; nunca toca no `wa_db`), e verifica: `integrity_check`, sha256 do manifesto, contagem de **todas** as tabelas = manifesto, FTS5 (`integrity-check` + 20 pesquisas), `events_feed`, 200 ficheiros de média por SHA-256, nº de ficheiros restaurados = snapshot, e que o binário atual abre o banco (`migrate`). Limpa tudo o que criou. Resultado em `get_connection_status.backup.last_restore_drill`.

### 3.2 Restauro real (`archive.db` perdido/corrompido, ou máquina nova)
1. **Parar:** `docker compose stop wa-mcp cloudflared`.
2. **Repor:** `deploy/scripts/restore.sh --apply [--db-snapshot ID] [--files-snapshot ID]` (IDs em `restic.sh snapshots`).
   * O `archive.db` existente é **movido** (não apagado) para `<volume>/replaced-<data>/`; a média/bruto só se repõem **se faltarem** (`--overwrite never`).
   * Verifica o restaurado (como no drill) antes de acabar. Nota: o restic pode repor as permissões da pasta `$DATA_DIR`; confirmar com `ls -ld $DATA_DIR`.
3. **Subir:** `deploy/scripts/up.sh` → `docker compose exec wa-mcp /wa-mcp status`.
4. **Máquina nova / volume novo:** o `session.db` **não** está no backup → emparelhar outra vez (§5); o `archive.db` continua válido e o history sync repetido é idempotente. Refazer `secrets/` (chave do agente: `key create`; túnel: token novo no Cloudflare), instalar o restic password a partir do cofre, `install-launchd.sh install`.
5. Se o Dock se perdeu: o `archive.db` vivo está no volume interno `wa_db`; a média só existe no Dock/backup — repor com `restore.sh` (o backup da média também está no Dock: se o disco se perder, a média viva e o backup dela perdem-se; decisão do dono, 05/12/2026 — sem segundo destino).

**Limite honesto:** repõe o **arquivo** (consultar/exportar). Não repõe conversas dentro da conta do WhatsApp.

## 4. Kill switch

* Ativar (qualquer momento): CLI `killswitch on [read_only|halt]`; `touch $DATA_DIR/control/KILL`; ou o agente por `engage_kill_switch` (**só ativa**; nunca desativa). Modos: `read_only` = nenhum envio, leitura e arquivo continuam; `halt` = também fecha o socket do WhatsApp e não reconecta.
* Ver: CLI `killswitch status`.
* **Desativar (só local):** CLI `killswitch off` **e** `rm $DATA_DIR/control/KILL`. Antes, ler `audit` e os alertas para perceber a causa.
* Bloqueia também a gestão de grupos (§4.1), em qualquer modo. `get_profile_picture` (§4.2) só é bloqueada em `halt`.
* Automático (read_only): 3 falhas de envio gerais seguidas (ligação, sessão, servidor, timeout; nas operações de grupo só estas contam) ou 3 destinatários diferentes a falhar seguidos; > 2× o limite horário em 10 min; ≥ 10 bloqueios de contacto novo/h. Automático (halt): `logged_out`, `temp_ban`.

* **`destinatario_indisponivel`:** o problema é só com aquele número ou chat e, repetido, não ativa o kill switch. Após 3 falhas em 15 min, esse destinatário fica recusado durante 15 min desde a última (`details.rule=recipient_cooldown`, `retry_after_s`). É em memória: reiniciar o serviço limpa a pausa.
* **Ver o erro original do WhatsApp:** CLI `audit`, coluna REASON (ou `block_reason` em `get_audit_log`): `código: tipo=… codigo=… erro=…`, com os números mascarados e sem conteúdo. O log tem o mesmo em `envio falhou` (`scope=destinatario|geral`, `err_type`, `err_code`, `err`).
* **`codigo=463`:** o WhatsApp pode estar a restringir a conta para contactos novos. Conta como falha geral: parar os envios a números novos antes de desligar o kill switch.

## 4.1 Gestão de grupos (escopo `groups`)

* **Dar a uma chave existente** (sem trocar o token; efeito imediato): `docker compose exec -T wa-mcp /wa-mcp key scopes <key_id> add groups`. Ver: `key list`. Tirar: `key scopes <key_id> remove groups`. Chaves novas: `key create --name … --scopes "read media send admin_read groups"`.
* **Desligar já, sem reiniciar:** kill switch (§4) — bloqueia envios **e** operações de grupo (incluindo consultar o link de convite). Ou tirar o escopo à chave (acima).
* **Desligar por configuração** (com reinício): `WA_MCP_GROUPS_ENABLED=false` no `.env` (ou `[groups] enabled = false`) e `docker compose up -d wa-mcp`. `send.enabled=false` também desliga os grupos.
* **Limites** (`[groups]` no `config.toml`, padrões: 20 por chamada, 20 ops/h, 60/dia, 30 participantes/h, 100/dia, 10 desconhecidos/dia, 10 links/h, 3 grupos criados/dia, **fotos: `photo_per_hour = 5`, `photo_per_day = 20`** — trocar + remover foto, que contam também nas ops/h e ops/dia; validação no arranque: 1–60 e 1–500): ver uso em `get_send_quota` → `groups` (`photo_hour_remaining`, `photo_day_remaining`). Separados da quota de mensagens. A imagem de `group_set_photo` segue o limite `mcp.inline_max_upload_bytes` (2 MiB).
* **Ver o que foi feito:** `get_audit_log` (ou `sqlite3 … "SELECT ts,key_id,tool,to_jid,outcome,block_reason,participants,targets FROM send_audit WHERE content_kind LIKE 'group_%' ORDER BY id DESC LIMIT 20"`). O link de convite nunca é guardado (só o sha256).
* **Link de convite exposto por engano:** pedir ao agente `group_reset_invite_link` (ou no telemóvel: Info do grupo → Convidar por link → Repor link). Revogar = gerar outro; o antigo deixa de funcionar logo.
* **Foto do grupo** (`group_set_photo` / `group_remove_photo`): o servidor converte a imagem para JPEG 640×640 ≤ 150 KB (recorte central, sem metadados). A auditoria guarda só o sha256 do JPEG enviado e o tamanho (`SELECT ts,tool,outcome,block_reason,content_sha256,bytes FROM send_audit WHERE content_kind IN ('group_set_photo','group_remove_photo') ORDER BY id DESC LIMIT 20`); a imagem em si não fica em lado nenhum do servidor. `invalid_argument` com `rule=invalid_image` = o WhatsApp recusou a imagem; `image_*` = recusada antes (ver MCP-TOOLS.md, «Foto do grupo»).
* **«privacy_restricted / invite_possible»:** a pessoa não deixa ser adicionada; o servidor não envia convites. O dono pode mandar-lhe o link de convite ou adicioná-la a partir do telemóvel depois de ela mudar a privacidade.

## 4.2 Foto de perfil (`get_profile_picture`, escopo `read`)

* Só leitura: pede ao WhatsApp a URL da foto de um contacto/grupo e devolve a imagem inline (base64); a URL do CDN nunca sai do servidor. Não envia nada nem aparece a ninguém.
* **Limite:** 120 consultas ao WhatsApp por hora (cache miss; o cache de 5 min não conta). Ajustar com `WA_MCP_PROFILE_PIC_PER_HOUR=<1–3600>` no `.env` e `docker compose up -d wa-mcp`. O cache é só em memória (reiniciar limpa-o).
* **Desligar já:** kill switch `halt` (§4) → `kill_switch_active`; `read_only` **não** bloqueia (é leitura). Ou tirar o escopo `read` à chave. Chats na lista de exclusão (§6) → `chat_denied`, incluindo a mesma pessoa por LID/PN.
* **Erros:** `media_too_large` = a foto em alta resolução passa de `mcp.inline_max_bytes` (512 KiB) → o agente deve repetir com `preview=true`; `media_unavailable` = o download foi recusado pelas guardas (host fora de `*.whatsapp.net`/`*.fbcdn.net`/`*.whatsapp.com`, IP privado, redirecionamento, conteúdo que não é JPEG/PNG/WebP) ou falhou; `has_picture=false` com `reason` `not_set`/`unauthorized` não é erro.
* **Logs:** `get_profile_picture: …` com `target_hash` (8 hex), `target_kind` e `class` (`timeout`, `url_rejected`, `dial_rejected`, `bad_image`, `http_status`, `other`). Muitos `url_rejected`/`dial_rejected` = o WhatsApp mudou de CDN (rever a allowlist em `internal/profilepic/fetch.go`, DECISIONS n.º 86) ou algo anómalo: avisar o DevForge.

## 4.3 Own profile photo (local CLI)

Sets the profile photo of the account this instance is paired with. An agent can only do this with the `profile` scope (§4.5); this command needs no API key and does not count towards the limit of the MCP tools.

```bash
cp photo.jpg "$DATA_DIR/uploads/"      # the container user (uid 10001) must be able to read it
docker compose exec -T wa-mcp /wa-mcp profile-photo set /data/uploads/photo.jpg
docker compose exec -T wa-mcp /wa-mcp profile-photo get
rm "$DATA_DIR/uploads/photo.jpg"       # not deleted automatically
```

* **Output:** one JSON line, `{"ok":true,"picture_id":"…"}` (`get` adds `url`) or `{"ok":false,"error":"…"}`. The exit code is nonzero on any error.
* **File:** JPEG or PNG, directly in or below `/data/uploads` (no symbolic links), up to 20 MiB, sides 64–8000 px. It goes through the same conversion as group photos: central square crop, at most 640×640, JPEG up to 150 KB, no metadata. EXIF rotation is not applied, so export phone photos already upright.
* **How it works:** the command does not open a WhatsApp session. It writes `$DATA_DIR/control/PROFILE_PHOTO`; the running service checks every 2 s, deletes the request **before** acting (it runs at most once, never retried) and answers in `PROFILE_PHOTO.result`, which the command prints and deletes. The command waits up to 60 s. A request not picked up within 30 s expires and is never executed later.
* **Kill switch (§4):** any mode blocks `set`; only `halt` blocks `get` (it is a read).
* **Errors:** `kill_switch_active`; `not_connected` (not paired or offline for 30 s); `invalid_file` (missing, unreadable, outside uploads, too large); `image_*` (refused by the conversion); `invalid_image` (refused by WhatsApp); `not_set` / `unauthorized` (`get`: no photo / hidden); `timeout` (**the photo may have changed**: check with `get` before repeating); `whatsapp_error`; `busy` (another request is pending); `no_response` (service not running, or running in stub mode).
* **Privacy:** the `url` from `get` is a temporary WhatsApp CDN link to the photo; do not paste it into tickets or logs. The service logs only the operation and the result code, never the path, URL or picture id.

## 4.4 Notas de voz por texto (`send_voice_note_tts`, escopo `send`)

Gera a fala no serviço TTS local (repositório `tts-gpu`, `POST /v1/tts`) e envia-a pelo mesmo caminho de
`send_voice_note_audio`: mesma conversão, guardas, allowlist, aprovação e limite `voice_per_hour`.

| Variável (no contentor) | Omissão | Uso |
|---|---|---|
| `WA_MCP_TTS_URL` | vazio | URL completa do endpoint, ex. `http://100.84.224.122:8096/v1/tts` |
| `WA_MCP_TTS_TOKEN_FILE` | vazio | ficheiro com a chave; lido em cada pedido, tem de ser legível pelo UID 10001 |
| `WA_MCP_TTS_TIMEOUT_S` | `300` | prazo total do pedido ao TTS, em segundos (1–3600; fora disso vale a omissão) |

O `compose.yaml` ainda **não** passa estas variáveis nem monta a chave: pô-las só no `.env` não chega. Num ficheiro de
override da instalação:

```yaml
services:
  wa-mcp:
    secrets: [tts_token]
    environment:
      WA_MCP_TTS_URL: http://100.84.224.122:8096/v1/tts
      WA_MCP_TTS_TOKEN_FILE: /run/secrets/tts_token
secrets:
  tts_token: { file: ./secrets/tts_token }
```

Sem URL válida ou sem chave legível, a ferramenta continua registada e devolve `tts_not_configured`; o resto do serviço
não muda. O log de arranque («etapa 4 ativa») traz `tts_configured`.

* **Rede:** o contentor chega ao TTS pela rede `edge`. Se o TTS estiver no mesmo host, a regra de firewall sugerida no
  README do `tts-gpu` (descartar na 8096 o que não vier de `tailscale0`) também bloqueia este contentor.
* **Ordem:** as guardas correm antes de gerar (um envio bloqueado não ocupa a GPU e é auditado) e outra vez no envio.
* **`dry_run`:** só valida argumentos, configuração e guardas. Não gera áudio nem contacta o TTS, por isso não devolve
  `duration_s` nem deteta um TTS fora do ar.
* **Idempotência:** o pedido é identificado por `to` + `texto`, não pelo áudio. Repetir um `client_request_id` já enviado ou
  à espera de aprovação devolve o resultado anterior sem gerar de novo.
* **Demora:** um pedido frio leva uns 31 s e um texto de 4096 caracteres pode passar de 3 minutos. O cliente MCP ou um proxy
  no caminho pode desistir antes; repita com o mesmo `client_request_id`, que nunca envia duas vezes.
* **Aprovação (nível `read`):** o áudio gerado fica congelado e é o que será enviado. O `summary` descreve a nota de voz
  (duração e tamanho), como em `send_voice_note_audio`, mas **não** traz o texto falado: o agente deve mostrá-lo ao dono.
* **Privacidade:** texto, áudio e chave nunca vão para logs. `tool_calls` guarda só o número de caracteres e a auditoria só
  `[nota de voz Ns]`.

| Código | Causa |
|---|---|
| `invalid_argument` | texto vazio ou acima de 4096 caracteres; com `rule=tts_rejected_text`, o TTS recusou-o (ex.: só emojis) |
| `tts_not_configured` | falta a URL ou a chave |
| `tts_unavailable` | sem ligação, prazo esgotado (`rule=timeout`) ou fila cheia (`rule=queue_full`, com `retry_after_s`) |
| `tts_text_too_long` | o serviço recusou por limite de texto ou de áudio (413) |
| `tts_error` | outra falha: chave recusada (`rule=tts_auth`), erro 5xx ou áudio inválido (`rule=invalid_audio`) |

Em todos eles nada foi enviado.

## 4.5 Perfil da própria conta (escopo `profile`)

`set_profile_photo`, `set_profile_name` e `set_profile_status` mudam a foto, o nome e o recado da conta ligada a esta instância, e só dela. Parâmetros e erros: [MCP-TOOLS.md](MCP-TOOLS.md), «Perfil da própria conta».

* **Dar a uma chave existente** (sem trocar o token; efeito imediato): `docker compose exec -T wa-mcp /wa-mcp key scopes <key_id> add profile`. Tirar: `key scopes <key_id> remove profile`. Nenhuma chave o recebe sozinha. Para enviar a foto por `upload_id`, a chave precisa também de `media` (`create_upload`).
* **Limite:** 5 alterações por hora e 10 por dia, somando as três ferramentas. É fixo no código (`DefaultProfileLimits`) e não gasta a quota de mensagens.
* **Desligar já:** kill switch (§4), em qualquer modo, ou tirar o escopo. `send.enabled=false` também as desliga. A allowlist de chats não se aplica.
* **Ver o que foi feito:** `get_audit_log`, ou `sqlite3 … "SELECT ts,key_id,tool,outcome,block_reason,content_sha256,bytes FROM send_audit WHERE content_kind LIKE 'profile_%' ORDER BY id DESC LIMIT 20"`. Da foto fica só o sha256, as dimensões e o tamanho.
* **`internal` com `rule=timeout`:** a alteração pode ter sido aplicada; confirmar no telemóvel antes de repetir.
* **Voltar a uma versão anterior:** não há migração de banco. As chaves com `profile` continuam a autenticar, mas a versão antiga recusa `key rotate` e `key scopes … add` enquanto o tiverem (`escopo inválido "profile"`): correr antes `key scopes <key_id> remove profile`. As alterações de perfil das últimas 24 h passam a contar na quota de mensagens dessa versão.

## 5. Reparear o WhatsApp (QR ou código)

```bash
docker compose exec wa-mcp /wa-mcp pairing-window 15m          # abre a janela (máx. 1 h)
# QR: $DATA_DIR/pair/qr.png, ou no browser em http://127.0.0.1:8081/pair (pede a chave de administração: secrets/admin_api_key)   (o agente leva a imagem ao dono)
docker compose exec wa-mcp /wa-mcp pair-code +<cc><número>     # alternativa: código de 8 caracteres em $DATA_DIR/pair/code.txt
```
No telemóvel: WhatsApp → Dispositivos conectados → Conectar dispositivo. Depois do `logged_out` o kill switch está em `halt`: com a ligação **online**, `killswitch off` + `rm $DATA_DIR/control/KILL`. O `archive.db` **nunca** se apaga. Cada novo emparelhamento reenvia history sync: o arquivo deduplica.
Se suspeitar de comprometimento: no telemóvel *Dispositivos conectados → terminar sessão* (gera `logged_out` → `halt`), `killswitch on halt`, revogar chaves (§8).

## 6. Exclusão de chats (lista de exclusão do agente)

* `docker compose exec wa-mcp /wa-mcp chat deny <jid>` — o chat deixa de aparecer em **todas** as ferramentas (leitura, pesquisa, estatísticas, envio → `chat_denied`), efeito imediato; as mensagens continuam arquivadas (e no backup).
* `chat allow <jid>` reverte; `chat denied` lista.
* Para apagar de facto dados de um chat é preciso uma operação à parte (não existe ferramenta, de propósito): pedir ao DevForge; implica também apagar dos backups (restic `forget` dos snapshots que o contêm).

## 6.1 Webhook do agente (Etapa 2c)

Ligado por `WA_MCP_WEBHOOK_URL` no `.env` (sem a variável, o worker não arranca). Segredo em `secrets/webhook_secret` (600) montado em `/run/secrets/webhook_secret`. Assinaturas: `X-Hub-Signature-256` (HMAC do corpo cru, padrão GitHub) e `X-WA-MCP-Timestamp` / `X-WA-MCP-Signature` / `X-WA-MCP-Delivery`. Não envia mensagens do próprio o dono (`from_me`, qualquer dispositivo, incluindo MCP). Respeita o filtro de tipos e a lista de exclusão. Conteúdo livre só em `untrusted_content`; `muted` (bool ou `null`) e `archived` (bool) vão nos metadados. Evento de teste sintético (sem dados reais): `docker compose exec -T wa-mcp /wa-mcp webhook test`. Detalhe do payload: [SCOPE-ADDITIONS.md](SCOPE-ADDITIONS.md). Rotação do segredo: §8.

**Verificar a assinatura no recetor** (já ativo desde 05/12; conferido a 07/12):
* `X-Hub-Signature-256` = `sha256=` + hex(HMAC-SHA256(segredo, corpo cru)) — padrão GitHub;
* `X-WA-MCP-Signature` = `sha256=` + hex(HMAC-SHA256(segredo, "<X-WA-MCP-Timestamp>.<corpo cru>")); rejeitar se o timestamp tiver mais de ~5 min (anti-repetição);
* comparar sempre em tempo constante; o segredo é o conteúdo de `secrets/webhook_secret` (o mesmo que o recetor guarda).
O `webhook test` usa o mesmo caminho e cabeçalhos.

**Optional `X-Webhook-Signature` header** (Stripe-style `t=<unix>,v1=<hex>`), for receivers that expect that format: set `WA_MCP_WEBHOOK_STRIPE_SIGNATURE=true` in `.env`, recreate the service (`docker compose up -d wa-mcp`) and check with `webhook test`. Off by default; the other headers stay the same. Format and verification: [SCOPE-ADDITIONS.md](SCOPE-ADDITIONS.md) §1.

## 7. Disco cheio

* **Dock (média, bruto, backups):** ≥ 90 % alerta; ≥ 95 % os downloads de média **param sozinhos** (os jobs ficam em fila; o texto continua a ser arquivado; retoma abaixo de 93 %). Limiar: `WA_MCP_MEDIA_PAUSE_PCT` (50–99, por defeito 95).
  Libertar: apagar as cópias antigas listadas no relatório (decisão do dono); reduzir retenção (`backup.sh` → `RET`); mover as gravações do print-kombat. **Não** correr `docker prune` sem ver o que apaga.
* **Volume `wa_db` (interno):** ≥ 90 % alerta, ≥ 97 % crítico: `docker system df`, imagens/caches de build antigos (`docker builder prune`) — o agente faz as limpezas aprovadas.
* O backup falha de forma segura sem espaço (alerta `backup_failed`); nunca escreve no disco interno por engano (usa `--mount`, que não cria pastas).

## 8. Rotação de chaves e segredos

Segredos: ficheiros 600 em `~/wa-mcp/secrets/`. **Nunca** em chat, e-mail, repositório ou logs; só se comunica o caminho.

| Segredo | Quando rodar | Como | Efeito / reinício |
|---|---|---|---|
| **Chave do agente** (`client_api_key`) | 90 dias (expira; `warnings: api_key_expiring_soon` 14 dias antes) ou suspeita de fuga | `docker compose exec -T wa-mcp /wa-mcp key rotate <key_id> > secrets/client_api_key.new && chmod 600 secrets/client_api_key.new`; o agente passa a usar o ficheiro novo; confirmar com `get_connection_status`; `mv` por cima do antigo. A antiga vale mais **7 dias** (sobreposição) ou revoga-se já: `key revoke <key_id> "motivo"` (efeito imediato, invalida também os URLs assinados dela) | sem reinício |
| **Fuga da chave** | já | `key revoke <id>` + `killswitch on read_only` + `audit` + criar nova (`key create --name agent-prod`) | sem reinício |
| **admin_api_key** | 12 meses ou suspeita | `openssl rand -hex 32 \| tr -d '\n' > secrets/admin_api_key && chmod 600 secrets/admin_api_key`; `docker compose up -d wa-mcp` | reinício; o browser refaz o login em `/pair`; `alerts-notify.sh` lê o ficheiro novo sozinho |
| **webhook_secret** | 12 meses ou fuga | `openssl rand -base64 48 \| tr -d '\n' > secrets/webhook_secret && chmod 600 …`; dar à o agente o caminho; ela atualiza o recetor; `docker compose up -d wa-mcp` | reinício (entregas pendentes ficam na fila e repetem) — agrupar com outro reinício |
| **url_signing_key** | 12 meses ou fuga | mesmo processo, ficheiro `secrets/url_signing_key` | reinício; URLs assinados em circulação (≤ 15 min) deixam de valer |
| **api_key_pepper** | só se vazar (invalida **todas** as chaves) | novo ficheiro, reinício, **recriar** todas as chaves (`key create`) e entregá-las | reinício + o agente fica sem acesso até receber a nova |
| **cf_tunnel_token** | fuga | Cloudflare → Zero Trust → Tunnels → rodar token; escrever em `secrets/cf_tunnel_token`; `docker compose up -d cloudflared` | só reinicia o túnel (wa-mcp não) |
| **restic_password** | fuga ou 24 meses | `openssl rand -base64 36 \| tr -d '\n' > secrets/restic_password.new && chmod 600 …`; `NEWPW=secrets/restic_password.new deploy/scripts/restic.sh key add --new-password-file /run/new_password`; `mv secrets/restic_password secrets/restic_password.old && mv secrets/restic_password.new secrets/restic_password`; confirmar `deploy/scripts/restic.sh snapshots`; `restic.sh key list` e `restic.sh key remove <id da chave antiga, a que não tem *>`; guardar a nova no cofre/papel e só então apagar `.old` | sem reinício |
| **Sessão do WhatsApp** | suspeita | terminar sessão no telemóvel e reparear (§5) | `logged_out` → halt |
| **Cloudflare Access** (opcional, v1.1) | — | não ativado; ver README | — |

## 9. Atualizar o whatsmeow / a app

1. Branch/bump: `go get go.mau.fi/whatsmeow@latest && go mod tidy`, `go vet ./... && go test -race ./...`, `govulncheck ./...`.
2. `git pull && docker compose build wa-mcp` (a imagem anterior fica `wa-mcp:dev` até ao próximo build — para voltar atrás: `git checkout <commit> && docker compose build && deploy/scripts/up.sh`).
3. Fazer um `backup.sh full` **antes** de reiniciar; `deploy/scripts/up.sh` (um reinício); `status`; `deploy/scripts/e2e-read.py`; se tudo bem, `e2e-send.py` (só self-chat).
4. `client_outdated`: o kill switch fica `read_only` até haver versão nova e `killswitch off`.

## 10. Arranque depois de um reinício (decisões do dono, 05/12/2026)

Aplicado. Não se mexeu em energia, FileVault, TCC, auto-login, nem em nada que exigisse sudo.

1. **Docker Desktop no login.** `AutoStart: true` em `~/Library/Group Containers/group.com.docker/settings-store.json` (Settings → General → *Start Docker Desktop when you sign in*). O login item oficial do Docker só fica registado na próxima abertura da app; entretanto o LaunchAgent `local.wa-mcp-up` faz `open -a Docker` se o motor ainda não responder. Script: `deploy/scripts/enable-docker-autostart.sh`.
2. **Montagem do Dock.** O Dock é um SSD USB externo (APFS, ~500 GB, *Fixed* / não amovível, sem FileVault próprio). Não há `/etc/fstab` nem flag `noauto`: o macOS monta volumes externos fixos automaticamente quando o disco está ligado. Nada foi forçado (isso exigiria sudo). Com FileVault no disco interno, os LaunchAgents e o Docker **só arrancam depois do login** — o dono tem de iniciar sessão; auto-login **não** foi ligado (enfraqueceria o FileVault).
3. **Contentores e guarda do Dock.** Os três serviços já tinham `restart: unless-stopped`. Os binds usam `create_host_path: false` (se o Dock ainda não montou, o Docker não cria pastas no disco interno e o contentor não arranca). O LaunchAgent `local.wa-mcp-up` (login + a cada 2 min) espera pelo sentinela em `$DATA_DIR/control/.wa-mcp-volume` e só então chama `deploy/scripts/up.sh`. Não reinicia contentores que já estão saudáveis. Instalar: `deploy/scripts/install-launchd.sh install --hourly-files`.
4. **Backups só no Dock.** Sem segundo destino. Risco aceite: uma falha do Dock perde a média viva e o backup dela; o banco vivo fica no disco interno (`wa_db`).
5. **Senha do restic.** O dono guarda-a ele (cofre/papel). O ficheiro `secrets/restic_password` não foi alterado.
6. **Alertas.** Notificações macOS (já existentes, `alerts-notify.sh`) + o agente (watchdog a cargo dela). **Não** foi montado healthchecks.io nem qualquer canal externo.
7. **Cópias antigas.** Apagadas em 05/12/2026, 16:36 BRT (America/Sao_Paulo), depois de confirmar que a produção não as usava (dados vivos em `/Volumes/Dock/wa-mcp-data` + volume `wa-mcp_wa_db`). Mantidos `~/wa.bundle` e a imagem `wa-mcp-whisper:dev`. Lista e tamanhos: docs/STAGE-REPORT-5.md e decisão 58.

Não se reiniciou o Mac para testar o arranque. Não se parou o Docker nem se desmontou o Dock (produziria interrupção). O caminho "já saudável" do `ensure-up.sh` foi verificado em produção (não-op).

## 11. A ligação caiu / a transcrição está lenta

**Ligação (`internal/session`).** O whatsmeow corre com `EnableAutoReconnect=false`: quem reconecta é o supervisor (backoff 2 s → 5 min com jitter, reposto após 10 min estável).

| Evento | O que acontece |
|---|---|
| `Disconnected`, `ConnectFailure` (503 etc.), erro ao ligar | reconecta sozinho com backoff; `offline_10min` (ALTO) se passar de 10 min sem ligação |
| `KeepAliveTimeout` | conta; se os keepalives falharem há > `[session] keepalive_max_fail_s` (120 s) o **watchdog** deita abaixo o socket e reconecta (antes, um socket meio-aberto ficava «online» para sempre) |
| ligado mas **nenhum evento** há > `[session] silence_reconnect_min` (90 min; `-1` desliga) | o watchdog reconecta (alerta `connection_watchdog`, AVISO, que se resolve sozinho após 10 min estável) |
| `LoggedOut`, `ConnectFailure` de logout | **não** reconecta: kill switch `halt`, estado `logged_out`, alerta CRÍTICO `session_ended`; reparear (§5) |
| `StreamReplaced` | não reconecta (nunca duas instâncias): alerta CRÍTICO; verificar quem mais usa a sessão e reiniciar o serviço |
| `TemporaryBan` | pára até ao fim do banimento, mas o kill switch `halt` automático mantém-se: depois, `killswitch off` à mão |
| `ClientOutdated` | kill switch `read_only` + alerta; atualizar o whatsmeow (§9) |

Diagnóstico: `connlog` (acima). `watchdog_reconnect` no histórico = o watchdog atuou (o detalhe diz porquê); se se repetir, ver rede/Docker do Mac (suspensão, Wi-Fi).

**Transcrição (`internal/transcribe`).** Fila com prioridade (`transcription_jobs.priority`): 0 = tempo real (mensagem com < 30 min na ingestão), 1 = pedido por `get_transcription`, 2 = backfill (mensagem antiga entregue tarde, p.ex. depois de uma queda). Serve 0 → 1 → 2; a cada 4 trabalhos seguidos de prioridade 0 dá uma vaga ao 1/2 (sem starvation); no backfill, as mensagens mais recentes primeiro. Cada pedido ao whisper tem um limite proporcional à duração do áudio (2 min + 2 s por segundo de áudio, mínimo 5 min, teto 60 min; 20 min sem duração conhecida — folga para o large-v3 em CPU dentro da VM Docker). Todo áudio/PTT **novo** (recebido ou enviado) entra automaticamente na prioridade 0 assim que a média termina de baixar. O history sync por si não cria jobs: o backlog dos últimos 60 dias já baixados corre-se uma vez com `transcribe-backlog --days 60 --ready-only` (nunca pede redownload nem reenvio ao telemóvel; ignora expired/failed/not_available; é idempotente). Os jobs persistem na tabela e retomam depois de um reinício. Concorrência 1 ( `[transcribe] concurrency` / `WA_MCP_TRANSCRIBE_CONCURRENCY` ); o contentor whisper (whisper.cpp **large-v3 q5_0**, `mem_limit: 4g`) usa `WHISPER_THREADS` (omissão 4, para deixar folga num Mac de 10 núcleos). **Provedor principal: whisper local por omissão** (`[transcribe] primary` / `WA_MCP_TRANSCRIBE_PRIMARY`; ver §11.1). **Nenhum ficheiro de áudio é apagado** — não há GC de média. Nas ferramentas de leitura, `has_transcription` e `media.duration_s` ficam nos metadados e o texto em `untrusted_content` leva o prefixo `[áudio M:SS]`; a FTS indexa o texto sem prefixo. `get_connection_status` → `archive.pending_transcriptions_live` e `archive.oldest_pending_live_transcription_age_s` mostram se há áudio em tempo real à espera.

### 11.1 Provedor principal da transcrição (whisper local por omissão; Gemini opcional com fallback)

**Por omissão o provedor principal é o whisper.cpp local** (`large-v3 q5_0`, rede interna sem Internet): `[transcribe] primary = "whisper"` no `config.toml`, sobreposto por `WA_MCP_TRANSCRIBE_PRIMARY` (o compose passa `whisper` se não estiver no `.env`). Com `primary = whisper` **nenhum áudio vai ao Gemini, mesmo com `GEMINI_API_KEY` definida** (o log de arranque avisa que a chave está a ser ignorada, sem a mostrar). Valor inválido (ex.: `gemni`) não impede o arranque: fica whisper e sai um `WARN` (sem o valor). O Gemini só é usado com **`primary = gemini` E `GEMINI_API_KEY`**; `primary = gemini` sem chave → whisper com `WARN`.

Com `primary = gemini` e `GEMINI_API_KEY` definida, o worker transcreve primeiro pelo **Gemini Transcribe** (`gemini-transcribe-1`, Gemini API REST, áudio inline, modo sempre `verbatim`) e, se a chamada falhar (rede, timeout, HTTP ≠ 200 incluindo 429/5xx, JSON inválido, texto vazio), **o mesmo job** transcreve pelo whisper local. Só se o whisper também falhar entra a retentativa normal. Sem chave (ou com `primary = whisper`), só whisper, sem avisos por áudio. Áudios > 15 MB vão direto ao whisper (limite do envio inline).

**Ativar o Gemini como principal** (um único reinício):

1. No `.env` de runtime do deploy (fora do git; nunca no `.env.example` nem no repositório), acrescentar:
   ```
   WA_MCP_TRANSCRIBE_PRIMARY=gemini
   GEMINI_API_KEY=<chave>
   WA_MCP_GEMINI_CUSTOM_VOCABULARY=Acme,Zentrix,Foobar   # termos do domínio (csv, máx. 1000); exemplo fictício
   ```
   Opcionais (vazio = omissão): `WA_MCP_GEMINI_TRANSCRIBE_MODEL` (`gemini-transcribe-1`), `WA_MCP_GEMINI_LANGUAGE_CODES` (csv, `pt-BR`; `auto` = deteção automática), `WA_MCP_GEMINI_DIARIZATION` (`true`: com 2+ vozes o texto vem em linhas `Falante 1: …` / `Falante 2: …`; só em áudios até 15 min), `WA_MCP_GEMINI_TIMEOUT` (segundos ou duração Go, `300`). Os mesmos campos (menos a chave) existem em `[transcribe.gemini]` no `config.toml`.
2. `deploy/scripts/up.sh --no-deps wa-mcp` (recria só o `wa-mcp`; o whisper continua a correr como fallback).

**Verificar:**

- Log de arranque: `docker compose logs wa-mcp | grep 'transcrição: provedor'` → `provedor gemini (fallback whisper.cpp)` com o modelo, línguas e **número** de termos do vocabulário (nunca a chave nem os termos). Omissão: `provedor whisper.cpp` (com `primary=whisper` e chave definida: `provedor whisper.cpp (GEMINI_API_KEY definida mas ignorada: primary=whisper; …)`; com `primary=gemini` sem chave: `WARN … GEMINI_API_KEY vazia; Gemini desligado`).
- Por áudio: `docker compose exec -T wa-mcp /wa-mcp transcribe-queue` (2.ª tabela: transcrições por engine/modelo/língua, sem conteúdo; equivale a `SELECT engine, model, language, count(*) FROM media_text GROUP BY 1,2,3`) → `gemini | gemini-transcribe-1 | pt-BR` para o que veio do Gemini e `whisper.cpp | ggml-large-v3-q5_0 | pt` para o que veio do whisper (transcrições antigas continuam com `ggml-small-q5_1`; o rótulo vem de `[transcribe] model`). `transcription_jobs.model/language` refletem o provedor realmente usado.
- Fallbacks: linhas `WARN transcrição: provedor principal falhou; a usar whisper` com `reason` genérico (`gemini: http 429`, `gemini: timeout`, `gemini: erro de rede`, `gemini: resposta inválida`, `gemini: texto vazio`). Nunca contêm a chave, o corpo da resposta nem o texto transcrito.

**Desligar (voltar ao whisper como principal):** `WA_MCP_TRANSCRIBE_PRIMARY=whisper` (ou remover a linha: a omissão é whisper) no `.env` de runtime e repetir o passo 2; a `GEMINI_API_KEY` pode ficar (é ignorada). O que já foi transcrito pelo Gemini fica em `media_text` (engine `gemini`) e continua a ser servido por `get_transcription`, pela pesquisa e pelo webhook; a deduplicação por sha256 aceita qualquer engine (um áudio já transcrito não volta a ser enviado a nenhum provedor).

**Privacidade:** só com `primary = gemini` e a chave definida o áudio sai para a Google pela rede `edge` (HTTPS). A chave só vai no cabeçalho `x-goog-api-key` (nunca na URL) e não aparece em logs, erros, `transcription_jobs.error` nem estatísticas.

## 12. Nomes da agenda (contactos)

- Estado: `docker compose exec -T wa-mcp /wa-mcp contacts-stats` (só contagens: com nome de agenda, com LID e PN, nome comercial, só push name, último snapshot, último full sync).
- Os nomes vêm do app state do telemóvel (via whatsmeow) e actualizam-se sozinhos: `events.Contact` em direto (adicionar, renomear, apagar) e um snapshot do armazém de contactos à partida, de 6 em 6 h (se mudou) e 15 s depois de cada evento. Registo: linhas `contactos: sincronizados` (só contagens).
- Se `com nome de agenda` for 0 depois de uns minutos online: o worker pede sozinho um full sync do app state (máx. 1/dia, sem re-emparelhar). Se mesmo assim ficar a 0, o telemóvel principal ainda não partilhou as chaves de sync — abrir o WhatsApp no telemóvel e reiniciar o `wa-mcp` (`deploy/scripts/up.sh --no-deps wa-mcp`).
- Precedência do nome mostrado: agenda > nome comercial > push name. `reprocess` reconstrói tudo a partir do bruto (`other:ContactsSnapshot` / `other:Contact`).
- Nunca editar o `session.db` à mão.


## 13. «Não chegou uma mensagem» (diagnóstico)

1. `docker compose exec -T wa-mcp /wa-mcp connlog` — quedas/reconexões; `offline_sync_completed count=0` = o servidor não tinha nada na fila.
2. `docker compose run --rm --no-deps -T wa-mcp rawstats --hours 24 [--chat JID --minutes 120]` — mensagens por hora (recebidas vs. minhas, origem), eventos brutos por tipo e, por chat, cada evento bruto com «→ mensagem arquivada?» (`msgs=`). Só contagens/horas.
3. `docker compose run --rm --no-deps -T wa-mcp rawdecode [--chat JID --minutes 120]` — classifica os eventos `message` (texto, protocolo, `sender_key_distribution`…) e os nomes dos campos do proto, sem conteúdo. Sem `--chat`: resumo por classe.
4. Evento bruto recebido mas sem mensagem (`msgs=0`) com `sender_key_distribution`: é a perda corrigida na decisão 73; o worker de recuperação pede o histórico ao telemóvel sozinho (ciclo de 12 h, `WA_MCP_HEAL_INTERVAL`; ≤ 5 chats/ciclo, `WA_MCP_HEAL_MAX_CHATS`; no máximo 3 pedidos por mensagem e 3 por chat em 7 dias — decisão 85; logs `recuperação: pedido de histórico` / `recuperação: pedido saltado` e o resumo `recuperação: histórico pedido ao telemóvel`; `wa-mcp heal-stats` mostra quantas ainda faltam). Evento ausente também no bruto: ver `Error decrypting`/`undecryptable` nos logs (`docker compose logs wa-mcp | grep -i decrypt`).

## 14. «search_contacts falhou» / panic nos logs
* Até 07/12/2026: `panic: runtime error: slice bounds out of range` em `mcpserver.fold` com pesquisas de contactos simultâneas
  (transformador x/text partilhado). Corrigido na decisão 76 (`sync.Pool`). Se voltar a aparecer um panic:
  `docker compose logs wa-mcp 2>&1 | grep -n panic`, guardar o stack (sem dados pessoais) e avisar o DevForge.
