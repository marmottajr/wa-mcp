# Decisões e relatório dos spikes

## Decisões finais do dono (05/12/2026, sobrepõem-se à especificação)

| Tema | Spec | Decisão do dono | Onde fica no código |
|---|---|---|---|
| Plataforma | Docker no Mac Mini | Igual; portável (compose + volumes) | `compose.yaml`, `Dockerfile` |
| Exposição | Tunnel + Bearer; Access opcional | Igual; subdomínio aleatório; Access opcional (não ativado) | túnel `wa-mcp`, hostname `wa-<aleatório>.example.com` |
| Período só-leitura | ≥ 7 dias | **Sem** período só-leitura | Etapa 4a quando pronta |
| Confirmação | `confirm_new_recipient` | **Sem** confirmação por envio, nem para contacto novo | não existe passo de confirmação (opção `require_new_recipient_confirm` removida — decisão 64) |
| Limites | opção A | **40/h, 250/dia, 6/min por chat**; 1 destinatário/pedido; auditoria; kill switch | `[send]` |
| TTS / nota de voz | Piper | **Fase 2** — nada de Piper/TTS agora; `send_voice_note_audio` também adiado (ver abaixo) | serviço `piper` removido do compose |
| Grupos | — | Incluídos; history sync + tudo daqui para a frente | — |
| Retenção | Pergunta 4 | Guardar tudo (temporárias, view-once, apagadas) marcado; **status/stories nunca** | `[archive]`, `raw.Excluded` |
| Backup | SSD + R2 | **Só disco do Mac Mini**, sem nuvem | Etapa 5 |
| Acesso do agente | Pergunta 7 | Total, com lista de exclusão pronta (`chats.mcp_denied`) | Etapa 3 |
| macOS | — | FileVault ligado; não mexer em energia/segurança | nada é alterado no host |

## Decisões técnicas (DevForge)

1. **Driver SQLite: `modernc.org/sqlite` em vez de `mattn/go-sqlite3`** (spike b). Evidência:
   `internal/store/sqlite/db_test.go` (DDL completo da spec + FTS5 `unicode61 remove_diacritics 2`:
   "acao" encontra "ação", prefixos e frases) e `internal/wa/whatsmeow/adapter_test.go` (`sqlstore.NewWithDB`
   com dialeto `sqlite`, FKs ligadas, tabelas criadas). Vantagem: binário sem CGO → build multi-arch trivial
   e imagem distroless sem libc. Reavaliar desempenho na Etapa 2 (critério p95 < 150 ms em 500 k mensagens).
2. **SDK MCP: go-sdk v1.9.0**, `Stateless: true`, `JSONResponse: true` (respostas `application/json`, mais
   simples atrás do túnel). Contract test com o cliente go-sdk real sobre `httptest`
   (`internal/httpd/httpd_test.go`). Spike (a) com o cliente real do agente: é o teste E2E pelo URL do túnel.
3. **Autenticação** com o middleware `auth.RequireBearerToken` do go-sdk + verificador próprio (HMAC+pepper) +
   bloqueio de força bruta por IP; `key_id` e escopos chegam às ferramentas por `TokenInfo`.
4. **Migrações:** runner próprio embutido (`schema_migrations`), só para a frente, em vez de `goose`
   (menos dependências; mesmo comportamento).
5. **Reconexão:** `EnableAutoReconnect=false` na biblioteca; o supervisor faz backoff exponencial com jitter
   2 s → 5 min e *reset* após 10 min estável. `SynchronousAck=true`: o ack ao WhatsApp só sai depois de o
   evento estar gravado (sem perdas em `kill -9`). Dedupe em `raw_events` por chave natural
   (tipo|chat|remetente|id) → reentregas não duplicam.
6. **Emparelhamento:** só com janela aberta localmente (`pairing-window`, máx. 1 h). O QR é renovado a cada
   rotação (`pair/qr.png` + `qr.json` com `expires_at`); ao esgotar um ciclo de códigos, reabre outro enquanto
   a janela estiver aberta. Alternativa por código de telefone (`pair-code`). `get_pairing_qr` via MCP
   continua desligado (`allow_remote_pairing=false`).
7. **Perfil do dispositivo:** `PlatformType=DESKTOP`, `RequireFullSync=true`, limites de history sync no máximo
   (3650 dias / 10 GB); nome "wa-mcp (arquivo)". O relatório de quanto histórico chegou é feito
   depois do emparelhamento (critério 5 da Etapa 1).
8. **Etapa 1 sem envio, estruturalmente:** a interface `WAAdapter` não tem métodos de envio de mensagens.
   Única exceção técnica: o pedido de recuperação de app-state (`BuildAppStateRecoveryRequest`) é uma
   *peer message* para o próprio telemóvel (invisível, limitada a 1×/h por coleção), exigida pela spec.
9. **`send_voice_note_audio`** fica também para a fase 2: depende da cadeia ffmpeg→ogg/opus+forma de onda,
   que é a mesma da TTS; adiar tudo junto evita meia-implementação.
10. **Transcrição:** whisper.cpp (`ggml-small-q5_1`, pt) num contentor próprio em rede interna — dentro do
    Docker do Mac não há Metal/GPU; whisper.cpp tem NEON otimizado e não precisa de Python. `medium` fica como
    opção de config se a qualidade do `small` não chegar (≈3× mais lento em CPU). Não se reutiliza o
    contentor `rhasspy/wyoming-whisper` que já existe no Mac Mini, para manter a portabilidade.
11. **Disco:** o Mac Mini tinha 94 % do disco ocupado (≈12 GiB livres) em 05/12/2026 — a média e o
    history sync podem encher o disco. A pausa de média com disco ≥ 95 % é critério da Etapa 2; até lá,
    vigiar.

## Spikes da Etapa 0

| Spike | Resultado |
|---|---|
| (a) go-sdk v1.9.0 com o cliente MCP real do agente | Contract test go-sdk ↔ go-sdk ✅; E2E pelo túnel com `curl` ✅ (initialize negociou `2025-06-18`; tools/list; tools/call). Falta só o agente ligar o cliente dela com a chave. |
| (b) `mattn` vs `modernc` com FTS5 + `sqlstore.NewWithDB` | `modernc` ✅ (ver acima). `mattn` não testado: só seria preciso se `modernc` falhar no desempenho. |
| (c) Piper → ffmpeg → ogg/opus | **Não feito** — TTS adiado para a fase 2 por decisão do dono. |
| (d) SQLite WAL em volume nomeado vs *bind mount* | Regra mantida (volume nomeado); teste de carga comparativo fica para a Etapa 2 (com dados reais). |

12. **Worker catch-all na zona do domínio:** se a zona tiver uma rota `*/*` para um Worker, esta responde ao hostname do túnel em vez de o túnel.
    Criar uma rota **sem script** só para `wa-<aleatório>.example.com/*`, para o tráfego ir direto ao túnel. Se o hostname mudar, repetir a exclusão.
13. **Horas nos ficheiros de emparelhamento** (`qr.json`) em UTC (RFC 3339 com `Z`): a imagem distroless não
    traz tzdata; o fuso de apresentação (`[server] timezone`) entra nas respostas MCP a partir da Etapa 3.

## Registo de 05/12/2026 (tarde) — ligação e disco externo

14. **Bug de ligação após o pareamento (corrigido):** o whatsmeow liga a vida do socket (handler queue,
    keepalive) ao `context` passado a `ConnectContext`. O adaptador passava um contexto com *timeout* e
    cancelava-o logo que `Connect()` devolvia → a fila fechava de imediato, "Disconnected" e o supervisor
    entrava em ciclo de backoff, sem nunca chegar a `connected` (o pareamento em si tinha ficado gravado).
    Agora `Adapter.Connect` usa o contexto do processo; o `ctx` do chamador só limita o tempo de ligar.
15. **Dados no disco externo `/Volumes/Dock`** (APFS, USB, SSD, sem FileVault, `noowners`):
    `DATA_DIR=/Volumes/Dock/wa-mcp-data` (media, raw, snapshots, uploads, pair, control) e repositório de
    backup em `/Volumes/Dock/wa-mcp-backup`. **Os bancos vivos (`archive.db`, `session.db`) continuam no
    volume nomeado `wa_db`** (§1.7: SQLite WAL em *bind mount* macOS/VirtioFS é risco de corrupção); o que
    protege o arquivo é o snapshot consistente diário (`VACUUM INTO`) em `snapshots/` (no Dock) + backup.
