# Runbook — operating wa-mcp (macOS host)

All commands are run from `~/wa-mcp` on the host Mac, unless stated otherwise. `docker compose exec -T wa-mcp /wa-mcp <cmd>` = **CLI** below.
Timezone: the one configured in `config.toml` (`[server] timezone`). Nothing here requires touching power, security, disk encryption or TCC settings.

## 0. First aid (30 seconds)

| I want to… | I do… |
|---|---|
| See everything | `docker compose exec -T wa-mcp /wa-mcp status` (or on the host: `. deploy/scripts/lib-admin.sh; admin_get /status`) (or the agent: `get_connection_status` → `state`, `alerts`, `warnings`, `disk`, `backup`) |
| History of drops / reconnections | `docker compose exec -T wa-mcp /wa-mcp connlog --n 40` (summary per event + latest events; numbers masked) |
| Transcription queue | `docker compose exec -T wa-mcp /wa-mcp transcribe-queue` (state × priority, age of the oldest; transcriptions per engine `gemini`/`whisper.cpp`; no content) |
| Transcription backlog (media already downloaded, last N days) | `docker compose exec -T wa-mcp /wa-mcp transcribe-backlog --days 60 --ready-only` (`--dry-run` only counts; never requests a redownload) |
| See open alerts | CLI `alerts` (or `alerts resolve <code>` to manually close an alert that has already been dealt with) |
| Stop all sending right now | CLI `killswitch on read_only` · also stop the connection: `killswitch on halt` · file: `touch $DATA_DIR/control/KILL` |
| Logs | `docker compose logs -f wa-mcp` (masked: numbers/JIDs and message ids show only the last 4 digits, text/names as `[text len=N h=…]`; no secrets) |
| Sending audit | CLI `audit --n 20` (no content; `--preview` shows ≤ 80 chars) |

## 1. Alerts (how the service warns)

For now there is **no external channel** (decision: file/state). Alerts are kept:
* in the `alerts` table (persisted across restarts) and in `$DATA_DIR/control/alerts.jsonl` (*raised/resolved* events);
* in `get_connection_status` (`alerts[]` with a stable code + `warnings: ["alert_<code>"]`) and `get_archive_stats` (`open_alerts`, `disk`, `backup`);
* in the container log (`ALERT <level>: …`);
* on the Mac, via the `local.wa-mcp-alerts` watcher (every 5 min; a macOS notification for each new alert and if the service does not respond; log in `~/Library/Logs/wa-mcp-alerts.log`).

The agent must read `get_connection_status` at the start of every session and hourly (watchdog) and notify the owner if `alerts` is not empty.

Levels are the literal values emitted by the program: `AVISO` = warning, `ALTO` = high, `CRÍTICO` = critical.

| Code | Level | Meaning | Action |
|---|---|---|---|
| `session_ended` | CRÍTICO | WhatsApp ended the session (`logged_out`); `halt` active | §5 Re-pair; then `killswitch off` |
| `stream_replaced` | CRÍTICO | another instance is using the same session | stop the other one; `docker compose restart wa-mcp` |
| `temporary_ban` | CRÍTICO | temporary ban | wait; review `audit`; only `killswitch off` with the owner's authorisation |
| `client_outdated` | ALTO | WhatsApp rejects the client version | §9 update whatsmeow |
| `offline_10min` | ALTO | no connection for > 10 min | check `status`/logs; Docker/network/phone; resolves itself once connected |
| `kill_switch_on` / `kill_switch_auto` | ALTO / CRÍTICO | sending blocked (manual or automatic) | find the cause in `audit`/logs; `killswitch off` only on the machine |
| `new_recipient_blocks` | AVISO | ≥ 5 sends to new contacts blocked within 1 h | review `audit`; ≥ 10 engages the kill switch |
| `media_paused_disk_full` | ALTO | data disk ≥ 95 %: media downloads paused (**text keeps going**) | §7 disk; resumes by itself below 93 % |
| `disk_media_high` / `disk_media_full` | AVISO / CRÍTICO | data disk ≥ 90 % / ≥ 95 % | §7 |
| `disk_db_high` / `disk_db_full` | AVISO / CRÍTICO | disk holding the `wa_db` volume ≥ 90 % / ≥ 97 % | §7 |
| `backup_stale` | ALTO | no completed database backup for > 30 h | §2 (Docker running? data disk mounted? user logged in?) |
| `backup_failed` | ALTO | the last run failed | `tail ~/Library/Logs/wa-mcp-backup.log`; fix it and run `deploy/scripts/backup.sh` |
| `restore_drill_failed` | ALTO | the last restore test failed | `tail ~/Library/Logs/wa-mcp-backup.log`; **the backup may not be restorable** |
| `no_events_10d` | AVISO | no WhatsApp events for 10 days | use the primary phone (after 14 days WhatsApp unlinks linked devices) |
| `webhook_failed` | AVISO | webhook deliveries exhausted their attempts | check the agent's receiver; `webhook_outbox` keeps the failed ones |
| `auth_ip_blocked` | AVISO | an IP was blocked due to authentication failures | check logs; if it is an attack, rotate the key (§8) |

