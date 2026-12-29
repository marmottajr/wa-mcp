# Decisions and spike report

## Owner's final decisions (05/12/2026, these override the specification)

| Topic | Spec | Owner's decision | Where it lives in the code |
|---|---|---|---|
| Platform | Docker on the host Mac | Same; portable (compose + volumes) | `compose.yaml`, `Dockerfile` |
| Exposure | Tunnel + Bearer; Access optional | Same; random subdomain; Access optional (not enabled) | tunnel `wa-mcp`, hostname `wa-<random>.example.com` |
| Read-only period | ≥ 7 days | **No** read-only period | Stage 4a when ready |
| Confirmation | `confirm_new_recipient` | **No** per-send confirmation, not even for a new contact | there is no confirmation step (option `require_new_recipient_confirm` removed — decision 64) |
| Limits | option A | **40/h, 250/day, 6/min per chat**; 1 recipient/request; audit; kill switch | `[send]` |
| TTS / voice note | Piper | **Phase 2** — no Piper/TTS for now; `send_voice_note_audio` also deferred (see below) | `piper` service removed from compose |
| Groups | — | Included; history sync + everything from now on | — |
| Retention | Question 4 | Keep everything (disappearing, view-once, deleted) flagged; **status/stories never** | `[archive]`, `raw.Excluded` |
| Backup | external disk + R2 | **Host Mac disk only**, no cloud | Stage 5 |
| Agent access | Question 7 | Full, with an exclusion list ready (`chats.mcp_denied`) | Stage 3 |
| macOS | — | Do not touch power/security settings | nothing is changed on the host |

## Technical decisions (DevForge)

1. **SQLite driver: `modernc.org/sqlite` instead of `mattn/go-sqlite3`** (spike b). Evidence:
   `internal/store/sqlite/db_test.go` (full DDL from the spec + FTS5 `unicode61 remove_diacritics 2`:
   "acao" finds "ação", prefixes and phrases) and `internal/wa/whatsmeow/adapter_test.go` (`sqlstore.NewWithDB`
   with the `sqlite` dialect, FKs on, tables created). Advantage: CGO-free binary → trivial multi-arch build
   and a distroless image without libc. Re-evaluate performance in Stage 2 (criterion p95 < 150 ms on 500 k messages).
2. **MCP SDK: go-sdk v1.9.0**, `Stateless: true`, `JSONResponse: true` (`application/json` responses, simpler
   behind the tunnel). Contract test with the real go-sdk client over `httptest`
   (`internal/httpd/httpd_test.go`). Spike (a) with the agent's real client: this is the E2E test through the tunnel URL.
3. **Authentication** with the go-sdk `auth.RequireBearerToken` middleware + our own verifier (HMAC+pepper) +
   per-IP brute-force lockout; `key_id` and scopes reach the tools via `TokenInfo`.
4. **Migrations:** our own embedded runner (`schema_migrations`), forward-only, instead of `goose`
   (fewer dependencies; same behaviour).
5. **Reconnection:** `EnableAutoReconnect=false` in the library; the supervisor does exponential backoff with jitter
   2 s → 5 min and a *reset* after 10 min of stability. `SynchronousAck=true`: the ack to WhatsApp is only sent after the
   event has been written (no losses on `kill -9`). Dedupe in `raw_events` by natural key
   (type|chat|sender|id) → redeliveries do not duplicate.
6. **Pairing:** only with a window opened locally (`pairing-window`, max. 1 h). The QR is renewed on every
   rotation (`pair/qr.png` + `qr.json` with `expires_at`); when a cycle of codes is exhausted, another one is opened while
   the window is open. Alternative via phone-number code (`pair-code`). `get_pairing_qr` via MCP
   stays disabled (`allow_remote_pairing=false`).
7. **Device profile:** `PlatformType=DESKTOP`, `RequireFullSync=true`, history sync limits at the maximum
   (3650 days / 10 GB); name "wa-mcp (arquivo)" (Portuguese for "archive"). The report on how much history arrived is produced
   after pairing (criterion 5 of Stage 1).
8. **Stage 1 without sending, structurally:** the `WAAdapter` interface has no message-sending methods.
   Only technical exception: the app-state recovery request (`BuildAppStateRecoveryRequest`) is a
   *peer message* to the owner's own phone (invisible, limited to 1×/h per collection), required by the spec.
9. **`send_voice_note_audio`** is also deferred to phase 2: it depends on the ffmpeg→ogg/opus+waveform chain,
   which is the same as for TTS; deferring everything together avoids a half-implementation.
10. **Transcription:** whisper.cpp (`ggml-small-q5_1`, pt) in its own container on an internal network — inside
    Docker on the Mac there is no Metal/GPU; whisper.cpp has optimised NEON and does not need Python. `medium` remains a
    config option if the quality of `small` is not enough (≈3× slower on CPU). An existing whisper container
    on the host (e.g. `rhasspy/wyoming-whisper`) is not reused, to keep things portable.
11. **Disk:** the host's internal disk was almost full when this was decided — media and
    history sync can fill the disk. Pausing media when the disk is ≥ 95 % full is a Stage 2 criterion; until then,
    keep an eye on it.

## Stage 0 spikes

| Spike | Result |
|---|---|
| (a) go-sdk v1.9.0 with the agent's real MCP client | go-sdk ↔ go-sdk contract test ✅; E2E through the tunnel with `curl` ✅ (initialize negotiated `2025-06-18`; tools/list; tools/call). All that remains is for the agent to connect its client with the key. |
| (b) `mattn` vs `modernc` with FTS5 + `sqlstore.NewWithDB` | `modernc` ✅ (see above). `mattn` not tested: only needed if `modernc` fails on performance. |
| (c) Piper → ffmpeg → ogg/opus | **Not done** — TTS deferred to phase 2 by owner decision. |
| (d) SQLite WAL on a named volume vs *bind mount* | Rule kept (named volume); comparative load test deferred to Stage 2 (with real data). |

12. **Catch-all Worker on the domain's zone:** if the zone has a `*/*` route to a Worker, the Worker answers for the tunnel hostname instead of the tunnel.
    Create a route **with no script** just for `wa-<random>.example.com/*`, so traffic goes straight to the tunnel. If the hostname changes, repeat the exclusion.
13. **Times in the pairing files** (`qr.json`) are in UTC (RFC 3339 with `Z`): the distroless image does not
    ship tzdata; the display timezone (`[server] timezone`) is applied to MCP responses from Stage 3 onwards.

## Log of 05/12/2026 (afternoon) — connection and external disk

14. **Connection bug after pairing (fixed):** whatsmeow ties the socket's lifetime (handler queue,
    keepalive) to the `context` passed to `ConnectContext`. The adapter passed a context with a *timeout* and
    cancelled it as soon as `Connect()` returned → the queue closed immediately, "Disconnected", and the supervisor
    went into a backoff loop, never reaching `connected` (the pairing itself had been saved).
    Now `Adapter.Connect` uses the process context; the caller's `ctx` only bounds the time to connect.