16. **Proteção contra disco desmontado (falha fechada):** (a) os binds do compose usam
    `create_host_path: false` → sem disco o Docker não arranca o contentor nem cria pastas no disco interno;
    (b) ficheiro-sentinela `$DATA_DIR/control/.wa-mcp-volume` (ID aleatório = `WA_MCP_VOLUME_ID` do `.env`):
    `wa-mcp run` recusa arrancar (exit 78) sem ele, verifica de 15 em 15 s e termina se desaparecer, e o
    `healthcheck` falha; (c) `deploy/scripts/up.sh` valida antes de `docker compose up`.
17. **Segredos** ficam em `~/wa-mcp/secrets` (disco interno, FileVault, 700/600): o Dock está sem cifra e
    `noowners` (não aplica permissões de dono), por isso não é sítio para segredos.
18. **Spec v1.1:** `status_updates` removida (migração `0003`), `list_status_updates` não existe;
    Cloudflare Access continua **opcional e desligado** (decisão do dono; a v1.1 do documento fala em
    "recomendado" — ver relatório).

## Registo de 05/12/2026 (noite) — Etapa 2 (ingestão, média, 2b transcrição, 2c webhook)

19. **Ingestão determinística a partir do bruto** (`internal/ingest/process`): `raw_events` e lotes de
    history sync são aplicados pela ordem de `received_ts`; os tempos gravados vêm do bruto, por isso
    `wa-mcp reprocess` (sobre uma cópia `VACUUM INTO`, nunca o arquivo vivo) reproduz as tabelas e
    `wa-mcp dump` compara-as (contagem + sha256 por tabela).
20. **Dedupe pela chave natural** `(chat, wa_message_id)` com o remetente canónico; a mesma mensagem ao
    vivo e no histórico funde-se (o placeholder "apagada"/indecifrável é preenchido se o conteúdo chegar).
21. **LID ↔ número:** guarda-se sempre o número quando o mapeamento é conhecido (o meu LID = o meu número).
    Quando chega um mapeamento novo, o chat/remetentes/reações/recibos/participantes do LID são fundidos
    de imediato no número (duplicados eliminados, filhos transferidos).
22. **Mutações fora de ordem** (edição/revoke/reação antes da mensagem) ficam em `pending_mutations`
    (migração `0004`: JSON canónico, sem exigir `raw_event_id`, porque o histórico não o tem) e aplicam-se
    quando a mensagem chega. Texto atual = revisão com o `edited_ts` mais recente; reação mais recente ganha.
    Teste de propriedade: 25 permutações da mesma sequência dão o mesmo estado.
23. **Temporárias, ver-uma-vez e apagadas** são guardadas e marcadas (`ephemeral_seconds`, `is_view_once`,
    `revoked_ts` com o texto original preservado). **Status/stories nunca** (nem `status@broadcast` nem
    lotes `INITIAL_STATUS_V3`).
24. **Transações curtas**: blocos de 100 eventos e lotes de histórico partidos em ~500 mensagens por
    transação, para o bruto ao vivo nunca ficar à espera do escritor; a gravação do bruto tem retry em
    `SQLITE_BUSY`.
25. **Média** (`internal/media`): CAS `media/ab/cd/<sha256>.<ext>` no Dock, tmp→fsync→rename, sha256
    verificado, tipo real por *sniffing*; prioridade ao vivo (1) > histórico < 90 dias (5) > antigo (8);
    403/404/410 → *media retry* ao telemóvel (uma vez, só média com ≤ 7 dias — `WA_MCP_MEDIA_RETRY_MAX_AGE_DAYS` — e no máximo 1 pedido / 2 min; 24 h sem resposta → `expired`). **Pausa automática
    com o disco a ≥ 95%** (`WA_MCP_MEDIA_PAUSE_PCT`), retoma abaixo de 93%; o texto continua a entrar;
    alerta e `media_paused_disk_full` no `get_connection_status`.
26. **Transcrição (2b)**: serviço `whisper` (whisper.cpp v1.9.6 compilado no Mac, modelo small q5_1 com
    sha256 verificado, `-l pt --convert`), rede interna sem Internet. Só áudios **recebidos** ao vivo/offline
    (o histórico fica para pedido explícito na Etapa 3); dedupe por sha256 em `media_text`; entra no FTS.
    Áudios > 30 min são `skipped`.
27. **Webhook (2c)**: outbox transacional (mesma transação da mensagem), POST assinado
    `X-WA-MCP-Signature: sha256=HMAC(segredo, "<ts>.<corpo>")` + `X-WA-MCP-Timestamp` + `X-WA-MCP-Delivery`,
    backoff exponencial, 4xx (exceto 408/429) = falha definitiva. **Desligado enquanto `WA_MCP_WEBHOOK_URL`
    estiver vazio** (nada é enfileirado). Segredo em `secrets/webhook_secret` (600). Sem webhooks durante
    reprocessamento nem para o histórico. Chats `mcp_denied` e `from_me` (por defeito) excluídos.
28. **Anti prompt-injection na ingestão**: nenhuma decisão depende do texto (só tipo, JIDs, flags); testes
    com mensagens "de comando" (incluindo self-chat) verificam que nada acontece além de as guardar e que o
    webhook só tem conteúdo dentro de `untrusted_content`.
29. **Metadados de grupos** pedidos ao servidor a ritmo baixo (1 pedido / 5 s, refresh semanal) e gravados
    como bruto `other:GroupMeta` (reprocessável sem rede).
30. **Notificações "a sincronizar" no telemóvel (05/12, 14:15 BRT):** o serviço não repete pedidos de
    history sync (RequireFullSync só vai no pareamento; nenhum código pede histórico/app state por ligação).
    As notificações vieram da sincronização completa inicial (12:48→13:40 BRT, 119 lotes) interrompida e
    retomada a cada reinício/teste meu (13:06–13:26) e das reconexões dos deploys. Para reduzir pedidos ao
    telemóvel, o *media retry* passou a 7 dias / 1 pedido por 2 min. Ver `SYNC_NOTIF.txt` no relatório.

## Registo de 05/12/2026 (fim da tarde) — fecho da Etapa 2 e Etapa 3

31. **Média antiga:** o *media retry* automático fica em ≤ 7 dias; `redownload_media` (pedido explícito, prioridade 0)
    ignora esse limite (30/h). Cobertura dos 90 dias (30,8 %) aguarda decisão do dono (STAGE-REPORT-2).
32. **Transcrição a pedido:** `get_transcription` enfileira áudios ainda sem transcrição (incluindo histórico), 60/h,
    `wait_seconds` ≤ 60. A automática continua só para áudios recebidos ao vivo/offline.
33. **`request_history_backfill` desligado** salvo `WA_MCP_BACKFILL_ENABLED=true` (gera atividade no telemóvel); 1/min, 20/dia.
34. **Lista de exclusão por CLI:** `wa-mcp chat deny|allow|denied`, efeito imediato (as consultas leem `mcp_denied` a cada pedido).
35. **Contrato de leitura:** `notice` no topo e `untrusted_content` por item com todo o texto livre; refs `m_<id>`;
    cursores opacos (24 h); datas sem fuso são rejeitadas (`invalid_argument`).
36. **Reprocess** corre num contentor à parte e escreve no volume `wa_db` (não no *bind mount* de snapshots, lento no
    macOS); `ResetDerived` com `foreign_keys=OFF` na cópia. Nota: `messages.quoted_message_id` sem índice (fusões raras).
37. **Logs:** saída do whatsmeow sempre redigida (texto entre aspas e números longos) e nível WARN; `query` redigida em `tool_calls`.
38. **Schemas estáveis:** golden test + `docs/MCP-TOOLS.md` gerado (`UPDATE_GOLDEN=1`).

## Registo de 05/12/2026 (noite) — Etapa 4 (envio com guardas)

39. **Média antiga — opção a) do dono:** sem campanha de recuperação; `redownload_media` só a pedido (30/h).
40. **Pipeline de envio único e serializado** (`internal/send.Service.Execute`, mutex): kill switch → envio ligado →
    validação do destinatário (JID/E.164; nunca nome; status/broadcast/newsletter e `send_blocked` → `recipient_not_allowed`;
    `mcp_denied` → `chat_denied`; grupo desconhecido → `not_found`) → idempotência (`client_request_id` + sha do pedido)
    → quota de contactos novos (5/dia, 15/semana, sem confirmação) → limites → anti-repetição → dry-run → ligação →
    auditoria `pending` + outbox → intervalo mínimo 3 s + 0–2 s → nova verificação do kill switch → envio → `sent|failed`.