## 2. Backups (local restic, only `/Volumes/<data-disk>/wa-mcp-backup`, no cloud)

**What is included:** `archive.db` (consistent snapshot `wa-mcp snapshot` = `VACUUM INTO` + `integrity_check` + zstd + manifest with counts/sha256 — never a copy of the live WAL), `config.toml`, `media/` (CAS) and `raw/` (raw events + history sync blobs).
**What is NOT included (on purpose):** `session.db` (equivalent to the account), `secrets/`, `uploads/`, `pair/`, `control/`.

| When | What | How |
|---|---|---|
| daily 04:00 | database snapshot + restic (db, media, raw) + retention | LaunchAgent `local.wa-mcp-backup` → `backup.sh full` |
| hourly (:17) | media and raw only (immutable, incremental ≈ 3 s) | `local.wa-mcp-backup-files` → `backup.sh files` |
| 1st of each month | `restic check --read-data-subset=5%` | inside `full` |
| 2nd of each month, 05:30 | **full restore test** (see §3) | `local.wa-mcp-restore-drill` |
| every 5 min | alert watcher | `local.wa-mcp-alerts` |

**Retention:** tag `db`: 7 daily, 8 weekly, 24 monthly, 5 yearly; tag `files`: + 24 hourly; `forget --prune` on every run. The database additionally keeps the last 14 local snapshots in `$DATA_DIR/snapshots/` (only `archive-*.db.zst`; nothing else is deleted).
**Objectives:** database RPO ≤ 24 h (+ a manual `wa-mcp snapshot` whenever wanted), media ≤ 1 h; RTO ≈ minutes for an archive of a few hundred MB, to be measured with the drill.

**Install/remove schedules** (user LaunchAgents, no sudo): `deploy/scripts/install-launchd.sh install --hourly-files` · `status` · `uninstall`. They only run while the owner's user session is logged in (like Docker Desktop); if the Mac was asleep at 04:00, they run on wake. Docker Desktop is configured to start at login; the `local.wa-mcp-up` LaunchAgent waits for the data disk and calls `up.sh` if the service is not yet healthy (see §10).

**restic password:** `secrets/restic_password` (600, internal disk only). **Without it the backups are unrecoverable**, and it is *not* on the data disk. The owner must copy it **once** to a password manager/paper (`cat ~/wa-mcp/secrets/restic_password` on the machine; never via chat/e-mail).

**Status:** `deploy/scripts/restic.sh snapshots`, `restic.sh stats`; log in `~/Library/Logs/wa-mcp-backup.log`; in MCP: `get_connection_status.backup` (`last_db`, `last_files`, `last_check`, `last_restore_drill`, `last_ok_age_hours`).
**Manually:** `deploy/scripts/backup.sh [full|files|check]`.

## 3. Restore

### 3.1 Drill (what the drill does every month, and can be run whenever wanted)
`deploy/scripts/restore-drill.sh` — restores the latest restic `db` + `files` snapshot into a temporary folder on the data disk, restores the database into a **new Docker volume** in a **separate container** (no network, same hardening as production; never touches `wa_db`), and checks: `integrity_check`, the manifest's sha256, row counts of **all** tables = manifest, FTS5 (`integrity-check` + 20 searches), `events_feed`, 200 media files by SHA-256, number of restored files = snapshot, and that the current binary opens the database (`migrate`). Cleans up everything it created. Result in `get_connection_status.backup.last_restore_drill`.

### 3.2 Real restore (`archive.db` lost/corrupted, or a new machine)
1. **Stop:** `docker compose stop wa-mcp cloudflared`.
2. **Restore:** `deploy/scripts/restore.sh --apply [--db-snapshot ID] [--files-snapshot ID]` (IDs from `restic.sh snapshots`).
   * The existing `archive.db` is **moved** (not deleted) to `<volume>/replaced-<date>/`; media/raw are only restored **if missing** (`--overwrite never`).
   * Verifies the restored data (as in the drill) before finishing. Note: restic may restore the permissions of the `$DATA_DIR` folder; confirm with `ls -ld $DATA_DIR`.
