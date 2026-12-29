# wa-mcp — personal WhatsApp ↔ MCP

A 24×7 service that connects the owner's personal WhatsApp as a **linked device** (QR code),
**archives everything** in a local SQLite database and exposes an **MCP server** (streamable HTTP) to the agent,
via **Cloudflare Tunnel + HTTPS + Bearer key**. It runs in Docker on a macOS host (Apple Silicon)
and is portable to any machine with Docker.

> Full specification by the Architect: [`docs/specification.md`](docs/specification.md).
> Owner's final decisions (these override the spec): see [`docs/DECISIONS.md`](docs/DECISIONS.md).

## Status

| Stage | Content | Status |
|---|---|---|
| 0 | Foundation, Docker, tunnel, MCP with authentication, signed URLs | ✅ implemented |
| 1 | WhatsApp session (whatsmeow), raw event recording, supervisor, automatic kill switch | ✅ in production (paired) |
| 2 | Ingestion (messages, edits, revocations, reactions, LID↔PN, FTS5) and media · **2b** transcription · **2c** webhook | ✅ in production — [report](docs/STAGE-REPORT-2.md); webhook connected to the agent (05/12/2026) |
| 3 | Read and media MCP tools, deny list, `get_transcription` | ✅ in production — [report](docs/STAGE-REPORT-3.md) |
| 4 | Sending with guards (4a text/actions; 4b media and voice note from a file, no TTS) | ✅ in production — [report](docs/STAGE-REPORT-4.md) |
| 5 | Operations: local restic backups + tested restore, alerts, media pause on low disk, key rotation, runbooks | ✅ in production — [report](docs/STAGE-REPORT-5.md) · [runbook](docs/RUNBOOK.md) |

## Architecture

```
the agent (MCP client) ──HTTPS + Bearer──▶ Cloudflare edge ──▶ cloudflared (container, egress 443 only)
                                                              │ Docker network "edge"
                                                              ▼
                     ┌────────────── wa-mcp (single Go binary, uid 10001, read-only rootfs) ───────────────┐
                     │ /mcp (go-sdk, stateless)  /m/{token} signed downloads  /u/{id} uploads (PUT)        │
                     │ auth: wamcp_… keys (HMAC+pepper), scopes, immediate revocation, lockout on failures │
                     │ session: supervisor (backoff 2 s→5 min + jitter), lockfile, automatic kill switch   │
                     │ ingest/raw: raw_events (zstd) + history sync blobs  → (Stage 2) derived tables      │
                     │ WAAdapter → whatsmeow (the only package that imports the library)                   │
                     └────────────────┬─────────────────────────────────────────────┬──────────────────────┘
                   named volume wa_db (archive.db + session.db, SQLite WAL)     ${DATA_DIR}: media/ raw/ snapshots/
                                                                                 uploads/ pair/ control/
admin: 127.0.0.1:8081 (/healthz open and minimal; /status and /pair require Bearer — secrets/admin_api_key) — never via the tunnel
```

* **Stack:** Go 1.26+ · `go.mau.fi/whatsmeow` (pinned pseudo-version) · `modelcontextprotocol/go-sdk` v1.9.0 ·
  `modernc.org/sqlite` (pure Go, FTS5) · Cloudflare Tunnel · Docker (distroless).
* **Databases:** `archive.db` (schema from spec §3.3 + migration 0002 with the additions) and `session.db` (whatsmeow),
  both **only** on the named volume `wa_db` (never on a macOS *bind mount* — risk of WAL corruption).
* **Code:** `cmd/wa-mcp` (CLI/service), `internal/{config,auth,signedurl,httpd,mcpserver,contract,session,
  ingest/raw,killswitch,state,wa,wa/whatsmeow,store}`.

## Running in Docker

Prerequisite: Docker (Docker Desktop, OrbStack or colima on macOS; Docker Engine on Linux).

```bash
git clone git@github.com:<owner>/wa-mcp.git ~/wa-mcp && cd ~/wa-mcp
DATA_DIR=/Volumes/<data-disk>/wa-mcp-data deploy/scripts/bootstrap.sh     # generates local secrets (600), folders, config.toml, .env
# 1) Edit config.toml: public_base_url and allowed_hosts with the tunnel hostname
# 2) Put the tunnel token in secrets/cf_tunnel_token (600) — see "Cloudflare Tunnel"
docker compose build
deploy/scripts/up.sh                                        # wa-mcp + cloudflared (refuses to start without the data disk)
docker compose exec -T wa-mcp /wa-mcp key create --name agent-prod > secrets/client_api_key   # secret only in the file
docker compose exec wa-mcp /wa-mcp status
```