41. **Limites (janelas deslizantes sobre `send_audit`, só `outcome='sent'` não isentos):** global 40/h e 250/dia; por chat
    6/min e 60/h; voz 10/h, média 20/h, reações 30/h, edições 20/h; `mark_as_read` 60/h à parte (não conta no global).
    Reações e edições contam no global, não no limite por chat.
42. **Isenções:** só o self-chat (PN/LID próprios) e `WA_MCP_SEND_EXEMPT_CHATS` (vazia até o agente dar o JID do grupo
    "resumos"). Isentos continuam auditados (`limit_exempt=self_chat|allowlist`) e sujeitos ao kill switch,
    à validação e à idempotência; não gastam quota de contactos novos.
43. **Kill switch automático (read_only):** 3 falhas seguidas (quais contam: decisão 89); > 2× o limite horário em tentativas em 10 min; ≥ 10
    bloqueios de contacto novo/h (≥ 5/h só alerta). `halt` fecha o socket já (`Supervisor.Kick`) e não reconecta até
    `wa-mcp killswitch off` (só CLI). Arranque: `Recover()` marca envios interrompidos como `failed` — nunca reenvia.
44. **Repetição do mesmo `client_request_id`:** devolve o resultado anterior (`duplicate:true`) sem nova linha de auditoria;
    com conteúdo diferente → `duplicate_request`. Dry-run e erros de validação não escrevem auditoria.
45. **Sem pré-visualização de links** (o servidor nunca vai buscar URLs de terceiros) e **sem indicador "a escrever"**.
46. **URLs de origem (`send_media` source.url):** só https, ≤ 3 redirecionamentos https, IP verificado no *dial*
    (privados/loopback/link-local/CGNAT/multicast recusados), ≤ 25 MB. Uploads: PUT ou multipart, O_EXCL, sha opcional
    verificado, MIME confirmado por *sniffing* (415 se não bater), apagados 1 h depois de usados/expirados.
47. **Média enviada:** imagens recodificadas (remove EXIF; webp→jpeg), miniatura ≤ 320 px; vídeo via ffprobe/ffmpeg
    (copia se já for h264/aac, senão transcodifica); nota de voz → ogg/opus mono 48 kHz 32 kbps, validada com ffprobe,
    ≤ 15 min e ≤ 16 MB, forma de onda de 64 pontos. ffmpeg/ffprobe estáticos (`mwader/static-ffmpeg:7.1`) na imagem distroless.
48. **Mensagens enviadas entram no arquivo** pelo mesmo caminho do bruto (`raw_events`, `sent_via=wa-mcp`, `source='sent'`),
    determinístico no *reprocess*; a média enviada vai para o CAS (`media_files`).
49. **`edit_message`:** só texto próprio, ≤ 15 min (`details.rule` `only_own_text` / `edit_window_15min`).
    `reply_to_message`: a citação tem de ser do mesmo chat. `mark_as_read`: por defeito até à última recebida (≤ 7 dias).

## Registo de 05/12/2026 (noite) — Etapa 5 (operação e endurecimento)

50. **Backup = `wa-mcp snapshot` + restic em contentor.** O banco nunca é copiado vivo: `VACUUM INTO` → `integrity_check` → contagens por tabela →
    zstd → manifesto (sha256, contagens, `events_feed` max seq) em `$DATA_DIR/snapshots/` (14 mais recentes; só `archive-*.db.zst`). O restic
    (`restic/restic:0.20.0`, sem rede, `--mount` para nunca criar pastas no disco interno) copia snapshots + `config.toml` (tag `db`) e média + bruto
    (tag `files`) para `/Volumes/Dock/wa-mcp-backup/restic-repo`. Fora do backup: `session.db`, `secrets/`, `uploads/`, `pair/`, `control/`.
    O restic corre em Docker (e não via Homebrew) porque o Docker já é obrigatório, já tem acesso ao Dock e o launchd não precisa de ler `/Volumes/Dock`.
51. **Retenção:** tag `db` 7 diários/8 semanais/24 mensais/5 anuais; `files` + 24 horários; `forget --prune` em cada execução; `restic check
    --read-data-subset=5%` no dia 1. Agendamento: LaunchAgents do utilizador (`gui/<uid>`): diário 04:00, média de hora a hora (:17, ≈ 3 s), drill mensal (dia 2, 05:30; a spec dizia trimestral, é barato), vigilante 5 min.
52. **Restore drill completo e isolado** (`restore-drill.sh`): restaura tudo do restic para uma pasta temporária no Dock, repõe o banco num volume Docker
    novo num contentor sem rede e verifica integridade, sha256, contagem de TODAS as tabelas, FTS5, `events_feed`, 200 hashes de média, contagem de ficheiros e `migrate`.
    `restore.sh` (real) nunca apaga: move o `archive.db` antigo para `replaced-<data>` e repõe só a média em falta (`--overwrite never`).
53. **Alertas sem canal externo (por agora):** tabela `alerts` (um aberto por código, persiste entre reinícios) + `control/alerts.jsonl` + log, expostos em
    `get_connection_status` (`alerts`, `warnings: alert_<código>`, `disk`, `backup`) e `get_archive_stats`. Monitor de 60 s no serviço (offline > 10 min,
    kill switch, disco, backup atrasado/falhado, drill falhado, telemóvel sem eventos 10 dias, webhook). No Mac, vigilante `alerts-notify.sh` (5 min) com
    notificação macOS e deteção de "serviço sem resposta". Textos fixos: nunca conteúdo de mensagens. O agente (watchdog, a cargo dela) lê o estado e avisa o
    o dono. Healthchecks.io / qualquer destino externo: **não montado** (decisão de 05/12/2026).
54. **Pausa de média por disco** (já existia na Etapa 2) ganhou alerta persistente e teste do ciclo: ≥ 95 % pausa (jobs ficam em fila, texto continua), retoma < 93 %; `WA_MCP_MEDIA_PAUSE_PCT`.
55. **Índice `ix_msg_quoted_id`** (migração 0006) — fecha o pendente de `messages.quoted_message_id` sem índice.
56. **Registo de execuções** em `backup_runs` via `wa-mcp backup-report` (os scripts reportam por `docker compose exec`); o alerta `backup_stale` conta 30 h desde o último `db` ok
    (graça de 30 h desde o arranque se nunca houve backup).
57. **Docker Desktop auto-start e montagem automática do Dock: NÃO ativados** na Etapa 5 (restrição de então). **Superado pela decisão 59** (05/12/2026, noite).

## Registo de 05/12/2026 (noite) — decisões do dono após a Etapa 5

58. **Cópias antigas apagadas** (16:36 BRT, America/Sao_Paulo), depois de `docker inspect` / mounts confirmarem que a produção não as usava
    (dados vivos: volume `wa-mcp_wa_db` no disco interno, média/bruto/snapshots em `/Volumes/Dock/wa-mcp-data`; `~/wa-mcp-data` era outro dispositivo/inode).
    Removido: `~/wa-mcp-data` (23 MB), `~/wa-mcp-premigration` (28 MB, tinha `session.db`), `~/wa-mcp-prestage2` (82 MB, tinha `session.db`),
    `~/wa-mcp-config.toml.pre-stage4` (4 KB), `~/wa-mcp-env.pre-migration.bak` (4 KB), cinco `~/wa-reprocess-20261205-*.log` e `~/wa-reprocess.ts` (4 KB cada),
    volume Docker vazio `guardtest_wa_db` (0 B). **Mantidos:** `~/wa.bundle` e a imagem `wa-mcp-whisper:dev` (~1,09 GB, em uso). Produção continuou saudável.
59. **Arranque automático no login, sem sudo nem alteração de segurança.** `AutoStart: true` no `settings-store.json` do Docker Desktop (utilizador);
    LaunchAgent `local.wa-mcp-up` (`ensure-up.sh`, RunAtLoad + cada 2 min) faz `open -a Docker` se o motor não responder, espera pelo sentinela do Dock
    e chama `up.sh` só se o `wa-mcp` ainda não estiver saudável. Os três serviços já tinham `restart: unless-stopped`. O Dock (SSD USB externo, APFS, *Fixed*,
    sem `fstab`/`noauto`) já monta sozinho quando está ligado; nada foi forçado (exigiria sudo). Auto-login, FileVault, TCC e energia: intocados.
    Não se reiniciou o Mac nem se desmontou o Dock / parou o Docker para ensaiar o arranque a frio (interrompia a produção).
