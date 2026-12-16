# Stage 4 report — sending with guards (4a + 4b)

Date: 05/12/2026. Commits: `df8c517` (implementation), `f433c8e` (e2e-send), this report.
Production: `df8c517`, **1 restart**, session online, no re-pairing.

## New tools (all via authenticated MCP)

| Tool | Scope | Notes |
|---|---|---|
| `send_text` | send | DM, group, self-chat; JID or E.164, never a name; `client_request_id`, `dry_run` |
| `reply_to_message` | send | quote from the same chat |
| `react_to_message` | send | one emoji; empty removes |
| `edit_message` | send | own text only ≤ 15 min |
| `mark_as_read` | send | by batch/sender; `dry_run` |
| `create_upload` | media | PUT or POST multipart, 15 min, ≤ 64 MiB, optional sha |
| `send_media` | send | image/video/document/audio/sticker; source upload_id/url/base64/message_ref |
| `send_voice_note_audio` | send | audio file → ogg/opus voice note with waveform (no TTS) |
| `get_send_quota`, `get_audit_log` | admin_read | audit preview inside `untrusted_content` |
| `engage_kill_switch` | send | `read_only`/`halt`; engage only (turning off = local CLI) |

## Guards

40/h and 250/day global, 6/min (and 60/h) per chat, new contacts 3/day and 10/week without confirmation, one recipient
per request, audit of every attempt, manual and automatic kill switch, anti-repetition (same text to > 2
recipients in 24 h). Exempt from limits: only the self-chat and `WA_MCP_SEND_EXEMPT_CHATS` (empty) — audited all the same.
Details in DECISIONS §39–49.

## Tests

* Unit/integration (`go test -race ./...`, all green), with a fake adapter — no real sends:
  idempotency; 6/min per chat; 50 parallel requests → 6 sent / 44 `rate_limited` / 50 audit rows;
  40/h and 250/day global; 4th new contact in a day and 11th in a week blocked; chat types; kill switch (and
  sentinel; the key cannot lower it); `halt` disconnects the socket and does not reconnect until `off`; exemptions (41
  sends to self-chat/allowlist, all audited, quota untouched); anti-repetition; automatic kill switch on
  failures and on bursts; recovery after a drop; SSRF (private addresses, redirects); voice conversion
  (opus/1 channel/48 kHz validated by ffprobe), image and video; PUT/multipart uploads; ingestion of
  sent messages (`source='sent'`, `sent_via='wa-mcp'`).
* Production, via the public URL with the agent-prod key (`deploy/scripts/e2e-send.py`):
  * dry-run/validation (nothing sent): name → `invalid_argument`; `status@broadcast` and newsletter →
    `recipient_not_allowed`; nonexistent group → `not_found`; known DM and group → `would_send`;
    `mark_as_read` dry-run; text > 4096 → `invalid_argument`.
  * kill switch `read_only` via the tool → send `kill_switch_active` → turned off via the CLI.
  * **Real sends, only to the self-chat, marked "[wa-mcp test]" (5 actions):** text (repeat with the same
    `client_request_id` → `duplicate:true`, no 2nd send), edit, reaction ✅, image (PUT upload), voice note of
    2 s (generated tone, multipart upload, quoting the text).
  * Archive: the 3 messages with `sent_via='wa-mcp'`, `source='sent'`; text marked as edited with 1 reaction;
    image and audio in the CAS (`audio/ogg`, 9.7 KB).
  * Audit: 5 `sent` rows, `limit_exempt=self_chat`; global quota intact (40/h, 250/day).

## Not tested in production (on purpose)

Real `mark_as_read` (sends read receipts), `halt` (disconnects), sends to contacts/groups, limits with real
bulk sends — all covered by the fake adapter/dry-run.

## Pending

* the owner to confirm on the phone that the test voice note plays and shows the waveform (and the image/edit/reaction).
* Allowlist empty until the agent provides the JID of the summaries group (owner only) (`WA_MCP_SEND_EXEMPT_CHATS` in `.env` + restart).
* From Stage 2/3: live automatic transcription still to be confirmed with a real audio; 24 h `get_updates` check.
* Stage 5 only on the owner's order.