15. **Data on the external data disk `/Volumes/<data-disk>`:**
    `DATA_DIR=/Volumes/<data-disk>/wa-mcp-data` (media, raw, snapshots, uploads, pair, control) and the backup
    repository in `/Volumes/<data-disk>/wa-mcp-backup`. **The live databases (`archive.db`, `session.db`) stay on the
    named volume `wa_db`** (§1.7: SQLite WAL on a macOS/VirtioFS *bind mount* is a corruption risk); what
    protects the archive is the consistent daily snapshot (`VACUUM INTO`) in `snapshots/` (on the data disk) + backup.
16. **Protection against an unmounted disk (fail closed):** (a) the compose binds use
    `create_host_path: false` → without the disk, Docker does not start the container nor create folders on the internal disk;
    (b) sentinel file `$DATA_DIR/control/.wa-mcp-volume` (random ID = `WA_MCP_VOLUME_ID` from `.env`):
    `wa-mcp run` refuses to start (exit 78) without it, checks every 15 s and exits if it disappears, and the
    `healthcheck` fails; (c) `deploy/scripts/up.sh` validates before `docker compose up`.
17. **Secrets** live in `~/wa-mcp/secrets` (internal disk, 700/600): the external data disk is not encrypted and is mounted
    with `noowners` (owner permissions are not enforced), so it is no place for secrets.
18. **Spec v1.1:** `status_updates` removed (migration `0003`), `list_status_updates` does not exist;
    Cloudflare Access remains **optional and disabled** (owner decision; v1.1 of the document says
    "recommended" — see report).

## Log of 05/12/2026 (night) — Stage 2 (ingestion, media, 2b transcription, 2c webhook)

19. **Deterministic ingestion from the raw data** (`internal/ingest/process`): `raw_events` and
    history sync batches are applied in `received_ts` order; the stored times come from the raw data, so
    `wa-mcp reprocess` (on a `VACUUM INTO` copy, never the live archive) reproduces the tables and
    `wa-mcp dump` compares them (count + sha256 per table).
20. **Dedupe by the natural key** `(chat, wa_message_id)` with the canonical sender; the same message arriving
    live and in history is merged (the "deleted"/undecryptable placeholder is filled in if the content arrives).
21. **LID ↔ number:** the number is always stored when the mapping is known (my LID = my number).
    When a new mapping arrives, the LID's chat/senders/reactions/receipts/participants are merged
    into the number immediately (duplicates removed, children transferred).
22. **Out-of-order mutations** (edit/revoke/reaction before the message) are kept in `pending_mutations`
    (migration `0004`: canonical JSON, without requiring `raw_event_id`, because history does not have it) and applied
    when the message arrives. Current text = the revision with the most recent `edited_ts`; the most recent reaction wins.
    Property test: 25 permutations of the same sequence give the same state.
23. **Disappearing, view-once and deleted messages** are stored and flagged (`ephemeral_seconds`, `is_view_once`,
    `revoked_ts` with the original text preserved). **Status/stories never** (neither `status@broadcast` nor
    `INITIAL_STATUS_V3` batches).
24. **Short transactions**: blocks of 100 events, and history batches split into ~500 messages per
    transaction, so live raw data never waits for the writer; writing raw data retries on
    `SQLITE_BUSY`.
25. **Media** (`internal/media`): CAS `media/ab/cd/<sha256>.<ext>` on the data disk, tmp→fsync→rename, sha256
    verified, real type by *sniffing*; priority live (1) > history < 90 days (5) > old (8);
    403/404/410 → *media retry* to the phone (once, only media ≤ 7 days old — `WA_MCP_MEDIA_RETRY_MAX_AGE_DAYS` — and at most 1 request / 2 min; 24 h without a reply → `expired`). **Automatic pause
    when the disk is ≥ 95% full** (`WA_MCP_MEDIA_PAUSE_PCT`), resumes below 93%; text keeps coming in;
    alert and `media_paused_disk_full` in `get_connection_status`.
26. **Transcription (2b)**: `whisper` service (whisper.cpp v1.9.6 compiled on the Mac, small q5_1 model with
    verified sha256, `-l pt --convert`), internal network without Internet. Only **received** audio, live/offline
    (history is left for an explicit request in Stage 3); dedupe by sha256 in `media_text`; goes into FTS.
    Audio > 30 min is `skipped`.
27. **Webhook (2c)**: transactional outbox (same transaction as the message), signed POST
    `X-WA-MCP-Signature: sha256=HMAC(secret, "<ts>.<body>")` + `X-WA-MCP-Timestamp` + `X-WA-MCP-Delivery`,
    exponential backoff, 4xx (except 408/429) = permanent failure. **Disabled while `WA_MCP_WEBHOOK_URL`
    is empty** (nothing is queued). Secret in `secrets/webhook_secret` (600). No webhooks during
    reprocessing nor for history. `mcp_denied` chats and `from_me` (by default) excluded.
28. **Anti prompt-injection at ingestion**: no decision depends on the text (only type, JIDs, flags); tests
    with "command" messages (including self-chat) check that nothing happens other than storing them and that the
    webhook only has content inside `untrusted_content`.
29. **Group metadata** requested from the server at a low rate (1 request / 5 s, weekly refresh) and stored
    as raw `other:GroupMeta` (reprocessable without network).
30. **"Syncing" notifications on the phone (05/12):** the service does not repeat
    history sync requests (RequireFullSync is only sent at pairing; no code requests history/app state per connection).
    The notifications came from the initial full sync (119 batches) being interrupted and
    resumed on each of my restarts/tests and from the reconnections caused by deploys. To reduce requests to the
    phone, the *media retry* was changed to 7 days / 1 request per 2 min. See `SYNC_NOTIF.txt` in the report.

## Log of 05/12/2026 (late afternoon) — closing Stage 2 and Stage 3

31. **Old media:** the automatic *media retry* stays at ≤ 7 days; `redownload_media` (explicit request, priority 0)
    ignores that limit (30/h). Coverage of the 90 days (30.8 %) awaits an owner decision (STAGE-REPORT-2).
32. **On-demand transcription:** `get_transcription` queues audio that has no transcription yet (including history), 60/h,
    `wait_seconds` ≤ 60. Automatic transcription remains only for audio received live/offline.
33. **`request_history_backfill` disabled** unless `WA_MCP_BACKFILL_ENABLED=true` (it generates activity on the phone); 1/min, 20/day.
34. **Exclusion list via CLI:** `wa-mcp chat deny|allow|denied`, immediate effect (queries read `mcp_denied` on every request).
35. **Read contract:** `notice` at the top and `untrusted_content` per item with all free text; refs `m_<id>`;
    opaque cursors (24 h); dates without a timezone are rejected (`invalid_argument`).