60. **Backups só no Dock** — a pedido do dono; não se acrescentou segundo destino. Risco aceite (média viva e backup da média no mesmo disco físico).
61. **Senha do restic:** o dono guarda-a ele. `secrets/restic_password` não foi alterado.
62. **Alertas:** notificações macOS (já existentes) + o agente (a cargo dela). Healthchecks.io não foi montado.

63. **Webhook de mensagens novas ligado para o agente (Etapa 2c, 05/12/2026).** URL em `WA_MCP_WEBHOOK_URL` (env);
    segredo em `secrets/webhook_secret` (600, 50 bytes, copiado pelo agente; o de bootstrap foi substituído).
    Assinatura adicional `X-Hub-Signature-256` (HMAC do corpo cru, padrão GitHub) além dos cabeçalhos `X-WA-MCP-*`.
    Payload inclui `message.muted` (*bool ou null) e `message.archived` (bool). Não se enfileira `from_me`
    (qualquer dispositivo, incluindo envios via MCP). Filtro de tipos e lista de exclusão mantidos.
    Comando `wa-mcp webhook test` entrega um evento sintético `event=test` pelo mesmo caminho do worker.
    Canal: só o agente + notificações macOS; sem healthchecks.

## Ronda de revisão de código (05/12/2026)

64. **Confirmação de envio: removida, não implementada.** Verificação: `send.require_new_recipient_confirm`
    estava só em `config.go`/`config.example.toml`/docs; **nenhum código a lia** (o serviço de envio nunca teve
    passo de confirmação) e a coluna `new_recipients.confirmed_by` só guardava o `key_id` do 1.º envio. Era uma
    proteção aparente. Escolhida a remoção: um fluxo de dois passos com token de uso único devolvido ao *mesmo*
    cliente MCP não protege contra um agente comprometido ou induzido por injeção (ele próprio confirma); só valeria
    com aprovação humana por um canal fora do MCP, o que o dono não quer (envio direto quando ele manda).
    Feito: campo removido; **pedir a opção como `true` faz o arranque falhar** com mensagem clara (`false`/ausente
    continua aceite); migração 0007 renomeia a coluna para `first_sent_by`; docs corrigidos. Proteções reais, e
    documentadas como tal: quota de destinatários novos (5/dia, 15/semana), limites (40/h, 250/dia, 6/min por chat),
    um destinatário por pedido, auditoria, kill switch, e conteúdo recebido nunca dispara ações. Se um dia houver
    confirmação, será um canal humano fora de banda (nova decisão).
65. **Porta de administração com autenticação.** `127.0.0.1:8081` exige `Authorization: Bearer` mesmo em localhost
    (SSRF/outros processos/contentores no mesmo host). Segredo próprio `secrets/admin_api_key` (600, `bootstrap.sh`,
    compose secret → `/run/secrets/admin_api_key`; `admin_key_file`/`WA_MCP_ADMIN_KEY_FILE`), comparação em tempo
    constante (SHA-256 + `ConstantTimeCompare`), nunca logado, falha fechada (503 sem chave). Único endpoint livre:
    `/healthz` (só `ok`, usado pelo HEALTHCHECK do contentor e `ensure-up`). `/pair` no browser: formulário de chave →
    cookie de sessão (HttpOnly, SameSite=Strict, valor = HMAC da chave, nunca a chave). Scripts do anfitrião usam
    `deploy/scripts/lib-admin.sh` (chave por stdin do curl, não em `ps`). `wa-mcp status` (CLI) usa a chave.
66. **Fuso horário configurável.** `[server] timezone` (IANA) em `config.toml`, ou `WA_MCP_TIMEZONE`; por omissão
    **UTC** (documentado); fuso inválido recusa arrancar; tzdata embebido. Nada fixo no código. A instalação
    define o seu fuso no `config.toml`. O `TZ` do compose foi retirado (logs em UTC).
67. **Sem dados pessoais no repositório.** Nomes, telefones, JIDs, e-mails, caminhos de utilizador, hostnames e IDs de
    túnel passaram a placeholders/config; módulo Go `wa-mcp`; rótulos launchd `local.wa-mcp-*` (prefixo configurável
    por `WA_MCP_LAUNCHD_PREFIX`); a chave do cliente dos scripts de e2e é `WA_MCP_API_KEY_FILE` (omissão
    `secrets/client_api_key`). O histórico git **não** foi reescrito; ver relatório.

## Ronda: fila de transcrição e queda de sessão (06/12/2026)

68. **Watchdog da ligação.** Causa: com `EnableAutoReconnect=false` o whatsmeow nunca reinicia a ligação por falha de
    keepalive (`keepalive.go` só o faz se o auto-reconnect estiver ligado) e o supervisor só registava o evento. Um socket
    meio-aberto (suspensão do Mac, queda de Wi-Fi/rede do Docker) ficava `IsConnected()=true`, estado «online», sem
    `offline_10min`. Agora: keepalives sem resposta há > 120 s forçam reconexão (`watchdog_reconnect` no
    `connection_log`, alerta AVISO `connection_watchdog`); e um watchdog de silêncio (nenhum evento há > 90 min) faz o
    mesmo — configurável em `[session]`. O estado `logged_out/banned/...` deixou de ser sobrescrito por «offline» sob
    kill switch `halt`. Mantidos por decisão: LoggedOut/StreamReplaced/TemporaryBan não reconectam (alerta claro, sem
    ciclo). Novo `wa-mcp connlog`.
69. **Fila de transcrição com prioridade.** Antes: FIFO por `next_attempt_ts` (áudios antigos à frente de áudios novos).
    Agora `transcription_jobs.priority` (migração 0008): 0 tempo real, 1 pedido (`get_transcription`), 2 backfill (> 30 min
    entre a hora da mensagem e a ingestão); 1 vaga em cada 5 para os de prioridade inferior; backfill mais recente
    primeiro; limite por pedido ao whisper proporcional à duração. O webhook (`transcription_pending` / `audio_transcribed`)
    não muda. Novo `wa-mcp transcribe-queue` e dois campos aditivos em `get_connection_status.archive`.

70. **Quota de destinatários novos: 5/dia e 15/semana** (06/12/2026, pedido do dono). Antes: 3/dia e
    10/semana (opção A original). Só estes dois valores em `DefaultLimits()`; `same_text_max_recipients_24h`
    continua 2 e os outros limites não mudam. `config.toml` `[send]` não sobrepõe estes campos (`sendLimits`
    só aplica per-chat/global/gap/jitter).

71. **Transcrição automática de todo o áudio/PTT novo (recebido e enviado)** (06/12/2026, pedido do dono).
    Antes só se enfileiravam áudios recebidos (`!from_me`). Agora todos os novos entram na fila com prioridade 0
    assim que a média termina de baixar (a prioridade da decisão 69 aplica-se: live fura o backlog).
    Backlog único: `wa-mcp transcribe-backlog --days 60 --ready-only` — só média já `done` nos últimos 60 dias;
    nunca pede redownload nem reenvio ao telemóvel; ignora expired/failed/not_available; idempotente.
    Exibição: `has_transcription` e `media.duration_s` ficam nos metadados; o texto em `untrusted_content`
    (list/search/contexto/get_transcription) leva o prefixo `[áudio M:SS]`. O texto em `media_text`/FTS não
    leva o prefixo, para a busca continuar a encontrar as palavras. **Nenhum ficheiro de áudio é apagado**
    (não havia GC de média; mantém-se assim). CPU: concorrência 1 (configurável) e whisper com
    `WHISPER_THREADS` 4 por omissão (de 10 núcleos); os jobs persistem e retomam após reinício.


