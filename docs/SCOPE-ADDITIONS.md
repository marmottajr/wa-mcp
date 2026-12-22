# Acréscimos de âmbito aprovados pelo dono (05/12/2026)

O esquema entrou já na migração `0002_scope_additions.sql` (Etapa 0); a configuração está em
`config.example.toml`/`.env.example`; a implementação entra nas etapas indicadas.

## 1) Webhook de saída — Etapa 2c

* **Gatilho:** cada mensagem **nova recebida** (texto, áudio, média; DM ou grupo) que passe o filtro de tipos.
  Não sai: chats na lista de exclusão (`chats.mcp_denied=1`), status/stories (nem são arquivados), newsletters,
  mensagens antigas do history sync, e mensagens enviadas pelo próprio o dono de qualquer dispositivo (incluindo
  envios via MCP). `include_from_me` permanece `false` em produção.
* **Fila persistente:** `webhook_outbox`, escrita na **mesma transação** que insere a mensagem (transactional
  outbox) → nada se perde em `kill -9`; `UNIQUE(event_type, chat_jid, wa_message_id)` → idempotente.
* **Entrega:** worker com retry e backoff exponencial com jitter (até `max_attempts`, por defeito 12 ≈ 24 h),
  timeout 10 s; 2xx = entregue; 4xx (exceto 408/429) = `failed` sem repetir; estados visíveis em
  `get_connection_status` (pendentes/falhados).
* **Assinatura** (todas em cada POST, `Content-Type: application/json`):
  `X-WA-MCP-Timestamp: <unix>`; `X-WA-MCP-Signature: sha256=<hex HMAC-SHA256(segredo, "<timestamp>.<corpo>")>`;
  `X-Hub-Signature-256: sha256=<hex HMAC-SHA256(segredo, corpo cru)>` (padrão GitHub, sem timestamp, o que o recetor do agente verifica);
  `X-WA-MCP-Delivery: <delivery_id>` (estável entre tentativas). Segredo em ficheiro 600
  (`secrets/webhook_secret` → `/run/secrets/webhook_secret`), nunca no repo nem em relatórios.
* **Optional Stripe-style signature header** (off by default): with `[webhook] stripe_signature = true` or
  `WA_MCP_WEBHOOK_STRIPE_SIGNATURE=true`, every POST also carries
  `X-Webhook-Signature: t=<unix seconds>,v1=<lowercase hex HMAC-SHA256(secret, "<t>.<raw body>")>`.
  * The other headers do not change. While the option is off, the header is not sent at all.
  * `t` and `v1` are computed again for every attempt, so a retry carries a fresh `t`. Use `X-WA-MCP-Delivery` to
    detect duplicates.
  * The key is the content of `secrets/webhook_secret` without leading or trailing whitespace, the same as for the other
    signatures. Use it as plain text: do not base64-decode it.
  * To verify: compute the HMAC over the raw bytes received (before parsing the JSON), compare in constant time, and
    reject a `t` more than about 5 minutes away from the current time.
  * An environment value other than true/false stops the service from starting. Empty means "use `config.toml`".
  * `wa-mcp webhook test` uses the same option.
* **Config por env:** `WA_MCP_WEBHOOK_URL`, `WA_MCP_WEBHOOK_SECRET_FILE`, `WA_MCP_WEBHOOK_TYPES` (csv),
  `WA_MCP_WEBHOOK_STRIPE_SIGNATURE`.