3. **Start:** `deploy/scripts/up.sh` → `docker compose exec wa-mcp /wa-mcp status`.
4. **New machine / new volume:** `session.db` is **not** in the backup → pair again (§5); `archive.db` remains valid and a repeated history sync is idempotent. Recreate `secrets/` (agent key: `key create`; tunnel: new token in Cloudflare), install the restic password from the vault, `install-launchd.sh install`.
5. If the data disk is lost: the live `archive.db` is on the internal `wa_db` volume; media only exists on the data disk/backup — restore with `restore.sh` (the media backup is also on the data disk: if the disk is lost, both the live media and its backup are lost; owner decision, 2026-12-05 — no second destination).

**Honest limit:** this restores the **archive** (querying/exporting). It does not restore conversations inside the WhatsApp account.

## 4. Kill switch

* Engage (at any time): CLI `killswitch on [read_only|halt]`; `touch $DATA_DIR/control/KILL`; or the agent via `engage_kill_switch` (**engage only**; never disengages). Modes: `read_only` = no sending, reading and archiving continue; `halt` = also closes the WhatsApp socket and does not reconnect.
* Check: CLI `killswitch status`.
* **Disengage (local only):** CLI `killswitch off` **and** `rm $DATA_DIR/control/KILL`. Beforehand, read `audit` and the alerts to understand the cause.
* It also blocks group management (§4.1), in any mode. `get_profile_picture` (§4.2) is only blocked in `halt`.
* Automatic (read_only): 3 consecutive sending failures (for group operations only connection/server failures count); > 2× the hourly limit within 10 min; ≥ 10 new-contact blocks/h. Automatic (halt): `logged_out`, `temp_ban`.

## 4.1 Group management (`groups` scope)

* **Grant to an existing key** (without changing the token; immediate effect): `docker compose exec -T wa-mcp /wa-mcp key scopes <key_id> add groups`. Check: `key list`. Remove: `key scopes <key_id> remove groups`. New keys: `key create --name … --scopes "read media send admin_read groups"`.
* **Turn off right now, without restarting:** kill switch (§4) — blocks sending **and** group operations (including reading the invite link). Or remove the scope from the key (above).
* **Turn off via configuration** (with restart): `WA_MCP_GROUPS_ENABLED=false` in `.env` (or `[groups] enabled = false`) and `docker compose up -d wa-mcp`. `send.enabled=false` also turns groups off.
* **Limits** (`[groups]` in `config.toml`, defaults: 20 per call, 20 ops/h, 60/day, 30 participants/h, 100/day, 10 unknown/day, 10 links/h, 3 groups created/day, **photos: `photo_per_hour = 5`, `photo_per_day = 20`** — set + remove photo, which also count towards ops/h and ops/day; validated at startup: 1–60 and 1–500): see usage in `get_send_quota` → `groups` (`photo_hour_remaining`, `photo_day_remaining`). Separate from the message quota. The `group_set_photo` image follows the `mcp.inline_max_upload_bytes` limit (2 MiB).
* **See what was done:** `get_audit_log` (or `sqlite3 … "SELECT ts,key_id,tool,to_jid,outcome,block_reason,participants,targets FROM send_audit WHERE content_kind LIKE 'group_%' ORDER BY id DESC LIMIT 20"`). The invite link is never stored (only its sha256).
* **Invite link exposed by mistake:** ask the agent for `group_reset_invite_link` (or on the phone: Group info → Invite via link → Reset link). Revoking = generating a new one; the old one stops working immediately.
* **Group photo** (`group_set_photo` / `group_remove_photo`): the server converts the image to JPEG 640×640 ≤ 150 KB (centre crop, no metadata). The audit stores only the sha256 of the JPEG sent and its size (`SELECT ts,tool,outcome,block_reason,content_sha256,bytes FROM send_audit WHERE content_kind IN ('group_set_photo','group_remove_photo') ORDER BY id DESC LIMIT 20`); the image itself is not kept anywhere on the server. `invalid_argument` with `rule=invalid_image` = WhatsApp rejected the image; `image_*` = rejected beforehand (see MCP-TOOLS.md, "Group photo").
* **"privacy_restricted / invite_possible":** the person does not allow being added; the server does not send invites. The owner can send them the invite link or add them from the phone after they change their privacy settings.