72. **Nomes da agenda do telemóvel (06/12/2026, pedido do dono).** O telemóvel principal sincroniza a agenda aos
    aparelhos ligados no app state `critical_unblock_low`. O whatsmeow guarda-a no seu armazém de contactos **sem emitir
    eventos no full sync**, e só emite `events.Contact` nas alterações seguintes — por isso, até aqui, nenhum contacto
    tinha nome de agenda. Agora: (1) o worker `internal/contacts` lê esse armazém (só leitura, pela API da biblioteca;
    nunca o `session.db` à mão), grava lotes como bruto `other:ContactsSnapshot` (reprocessável sem rede) à partida, de
    6 em 6 h (só se mudou: hash) e 15 s depois de cada `events.Contact` em direto; (2) se a agenda não chegou, pede
    **um** full sync do app state (`FetchAppState(critical_unblock_low, full)`; no máximo 1/dia; sem re-emparelhar);
    (3) fonte `address_book` (é o que a API mostra em `names[].source`; «agenda» = `address_book`); renomear
    substitui o nome antigo, ação vazia/remoção apaga-o; (4) `display_name` = agenda > nome comercial
    (`verified_business`) > push name (os outros nomes ficam em `names`); recalculado a cada alteração e na fusão LID↔PN;
    o FTS (`sender_name`, `chat_name` do DM) é reindexado quando o nome mostrado muda; (5) o nome aplica-se ao LID e ao
    PN (mesma identidade; o snapshot traz o mapeamento da biblioteca e agrega as duas formas — a forma PN vazia nunca
    apaga o nome da forma LID); (6) `chat_name` dos DMs (MCP e webhook) passa a ser o nome da pessoa, e só depois o nome
    que o histórico trouxe para o chat; grupos não mudam. Contratos MCP/webhook sem campos novos nem removidos.
    **Efeito colateral intencional (especificação §guardas, regra 7):** quem está na agenda conta como «destinatário
    conhecido» na quota de destinatários novos. Novo `wa-mcp contacts-stats` (só contagens).

73. **Mensagens de grupo perdidas: evento «só chave» ocupava o lugar do conteúdo** (07/12/2026, caso do dono). Uma
    mensagem de grupo chega como duas cifras com o mesmo id — a distribuição da chave de remetente (SKDM, `pkmsg`) e o
    conteúdo (`skmsg`) — e o whatsmeow emite um evento por cifra. O bruto deduplicava `message` por
    `(chat, remetente, id)` com `INSERT OR IGNORE`: o evento da chave (primeiro) ficava, o do conteúdo era descartado
    como «reentrega». Resultado: a mensagem (recebida ou enviada do telemóvel) nunca chegava ao arquivo, sem erro nem
    aviso. Só acontecia quando a chave vinha junto (primeira mensagem de um remetente/grupo depois de rodar a chave).
    Correção: uma marca do conteúdo da mensagem (hash do protobuf, `Event.DedupeSuffix`) entra na chave natural —
    reentregas do mesmo evento continuam deduplicadas; eventos de conteúdo diferente com o mesmo id são ambos
    guardados e a ingestão funde por id. **Recuperação:** o
    que já se perdeu fica como evento «só chave» sem mensagem; o worker `internal/heal` encontra-o (janela 14 dias) e pede
    **ao telemóvel principal** (nunca a terceiros) o histórico recente desse chat, ancorado na mensagem em falta
    (`BuildHistorySyncRequest`, 1 pedido por chat, ≤ 15 chats por ciclo, 30 s entre pedidos, no arranque e de hora a
    hora). O telemóvel devolve as mensagens ANTERIORES à âncora: usa-se a mensagem arquivada mais recente do chat se for
    posterior à em falta; senão a própria em falta, e a mais recente de um chat só se recupera quando chegar outra depois
    (até 3 tentativas, uma por ciclo). Cada evento é tratado uma vez (estado `heal2:*`). Desligar: `WA_MCP_HEAL_ENABLED=false`. Isto aparece como sincronização no telemóvel; é
    pontual (só há pedidos se houver mensagens em falta). O `silent_1h30m` do watchdog não perdeu nada: reconexões em
    silêncio noturno com `offline_sync_completed count=0` (o servidor não tinha nada na fila). Novos diagnósticos sem
    conteúdo: `wa-mcp rawstats [--chat JID]` e `wa-mcp rawdecode [--chat JID]`.

## Registo de 07/12/2026 — webhook assinado (conferência) e logs mascarados

74. **Webhook de saída: já era assinado; nada mudou no envio nem no recetor.** Conferido no código (`internal/webhook/worker.go`),
    no binário em produção e no estado (`webhook_enabled: true`, `webhook_failed: 0`). Cada POST leva:
    `X-Hub-Signature-256: sha256=<HMAC-SHA256(segredo, corpo cru)>` (padrão GitHub, o que a rotina do agente verifica),
    `X-WA-MCP-Timestamp` + `X-WA-MCP-Signature: sha256=<HMAC-SHA256(segredo, "<timestamp>.<corpo>")>` (permite rejeitar
    repetições por janela de tempo) e `X-WA-MCP-Delivery` (idempotência). Segredo em `secrets/webhook_secret` (600), mínimo
    32 bytes imposto no arranque. Único recetor configurado: a rotina do agente acionada por webhook (URL em
    `WA_MCP_WEBHOOK_URL`). Não foi gerado segredo novo nem é preciso alterar a rotina.
75. **Logs mascarados (pedido do dono, 07/12/2026).** Novo pacote `internal/logredact`, aplicado:
    * ao `slog` do processo (handler JSON em stdout, e `slog.Default()` definido logo no `main`, o que cobre os fallbacks
      dos workers e o CLI), incluindo atributos, erros e grupos; atributos de texto livre (`text`, `caption`, `query`,
      `push_name`…) são sempre substituídos;
    * à saída da biblioteca whatsmeow (o embrulho `RedactingLogger` passa a usar a mesma lógica);
    * às mensagens de erro do CLI (`die`).
    Regras: números/JIDs ficam só com os 4 últimos dígitos (`…1234@s.whatsapp.net`, dispositivo e servidor mantidos);
    ids de mensagem do WhatsApp (hex 16–32) idem (`…C7D8`); texto entre aspas, conteúdo de elementos XML e nomes em frases
    conhecidas do whatsmeow (`push name … for`, `… changed from … to …`) viram `[texto len=N h=xxxxxxxx]` (N = caracteres,
    h = 8 hex do sha256, para correlacionar sem revelar). Horas, datas, contagens, códigos HTTP e sha256 não mudam.
    Antes, os ids de mensagem hex e os nomes sem aspas passavam; os JIDs já eram mascarados. Testes com dados sintéticos em
    `internal/logredact`.

76. **Correção: panic em `search_contacts` com pedidos simultâneos (07/12/2026, aprovado pelo dono).** O `fold`
    (minúsculas sem acentos, `internal/mcpserver/readutil.go`) usava um único transformador `transform.Chain` global.
    Os transformadores de `golang.org/x/text` guardam estado e não são seguros para uso concorrente; com vários pedidos MCP
    ao mesmo tempo o estado corrompia-se e havia panic `slice bounds out of range` (2 vezes a 07/12; o servidor HTTP
    recupera o panic, o serviço não caiu, mas o pedido falhava). Correção: `sync.Pool` de transformadores — cada chamada
    usa um transformador exclusivo e devolve-o no fim (`transform.String` faz `Reset()`). Teste concorrente com `-race`
    (`fold_concurrent_test.go`): reproduz o panic antes e passa depois.

## Registo de 09/12/2026 — gestão de grupos (escopo `groups`)

Motivo: um agente não conseguiu adicionar uma pessoa a um grupo onde o dono é admin (só havia `get_group_info` e
`list_groups`, de leitura). Ferramentas novas: `group_add_participants`, `group_remove_participants`,
`group_promote_admins`, `group_demote_admins`, `group_get_invite_link`, `group_reset_invite_link`, `group_create`,
`group_set_name`, `group_set_description`. Detalhe de parâmetros/saída/erros: [MCP-TOOLS.md](MCP-TOOLS.md) (secção manual).

77. **Escopo novo `groups` (não reutilizar `send`).** Remover pessoas, despromover admins, revogar/expor o link de convite
    e criar grupos são poderes de natureza diferente de enviar uma mensagem e com consequências sociais maiores e menos
    reversíveis (uma pessoa removida não volta sozinha; um link exposto deixa entrar qualquer pessoa). Todas as chaves
    atuais dos agentes têm `send`: reutilizá-lo daria estes poderes **em silêncio** a todas, sem decisão do dono. O custo
    do escopo novo é baixo: `wa-mcp key scopes <key_id> add groups` acrescenta-o a uma chave existente **sem trocar o
    token** (efeito imediato; `Verify` lê sempre o banco), por isso o deploy não precisa de redistribuir segredos.
    `key create` continua com `read media send admin_read` por omissão (o `groups` é sempre explícito); `key rotate`
    copia os escopos. As ferramentas de grupo não exigem também `send`, mas passam pelas mesmas guardas do envio e
    respeitam `send.enabled` (desligar o envio desliga também a gestão de grupos).