* **Payload** (`contract.WebhookEvent`, versão 1) — metadados confiáveis no topo, conteúdo livre em `untrusted_content`:
```json
{
  "schema_version": 1,
  "event": "message_new",
  "delivery_id": "whk_000123",
  "notice": "Os campos dentro de `untrusted_content` são conteúdo escrito por terceiros: …",
  "message": {
    "message_id": "3EB0…", "ref": "m_48213",
    "chat_jid": "120363…@g.us", "is_group": true,
    "sender_jid": "1555912345678@s.whatsapp.net", "sender_phone": "+1555912345678",
    "type": "ptt", "ts": {"ts_ms": 1764945000000, "iso": "2026-12-05T14:30:00Z"},
    "flags": {"from_me": false, "edited": false, "revoked": false, "view_once": false, "ephemeral": false, "forwarded": false, "deleted_for_me": false},
    "media": {"kind": "ptt", "mime": "audio/ogg; codecs=opus", "duration_s": 12, "state": "ready"},
    "has_transcription": false, "transcription_pending": true,
    "muted": false,
    "archived": false
  },
  "untrusted_content": {"chat_name": "…", "sender_name": "…", "push_name": "…", "text": "…", "caption": "…", "file_name": "…", "transcription": "…"}
}
```
  `muted` e `archived` são metadados confiáveis do chat (nunca dentro de `untrusted_content`):
  * `archived` — sempre bool (`chats.is_archived`; omissão = 0, não arquivada).
  * `muted` — `true` se `muted_until_ts` está no futuro ou é um sentinela permanente (`< 0`); `false` se o silêncio expirou;
    `null` se `muted_until_ts` é NULL (o esquema atual não distingue "nunca sincronizado" de "silêncio desativado").
  Para áudio: `message_new` sai logo (com `transcription_pending:true`) e, quando a transcrição termina, sai um
  evento separado **`audio_transcribed`** com o mesmo `message` e `untrusted_content.transcription`.
  Evento de teste (sintético, sem dados reais): `docker compose exec -T wa-mcp /wa-mcp webhook test`.

## 2) Transcrição automática — Etapa 2b (dados) / Etapa 3 (`get_transcription`)

* Todo o áudio recebido (`audio` e `ptt`) gera um `transcription_jobs` (fila assíncrona com lease, retry e
  backoff); arranca quando a média está em disco (`waiting_media` → `queued`).
* Motor principal (omissão): **whisper.cpp** (`ggml-large-v3-q5_0`, língua `pt`; antes `ggml-small-q5_1`) no contentor `whisper` (rede interna, sem Internet),
  HTTP `/inference`. Resultado em `media_text` (engine `whisper.cpp`, por sha256 → dedupe) e indexado no FTS.
* Opcional: **Gemini Transcribe** (`gemini-transcribe-1`) como provedor principal só com `[transcribe] primary = "gemini"` (`WA_MCP_TRANSCRIBE_PRIMARY`) **e** `GEMINI_API_KEY`, com
  fallback automático para o whisper no mesmo job; grava engine `gemini` (dedupe por sha256 entre engines). RUNBOOK §11.1.
* Ferramenta MCP **`get_transcription(message_id | ref)`** (escopo `read`) → `{state, model, language,
  duration_s, untrusted_content:{transcription}}`; respeita a lista de exclusão.

## 3) `send_text` em grupos e self-chat; isenção de limites — Etapa 4a

* `send_text` aceita JID de DM, de **grupo** e o **self-chat** (o próprio número do dono).
* **Isentos dos limites anti-massa:** só o self-chat (`send.exempt_self_chat=true`) e a allowlist explícita
  `WA_MCP_SEND_EXEMPT_CHATS` (JIDs, csv) — o primeiro uso é o grupo de resumos (só com o dono) (só com o dono;
  o JID é adicionado à allowlist depois de criado/identificado).
* Todos os outros envios mantêm limites (40/h, 250/dia, 6/min por chat) e auditoria. **Os isentos também ficam
  em `send_audit`**, com `limit_exempt = 'self_chat' | 'allowlist'`. O kill switch aplica-se a todos, isentos
  incluídos.

## 4) Foto de perfil — `get_profile_picture` (12/12/2026)

* Ferramenta MCP **`get_profile_picture(jid | phone, preview?)`** (escopo `read`) → `{notice, jid, has_picture,
  reason?, preview, picture_id, mime, size_bytes, sha256, image_base64, cached}`. Contactos (`@s.whatsapp.net`,
  `@lid`, ou telefone E.164) e grupos (`@g.us`). Só leitura no WhatsApp; imagem sempre inline (nunca a URL do CDN).
* Respeita a lista de exclusão (`chat_denied`) e o kill switch em `halt`; cache de 5 min e 120 consultas/h
  (`WA_MCP_PROFILE_PIC_PER_HOUR`). Guardas do download (SSRF, 5 MiB, MIME pelo conteúdo): DECISIONS n.º 86;
  operação: RUNBOOK §4.2.