## 4.2 Profile picture (`get_profile_picture`, `read` scope)

* Read-only: asks WhatsApp for the picture URL of a contact/group and returns the image inline (base64); the CDN URL never leaves the server. It sends nothing and is not visible to anyone.
* **Limit:** 120 lookups to WhatsApp per hour (cache misses; the 5-min cache does not count). Adjust with `WA_MCP_PROFILE_PIC_PER_HOUR=<1–3600>` in `.env` and `docker compose up -d wa-mcp`. The cache is in memory only (restarting clears it).
* **Turn off right now:** kill switch `halt` (§4) → `kill_switch_active`; `read_only` does **not** block it (it is a read). Or remove the `read` scope from the key. Chats on the exclusion list (§6) → `chat_denied`, including the same person by LID/PN.
* **Errors:** `media_too_large` = the high-resolution picture exceeds `mcp.inline_max_bytes` (512 KiB) → the agent should retry with `preview=true`; `media_unavailable` = the download was refused by the guards (host outside `*.whatsapp.net`/`*.fbcdn.net`/`*.whatsapp.com`, private IP, redirect, content that is not JPEG/PNG/WebP) or failed; `has_picture=false` with `reason` `not_set`/`unauthorized` is not an error.
* **Logs:** `get_profile_picture: …` with `target_hash` (8 hex), `target_kind` and `class` (`timeout`, `url_rejected`, `dial_rejected`, `bad_image`, `http_status`, `other`). Many `url_rejected`/`dial_rejected` = WhatsApp changed CDN (review the allowlist in `internal/profilepic/fetch.go`, DECISIONS no. 86) or something anomalous: notify DevForge.

## 5. Re-pairing WhatsApp (QR or code)

```bash
docker compose exec wa-mcp /wa-mcp pairing-window 15m          # opens the window (max. 1 h)
# QR: $DATA_DIR/pair/qr.png, or in the browser at http://127.0.0.1:8081/pair (asks for the admin key: secrets/admin_api_key)   (the agent takes the image to the owner)
docker compose exec wa-mcp /wa-mcp pair-code +<cc><number>     # alternative: 8-character code in $DATA_DIR/pair/code.txt
```
On the phone: WhatsApp → Linked devices → Link a device. After `logged_out` the kill switch is in `halt`: with the connection **online**, `killswitch off` + `rm $DATA_DIR/control/KILL`. `archive.db` is **never** deleted. Each new pairing resends history sync: the archive deduplicates.
If compromise is suspected: on the phone *Linked devices → log out* (generates `logged_out` → `halt`), `killswitch on halt`, revoke keys (§8).

## 6. Chat exclusion (the agent's exclusion list)

* `docker compose exec wa-mcp /wa-mcp chat deny <jid>` — the chat disappears from **all** tools (reading, search, statistics, sending → `chat_denied`), immediate effect; the messages remain archived (and in the backup).
* `chat allow <jid>` reverts; `chat denied` lists.
* Actually deleting a chat's data requires a separate operation (there is no tool, on purpose): ask DevForge; it also implies deleting it from the backups (restic `forget` of the snapshots that contain it).

## 6.1 Agent webhook (Stage 2c)

Enabled by `WA_MCP_WEBHOOK_URL` in `.env` (without the variable, the worker does not start). Secret in `secrets/webhook_secret` (600) mounted at `/run/secrets/webhook_secret`. Signatures: `X-Hub-Signature-256` (HMAC of the raw body, GitHub style) and `X-WA-MCP-Timestamp` / `X-WA-MCP-Signature` / `X-WA-MCP-Delivery`. Does not send the owner's own messages (`from_me`, any device, including MCP). Respects the type filter and the exclusion list. Free-form content only in `untrusted_content`; `muted` (bool or `null`) and `archived` (bool) go in the metadata. Synthetic test event (no real data): `docker compose exec -T wa-mcp /wa-mcp webhook test`. Payload details: [SCOPE-ADDITIONS.md](SCOPE-ADDITIONS.md). Secret rotation: §8.