36. **Reprocess** runs in a separate container and writes to the `wa_db` volume (not to the snapshots *bind mount*, which is slow on
    macOS); `ResetDerived` with `foreign_keys=OFF` on the copy. Note: `messages.quoted_message_id` has no index (merges are rare).
37. **Logs:** whatsmeow output is always redacted (quoted text and long numbers) and at WARN level; `query` redacted in `tool_calls`.
38. **Stable schemas:** golden test + generated `docs/MCP-TOOLS.md` (`UPDATE_GOLDEN=1`).

## Log of 05/12/2026 (night) — Stage 4 (sending with guards)

39. **Old media — owner's option a):** no recovery campaign; `redownload_media` only on request (30/h).
40. **Single, serialised sending pipeline** (`internal/send.Service.Execute`, mutex): kill switch → sending enabled →
    recipient validation (JID/E.164; never a name; status/broadcast/newsletter and `send_blocked` → `recipient_not_allowed`;
    `mcp_denied` → `chat_denied`; unknown group → `not_found`) → idempotency (`client_request_id` + sha of the request)
    → new-contact quota (5/day, 15/week, no confirmation) → limits → anti-repetition → dry-run → connection →
    `pending` audit + outbox → minimum gap 3 s + 0–2 s → kill switch checked again → send → `sent|failed`.
41. **Limits (sliding windows over `send_audit`, only non-exempt `outcome='sent'`):** global 40/h and 250/day; per chat
    6/min and 60/h; voice 10/h, media 20/h, reactions 30/h, edits 20/h; `mark_as_read` 60/h separately (does not count towards the global limit).
    Reactions and edits count towards the global limit, not the per-chat limit.
42. **Exemptions:** only the self-chat (own PN/LID) and `WA_MCP_SEND_EXEMPT_CHATS` (empty until the agent provides the JID of the
    "resumos" ("summaries") group). Exempt sends are still audited (`limit_exempt=self_chat|allowlist`) and subject to the kill switch,
    validation and idempotency; they do not use up the new-contact quota.
43. **Automatic kill switch (read_only):** 3 consecutive failures; > 2× the hourly limit in attempts within 10 min; ≥ 10
    new-contact blocks/h (≥ 5/h only alerts). `halt` closes the socket immediately (`Supervisor.Kick`) and does not reconnect until
    `wa-mcp killswitch off` (CLI only). Startup: `Recover()` marks interrupted sends as `failed` — never resends.
44. **Repeating the same `client_request_id`:** returns the previous result (`duplicate:true`) with no new audit row;
    with different content → `duplicate_request`. Dry-run and validation errors do not write to the audit.
45. **No link previews** (the server never fetches third-party URLs) and **no "typing" indicator**.
46. **Source URLs (`send_media` source.url):** https only, ≤ 3 https redirects, IP checked at *dial*
    (private/loopback/link-local/CGNAT/multicast refused), ≤ 25 MB. Uploads: PUT or multipart, O_EXCL, optional sha
    verified, MIME confirmed by *sniffing* (415 if it does not match), deleted 1 h after being used/expiring.
47. **Sent media:** images re-encoded (removes EXIF; webp→jpeg), thumbnail ≤ 320 px; video via ffprobe/ffmpeg
    (copied if already h264/aac, otherwise transcoded); voice note → ogg/opus mono 48 kHz 32 kbps, validated with ffprobe,
    ≤ 15 min and ≤ 16 MB, 64-point waveform. Static ffmpeg/ffprobe (`mwader/static-ffmpeg:7.1`) in the distroless image.
48. **Sent messages enter the archive** through the same raw-data path (`raw_events`, `sent_via=wa-mcp`, `source='sent'`),
    deterministic on *reprocess*; sent media goes into the CAS (`media_files`).
49. **`edit_message`:** own text only, ≤ 15 min (`details.rule` `only_own_text` / `edit_window_15min`).
    `reply_to_message`: the quoted message must be from the same chat. `mark_as_read`: by default up to the last received message (≤ 7 days).

## Log of 05/12/2026 (night) — Stage 5 (operations and hardening)

50. **Backup = `wa-mcp snapshot` + restic in a container.** The database is never copied live: `VACUUM INTO` → `integrity_check` → per-table counts →
    zstd → manifest (sha256, counts, `events_feed` max seq) in `$DATA_DIR/snapshots/` (14 most recent; only `archive-*.db.zst`). restic
    (`restic/restic:0.20.0`, no network, `--mount` so it never creates folders on the internal disk) copies snapshots + `config.toml` (tag `db`) and media + raw
    (tag `files`) to `/Volumes/<data-disk>/wa-mcp-backup/restic-repo`. Outside the backup: `session.db`, `secrets/`, `uploads/`, `pair/`, `control/`.
    restic runs in Docker (and not via Homebrew) because Docker is already mandatory, already has access to the data disk, and launchd does not need to read `/Volumes/<data-disk>`.
51. **Retention:** tag `db` 7 daily/8 weekly/24 monthly/5 yearly; `files` + 24 hourly; `forget --prune` on every run; `restic check
    --read-data-subset=5%` on day 1. Scheduling: user LaunchAgents (`gui/<uid>`): daily 04:00, media hourly (:17, ≈ 3 s), monthly drill (day 2, 05:30; the spec said quarterly, it is cheap), 5-min watcher.
52. **Full, isolated restore drill** (`restore-drill.sh`): restores everything from restic to a temporary folder on the data disk, puts the database back on a new Docker volume
    in a container without network and checks integrity, sha256, the count of ALL tables, FTS5, `events_feed`, 200 media hashes, file count and `migrate`.
    `restore.sh` (real restore) never deletes: it moves the old `archive.db` to `replaced-<date>` and restores only missing media (`--overwrite never`).
53. **Alerts without an external channel (for now):** `alerts` table (one open per code, persists across restarts) + `control/alerts.jsonl` + log, exposed in
    `get_connection_status` (`alerts`, `warnings: alert_<code>`, `disk`, `backup`) and `get_archive_stats`. 60 s monitor in the service (offline > 10 min,
    kill switch, disk, backup late/failed, drill failed, phone with no events for 10 days, webhook). On the Mac, the `alerts-notify.sh` watcher (5 min) with
    macOS notification and detection of "service not responding". Fixed texts: never message content. The agent (watchdog, handled by the agent) reads the status and notifies
    the owner. Healthchecks.io / any external destination: **not set up** (decision of 05/12/2026).