78. **Mesma infraestrutura do envio** (`send.GroupService` usa o `send.Service`): mesmo mutex/fila serializada com
    intervalo mínimo + jitter (as operações de grupo e as mensagens não correm em paralelo), mesmo kill switch (qualquer
    estado ≠ `off` — `read_only`, `halt` ou sentinela `KILL` — bloqueia, também em `dry_run`, com `details.state`; é
    verificado de novo imediatamente antes da chamada), mesma auditoria (`send_audit`, `recipient_kind='group'`,
    `content_kind group_*`), mesmo outbox e o mesmo espaço de `client_request_id` (repetir → resultado anterior com
    `duplicate:true`; mesmo id com outros parâmetros, ou usado antes num envio → `duplicate_request`; o hash do pedido
    usa os participantes normalizados e ordenados, por isso reordenar ou trocar E.164 por JID é a mesma intenção), mesmo
    `Recover()` no arranque (operações a meio ficam `failed: interrupted`, nunca repetidas). Migração 0009: colunas
    `participants`, `participants_new`, `targets` em `send_audit` e `result_json` em `outbox` (resultado por participante
    para as repetições idempotentes). Auto kill switch: só falhas de transporte/servidor (timeout, erro do servidor,
    sem ligação) contam para as "3 falhas seguidas"; recusas semânticas do WhatsApp (sem permissão, grupo inexistente,
    406) não, para não parar os envios de mensagens por um erro de permissões num grupo. O detetor de rajadas conta tudo.
79. **Limites próprios, separados da quota de mensagens** (`[groups]` no config; janelas deslizantes sobre `send_audit`):
    20 operações/h e 60/dia (exceto consultar o link), 30 participantes/h e 100/dia (soma dos participantes pedidos),
    **10 participantes desconhecidos do arquivo por dia** (adicionar estranhos a grupos é um sinal clássico de spam para o
    WhatsApp — o equivalente da quota de destinatários novos), 10 consultas/revogações de link por hora, 3 grupos
    criados/dia, no máximo 20 participantes por chamada (configurável, 1–50). As operações de grupo **não** contam para
    `global_per_hour/day` das mensagens (condição `globalCond` em `send.Service`) e as isenções (self-chat/allowlist) não
    se lhes aplicam. Padrões conservadores; `groups.enabled=true` por omissão porque nenhuma chave tem o escopo `groups`
    até o dono o dar.
80. **Lista de exclusão:** grupo com `mcp_denied` não pode ser gerido (`chat_denied`), tal como já não pode ser lido.
    **Participante** com `mcp_denied` (por número ou pelo LID mapeado) → `chat_denied` (`rule=participant_denied`) em
    qualquer ação — adicionar, remover, promover ou despromover alguém que o dono escondeu do agente é agir sobre essa
    pessoa. `send_blocked` impede adicioná-la. Na `get_audit_log`, JIDs excluídos em `targets` aparecem como `[excluído]`.
    Só grupos do tipo `group` conhecidos do arquivo (comunidades e grupos de avisos ficam de fora nesta versão).
81. **Validação e verificação de admin.** `group_jid` tem de ser `@g.us`; participantes só por JID (`@s.whatsapp.net`,
    `@lid`) ou E.164, nunca nomes; deduplicados; o próprio número é recusado em todas as ações (adicionar não faz
    sentido, remover-se = sair do grupo, despromover-se perde o admin, no `create` o servidor junta o dono sozinho).
    Antes da alteração real o servidor lê o grupo **ao vivo** (`GetGroupInfo`, um pedido de leitura): dono fora →
    `not_in_group`; não admin → `not_group_admin` (nome/descrição só exigem admin se o grupo estiver trancado). O estado
    ao vivo também evita pedidos inúteis: quem já está/não está/já é admin vem `skipped` sem ir ao WhatsApp, e para
    remover/promover/despromover usa-se o JID que o grupo realmente usa (PN ou LID). `dry_run` nunca chama o WhatsApp:
    verifica o papel do dono pelo arquivo (`admin_check: archive`), que pode estar desatualizado.
82. **Erros por participante estruturados; convite nunca automático.** `UpdateGroupParticipants`/`CreateGroup` devolvem
    um código por participante: a resposta MCP traz `{input, jid, status, code, wa_code, message}`. O `jid` vai
    **completo** na resposta (o cliente precisa dele para agir) e mascarado nos logs (`logredact`; o serviço só regista
    código e `audit_id`). 403 ao adicionar = privacidade; se a whatsmeow devolver `AddRequest`, a resposta diz
    `invite_possible: true` + `invite_expires_at`, mas o código do convite **não** é exposto nem usado: não há ferramenta
    para enviar convites e o servidor nunca o faz sozinho (decisão consciente: um convite é uma mensagem a um terceiro).
83. **Link de convite: escopo `groups`, auditado, sem guardar o segredo.** Consultar é uma leitura no WhatsApp, mas o
    link é uma credencial de entrada no grupo — por isso não fica em `read`: exige `groups`, é auditado
    (`group_invite_get`, com o **sha256** do link para correlacionar, nunca o link), sujeito ao kill switch (uma chave
    comprometida com o kill switch ativo não deve conseguir extrair links) e ao limite `invite_link_per_hour`. Não usa
    `client_request_id` (repetir é inofensivo). `group_reset_invite_link` documenta que **revogar = gerar novo**
    (não há "desligar" o link no WhatsApp); a repetição idempotente não devolve o link (o outbox nunca o guarda):
    `invite_link_omitted: true` → usar `group_get_invite_link`. Os argumentos `name`/`description` passam a ser
    redigidos em `tool_calls` (`<N chars>`), como já eram `text`/`caption`. Nomes/descrições (do grupo e dos
    participantes) voltam sempre em `untrusted_content`.
    **Fora desta versão:** enviar convites (mensagem de convite com o `add_request`), sair de grupos, aprovar pedidos de
    entrada, mudar definições (trancar, só admins enviam, temporárias), comunidades. (A foto do grupo entrou a 10/12: n.º 84.)

## Registo de 10/12/2026 — foto do grupo

84. **`group_set_photo` e `group_remove_photo` (escopo `groups`; 11 ferramentas de grupos no total).**
    * **Duas ferramentas, não uma com `image_base64` opcional:** a mesma regra do resto das `group_*` (uma ação por
      ferramenta). Remover a foto é uma ação diferente e irreversível; com uma ferramenta só, um `image_base64` vazio
      ou esquecido pelo agente apagaria a foto do grupo em vez de dar erro. Separadas, cada uma tem schema próprio
      (na troca a imagem é obrigatória) e um `content_kind` próprio na auditoria. Ambas aceitam `chat_jid` como alias
      de `group_jid` (os agentes usam `chat_jid` noutras ferramentas); os dois com valores diferentes → `invalid_argument`.
    * **Processamento em Go puro** (`internal/send/group_photo.go`: `image/jpeg`, `image/png` e `golang.org/x/image/draw`,
      que já era dependência direta por causa de `convert.go`; nada novo no `go.mod`, sem ffmpeg nem ficheiros
      temporários): mime declarado ∈ {JPEG, PNG} → tamanho do base64 verificado **antes** de decodificar (o mesmo limite
      dos envios inline, `mcp.inline_max_upload_bytes`, 2 MiB) → bytes mágicos têm de coincidir com o mime (GIF/WebP/
      BMP/APNG recusados: a foto de grupo é estática) → `DecodeConfig` verifica as dimensões **antes** de decodificar
      (64–8000 px por lado, ≤ 40 MP: um PNG de 2 MiB pode declarar 50 000 × 50 000 e pedir gigabytes ao descomprimir) →
      recorte central quadrado → 640×640 com CatmullRom (o tamanho que o WhatsApp usa; nunca amplia uma imagem menor) →
      composição sobre branco (JPEG não tem alfa; preto seria o resultado por omissão e fica mal) → JPEG q85 a descer
      até ≤ 150 KB. Reencodar remove EXIF/GPS. O **mínimo de 64 px** é deliberadamente baixo (ícones/logótipos pequenos
      são casos reais); abaixo disso a foto fica ilegível nos clientes. O processamento corre dentro do mutex da fila
      (dezenas a centenas de ms; aceitável para uma operação rara e limitada a 5/h).
    * **Mesmas guardas** de `GroupService.Execute`: kill switch (também em `dry_run` e de novo antes da chamada),
      `send.enabled`/`groups.enabled`, grupo `@g.us` conhecido, não excluído (`mcp_denied` → `chat_denied`), tipo
      `group`; idempotência no outbox; `dry_run` valida e **processa** a imagem (o agente fica a saber se seria aceite e
      com que tamanho) mas não chama o WhatsApp. **Admin:** a foto faz parte dos "dados do grupo" que a definição
      *Editar dados do grupo* controla (`GroupInfo.IsLocked` na whatsmeow) — exatamente a regra de nome/descrição:
      com o grupo trancado só admins (`not_group_admin`, `rule=group_locked`); aberto, qualquer participante.
    * **Limites:** `photo_per_hour = 5`, `photo_per_day = 20` (`[groups]`), além de contarem nas `ops_per_*` gerais.
      Trocar a foto repetidamente é visível para todos os participantes (cada troca gera um aviso no grupo) e é um
      padrão de abuso; 5/h chega para corrigir uma escolha errada.
    * **Auditoria só com o hash:** `send_audit.content_sha256` = sha256 do JPEG **enviado** (correlacionável com o que o
      WhatsApp mostra), `bytes` = tamanho, `content_preview` = resumo fixo (`[foto do grupo: 640x640, 48 KB]`). Os bytes
      e o base64 nunca são guardados (nem no outbox/`result_json`, nem em logs; `tool_calls` já mascarava qualquer
      argumento com "base64" — confirmado por teste). O hash de idempotência usa o sha256 da imagem de **entrada**: o
      mesmo `client_request_id` com outra imagem → `duplicate_request`.
    * `whatsmeow.ErrInvalidImageFormat` (406 do servidor) → `wa.ErrGroupInvalidImage` → `invalid_argument` com
      `rule=invalid_image`; como as outras recusas semânticas, não conta para o kill switch automático.