**Verifying the signature at the receiver** (already implemented and verified in the agent's receiver):
* `X-Hub-Signature-256` = `sha256=` + hex(HMAC-SHA256(secret, raw body)) — GitHub style;
* `X-WA-MCP-Signature` = `sha256=` + hex(HMAC-SHA256(secret, "<X-WA-MCP-Timestamp>.<raw body>")); reject if the timestamp is older than ~5 min (anti-replay);
* always compare in constant time; the secret is the content of `secrets/webhook_secret` (the same one the receiver stores).
`webhook test` uses the same path and headers.

## 7. Disk full

* **Data disk (media, raw, backups):** ≥ 90 % alert; ≥ 95 % media downloads **stop by themselves** (the jobs stay queued; text keeps being archived; resumes below 93 %). Threshold: `WA_MCP_MEDIA_PAUSE_PCT` (50–99, default 95).
  To free space: delete old copies listed in the report (owner's decision); reduce retention (`backup.sh` → `RET`); move unrelated data off the disk. Do **not** run `docker prune` without checking what it deletes.
* **`wa_db` volume (internal):** ≥ 90 % alert, ≥ 97 % critical: `docker system df`, old images/build caches (`docker builder prune`) — the agent performs the approved cleanups.
* The backup fails safely when out of space (alert `backup_failed`); it never writes to the internal disk by mistake (it uses `--mount`, which does not create folders).

## 8. Key and secret rotation

Secrets: 600 files in `~/wa-mcp/secrets/`. **Never** in chat, e-mail, repository or logs; only the path is communicated.

| Secret | When to rotate | How | Effect / restart |
|---|---|---|---|
| **Agent key** (`client_api_key`) | 90 days (expires; `warnings: api_key_expiring_soon` 14 days before) or suspected leak | `docker compose exec -T wa-mcp /wa-mcp key rotate <key_id> > secrets/client_api_key.new && chmod 600 secrets/client_api_key.new`; the agent switches to the new file; confirm with `get_connection_status`; `mv` it over the old one. The old one stays valid for **7 more days** (overlap) or is revoked right away: `key revoke <key_id> "reason"` (immediate effect, also invalidates its signed URLs) | no restart |
| **Key leak** | now | `key revoke <id>` + `killswitch on read_only` + `audit` + create a new one (`key create --name agent-prod`) | no restart |
| **admin_api_key** | 12 months or suspicion | `openssl rand -hex 32 \| tr -d '\n' > secrets/admin_api_key && chmod 600 secrets/admin_api_key`; `docker compose up -d wa-mcp` | restart; the browser logs in again at `/pair`; `alerts-notify.sh` reads the new file by itself |
| **webhook_secret** | 12 months or leak | `openssl rand -base64 48 \| tr -d '\n' > secrets/webhook_secret && chmod 600 …`; give the agent the path; the agent updates the receiver; `docker compose up -d wa-mcp` | restart (pending deliveries stay queued and are retried) — bundle it with another restart |
| **url_signing_key** | 12 months or leak | same process, file `secrets/url_signing_key` | restart; signed URLs in circulation (≤ 15 min) stop being valid |
| **api_key_pepper** | only if leaked (invalidates **all** keys) | new file, restart, **recreate** all keys (`key create`) and hand them over | restart + the agent has no access until it receives the new one |
| **cf_tunnel_token** | leak | Cloudflare → Zero Trust → Tunnels → rotate token; write it to `secrets/cf_tunnel_token`; `docker compose up -d cloudflared` | only restarts the tunnel (not wa-mcp) |
| **restic_password** | leak or 24 months | `openssl rand -base64 36 \| tr -d '\n' > secrets/restic_password.new && chmod 600 …`; `NEWPW=secrets/restic_password.new deploy/scripts/restic.sh key add --new-password-file /run/new_password`; `mv secrets/restic_password secrets/restic_password.old && mv secrets/restic_password.new secrets/restic_password`; confirm `deploy/scripts/restic.sh snapshots`; `restic.sh key list` and `restic.sh key remove <id of the old key, the one without *>`; store the new one in the vault/on paper and only then delete `.old` | no restart |
| **WhatsApp session** | suspicion | log out on the phone and re-pair (§5) | `logged_out` → halt |
| **Cloudflare Access** (optional, v1.1) | — | not enabled; see README | — |

## 9. Updating whatsmeow / the app

1. Branch/bump: `go get go.mau.fi/whatsmeow@latest && go mod tidy`, `go vet ./... && go test -race ./...`, `govulncheck ./...`.
2. `git pull && docker compose build wa-mcp` (the previous image stays as `wa-mcp:dev` until the next build — to roll back: `git checkout <commit> && docker compose build && deploy/scripts/up.sh`).
3. Run a `backup.sh full` **before** restarting; `deploy/scripts/up.sh` (one restart); `status`; `deploy/scripts/e2e-read.py`; if all is well, `e2e-send.py` (self-chat only).
4. `client_outdated`: the kill switch stays `read_only` until there is a new version and `killswitch off`.

## 10. Startup after a reboot (owner decisions, 2026-12-05)

Applied. Nothing was changed in power, disk encryption, TCC or auto-login settings, nor anything that would require sudo.

1. **Docker Desktop at login.** `AutoStart: true` in `~/Library/Group Containers/group.com.docker/settings-store.json` (Settings → General → *Start Docker Desktop when you sign in*). Docker's official login item is only registered the next time the app is opened; meanwhile the `local.wa-mcp-up` LaunchAgent runs `open -a Docker` if the engine is not yet responding. Script: `deploy/scripts/enable-docker-autostart.sh`.
2. **Mounting the data disk.** The data disk is an external disk. There is no `/etc/fstab` entry nor `noauto` flag: macOS automatically mounts external volumes when the disk is connected. Nothing was forced (that would require sudo). LaunchAgents and Docker Desktop **only start after the user logs in** — the owner has to log in; auto-login is **not** enabled.
3. **Containers and the data-disk guard.** All three services already had `restart: unless-stopped`. The binds use `create_host_path: false` (if the data disk has not been mounted yet, Docker does not create folders on the internal disk and the container does not start). The `local.wa-mcp-up` LaunchAgent (at login + every 2 min) waits for the sentinel at `$DATA_DIR/control/.wa-mcp-volume` and only then calls `deploy/scripts/up.sh`. It does not restart containers that are already healthy. Install: `deploy/scripts/install-launchd.sh install --hourly-files`.
4. **Backups only on the data disk.** No second destination. Accepted risk: a failure of the data disk loses the live media and its backup; the live database stays on the internal disk (`wa_db`).
5. **restic password.** The owner keeps it themselves (vault/paper). The `secrets/restic_password` file was not changed.
6. **Alerts.** macOS notifications (already in place, `alerts-notify.sh`) + the agent (watchdog handled by the agent). healthchecks.io or any other external channel was **not** set up.
7. **Old copies.** Old copies of the data (from before the move to the data disk) may be deleted only after confirming that production no longer uses them (live data in `/Volumes/<data-disk>/wa-mcp-data` + volume `wa-mcp_wa_db`). See docs/STAGE-REPORT-5.md and decision 58.

The Mac was not rebooted to test startup. Docker was not stopped nor the data disk unmounted (that would cause an interruption). The "already healthy" path of `ensure-up.sh` was verified in production (no-op).

## 11. The connection dropped / transcription is slow

**Connection (`internal/session`).** whatsmeow runs with `EnableAutoReconnect=false`: reconnection is done by the supervisor (backoff 2 s → 5 min with jitter, reset after 10 min of stability).

| Event | What happens |
|---|---|
| `Disconnected`, `ConnectFailure` (503 etc.), error while connecting | reconnects by itself with backoff; `offline_10min` (ALTO) if it goes beyond 10 min without a connection |
| `KeepAliveTimeout` | counted; if keepalives have been failing for > `[session] keepalive_max_fail_s` (120 s) the **watchdog** tears down the socket and reconnects (previously, a half-open socket stayed "online" forever) |
| connected but **no events** for > `[session] silence_reconnect_min` (90 min; `-1` disables) | the watchdog reconnects (alert `connection_watchdog`, AVISO, which resolves itself after 10 min of stability) |
| `LoggedOut`, logout `ConnectFailure` | does **not** reconnect: kill switch `halt`, state `logged_out`, CRÍTICO alert `session_ended`; re-pair (§5) |
| `StreamReplaced` | does not reconnect (never two instances): CRÍTICO alert; check who else is using the session and restart the service |
| `TemporaryBan` | stops until the ban ends, but the automatic `halt` kill switch stays on: afterwards, `killswitch off` manually |
| `ClientOutdated` | kill switch `read_only` + alert; update whatsmeow (§9) |

Diagnosis: `connlog` (above). `watchdog_reconnect` in the history = the watchdog acted (the detail says why); if it repeats, check the Mac's network/Docker (sleep, Wi-Fi).

**Transcription (`internal/transcribe`).** Priority queue (`transcription_jobs.priority`): 0 = real time (message < 30 min old at ingestion), 1 = requested via `get_transcription`, 2 = backfill (old message delivered late, e.g. after an outage). Serves 0 → 1 → 2; after every 4 consecutive priority-0 jobs it gives a slot to 1/2 (no starvation); in backfill, the most recent messages first. Each whisper request has a timeout proportional to the audio duration (3–15 min). Every **new** audio/PTT (received or sent) automatically enters priority 0 as soon as the media has finished downloading. History sync by itself does not create jobs: the backlog of the last 60 days already downloaded is run once with `transcribe-backlog --days 60 --ready-only` (never requests a redownload nor a resend from the phone; skips expired/failed/not_available; it is idempotent). Jobs persist in the table and resume after a restart. Concurrency 1 ( `[transcribe] concurrency` / `WA_MCP_TRANSCRIBE_CONCURRENCY` ); the whisper container uses `WHISPER_THREADS` (default 4, to leave headroom on the host). **No audio file is ever deleted** — there is no media GC. In the read tools, `has_transcription` and `media.duration_s` stay in the metadata and the text in `untrusted_content` carries the `[áudio M:SS]` prefix; FTS indexes the text without the prefix. `get_connection_status` → `archive.pending_transcriptions_live` and `archive.oldest_pending_live_transcription_age_s` show whether real-time audio is waiting.

### 11.1 Transcription via Gemini Transcribe (optional, with fallback to whisper)

With `GEMINI_API_KEY` set, the worker first transcribes via **Gemini Transcribe** (`gemini-transcribe-1`, Gemini REST API, inline audio, always `verbatim` mode) and, if the call fails (network, timeout, HTTP ≠ 200 including 429/5xx, invalid JSON, empty text), **the same job** transcribes via local whisper. Only if whisper also fails does the normal retry kick in. Without a key, everything stays as before (whisper only, no per-audio warnings). Audio > 15 MB goes straight to whisper (inline upload limit).

**Enable** (a single restart):

1. In the deployment's runtime `.env` (outside git; never in `.env.example` nor in the repository), add:
   ```
   GEMINI_API_KEY=<key>
   WA_MCP_GEMINI_CUSTOM_VOCABULARY=Acme,Zentrix,Foobar   # domain terms (csv, max. 1000); fictitious example
   ```
   Optional (empty = default): `WA_MCP_GEMINI_TRANSCRIBE_MODEL` (`gemini-transcribe-1`), `WA_MCP_GEMINI_LANGUAGE_CODES` (csv, `pt-BR`; `auto` = automatic detection), `WA_MCP_GEMINI_DIARIZATION` (`true`: with 2+ voices the text comes in `Falante 1: …` / `Falante 2: …` lines — "Falante" = "Speaker"; only for audio up to 15 min), `WA_MCP_GEMINI_TIMEOUT` (seconds or Go duration, `300`). The same fields (except the key) exist in `[transcribe.gemini]` in `config.toml`.
2. `deploy/scripts/up.sh --no-deps wa-mcp` (recreates only `wa-mcp`; whisper keeps running as the fallback).

**Verify:**

- Startup log: `docker compose logs wa-mcp | grep 'transcription: provider'` → `provider gemini (fallback whisper.cpp)` with the model, languages and the **number** of vocabulary terms (never the key nor the terms). Without a key: `provider whisper.cpp`.
- Per audio: `docker compose exec -T wa-mcp /wa-mcp transcribe-queue` (2nd table: transcriptions by engine/model/language, no content; equivalent to `SELECT engine, model, language, count(*) FROM media_text GROUP BY 1,2,3`) → `gemini | gemini-transcribe-1 | pt-BR` for what came from Gemini and `whisper.cpp | ggml-small-q5_1 | pt` for what came from whisper. `transcription_jobs.model/language` reflect the provider actually used.
- Fallbacks: `WARN transcription: primary provider failed; using whisper` lines with a generic `reason` (`gemini: http 429`, `gemini: timeout`, `gemini: network error`, `gemini: invalid response`, `gemini: empty text`). They never contain the key, the response body nor the transcribed text.

**Disable:** delete (or empty) `GEMINI_API_KEY` in the runtime `.env` and repeat step 2. What has already been transcribed by Gemini stays in `media_text` (engine `gemini`) and continues to be served by `get_transcription`, search and the webhook; sha256 deduplication accepts any engine (an already transcribed audio is never sent to any provider again).

**Privacy:** with the key enabled, audio leaves for Google over the `edge` network (HTTPS). The key only goes in the `x-goog-api-key` header (never in the URL) and does not appear in logs, errors, `transcription_jobs.error` nor statistics.

## 12. Address book names (contacts)

- Status: `docker compose exec -T wa-mcp /wa-mcp contacts-stats` (counts only: with an address book name, with LID and PN, business name, push name only, last snapshot, last full sync).
- Names come from the phone's app state (via whatsmeow) and update by themselves: `events.Contact` live (add, rename, delete) and a snapshot of the contact store at startup, every 6 h (if it changed) and 15 s after each event. Logging: `contactos: sincronizados` lines (contacts: synced; counts only).
- If `com nome de agenda` (with address book name) is 0 after a few minutes online: the worker requests a full app state sync by itself (max. 1/day, without re-pairing). If it still stays at 0, the primary phone has not yet shared the sync keys — open WhatsApp on the phone and restart `wa-mcp` (`deploy/scripts/up.sh --no-deps wa-mcp`).
- Precedence of the displayed name: address book > business name > push name. `reprocess` rebuilds everything from the raw events (`other:ContactsSnapshot` / `other:Contact`).
- Never edit `session.db` by hand.


## 13. "A message did not arrive" (diagnosis)

1. `docker compose exec -T wa-mcp /wa-mcp connlog` — drops/reconnections; `offline_sync_completed count=0` = the server had nothing queued.
2. `docker compose run --rm --no-deps -T wa-mcp rawstats --hours 24 [--chat JID --minutes 120]` — messages per hour (received vs. mine, origin), raw events by type and, per chat, each raw event with "→ archived message?" (`msgs=`). Counts/times only.
3. `docker compose run --rm --no-deps -T wa-mcp rawdecode [--chat JID --minutes 120]` — classifies `message` events (text, protocol, `sender_key_distribution`…) and the proto field names, without content. Without `--chat`: summary per class.
4. Raw event received but no message (`msgs=0`) with `sender_key_distribution`: this is the loss fixed in decision 73; the recovery worker requests the history from the phone by itself (12 h cycle, `WA_MCP_HEAL_INTERVAL`; ≤ 5 chats/cycle, `WA_MCP_HEAL_MAX_CHATS`; at most 3 requests per message and 3 per chat in 7 days — decision 85; logs `recovery: history request` / `recovery: request skipped` and the summary `recovery: history requested from the phone`; `wa-mcp heal-stats` shows how many are still missing). Event also missing from the raw events: look for `Error decrypting`/`undecryptable` in the logs (`docker compose logs wa-mcp | grep -i decrypt`).

## 14. "search_contacts failed" / panic in the logs
* Until 2026-12-07: `panic: runtime error: slice bounds out of range` in `mcpserver.fold` with concurrent contact searches
  (shared x/text transformer). Fixed in decision 76 (`sync.Pool`). If a panic shows up again:
  `docker compose logs wa-mcp 2>&1 | grep -n panic`, save the stack trace (without personal data) and notify DevForge.

## 15. Internal listener for a companion service (optional)

Lets a service in another compose project on the same host call `/mcp` without going through the tunnel. Off by default.

1. Create the network once: `docker network create --internal wa-mcp-internal` (another name: `WA_MCP_INTERNAL_NETWORK` in `.env`).
2. In `.env`: `COMPOSE_FILE=compose.yaml:compose.internal.yaml` (so that every script and command uses both files), then
   `deploy/scripts/up.sh --no-deps wa-mcp`. The log shows `internal listener active`.
3. Create a key for the companion with the scopes it needs: `docker compose exec -T wa-mcp /wa-mcp key create --name companion --scopes "read media"`.
4. The companion joins the same external network and uses `http://wa-mcp-internal:8082/mcp` (alias: `WA_MCP_INTERNAL_ALIAS`; port:
   `WA_MCP_INTERNAL_LISTEN`).

* **Routes:** `/mcp` and `/m/{token}` (signed downloads); everything else is `404`. `download_url` from `get_media` still carries
  `public_base_url`: a companion without Internet access replaces scheme and host with the internal ones and keeps the path (the token is valid on both).
* **`404` on `/mcp`:** the `Host` name is not in `internal_allowed_hosts` (the override sets it to the alias).
* **Network scope:** a Docker network opens every port the container listens on, so members of this one also reach 8080 (public listener;
  Bearer) and 8081 (admin; separate Bearer, except `/healthz`). Likewise 8082 listens on all of the container's networks.
  Connect only trusted services, and never give them `secrets/admin_api_key`.
* **Turn off:** remove `COMPOSE_FILE` from `.env` and run `deploy/scripts/up.sh --no-deps wa-mcp`.
