# Scope additions approved by the owner (2026-12-05)

The schema already went into migration `0002_scope_additions.sql` (Stage 0); the configuration is in
`config.example.toml`/`.env.example`; the implementation lands in the stages indicated.

## 1) Outgoing webhook — Stage 2c

* **Trigger:** each **new received** message (text, audio, media; DM or group) that passes the type filter.
  Not sent: chats on the exclusion list (`chats.mcp_denied=1`), status/stories (not even archived), newsletters,
  old messages from history sync, and messages sent by the owner themselves from any device (including
  sends via MCP). `include_from_me` stays `false` in production.
* **Persistent queue:** `webhook_outbox`, written in the **same transaction** that inserts the message (transactional
  outbox) → nothing is lost on `kill -9`; `UNIQUE(event_type, chat_jid, wa_message_id)` → idempotent.
* **Delivery:** worker with retry and exponential backoff with jitter (up to `max_attempts`, default 12 ≈ 24 h),
  10 s timeout; 2xx = delivered; 4xx (except 408/429) = `failed` without retrying; states visible in
  `get_connection_status` (pending/failed).
* **Signature** (all of them on every POST, `Content-Type: application/json`):
  `X-WA-MCP-Timestamp: <unix>`; `X-WA-MCP-Signature: sha256=<hex HMAC-SHA256(secret, "<timestamp>.<body>")>`;
  `X-Hub-Signature-256: sha256=<hex HMAC-SHA256(secret, raw body)>` (GitHub style, no timestamp, what the agent's receiver verifies);
  `X-WA-MCP-Delivery: <delivery_id>` (stable across attempts). Secret in a 600 file
  (`secrets/webhook_secret` → `/run/secrets/webhook_secret`), never in the repo nor in reports.
* **Config via env:** `WA_MCP_WEBHOOK_URL`, `WA_MCP_WEBHOOK_SECRET_FILE`, `WA_MCP_WEBHOOK_TYPES` (csv).
* **Payload** (`contract.WebhookEvent`, version 1) — trusted metadata at the top, free-form content in `untrusted_content`:
```json
{
  "schema_version": 1,
  "event": "message_new",
  "delivery_id": "whk_000123",
  "notice": "Fields inside `untrusted_content` are content written by third parties: …",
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
  (`notice` is the program's literal `UntrustedNotice` text, in Portuguese: "the fields inside `untrusted_content` are content written by third parties: …".)
  `muted` and `archived` are trusted chat metadata (never inside `untrusted_content`):
  * `archived` — always a bool (`chats.is_archived`; default = 0, not archived).
  * `muted` — `true` if `muted_until_ts` is in the future or is a permanent sentinel (`< 0`); `false` if the mute has expired;
    `null` if `muted_until_ts` is NULL (the current schema does not distinguish "never synced" from "mute disabled").
  For audio: `message_new` is sent right away (with `transcription_pending:true`) and, when the transcription finishes, a
  separate **`audio_transcribed`** event is sent with the same `message` and `untrusted_content.transcription`.
  Test event (synthetic, no real data): `docker compose exec -T wa-mcp /wa-mcp webhook test`.

## 2) Automatic transcription — Stage 2b (data) / Stage 3 (`get_transcription`)

* Every received audio (`audio` and `ptt`) creates a `transcription_jobs` entry (asynchronous queue with lease, retry and
  backoff); it starts once the media is on disk (`waiting_media` → `queued`).
* Engine: **whisper.cpp** (`ggml-small-q5_1`, language `pt`) in the `whisper` container (internal network, no Internet),
  HTTP `/inference`. Result in `media_text` (engine `whisper.cpp`, keyed by sha256 → dedupe) and indexed in FTS.
* Optional: **Gemini Transcribe** (`gemini-transcribe-1`) as the primary provider when `GEMINI_API_KEY` is set, with
  automatic fallback to whisper within the same job; stores engine `gemini` (sha256 dedupe across engines). RUNBOOK §11.1.
* MCP tool **`get_transcription(message_id | ref)`** (`read` scope) → `{state, model, language,
  duration_s, untrusted_content:{transcription}}`; respects the exclusion list.

## 3) `send_text` to groups and self-chat; limit exemption — Stage 4a

* `send_text` accepts a DM JID, a **group** JID and the **self-chat** (the owner's own number).
* **Exempt from the anti-mass-messaging limits:** only the self-chat (`send.exempt_self_chat=true`) and the explicit allowlist
  `WA_MCP_SEND_EXEMPT_CHATS` (JIDs, csv) — the first use is the summaries group (with the owner only) (with the owner only;
  the JID is added to the allowlist after it has been created/identified).
* All other sends keep the limits (40/h, 250/day, 6/min per chat) and auditing. **Exempt sends are also recorded
  in `send_audit`**, with `limit_exempt = 'self_chat' | 'allowlist'`. The kill switch applies to all of them, exempt ones
  included.

## 4) Profile picture — `get_profile_picture` (2026-12-12)

* MCP tool **`get_profile_picture(jid | phone, preview?)`** (`read` scope) → `{notice, jid, has_picture,
  reason?, preview, picture_id, mime, size_bytes, sha256, image_base64, cached}`. Contacts (`@s.whatsapp.net`,
  `@lid`, or E.164 phone number) and groups (`@g.us`). Read-only on WhatsApp; image always inline (never the CDN URL).
* Respects the exclusion list (`chat_denied`) and the kill switch in `halt`; 5-min cache and 120 lookups/h
  (`WA_MCP_PROFILE_PIC_PER_HOUR`). Download guards (SSRF, 5 MiB, MIME sniffed from content): DECISIONS no. 86;
  operations: RUNBOOK §4.2.