## Registo de 11/12/2026 — recuperação (`internal/heal`): limites estritos e ciclo de 12 h

85. **Correção: a recuperação pedia histórico ao iPhone sem limite real (notificações «sincronização interrompida»).**
    Em produção, chats chegaram a 16, 19 e 22 «tentativas» (`heal2-try:<chat>`) apesar de `maxTopTries=3`.
    **Causa:** em `Worker.Once` o `RequestHistory` era chamado **sempre**, antes de olhar para o contador; o contador
    `heal2-try:<chat>` era **por chat**, cumulativo, nunca reiniciado, e só decidia quando marcar as órfãs como tratadas
    (`heal2:<chat>`). Passado o 3, cada nova mensagem órfã no topo de um chat gerava mais um pedido (era marcada como
    tratada logo a seguir, mas o pedido já tinha saído). O limite de 3 nunca impediu um envio e não era por mensagem.
    Com o ciclo de hora a hora (≤ 15 chats) isto dava várias sincronizações por dia no telemóvel do dono.
    **Correção:**
    * **3 pedidos por mensagem em falta**, verificado **antes** de enviar. A mensagem que conta é a mais recente em falta
      do chat (chat + `wa_message_id`), mesmo quando a âncora enviada é a mensagem arquivada posterior (âncora
      «posterior»): assim o limite não muda se a âncora mudar entre ciclos. Estado `heal3-try:<16 hex do sha256 de
      chat+id>`, persistido (sobrevive a restarts). Só incrementa depois de `RequestHistory` devolver sucesso. Com 3, a
      mensagem fica tratada e nunca mais é pedida (mesmo que o marcador `heal2:*` se perca). `RequestHistory` só é
      chamado num sítio, depois das duas verificações.
    * **Teto por chat: 3 pedidos em 7 dias** (`heal3-chat:<16 hex do sha256 do chat>` = `contagem:início da janela`;
      a janela começa no 1.º pedido e expira 7 dias depois). Saltado por este teto, nada fica marcado: a mensagem volta
      a ser considerada quando a janela expirar (se ainda estiver nos 14 dias da janela de recuperação).
    * **Ciclo de 12 h** (antes 1 h), `WA_MCP_HEAL_INTERVAL` (`time.ParseDuration`; inválido → 12 h e aviso; abaixo de
      1 h → 1 h e aviso). **≤ 5 chats por ciclo** (antes 15), `WA_MCP_HEAL_MAX_CHATS` (1–50; inválido → 5 e aviso);
      conta pedidos enviados, não chats saltados. O instante do último ciclo fica em `heal-last-run`: no arranque só
      corre logo (após 3 min) se já passou o intervalo; senão espera o que falta — um restart/deploy já não provoca um
      ciclo extra.
    * **Logs:** INFO `recuperação: pedido de histórico` por pedido (`chat` e `msg_id` = 8 hex do sha256, nunca o JID
      nem o id; `tentativa_msg`, `pedidos_chat_janela`, `count`, `ancora` = `posterior`|`em_falta`); INFO
      `recuperação: pedido saltado` com `motivo` = `limite_msg`|`limite_chat`. O resumo do ciclo mantém-se. O campo
      chama-se `msg_id` e não `msg` porque `msg` é a chave da mensagem no JSON do `slog` (ficaria duplicada).
    * As chaves antigas `heal2-try:*` deixam de ser lidas e escritas; **não são apagadas**. `heal2:*` continua em uso.
    Pior caso agora: 2 ciclos/dia × 5 chats, e cada chat ≤ 3 pedidos/semana. Testes com relógio injetável
    (`Worker.Now`) em `internal/heal/heal_test.go`.

## Registo de 12/12/2026 — foto de perfil (`get_profile_picture`)

86. **`get_profile_picture` (escopo `read`; 40 ferramentas no total).** Foto de perfil de um contacto
    (`jid` `@s.whatsapp.net`/`@lid` ou `phone`) ou de um grupo (`@g.us`). Escopo `read` (o mesmo de `get_contact`) para
    as chaves de leitura existentes a usarem sem alterações. Só é registada quando há cliente WhatsApp (não no modo stub).
    * **Entrada:** exatamente um de `jid`/`phone` (nenhum ou ambos → `invalid_argument`). `jid` passa pelo `validJID`
      das outras ferramentas e tem de terminar em `@s.whatsapp.net`, `@lid` ou `@g.us` (sem dispositivo; broadcast,
      newsletter e nomes → `invalid_argument`). `phone` usa a regra E.164 dos envios (`send.PhoneJID`, a mesma `e164Re`;
      aceita também só dígitos com o código do país) e **não** chama `IsOnWhatsApp` (não gasta a quota de contactos
      novos). `preview` (padrão `false` = alta resolução).
    * **Lista de exclusão:** `chat_denied` se o alvo, ou outro JID da mesma pessoa (mesma identidade, ou LID↔PN em
      `lid_pn_map`), ou o grupo, tiver `mcp_denied=1`. Verificado **antes** do cache: um chat excluído depois de
      cacheado deixa de ser servido logo.
    * **Kill switch:** `halt` → `kill_switch_active` (corta todo o tráfego para o WhatsApp); `read_only` não bloqueia
      (é uma leitura, como as outras ferramentas `read`). Cliente offline → `not_connected` (o cache ainda serve).
    * **Adaptador:** `wa.ProfilePictureClient` (interface pequena, fakes nos testes) → whatsmeow
      `GetProfilePictureInfo(ctx, jid, &GetProfilePictureParams{Preview})` com timeout de 15 s.
      `ErrProfilePictureNotSet` e `(nil, nil)` → `has_picture=false, reason=not_set`; `ErrProfilePictureUnauthorized`
      → `reason=unauthorized` (não são erros da ferramenta). Outros erros → `internal` (sem detalhes).
    * **Entrega inline, nunca a URL:** a URL do CDN (com tokens `oh`/`oe`) fica no servidor; a imagem volta em
      `image_base64` (nome alinhado com `image_base64` de `group_set_photo` e com `data_base64` de `get_media`: é a
      mesma ideia, mas o nome diz que é uma imagem), com `mime`, `size_bytes`, `sha256` e `picture_id`. Teto inline =
      `mcp.inline_max_bytes` (o mesmo `InlineMax` de `get_media`, 512 KiB): acima → `media_too_large` com
      `details.hint = "preview=true"`, `max_bytes`, `size_bytes`.
    * **Download com guardas SSRF** (`internal/profilepic.Fetcher`): só `https`; host por nome (nunca IP literal), sem
      userinfo, porta ausente ou 443, terminado exatamente em `.whatsapp.net`, `.fbcdn.net` ou `.whatsapp.com`
      (comparação por sufixo com ponto, sem distinguir maiúsculas: `evilwhatsapp.net` e `whatsapp.net.evil.com` são
      recusados). O IP é validado no `net.Dialer.Control`, **depois** da resolução DNS e sobre o endereço a que o
      socket se liga (protege contra DNS rebinding): recusa loopback, privados, link-local, unspecified, multicast,
      CGNAT e blocos reservados; porta 443. Sem proxy do ambiente, sem cookies (sem `Jar`), sem credenciais.
      Redirecionamentos: no máximo 3, cada um revalidado com as mesmas regras. Timeout total 15 s; leitura por
      `io.LimitReader` com teto de 5 MiB (acima → `media_too_large`). O MIME é detetado pelo **conteúdo**
      (`http.DetectContentType`) e tem de ser `image/jpeg`, `image/png` ou `image/webp`; o cabeçalho é ignorado.
      Recusa/falha do download → `media_unavailable`.
    * **Anti-abuso:** cache em memória por (jid canónico, preview), TTL 5 min (também para `not_set`, `unauthorized` e
      `media_too_large`), até 256 entradas e 32 MiB (sai a mais antiga), seguro para concorrência; pedidos iguais em
      simultâneo partilham uma única chamada (singleflight). Limite de **120 chamadas ao WhatsApp por hora** (só cache
      miss; hits e pedidos partilhados não contam) → `rate_limited` com `retry_after_s` e
      `details.rule = profile_picture_per_hour`; ajustável por `WA_MCP_PROFILE_PIC_PER_HOUR` (1–3600).
      Erros transitórios não são cacheados.
    * **Logs:** só `target_hash` (8 hex do sha256 do JID), `target_kind` (pn/lid/group), `preview` e a classe do erro;
      nunca a URL, os bytes, o JID nem o texto do erro. A chamada fica em `tool_calls` como as outras (argumentos
      redigidos; não há base64 na entrada).