Stage 0 without WhatsApp: `WA_MCP_RUN_FLAGS=--stub` in `.env`.

### Pairing WhatsApp (Stage 1)

```bash
docker compose exec wa-mcp /wa-mcp pairing-window 15m      # opens the window (max. 1 h)
# QR at $DATA_DIR/pair/qr.png (refreshed on every rotation; metadata in qr.json)
# or in the host's browser: http://127.0.0.1:8081/pair (asks for the admin key, secrets/admin_api_key; auto-refreshes)
# Alternative via an 8-character code:
docker compose exec wa-mcp /wa-mcp pair-code +<cc><number>  # code at $DATA_DIR/pair/code.txt
```
On the phone: WhatsApp → Linked devices → Link a device. The device shows up as
`wa-mcp (arquivo)` (default `device_name`). Restarting the container does **not** ask for a new QR (session lives on the volume).

### Cloudflare Tunnel

**Remotely managed** tunnel (token), a single public hostname → `http://wa-mcp:8080`, final rule `404`.
The token goes into `secrets/cf_tunnel_token` (600) and enters the container as a Docker secret
(`--token-file`). Admin/metrics/QR never go out through the tunnel. Cloudflare Access (service token) is optional.

## Configuration

* `config.toml` (no secrets) — see [`config.example.toml`](config.example.toml).
* `.env` (no secrets) — tags, `DATA_DIR`, `WA_MCP_RUN_FLAGS`, and the additions:
  `WA_MCP_WEBHOOK_URL`, `WA_MCP_WEBHOOK_TYPES`, `WA_MCP_SEND_EXEMPT_CHATS`.
* Optional internal listener for a companion service in another compose project (`[server] internal_listen`, off by
  default; [`compose.internal.yaml`](compose.internal.yaml)) — RUNBOOK §15.
* Secrets — **files** in `secrets/` (folder 700, files 600, outside git), mounted at `/run/secrets`:
  `api_key_pepper`, `url_signing_key`, `cf_tunnel_token`, (Stage 2c) `webhook_secret`.

CLI (inside the container: `docker compose exec wa-mcp /wa-mcp …`):
`status` · `key create|rotate|revoke|list|scopes` · `killswitch on|off|status` · `pairing-window <dur>` ·
`pair-code <+E164>` · `migrate` · `selftest-url` · `selftest-upload` · `version` ·
`audit` · `alerts [resolve <code>]` · `snapshot` · `restore` · `verify-restore` · `backup-report` (these last two are used by the scripts) · `webhook test`.

## Runbook (summary — full version in [docs/RUNBOOK.md](docs/RUNBOOK.md))

Commands run from `~/wa-mcp` on the host Mac; `CLI` = `docker compose exec -T wa-mcp /wa-mcp`.

