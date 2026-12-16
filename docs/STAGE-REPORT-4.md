# Relatório da Etapa 4 — envio com guardas (4a + 4b)

Data: 05/12/2026 (BRT). Commits: `df8c517` (implementação), `f433c8e` (e2e-send), este relatório.
Produção: `df8c517`, **1 reinício** (15:05 BRT), sessão online, sem novo emparelhamento.

## Ferramentas novas (todas por MCP autenticado)

| Ferramenta | Escopo | Notas |
|---|---|---|
| `send_text` | send | DM, grupo, self-chat; JID ou E.164, nunca nome; `client_request_id`, `dry_run` |
| `reply_to_message` | send | citação do mesmo chat |
| `react_to_message` | send | um emoji; vazio remove |
| `edit_message` | send | só texto próprio ≤ 15 min |
| `mark_as_read` | send | por lote/remetente; `dry_run` |
| `create_upload` | media | PUT ou POST multipart, 15 min, ≤ 64 MiB, sha opcional |
| `send_media` | send | image/video/document/audio/sticker; origem upload_id/url/base64/message_ref |
| `send_voice_note_audio` | send | ficheiro de áudio → nota de voz ogg/opus com forma de onda (sem TTS) |
| `get_send_quota`, `get_audit_log` | admin_read | pré-visualização da auditoria dentro de `untrusted_content` |
| `engage_kill_switch` | send | `read_only`/`halt`; só ativa (desligar = CLI local) |

## Guardas

40/h e 250/dia globais, 6/min (e 60/h) por chat, contactos novos 3/dia e 10/semana sem confirmação, um destinatário
por pedido, auditoria de cada tentativa, kill switch manual e automático, anti-repetição (mesmo texto para > 2
destinatários em 24 h). Isentos de limites só o self-chat e `WA_MCP_SEND_EXEMPT_CHATS` (vazia) — auditados na mesma.
Detalhe em DECISIONS §39–49.

## Testes

* Unitários/integração (`go test -race ./...`, tudo verde), com adaptador falso — nenhum envio real:
  idempotência; 6/min por chat; 50 pedidos paralelos → 6 enviados / 44 `rate_limited` / 50 linhas de auditoria;
  40/h e 250/dia globais; 4.º contacto novo no dia e 11.º na semana bloqueados; tipos de chat; kill switch (e
  sentinela; a chave não o consegue baixar); `halt` desliga o socket e não reconecta até `off`; isenções (41
  envios ao self-chat/allowlist, todos auditados, quota intocada); anti-repetição; kill switch automático por
  falhas e por rajada; recuperação após queda; SSRF (endereços privados, redirecionamentos); conversão de voz
  (opus/1 canal/48 kHz validado por ffprobe), imagem e vídeo; uploads PUT/multipart; ingestão de mensagens
  enviadas (`source='sent'`, `sent_via='wa-mcp'`).
* Produção, pelo URL público com a chave agent-prod (`deploy/scripts/e2e-send.py`):
  * dry-run/validação (nada enviado): nome → `invalid_argument`; `status@broadcast` e newsletter →
    `recipient_not_allowed`; grupo inexistente → `not_found`; DM conhecido e grupo → `would_send`;
    `mark_as_read` dry-run; texto > 4096 → `invalid_argument`.
  * kill switch `read_only` pela ferramenta → envio `kill_switch_active` → desligado pela CLI.
  * **Envios reais, só para o self-chat, marcados "[teste wa-mcp]" (5 ações):** texto (repetição com o mesmo
    `client_request_id` → `duplicate:true`, sem 2.º envio), edição, reação ✅, imagem (upload PUT), nota de voz de
    2 s (tom gerado, upload multipart, citando o texto).
  * Arquivo: as 3 mensagens com `sent_via='wa-mcp'`, `source='sent'`; texto marcado como editado com 1 reação;
    imagem e áudio no CAS (`audio/ogg`, 9,7 KB).
  * Auditoria: 5 linhas `sent`, `limit_exempt=self_chat`; quota global intacta (40/h, 250/dia).

## Não testado em produção (de propósito)

`mark_as_read` real (manda recibos de leitura), `halt` (desliga), envios a contactos/grupos, limites com envios
reais em massa — tudo coberto pelo adaptador falso/dry-run.

## Pendentes

* o dono confirmar no telemóvel que a nota de voz de teste toca e mostra a forma de onda (e a imagem/edição/reação).
* Allowlist vazia até o agente dar o JID do grupo de resumos (só com o dono) (`WA_MCP_SEND_EXEMPT_CHATS` no `.env` + reinício).
* Da Etapa 2/3: transcrição automática ao vivo ainda por confirmar com um áudio real; verificação de `get_updates` 24 h.
* Etapa 5 só com ordem do dono.