54. **Media pause on disk usage** (already present since Stage 2) gained a persistent alert and a test of the cycle: ≥ 95 % pauses (jobs stay queued, text keeps coming), resumes < 93 %; `WA_MCP_MEDIA_PAUSE_PCT`.
55. **Index `ix_msg_quoted_id`** (migration 0006) — closes the open item of `messages.quoted_message_id` having no index.
56. **Run log** in `backup_runs` via `wa-mcp backup-report` (the scripts report via `docker compose exec`); the `backup_stale` alert counts 30 h since the last successful `db`
    (30 h grace period from startup if there has never been a backup).
57. **Docker Desktop auto-start and automatic mounting of the data disk: NOT enabled** in Stage 5 (a constraint at the time). **Superseded by decision 59** (05/12/2026, night).

## Log of 05/12/2026 (night) — owner decisions after Stage 5

58. **Old copies deleted**, after `docker inspect` / the mounts confirmed that production did not use them
    (live data: volume `wa-mcp_wa_db` on the internal disk, media/raw/snapshots in `/Volumes/<data-disk>/wa-mcp-data`; a leftover data copy in the home directory was a different device/inode).
    Removed: leftover pre-migration and pre-stage data copies (some contained a `session.db`), backup copies of the old config and `.env`,
    reprocessing logs and timestamp files, and an empty test Docker volume. **Kept:** the whisper image in use. Production stayed healthy.
    General rule: old copies can be deleted after confirming that production no longer uses them.
59. **Automatic start at login, without sudo or security changes.** `AutoStart: true` in Docker Desktop's `settings-store.json` (user);
    LaunchAgent `local.wa-mcp-up` (`ensure-up.sh`, RunAtLoad + every 2 min) runs `open -a Docker` if the engine does not respond, waits for the data disk's sentinel
    and calls `up.sh` only if `wa-mcp` is not healthy yet. The three services already had `restart: unless-stopped`. The external data disk
    (no `fstab`/`noauto` entry) already mounts on its own when connected; nothing was forced (that would require sudo). Auto-login, disk encryption, TCC and power: untouched.
    The Mac was not restarted, nor was the data disk unmounted / Docker stopped, to rehearse a cold start (it would interrupt production).
60. **Backups only on the data disk** — at the owner's request; no second destination was added. Accepted risk (live media and the media backup on the same physical disk).
61. **restic password:** the owner keeps it themselves. `secrets/restic_password` was not changed.
62. **Alerts:** macOS notifications (already in place) + the agent (handled by the agent). Healthchecks.io was not set up.

63. **New-message webhook enabled for the agent (Stage 2c, 05/12/2026).** URL in `WA_MCP_WEBHOOK_URL` (env);
    secret in `secrets/webhook_secret` (600, 50 bytes, copied by the agent; the bootstrap one was replaced).
    Additional `X-Hub-Signature-256` signature (HMAC of the raw body, GitHub standard) on top of the `X-WA-MCP-*` headers.
    Payload includes `message.muted` (*bool or null) and `message.archived` (bool). `from_me` is not queued
    (any device, including sends via MCP). Type filter and exclusion list kept.
    The `wa-mcp webhook test` command delivers a synthetic `event=test` event through the same path as the worker.
    Channel: only the agent + macOS notifications; no healthchecks.

## Code review round (05/12/2026)

64. **Send confirmation: removed, not implemented.** Check: `send.require_new_recipient_confirm`
    was only in `config.go`/`config.example.toml`/docs; **no code read it** (the sending service never had a
    confirmation step) and the `new_recipients.confirmed_by` column only stored the `key_id` of the 1st send. It was
    an apparent protection. Removal was chosen: a two-step flow with a single-use token returned to the *same*
    MCP client does not protect against a compromised or injection-induced agent (it confirms by itself); it would only be worth it
    with human approval over a channel outside MCP, which the owner does not want (direct sending when the owner says so).
    Done: field removed; **setting the option to `true` makes startup fail** with a clear message (`false`/absent
    is still accepted); migration 0007 renames the column to `first_sent_by`; docs fixed. The real protections, now
    documented as such: new-recipient quota (5/day, 15/week), limits (40/h, 250/day, 6/min per chat),
    one recipient per request, audit, kill switch, and received content never triggers actions. If there is ever a
    confirmation, it will be an out-of-band human channel (a new decision).