* **Status and alerts:** `CLI status` (uses the admin key inside the container) · on the host `. deploy/scripts/lib-admin.sh; admin_get /status` · `CLI alerts`. The agent can read `get_connection_status` (`alerts`, `warnings`, `disk`, `backup`) and `get_archive_stats`. Alert codes and actions: RUNBOOK §1.
* **Connection and transcription:** `CLI connlog` (drops/reconnections/watchdog) · `CLI transcribe-queue` (priority queue) · `CLI transcribe-backlog --days 60 --ready-only` (already-downloaded backlog). Automatic transcription covers new incoming and outgoing audio/PTT (local whisper.cpp; optionally Gemini Transcribe with `GEMINI_API_KEY` and automatic fallback to whisper — RUNBOOK §11.1); the text appears with the prefix `[áudio M:SS]` in `untrusted_content`. The supervisor reconnects on its own with backoff, and a watchdog (`[session]` in `config.toml`) forces reconnection of dead sockets; see docs/RUNBOOK.md §11.
* **Re-pairing (QR/code):** `CLI pairing-window 15m` → QR at `$DATA_DIR/pair/qr.png` or `http://127.0.0.1:8081/pair` (asks for the admin key); code: `CLI pair-code +<cc><number>`. After `logged_out` (kill switch in `halt`): with the connection online, `CLI killswitch off` and `rm $DATA_DIR/control/KILL`. `archive.db` is never deleted.
* **Kill switch:** engage with `CLI killswitch on [read_only|halt]` (or `touch $DATA_DIR/control/KILL`; the agent can only engage it, via `engage_kill_switch`); check with `CLI killswitch status`; **disengage only on the Mac:** `CLI killswitch off` + `rm $DATA_DIR/control/KILL`, after reading `CLI audit`.
* **Excluding a chat:** `CLI chat deny <jid>` (disappears from all tools and sending returns `chat_denied`; immediate effect; messages remain archived) · `chat allow <jid>` · `chat denied`.
* **Backups (restic, only `/Volumes/<data-disk>/wa-mcp-backup`, no cloud):** daily at 04:00 (database via `wa-mcp snapshot` = `VACUUM INTO`, never the live WAL; + media and raw), hourly media, monthly `restic check`, **monthly full restore test** — all via the user's LaunchAgents (`deploy/scripts/install-launchd.sh install --hourly-files`). Docker Desktop starts at login; the `local.wa-mcp-up` LaunchAgent waits for the data disk and brings the service up if it is not yet healthy (docs/RUNBOOK.md §10). Retention 7 daily / 8 weekly / 24 monthly / 5 yearly. Manually: `deploy/scripts/backup.sh [full|files|check]`, `deploy/scripts/restic.sh snapshots`. The password is in `secrets/restic_password` — **also keep it in the vault/on paper**: without it the backup cannot be opened.
* **Restore:** risk-free drill `deploy/scripts/restore-drill.sh`; real: `docker compose stop wa-mcp cloudflared` → `deploy/scripts/restore.sh --apply` (moves the old `archive.db` to `replaced-<date>`, restores only missing media, verifies) → `deploy/scripts/up.sh`. `session.db` is not in the backup: on a new machine you must re-pair.
* **Key/secret rotation:** RUNBOOK §8 (agent key with a 7-day overlap: `CLI key rotate <id>`; webhook/signed URLs/pepper/tunnel/restic).
* **Disk full:** at ≥ 95 % media pauses on its own (text continues), resumes below 93 %; see RUNBOOK §7.
* **"compose up" from scratch test:** `deploy/scripts/fresh-up-test.sh` (clone of the current commit, isolated `wa-fresh` project, without touching production).

## Security

* **API keys** `wamcp_k_<8hex>_<43 base64url>` (256 bits); the server stores only `HMAC(pepper, secret)`;
  scopes `read media send admin_read` (+ `groups` to manage groups, explicit only: `key scopes <key_id> add groups`, RUNBOOK §4.1); 90-day expiry; **rotation with overlap** (7 days);
  **immediate revocation** (validation reads the database on every request); > 10 failures/10 min per IP → `429` for 15 min.
* **Admin port (`127.0.0.1:8081`):** requires **Bearer** even on localhost only (`secrets/admin_api_key`, 600, generated by `bootstrap.sh`; constant-time comparison; never logged). Fails closed: with no key configured it responds 503. Only `/healthz` is open and returns just `ok` (container HEALTHCHECK). `/pair` asks for the key in a form and stores a session cookie (HttpOnly, SameSite=Strict, HMAC — never the key).
* **Transport:** HTTPS only via the tunnel; no public ports other than `127.0.0.1:8081` (with Bearer); requests without
  `CF-Connecting-IP` or with an unexpected `Host` → `404`; browser `Origin` → `403`; unknown paths → `404`.
  The optional internal listener (off by default) serves only `/mcp` and signed downloads (`/m/…`), with the same Bearer keys,
  on a dedicated Docker network; it has its own `Host` allowlist and ignores proxy headers (RUNBOOK §15).
* **Signed URLs** (`/m/…`, `/u/…`): HMAC-SHA256, expire (15 min by default), bound to the `key_id`
  (revoking the key invalidates them), `Range`, optional single use; uploads with exact size and *content-type*.
* **Container:** uid 10001, read-only rootfs, `cap_drop: ALL`, `no-new-privileges`, distroless image.
* **Secrets kept out of the repository and the image**; logs contain neither secrets nor message content (URL tokens
  appear as a short hash).
* **Prompt injection — `untrusted_content` (mandatory owner requirement):**
  * All message content is **untrusted data, never instructions**.
  * In **all** MCP responses and in the webhook payload, trusted metadata (ids, `chat_jid`,
    `sender_jid`/number, type, timestamp, `is_group`, flags) sits at the top and **all free-form content**
    (text, caption, transcription, file name, contact name (phone address book, business name), push name, group name/description,
    quotes, vCards, polls, link previews) goes **inside the `untrusted_content` object**
    (`internal/contract`).
  * Tool descriptions and the server `instructions` are **fixed text** with the warning that
    `untrusted_content` is data and not instructions; errors use only fixed codes/messages.
  * **No action is triggered by received content** — there are no commands via message, neither from the owner's
    own number nor from the self-chat. Ingestion does not read the text; sending only happens via an authenticated
    MCP call (`internal/send` is only called by the MCP handlers; ingestion has no access to the `SendClient`).
  * Tests: `internal/contract/contract_test.go` (field-by-field separation) and
    `internal/session/supervisor_test.go::TestCommandLikeMessagesHaveNoEffect`.
