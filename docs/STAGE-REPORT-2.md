# Stage 2 report — ingestion, media, 2b transcription, 2c webhook

Date: 05/12/2026. Production on the macOS host (Docker), original WhatsApp session (no re-pairing).
Relevant commits: `ad4d7f7`/`f4f16df` (sync notifications), `7a3e9af`/`1ba0082` (redacted logs, natural dump),
`bc13c45`, `cf70593` (reprocess), `1f7220b` (media/transcription), `4c3ac1e` (Stage 3 close).

## Corrected numbers (replace those from Stage 1)

The 0-1 report estimated **122,245 messages** from the first history sync batches. After complete ingestion
of all batches (deduplicated by natural key), the archive has:

| Metric | Value |
|---|---|
| Messages | **447,544** |
| Chats | 402 (318 DM, 84 groups) — 0 `@lid` chats left to merge |
| Contacts | 3,513 |
| Reactions | 28,570 |
| View-once / disappearing / deleted (flagged, kept) | 150 / 138 / 1,763 |
| Total media | 63,095 — `done` 3,272 · `expired` 59,741 (all `media_gone` on the CDN) · `not_available` 71 · `failed` 6 (re-queued) · `pending` 5 |
| Transcriptions | 1 (explicit request, real 19 s note, `pt`, model small q5_1) |

## Acceptance criteria

| # | Criterion | Result |
|---|---|---|
| 1 | Per-chat count consistent with the phone (sample of 10) | ⏳ **needs the owner**: can only be compared by eye on the phone. Per-chat counts available via `get_archive_stats(chat_jid)`. |
| 2 | 100 % of media with `message_media` + `download_jobs`; ≥ 95 % of the last 90 days in `done` | ✅ 100 % with a job. ❌ **90 days: 30.8 %** (2,123 done, 4,760 expired) · **7 days: 98.8 %**. Cause: the WhatsApp CDN has already deleted files older than ~2 weeks; recovering them requires a *media retry* to the phone, which I limited to ≤ 7 days and 1 request / 2 min so as not to generate notifications/load on the phone (§30). **Owner decision** (see below). |
| 3 | `reprocess` reproduces the derived tables exactly | ✅ In a separate container (`docker compose run --rm --no-deps wa-mcp reprocess`), on a copy: 536 items in 1 min 40 s, 447,544 messages, 0 errors; **16/16 tables identical** by the natural dump (0 rows only-before / only-after). |
| 4 | Edits, revocations, disappearing/view-once, reactions, receipts, `from_me`, no status | ✅ tests `TestOutOfOrderEdit`, `TestEphemeralViewOnceRevokedKept`, `TestReceiptsStatus`, `TestStatusExcluded`, `TestDMReactionTargetChat`, `TestHistoryEditWithoutOriginal`; real data above. |
| 5 | No `@lid` × number duplication | ✅ 0 `@lid` chats; immediate merge when the mapping arrives (`TestLIDMerge`). The 24 h check goes in report 3. |
| 6 | FTS: accents, prefixes, phrases, p95 < 150 ms on 500 k | ✅ `TestFTSPerf`: p95 81 ms on 500 k synthetic; "acao" ↔ "ação", prefix and phrase covered. |
| 7 | Idempotency / ordering / `kill -9` | ✅ `TestOrderIndependence` (25 permutations), `TestLiveAndHistoryDedupe`; short transactions + natural key. I did not do a real `kill -9` in production (risk to the session); several restarts in the middle of ingestion without duplicates. |
| 8 | Disk ≥ 95 % → media pauses, text continues, alert | ✅ `TestDiskFullPauses`. |
| — | Recovery from `AppStateSyncError` | ✅ implemented in the adapter (`BuildAppStateRecoveryRequest`). |

### 2b transcription
- End-to-end **by explicit request via the public URL**: ✅ real 19 s voice note → `done`, `pt`, 397 characters, goes into the FTS.
- End-to-end **automatic, live**: ⏳ no received voice note has arrived yet since the service has been active
  (0 `ptt` received live since the service went live). The path is covered by `TestDownloadCASAndTranscriptionQueued`;
  I will confirm on the first real note.

### 2c webhook
Implemented with an outbox and HMAC. On 05/12/2026 the webhook was **enabled** for the agent (`WA_MCP_WEBHOOK_URL`, `X-Hub-Signature-256`, `muted`/`archived`; no `from_me`). See decision 63 and docs/SCOPE-ADDITIONS.md.

## Fixes made at close
- **Logs**: whatsmeow logging now goes through a filter that redacts text between quotes (`"<redigido>"`, Portuguese for "redacted") and numbers with 7+ digits (`…1234`), and the level went from INFO to WARN. HTTP logs only have method, path (`/m/` tokens replaced by a hash), status and latency.
- **Reprocess**: `ResetDerived` was quadratic due to FK checks without an index (`messages.quoted_message_id`); it now runs with `foreign_keys=OFF` on the copy. The output goes to the `wa_db` volume (the snapshots *bind mount* on macOS is too slow for SQLite).
- **Media**: 6 `database is locked` failures when writing are now retried; the old ones were re-queued at startup.

## Pending owner decision — media coverage 8–90 days
1. **Keep as is** (recommended): recent media (≤ 7 days) recovers by itself; for older media the agent uses `redownload_media` only when needed (asks the phone, 30/h).
2. **Slow bulk recovery** of the ~4,760 items from 8–90 days: ~1 request / 2 min ≈ 7 continuous days, with the phone having to answer each request (may generate activity/notifications).