65. **Authenticated admin port.** `127.0.0.1:8081` requires `Authorization: Bearer` even on localhost
    (SSRF/other processes/containers on the same host). Its own secret `secrets/admin_api_key` (600, `bootstrap.sh`,
    compose secret → `/run/secrets/admin_api_key`; `admin_key_file`/`WA_MCP_ADMIN_KEY_FILE`), constant-time
    comparison (SHA-256 + `ConstantTimeCompare`), never logged, fails closed (503 without a key). Only open endpoint:
    `/healthz` (just `ok`, used by the container HEALTHCHECK and `ensure-up`). `/pair` in the browser: key form →
    session cookie (HttpOnly, SameSite=Strict, value = HMAC of the key, never the key). Host scripts use
    `deploy/scripts/lib-admin.sh` (key via curl's stdin, not in `ps`). `wa-mcp status` (CLI) uses the key.
66. **Configurable timezone.** `[server] timezone` (IANA) in `config.toml`, or `WA_MCP_TIMEZONE`; default
    **UTC** (documented); an invalid timezone refuses to start; tzdata embedded. Nothing hard-coded. Each installation
    sets its timezone in `config.toml`. The compose `TZ` was removed (logs in UTC).
67. **No personal data in the repository.** Names, phone numbers, JIDs, e-mails, user paths, hostnames and tunnel
    IDs became placeholders/config; Go module `wa-mcp`; launchd labels `local.wa-mcp-*` (prefix configurable
    via `WA_MCP_LAUNCHD_PREFIX`); the client key for the e2e scripts is `WA_MCP_API_KEY_FILE` (default
    `secrets/client_api_key`). Git history was **not** rewritten; see report.

## Round: transcription queue and session drop (06/12/2026)

68. **Connection watchdog.** Cause: with `EnableAutoReconnect=false` whatsmeow never restarts the connection on a
    keepalive failure (`keepalive.go` only does so if auto-reconnect is enabled) and the supervisor only logged the event. A
    half-open socket (Mac sleep, Wi-Fi/Docker network drop) stayed at `IsConnected()=true`, status «online», with no
    `offline_10min`. Now: keepalives unanswered for > 120 s force a reconnection (`watchdog_reconnect` in the
    `connection_log`, `AVISO` (warning) alert `connection_watchdog`); and a silence watchdog (no event for > 90 min) does the
    same — configurable in `[session]`. The `logged_out/banned/...` status is no longer overwritten by «offline» under the
    `halt` kill switch. Kept by decision: LoggedOut/StreamReplaced/TemporaryBan do not reconnect (clear alert, no
    loop). New `wa-mcp connlog`.
69. **Prioritised transcription queue.** Before: FIFO by `next_attempt_ts` (old audio ahead of new audio).
    Now `transcription_jobs.priority` (migration 0008): 0 real time, 1 request (`get_transcription`), 2 backfill (> 30 min
    between the message time and ingestion); 1 slot in every 5 for lower-priority jobs; most recent backfill
    first; per-request whisper timeout proportional to duration. The webhook (`transcription_pending` / `audio_transcribed`)
    does not change. New `wa-mcp transcribe-queue` and two additive fields in `get_connection_status.archive`.

70. **New-recipient quota: 5/day and 15/week** (06/12/2026, owner's request). Before: 3/day and
    10/week (original option A). Only these two values in `DefaultLimits()`; `same_text_max_recipients_24h`
    stays at 2 and the other limits do not change. `config.toml` `[send]` does not override these fields (`sendLimits`
    only applies per-chat/global/gap/jitter).

71. **Automatic transcription of all new audio/PTT (received and sent)** (06/12/2026, owner's request).
    Previously only received audio (`!from_me`) was queued. Now all new audio enters the queue with priority 0
    as soon as the media finishes downloading (the priority from decision 69 applies: live jumps the backlog).
    One-off backlog: `wa-mcp transcribe-backlog --days 60 --ready-only` — only media already `done` in the last 60 days;
    never requests a redownload or a resend from the phone; ignores expired/failed/not_available; idempotent.
    Display: `has_transcription` and `media.duration_s` stay in the metadata; the text in `untrusted_content`
    (list/search/context/get_transcription) carries the `[áudio M:SS]` prefix. The text in `media_text`/FTS does not
    carry the prefix, so search still finds the words. **No audio file is deleted**
    (there was no media GC; it stays that way). CPU: concurrency 1 (configurable) and whisper with
    `WHISPER_THREADS` 4 by default (out of 10 cores); jobs persist and resume after a restart.


72. **Names from the phone's address book (06/12/2026, owner's request).** The primary phone syncs the address book to
    linked devices in the `critical_unblock_low` app state. whatsmeow stores it in its contact store **without emitting
    events during the full sync**, and only emits `events.Contact` on subsequent changes — which is why, until now, no contact
    had an address-book name. Now: (1) the `internal/contacts` worker reads that store (read-only, through the library's API;
    never `session.db` by hand), writes batches as raw `other:ContactsSnapshot` (reprocessable without network) at startup,
    every 6 h (only if it changed: hash) and 15 s after each live `events.Contact`; (2) if the address book has not arrived, it requests
    **one** full app-state sync (`FetchAppState(critical_unblock_low, full)`; at most 1/day; without re-pairing);
    (3) source `address_book` (this is what the API shows in `names[].source`; «agenda» (address book) = `address_book`); renaming
    replaces the old name, an empty action/removal deletes it; (4) `display_name` = address book > business name
    (`verified_business`) > push name (the other names stay in `names`); recalculated on every change and on the LID↔PN merge;
    FTS (`sender_name`, the DM's `chat_name`) is reindexed when the displayed name changes; (5) the name applies to both the LID and the
    PN (same identity; the snapshot carries the library's mapping and aggregates both forms — an empty PN form never
    deletes the LID form's name); (6) the `chat_name` of DMs (MCP and webhook) becomes the person's name, and only after that the name
    that history brought for the chat; groups do not change. MCP/webhook contracts with no new or removed fields.
    **Intended side effect (specification §guards, rule 7):** anyone in the address book counts as a «known
    recipient» for the new-recipient quota. New `wa-mcp contacts-stats` (counts only).

73. **Lost group messages: a «key-only» event took the content's place** (07/12/2026, owner's case). A
    group message arrives as two ciphertexts with the same id — the sender key distribution (SKDM, `pkmsg`) and the
    content (`skmsg`) — and whatsmeow emits one event per ciphertext. The raw store deduplicated `message` by
    `(chat, sender, id)` with `INSERT OR IGNORE`: the key event (first) was kept, the content event was discarded
    as a «redelivery». Result: the message (received, or sent from the phone) never reached the archive, with no error or
    warning. It only happened when the key came along (first message from a sender/group after the key rotated).
    Fix: a fingerprint of the message content (hash of the protobuf, `Event.DedupeSuffix`) is part of the natural key —
    redeliveries of the same event are still deduplicated; events with different content and the same id are both
    stored and ingestion merges by id. **Recovery:** what
    was already lost remains as a «key-only» event with no message; the `internal/heal` worker finds it (14-day window) and asks
    **the primary phone** (never third parties) for the recent history of that chat, anchored on the missing message
    (`BuildHistorySyncRequest`, 1 request per chat, ≤ 15 chats per cycle, 30 s between requests, at startup and
    hourly). The phone returns the messages PRIOR to the anchor: the chat's most recent archived message is used if it is
    later than the missing one; otherwise the missing one itself, and the most recent message of a chat can only be recovered when another one arrives after it
    (up to 3 attempts, one per cycle). Each event is handled once (state `heal2:*`). To disable: `WA_MCP_HEAL_ENABLED=false`. This shows up as syncing on the phone; it is
    occasional (requests are only made if there are missing messages). The watchdog's `silent_1h30m` lost nothing: reconnections during
    night-time silence with `offline_sync_completed count=0` (the server had nothing queued). New content-free
    diagnostics: `wa-mcp rawstats [--chat JID]` and `wa-mcp rawdecode [--chat JID]`.

## Log of 07/12/2026 — signed webhook (verification) and masked logs

74. **Outgoing webhook: it was already signed; nothing changed in the sender or the receiver.** Verified in the code (`internal/webhook/worker.go`),
    in the production binary and in the status (`webhook_enabled: true`, `webhook_failed: 0`). Each POST carries:
    `X-Hub-Signature-256: sha256=<HMAC-SHA256(secret, raw body)>` (GitHub standard, which the agent's routine verifies),
    `X-WA-MCP-Timestamp` + `X-WA-MCP-Signature: sha256=<HMAC-SHA256(secret, "<timestamp>.<body>")>` (allows rejecting
    replays by time window) and `X-WA-MCP-Delivery` (idempotency). Secret in `secrets/webhook_secret` (600), minimum of
    32 bytes enforced at startup. Only configured receiver: the agent's webhook-triggered routine (URL in
    `WA_MCP_WEBHOOK_URL`). No new secret was generated and the routine does not need to change.
75. **Masked logs (owner's request, 07/12/2026).** New package `internal/logredact`, applied:
    * to the process's `slog` (JSON handler on stdout, and `slog.Default()` set right at the start of `main`, which covers the workers'
      fallbacks and the CLI), including attributes, errors and groups; free-text attributes (`text`, `caption`, `query`,
      `push_name`…) are always replaced;
    * to the whatsmeow library's output (the `RedactingLogger` wrapper now uses the same logic);
    * to the CLI's error messages (`die`).
    Rules: numbers/JIDs keep only the last 4 digits (`…1234@s.whatsapp.net`, device and server kept);
    WhatsApp message ids (hex 16–32) likewise (`…C7D8`); quoted text, XML element content and names in known
    whatsmeow phrases (`push name … for`, `… changed from … to …`) become `[text len=N h=xxxxxxxx]` (N = characters,
    h = 8 hex of the sha256, to correlate without revealing). Times, dates, counts, HTTP codes and sha256 do not change.
    Previously, hex message ids and unquoted names got through; JIDs were already masked. Tests with synthetic data in
    `internal/logredact`.

76. **Fix: panic in `search_contacts` with concurrent requests (07/12/2026, approved by the owner).** `fold`
    (lower case without accents, `internal/mcpserver/readutil.go`) used a single global `transform.Chain` transformer.
    `golang.org/x/text` transformers keep state and are not safe for concurrent use; with several MCP requests
    at the same time the state got corrupted and there was a `slice bounds out of range` panic (twice on 07/12; the HTTP server
    recovers the panic, the service did not go down, but the request failed). Fix: a `sync.Pool` of transformers — each call
    uses an exclusive transformer and returns it at the end (`transform.String` does `Reset()`). Concurrent test with `-race`
    (`fold_concurrent_test.go`): reproduces the panic before and passes after.

## Log of 09/12/2026 — group management (`groups` scope)

Reason: an agent could not add a person to a group where the owner is an admin (there were only `get_group_info` and
`list_groups`, read-only). New tools: `group_add_participants`, `group_remove_participants`,
`group_promote_admins`, `group_demote_admins`, `group_get_invite_link`, `group_reset_invite_link`, `group_create`,
`group_set_name`, `group_set_description`. Parameter/output/error details: [MCP-TOOLS.md](MCP-TOOLS.md) (manual section).

77. **New `groups` scope (do not reuse `send`).** Removing people, demoting admins, revoking/exposing the invite link
    and creating groups are powers of a different nature from sending a message, with larger and less
    reversible social consequences (a removed person does not come back by themselves; an exposed link lets anyone in). All the agents'
    current keys have `send`: reusing it would grant these powers **silently** to all of them, without an owner decision. The cost
    of the new scope is low: `wa-mcp key scopes <key_id> add groups` adds it to an existing key **without changing the
    token** (immediate effect; `Verify` always reads the database), so the deploy does not need to redistribute secrets.
    `key create` still defaults to `read media send admin_read` (`groups` is always explicit); `key rotate`
    copies the scopes. The group tools do not also require `send`, but they go through the same guards as sending and
    honour `send.enabled` (disabling sending also disables group management).
78. **Same infrastructure as sending** (`send.GroupService` uses `send.Service`): same mutex/serialised queue with
    minimum gap + jitter (group operations and messages do not run in parallel), same kill switch (any
    state ≠ `off` — `read_only`, `halt` or the `KILL` sentinel — blocks, also in `dry_run`, with `details.state`; it is
    checked again immediately before the call), same audit (`send_audit`, `recipient_kind='group'`,
    `content_kind group_*`), same outbox and the same `client_request_id` space (repeating → previous result with
    `duplicate:true`; same id with other parameters, or previously used for a send → `duplicate_request`; the request hash
    uses the normalised and sorted participants, so reordering or swapping E.164 for JID is the same intent), same
    `Recover()` at startup (half-done operations become `failed: interrupted`, never repeated). Migration 0009: columns
    `participants`, `participants_new`, `targets` in `send_audit` and `result_json` in `outbox` (per-participant result
    for idempotent repeats). Automatic kill switch: only transport/server failures (timeout, server error,
    no connection) count towards the "3 consecutive failures"; semantic refusals from WhatsApp (no permission, nonexistent group,
    406) do not, so that a permissions error in a group does not stop message sending. The burst detector counts everything.
79. **Own limits, separate from the message quota** (`[groups]` in the config; sliding windows over `send_audit`):
    20 operations/h and 60/day (except fetching the link), 30 participants/h and 100/day (sum of the requested participants),
    **10 participants unknown to the archive per day** (adding strangers to groups is a classic spam signal for
    WhatsApp — the equivalent of the new-recipient quota), 10 link fetches/revocations per hour, 3 groups
    created/day, at most 20 participants per call (configurable, 1–50). Group operations do **not** count towards
    the messages' `global_per_hour/day` (`globalCond` condition in `send.Service`) and the exemptions (self-chat/allowlist) do not
    apply to them. Conservative defaults; `groups.enabled=true` by default because no key has the `groups` scope
    until the owner grants it.
80. **Exclusion list:** a group with `mcp_denied` cannot be managed (`chat_denied`), just as it already cannot be read.
    A **participant** with `mcp_denied` (by number or by the mapped LID) → `chat_denied` (`rule=participant_denied`) on
    any action — adding, removing, promoting or demoting someone the owner hid from the agent is acting on that
    person. `send_blocked` prevents adding them. In `get_audit_log`, excluded JIDs in `targets` show as `[excluded]`.
    Only groups of type `group` known to the archive (communities and announcement groups are left out in this version).
81. **Validation and admin check.** `group_jid` must be `@g.us`; participants only by JID (`@s.whatsapp.net`,
    `@lid`) or E.164, never names; deduplicated; the owner's own number is refused in all actions (adding makes no
    sense, removing oneself = leaving the group, demoting oneself loses admin, on `create` the server adds the owner by itself).
    Before the actual change the server reads the group **live** (`GetGroupInfo`, one read request): owner not in it →
    `not_in_group`; not admin → `not_group_admin` (name/description only require admin if the group is locked). The live
    state also avoids useless requests: whoever is already in / not in / already admin comes back `skipped` without going to WhatsApp, and for
    remove/promote/demote the JID the group actually uses (PN or LID) is used. `dry_run` never calls WhatsApp:
    it checks the owner's role from the archive (`admin_check: archive`), which may be out of date.
82. **Structured per-participant errors; invitations never automatic.** `UpdateGroupParticipants`/`CreateGroup` return
    a code per participant: the MCP response carries `{input, jid, status, code, wa_code, message}`. The `jid` is
    **complete** in the response (the client needs it to act) and masked in logs (`logredact`; the service only logs
    the code and `audit_id`). 403 on add = privacy; if whatsmeow returns `AddRequest`, the response says
    `invite_possible: true` + `invite_expires_at`, but the invite code is **not** exposed or used: there is no tool
    to send invitations and the server never does it by itself (a conscious decision: an invitation is a message to a third party).
83. **Invite link: `groups` scope, audited, the secret is not stored.** Fetching it is a read on WhatsApp, but the
    link is a credential for entering the group — so it does not live under `read`: it requires `groups`, is audited
    (`group_invite_get`, with the **sha256** of the link for correlation, never the link), subject to the kill switch (a
    compromised key with the kill switch active must not be able to extract links) and to the `invite_link_per_hour` limit. It does not use
    `client_request_id` (repeating is harmless). `group_reset_invite_link` documents that **revoking = generating a new one**
    (there is no way to "turn off" the link in WhatsApp); the idempotent repeat does not return the link (the outbox never stores it):
    `invite_link_omitted: true` → use `group_get_invite_link`. The `name`/`description` arguments are now
    redacted in `tool_calls` (`<N chars>`), as `text`/`caption` already were. Names/descriptions (of the group and of the
    participants) always come back in `untrusted_content`.
    **Outside this version:** sending invitations (invitation message with the `add_request`), leaving groups, approving join
    requests, changing settings (lock, only admins send, disappearing messages), communities. (The group photo was added on 10/12: no. 84.)

## Log of 10/12/2026 — group photo

84. **`group_set_photo` and `group_remove_photo` (`groups` scope; 11 group tools in total).**
    * **Two tools, not one with an optional `image_base64`:** the same rule as the rest of the `group_*` tools (one action per
      tool). Removing the photo is a different and irreversible action; with a single tool, an empty `image_base64`
      or one forgotten by the agent would delete the group's photo instead of returning an error. Kept separate, each has its own schema
      (for replacement the image is mandatory) and its own `content_kind` in the audit. Both accept `chat_jid` as an alias
      for `group_jid` (agents use `chat_jid` in other tools); both with different values → `invalid_argument`.
    * **Pure Go processing** (`internal/send/group_photo.go`: `image/jpeg`, `image/png` and `golang.org/x/image/draw`,
      which was already a direct dependency because of `convert.go`; nothing new in `go.mod`, no ffmpeg or temporary
      files): declared mime ∈ {JPEG, PNG} → base64 size checked **before** decoding (the same limit
      as inline sends, `mcp.inline_max_upload_bytes`, 2 MiB) → magic bytes must match the mime (GIF/WebP/
      BMP/APNG refused: the group photo is static) → `DecodeConfig` checks the dimensions **before** decoding
      (64–8000 px per side, ≤ 40 MP: a 2 MiB PNG can declare 50 000 × 50 000 and ask for gigabytes when decompressing) →
      square centre crop → 640×640 with CatmullRom (the size WhatsApp uses; never upscales a smaller image) →
      compositing over white (JPEG has no alpha; black would be the default result and looks bad) → JPEG q85 stepping down
      until ≤ 150 KB. Re-encoding removes EXIF/GPS. The **64 px minimum** is deliberately low (small icons/logos
      are real cases); below that the photo becomes illegible in clients. Processing runs inside the queue mutex
      (tens to hundreds of ms; acceptable for a rare operation limited to 5/h).
    * **Same guards** as `GroupService.Execute`: kill switch (also in `dry_run` and again before the call),
      `send.enabled`/`groups.enabled`, known `@g.us` group, not excluded (`mcp_denied` → `chat_denied`), type
      `group`; idempotency in the outbox; `dry_run` validates and **processes** the image (the agent learns whether it would be accepted and
      at what size) but does not call WhatsApp. **Admin:** the photo is part of the "group info" controlled by the setting
      *Edit group info* (`GroupInfo.IsLocked` in whatsmeow) — exactly the name/description rule:
      with the group locked, only admins (`not_group_admin`, `rule=group_locked`); unlocked, any participant.
    * **Limits:** `photo_per_hour = 5`, `photo_per_day = 20` (`[groups]`), in addition to counting towards the general `ops_per_*`.
      Changing the photo repeatedly is visible to all participants (each change generates a notice in the group) and is an
      abuse pattern; 5/h is enough to fix a wrong choice.
    * **Audit with the hash only:** `send_audit.content_sha256` = sha256 of the **sent** JPEG (can be correlated with what
      WhatsApp shows), `bytes` = size, `content_preview` = fixed summary (`[group photo: 640x640, 48 KB]`). The bytes
      and the base64 are never stored (not in the outbox/`result_json`, nor in logs; `tool_calls` already masked any
      argument containing "base64" — confirmed by a test). The idempotency hash uses the sha256 of the **input** image: the
      same `client_request_id` with another image → `duplicate_request`.
    * `whatsmeow.ErrInvalidImageFormat` (406 from the server) → `wa.ErrGroupInvalidImage` → `invalid_argument` with
      `rule=invalid_image`; like the other semantic refusals, it does not count towards the automatic kill switch.

## Log of 11/12/2026 — recovery (`internal/heal`): strict limits and a 12 h cycle

85. **Fix: recovery asked the phone for history with no real limit («sincronização interrompida» ("sync interrupted") notifications).**
    In production, chats reached 16, 19 and 22 «attempts» (`heal2-try:<chat>`) despite `maxTopTries=3`.
    **Cause:** in `Worker.Once`, `RequestHistory` was **always** called, before looking at the counter; the
    `heal2-try:<chat>` counter was **per chat**, cumulative, never reset, and only decided when to mark the orphans as handled
    (`heal2:<chat>`). Past 3, each new orphan message at the top of a chat generated one more request (it was marked as
    handled right afterwards, but the request had already gone out). The limit of 3 never prevented a send and was not per message.
    With the hourly cycle (≤ 15 chats) this meant several syncs a day on the owner's phone.
    **Fix:**
    * **3 requests per missing message**, checked **before** sending. The message that counts is the chat's most recent missing
      message (chat + `wa_message_id`), even when the anchor sent is the later archived message
      («later» anchor): this way the limit does not change if the anchor changes between cycles. State `heal3-try:<16 hex of the sha256 of
      chat+id>`, persisted (survives restarts). It is only incremented after `RequestHistory` returns success. At 3, the
      message is marked handled and is never requested again (even if the `heal2:*` marker is lost). `RequestHistory` is only
      called in one place, after both checks.
    * **Per-chat ceiling: 3 requests in 7 days** (`heal3-chat:<16 hex of the sha256 of the chat>` = `count:window start`;
      the window starts at the 1st request and expires 7 days later). When skipped because of this ceiling, nothing is marked: the message is
      considered again when the window expires (if it is still within the 14 days of the recovery window).
    * **12 h cycle** (previously 1 h), `WA_MCP_HEAL_INTERVAL` (`time.ParseDuration`; invalid → 12 h and a warning; below
      1 h → 1 h and a warning). **≤ 5 chats per cycle** (previously 15), `WA_MCP_HEAL_MAX_CHATS` (1–50; invalid → 5 and a warning);
      it counts requests sent, not skipped chats. The time of the last cycle is kept in `heal-last-run`: at startup it only
      runs right away (after 3 min) if the interval has already elapsed; otherwise it waits for the remainder — a restart/deploy no longer causes an
      extra cycle.
    * **Logs:** INFO `recovery: history request` per request (`chat` and `msg_id` = 8 hex of the sha256, never the JID
      nor the id; `msg_attempt`, `chat_window_requests`, `count`, `anchor` = `later`|`missing`); INFO
      `recovery: request skipped` with `reason` = `msg_limit`|`chat_limit`. The cycle summary is unchanged. The field
      is called `msg_id` and not `msg` because `msg` is the message key in the `slog` JSON (it would be duplicated).
    * The old `heal2-try:*` keys are no longer read or written; **they are not deleted**. `heal2:*` is still in use.
    Worst case now: 2 cycles/day × 5 chats, and each chat ≤ 3 requests/week. Tests with an injectable clock
    (`Worker.Now`) in `internal/heal/heal_test.go`.

## Log of 12/12/2026 — profile picture (`get_profile_picture`)

86. **`get_profile_picture` (`read` scope; 40 tools in total).** Profile picture of a contact
    (`jid` `@s.whatsapp.net`/`@lid` or `phone`) or of a group (`@g.us`). `read` scope (the same as `get_contact`) so that
    existing read keys can use it without changes. Only registered when there is a WhatsApp client (not in stub mode).
    * **Input:** exactly one of `jid`/`phone` (neither or both → `invalid_argument`). `jid` goes through the `validJID`
      of the other tools and must end in `@s.whatsapp.net`, `@lid` or `@g.us` (no device; broadcast,
      newsletter and names → `invalid_argument`). `phone` uses the E.164 rule from sending (`send.PhoneJID`, the same `e164Re`;
      also accepts digits only with the country code) and does **not** call `IsOnWhatsApp` (does not use up the new-contact
      quota). `preview` (default `false` = high resolution).
    * **Exclusion list:** `chat_denied` if the target, or another JID of the same person (same identity, or LID↔PN in
      `lid_pn_map`), or the group, has `mcp_denied=1`. Checked **before** the cache: a chat excluded after being
      cached stops being served immediately.
    * **Kill switch:** `halt` → `kill_switch_active` (cuts all traffic to WhatsApp); `read_only` does not block
      (it is a read, like the other `read` tools). Client offline → `not_connected` (the cache still serves).
    * **Adapter:** `wa.ProfilePictureClient` (small interface, fakes in tests) → whatsmeow
      `GetProfilePictureInfo(ctx, jid, &GetProfilePictureParams{Preview})` with a 15 s timeout.
      `ErrProfilePictureNotSet` and `(nil, nil)` → `has_picture=false, reason=not_set`; `ErrProfilePictureUnauthorized`
      → `reason=unauthorized` (these are not tool errors). Other errors → `internal` (no details).
    * **Inline delivery, never the URL:** the CDN URL (with `oh`/`oe` tokens) stays on the server; the image comes back in
      `image_base64` (name aligned with `image_base64` of `group_set_photo` and with `data_base64` of `get_media`: it is the
      same idea, but the name says it is an image), with `mime`, `size_bytes`, `sha256` and `picture_id`. Inline ceiling =
      `mcp.inline_max_bytes` (the same `InlineMax` as `get_media`, 512 KiB): above it → `media_too_large` with
      `details.hint = "preview=true"`, `max_bytes`, `size_bytes`.
    * **Download with SSRF guards** (`internal/profilepic.Fetcher`): `https` only; host by name (never a literal IP), no
      userinfo, port absent or 443, ending exactly in `.whatsapp.net`, `.fbcdn.net` or `.whatsapp.com`
      (dot-prefixed suffix comparison, case-insensitive: `evilwhatsapp.net` and `whatsapp.net.evil.com` are
      refused). The IP is validated in `net.Dialer.Control`, **after** DNS resolution and against the address the
      socket connects to (protects against DNS rebinding): refuses loopback, private, link-local, unspecified, multicast,
      CGNAT and reserved blocks; port 443. No environment proxy, no cookies (no `Jar`), no credentials.
      Redirects: at most 3, each revalidated with the same rules. Total timeout 15 s; read through
      `io.LimitReader` with a 5 MiB ceiling (above → `media_too_large`). The MIME is detected from the **content**
      (`http.DetectContentType`) and must be `image/jpeg`, `image/png` or `image/webp`; the header is ignored.
      Download refused/failed → `media_unavailable`.
    * **Anti-abuse:** in-memory cache by (canonical jid, preview), TTL 5 min (also for `not_set`, `unauthorized` and
      `media_too_large`), up to 256 entries and 32 MiB (oldest evicted first), safe for concurrency; identical concurrent
      requests share a single call (singleflight). Limit of **120 calls to WhatsApp per hour** (cache
      misses only; hits and shared requests do not count) → `rate_limited` with `retry_after_s` and
      `details.rule = profile_picture_per_hour`; adjustable via `WA_MCP_PROFILE_PIC_PER_HOUR` (1–3600).
      Transient errors are not cached.
    * **Logs:** only `target_hash` (8 hex of the sha256 of the JID), `target_kind` (pn/lid/group), `preview` and the error class;
      never the URL, the bytes, the JID or the error text. The call is recorded in `tool_calls` like the others (arguments
      redacted; there is no base64 in the input).

## Log of 29/12/2026 — companion service support (all opt-in)

87. **Long-polling in `get_updates` (`wait_seconds`, 0–25).** An in-process notifier (`internal/feed`) is signalled after each
    commit that may add feed events; the call subscribes before querying, so a commit in between is not lost, and queries once more
    at the deadline. No database connection is held while waiting. Caps: 8 waiting calls per key, 32 in total; above them the
    call answers without waiting instead of failing (`rate_limited` tells the agent to stop, which would be wrong here). 25 s stays
    well below the tunnel's request timeout, and the MCP servers have no write timeout.
    * The go-sdk detaches the tool context from the HTTP request, so the request's `Done` channel travels in the token info. Only the
      wait looks at it: a send is still never interrupted halfway by a client that disconnects.
    * Shutdown releases the waiters (otherwise `Shutdown` would run into its 10 s limit). The key is checked again before
      delivering events after a wait: revocation stays immediate.
88. **`transcription_ready` event.** `events_feed.kind` has a `CHECK` with a closed list, which SQLite can only change by rebuilding the
    table. To keep the migration additive (0010), the event is stored as `chat_update` with the real kind in the new column
    `ext_kind`; it shares the `seq`, so there is a single cursor. Side effect: a binary older than 0010 opened on the same
    database shows these events as `chat_update` to clients that ask for that kind. Written in the transaction that closes the
    job (`done`, `failed`, `skipped`); the feed stores only the state, never the text. Independent of the webhook, which is unchanged.
89. **Internal listener (`[server] internal_listen`).** Off by default. Serves `/mcp` and `/m/{token}` only; no uploads and no admin
    routes. `allowed_hosts` lists the public hostname, so there is a separate `internal_allowed_hosts`. Proxy headers are neither
    required nor trusted there, and authentication lockouts are counted separately from the public listener.