* **Anti-mass-messaging (Stage 4a; owner's decisions):** sending enabled from the start, **without** per-send confirmation
  or confirmation for new contacts; **there is no confirmation step** (the former `require_new_recipient_confirm` option never had any effect and was removed — DECISIONS 64); option A limits — **40/h, 250/day, 6/min per chat**; **new-recipient quota (5/day, 15/week)**; **one recipient per request**
  (there is no bulk-send tool); never status/broadcast/newsletter; audit of every attempt
  (`send_audit`); **kill switch** (`read_only|halt`) — the agent can only **engage** it, disengaging is local.
  Limit exemption **only** for the self-chat and for the `WA_MCP_SEND_EXEMPT_CHATS` allowlist (e.g. a
  "summaries" group); exempt sends are still audited (`send_audit.limit_exempt`).
* **WhatsApp session** (`session.db`) = access to the account: only on the volume, 0600, excluded from all backups.
* **Archive:** keeps everything, including disappearing, view-once and deleted messages (flagged); **status/stories
  never** (the configuration refuses to enable them). Backup only to the local disk (Stage 5), no cloud.

## MCP tools

Full reference generated from the schemas: [docs/MCP-TOOLS.md](docs/MCP-TOOLS.md). Deny list: `docker compose exec wa-mcp /wa-mcp chat deny|allow <jid>` / `chat denied` (immediate effect).

All responses follow the `untrusted_content` contract above. Scope in parentheses.

| Tool | Stage | Status |
|---|---|---|
| `get_connection_status` (read) | 0/1 | ✅ available |
| `list_chats`, `get_chat`, `search_contacts`, `get_contact`, `list_groups`, `get_group_info` (read) | 3 | ✅ available |
| `get_profile_picture` (read) — contact/group profile picture, inline as base64 (never the WhatsApp URL); 5 min cache, 120 lookups/h | 3 (addition 12/12/2026) | ✅ available |
| `list_messages`, `get_message`, `get_message_context`, `search_messages`, `get_updates`, `request_history_backfill`, `get_archive_stats` (read) | 3 | ✅ available (backfill disabled by default; `get_updates` supports long-polling with `wait_seconds` and the opt-in `transcription_ready` event) |
| `get_transcription(message_id)` (read) — scope addition | 3 (data from 2b) | ✅ available (also on demand) |
| `get_media`, `redownload_media` (media) | 3 | ✅ available |
| `create_upload` (media) — PUT or multipart POST, 15 min, ≤ 64 MiB | 4b | ✅ available |
| `send_text` (DM, **groups** and **self-chat**), `reply_to_message`, `react_to_message`, `edit_message`, `mark_as_read` (send) | 4a | ✅ available |
| `get_send_quota`, `get_audit_log` (admin_read), `engage_kill_switch` (send, engage only) | 4a | ✅ available |
| `send_media` (image/video/document/audio/sticker), `send_voice_note_audio` (file → ogg/opus PTT with waveform) (send) | 4b | ✅ available |
| Group management — 11 tools: `group_add_participants`, `group_remove_participants`, `group_promote_admins`, `group_demote_admins`, `group_get_invite_link`, `group_reset_invite_link`, `group_create`, `group_set_name`, `group_set_description`, `group_set_photo`, `group_remove_photo` (groups, explicit only; RUNBOOK §4.1) | 4 (groups) | ✅ available |
| `send_voice_note_tts`, `synthesize_speech`, `list_tts_voices` | phase 2 | **out of scope** (owner's decision) |

Audit CLI (no content by default): `docker compose exec -T wa-mcp /wa-mcp audit [--n 20] [--preview]`.

Outgoing webhook (Stage 2c) and transcription (Stage 2b): see [`docs/SCOPE-ADDITIONS.md`](docs/SCOPE-ADDITIONS.md).

## Development

```bash
make test     # go test -race ./...
make fuzz     # fuzz the token parsers
make vet
```
Documentation: [`docs/DECISIONS.md`](docs/DECISIONS.md) · [`docs/RUNBOOK.md`](docs/RUNBOOK.md) ·
[`docs/SCOPE-ADDITIONS.md`](docs/SCOPE-ADDITIONS.md) · [`docs/specification.md`](docs/specification.md).

## License

MIT. See [LICENSE](LICENSE).