87. **Transcrição: whisper.cpp large-v3 local como provedor principal por omissão (aprovado pelo dono).**
    * **Modelo:** a imagem `whisper` passa de `ggml-small-q5_1` para o GGML oficial `ggml-large-v3-q5_0.bin`
      (~1,08 GB; sha256 `d75795ecff3f83b5faa89d1900604ad8c780abd5739fae406de19f23ecd98ad1`, verificado no build),
      `-l pt --convert`. Escolhido em vez do `large-v3-turbo-q5_0` após teste comparativo no M4 (Docker, CPU, 4 threads):
      qualidade melhor no áudio difícil, tempo parecido (~23 s vs ~19 s por janela de 30 s), ~1,5 GiB de RAM em uso.
      `mem_limit` do serviço 2g → 4g (VM Docker com ~7,7 GiB). `[transcribe] model` (só rótulo) = `ggml-large-v3-q5_0`.
    * **Provedor principal explícito:** `[transcribe] primary = "whisper" | "gemini"` (env `WA_MCP_TRANSCRIBE_PRIMARY`
      sobrepõe; compose passa `whisper` por omissão). O Gemini só é usado com `primary = gemini` **e** `GEMINI_API_KEY`;
      com `whisper` nenhum áudio vai ao Gemini mesmo com a chave no ambiente (log de arranque diz que a chave está a ser
      ignorada, sem a mostrar). Valor inválido: whisper + `WARN` (não bloqueia o arranque nem liga o Gemini por engano;
      o valor não é logado, pode ser uma chave colada na variável errada). `transcribe.gemini.base_url` só é validado
      quando o Gemini está em uso.
    * **Limites do pedido ao whisper** (CPU, mais lento que o small): `max(5 min, 2 min + 2 s × duração)`, teto 60 min
      (cobre o limite de 30 min de áudio); 20 min sem duração conhecida; `http.Client.Timeout` = 60 min (≥ teto).
      Um whisper travado retém a fila no máximo esse tempo; depois o job volta à fila com backoff e, ao fim de
      `max_attempts`, fica `failed`.

## Registo de 30/12/2026 — perfil da própria conta (escopo `profile`)

88. **`set_profile_photo`, `set_profile_name` e `set_profile_status` (escopo novo `profile`).** Pedido do dono; substitui a
    regra anterior de a foto própria só se poder mudar pela CLI local, que continua a funcionar.
    * **Escopo próprio, nunca automático.** Mudar a identidade da conta não é enviar mensagens: `send` não chega e as chaves
      existentes não o ganham (`key scopes <key_id> add profile`). `scopes` é texto livre no banco: sem migração.
    * **Só a própria conta.** `wa.OwnProfileAdminClient` não tem nenhum método que aceite um JID.
    * **Um caminho só:** `send.ProfileService` usa o mutex, o kill switch e o `send_audit` dos envios. A foto partilha com a
      CLI o processamento (`ProcessProfilePhoto`) e a chamada (`SetOwnProfilePhoto`).
    * **Allowlist:** `classWrite`, mas em `ownAccountTools`: sem chat de destino não há nível a verificar nem aprovação.
    * **Limite de 5/hora e 10/dia, fixo.** Conta também as tentativas falhadas, porque um timeout pode ter mudado o perfil.
      As linhas `profile_*` ficam fora da quota de mensagens, e as falhas não contam para as «3 falhas seguidas» do kill switch.
    * **Nome:** app state (`setting_pushName`), que a whatsmeow grava em `Store.PushName`, e uma presença `unavailable` para o
      servidor o passar a usar sem mostrar o dono online.
    * **Sem `client_request_id`:** repetir a mesma alteração dá o mesmo perfil.
    * **Auditoria (`tool_calls`):** a redação passou a cobrir objetos aninhados. Antes, o `source.base64` de `send_media` e
      `send_voice_note_audio` ficava gravado por inteiro; as linhas antigas não foram alteradas. De um `url` guarda-se só a
      parte antes de `?`.

## Registo de 01/01/2027 — falhas de envio por destinatário

89. **Uma falha só de um destinatário não bloqueia os envios todos.** Três tentativas falhadas para o mesmo número, sem
    histórico, ligaram o kill switch com a sessão online, e o erro original não ficou registado.
    * **Do destinatário** (`destinatario_indisponivel`, com `details.reason`): fora do WhatsApp, sem LID, JID inválido,
      consulta do número/LID/dispositivos recusada ou incompleta, mensagem recusada com 4xx. Repetidas para o mesmo
      destino, não contam para o kill switch.
    * **Gerais** (`internal` ou `not_connected`): ligação, sessão, timeout, 5xx, falha do upload e tudo o que não se
      reconhece. Também 401, 408, 419, 429 e **463**, que falam da sessão ou da conta inteira. Ligam o kill switch à 3.ª seguida.
    * **Vários destinatários:** 3 destinos diferentes a falhar seguidos, por qualquer motivo, também o ligam. Um envio com
      sucesso põe as contagens a zero.
    * **Pausa por destinatário:** 3 falhas do destinatário em 15 min → recusado durante 15 min desde a última
      (`recipient_cooldown`), sem tocar no WhatsApp. Em memória, sem configuração; não se aplica ao self-chat.
    * **Consulta prévia:** qualquer número sem histórico passa por `IsOnWhatsApp`, não só os que trazem `+`: também
      `<número>@s.whatsapp.net`. Só dígitos, sem `+`, continua a ser recusado (`invalid_argument`). Grupos, LIDs, self-chat e contactos com histórico não são consultados.
      «Não está no WhatsApp» é uma resposta normal: conta para a pausa, não para o kill switch. Se a consulta falhar, conta
      como um envio falhado. Com `+`, o código passou de `not_found` para `destinatario_indisponivel`.
    * **Forma do número:** usa-se o número devolvido pelo WhatsApp em vez do LID (arquivo, allowlist e quotas usam o
      número) e volta a verificar-se a lista de exclusão e o bloqueio desse chat.
    * **Registo sem migração:** `send_audit.block_reason` = `código: tipo=… codigo=… erro=…`, também em grupos e perfil;
      `outbox.error_code` fica só com o código. O texto passa por `logredact`, perde URLs, segredos e textos do pedido, e é
      cortado a 200 caracteres. O chamador do envio recebe só o motivo e o código numérico.
    * **Grupos:** falhas por participante continuam a vir no resultado e não contam; só contam as da chamada inteira.
