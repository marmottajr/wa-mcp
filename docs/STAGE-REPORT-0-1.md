# Report — Stages 0 and 1 (05/12/2026)

Deployment: macOS host (Docker Desktop 29.8.1, arm64), `~/wa-mcp` (repo clone), data initially in a folder on the internal disk (later migrated to the external data disk; see the end of this report).
MCP: `https://wa-<random>.example.com/mcp` (Cloudflare tunnel `wa-mcp`, id `<tunnel-id>`).

## Stage 0 — acceptance criteria

| # | Criterion | Result |
|---|---|---|
| 1 | `get_connection_status` over HTTPS on the real hostname with the key; wrong/expired/revoked → 401; revocation < 5 s | ✅ 200 with key; 401 without key, wrong key, expired (unit test) and revoked; revocation effective in 0.15 s |
| 2 | `docker compose up` from scratch on two machines; uid 10001; read-only rootfs; only `127.0.0.1:8081` | ✅ macOS host (uid 10001, read-only, `cap_drop ALL`, only `127.0.0.1:8081`). ⚠️ Linux: only the amd64 image build in CI (GitHub Actions); `compose up` on a Linux test machine still to be done |
| 3 | No secret in the repo or in the image | ✅ gitleaks (local and CI) clean; `docker history` without secrets; secrets only in `~/wa-mcp/secrets` (600) |
| 4 | Signed URL expires (403), `Range`, tampered → 403; `PUT /u/{id}` rejects oversize and content-type | ✅ through the tunnel: 200 / 206 / 403 tampered / 403 after TTL / single use 200→403; upload 415 / 413 / 204 |
| 5 | End-to-end key rotation with overlap | ✅ old and new valid during the overlap; old 401 after revocation; new still 200 |
| 6 | SQLite driver and MCP SDK documented with evidence | ✅ `docs/DECISIONS.md` (modernc.org/sqlite + go-sdk v1.9.0) |

Tests: unit (HMAC/tokens, scopes, limits, brute force), MCP contract test with a go-sdk client over
`httptest`, fuzzing of the token parsers, container restart with state kept in the volume. CI green.

## Stage 1 — result (05/12/2026, macOS host)

Cause of the post-QR problem: `Adapter.Connect` cancelled the `context` right after connecting and whatsmeow ties the
socket's lifetime to that context → `disconnected` loop (fixed in `9ef3045`; see DECISIONS §14).

| # | Criterion | Result |
|---|---|---|
| 1 | Pair; 5 restarts without a new QR | ✅ paired (via QR); 5 consecutive `docker compose restart` → always `online` within ≤ 2 s of polling, `pairing_window_open=false`, `pair/` folder empty, no QR; plus 3 re-creations (migration/build) with the same session |
| 2 | 10 min network cut → reconnects without a tight loop, without losing messages | ✅ container without network for 10 min: 17 `keepalive_timeout` (~1 every 35 s, no reconnection loop); 4 s after restoring the network: `disconnected`→`connected`, `offline_sync_completed count=6` (messages sent during the cut delivered by the WhatsApp queue). Note: during the cut the supervisor only logs the timeouts; connection re-established when the network comes back (acceptable) |
| 3 | `kill -9` during history → no losses or duplicates | ✅ `docker kill -s KILL` right after a restart (history arriving): `PRAGMA integrity_check=ok`, `raw_events` 144 = 144 distinct `payload_sha256`, 67 batches and 67 blobs on disk before and after (same), next startup without lock error and with the same session. Note: Docker does not restart a container terminated with `docker kill` (`unless-stopped` policy); a real crash/OOM does restart it |
| 4 | Two instances → `StreamReplaced` → the second one stops | ✅ partial: lockfile (tested on the macOS host); `StreamReplaced` with a fake adapter |
| 5 | History sync report; DESKTOP vs default | ✅ see below. Decision: keep `PlatformType=DESKTOP` + `RequireFullSync` (delivers FULL since 2018; the default value was not tested because it would require re-pairing) |
| 6 | Zero messages sent | ✅ structural (`WAAdapter` has no send methods) |
| 7 | `ClientOutdated`/`LoggedOut`/`TemporaryBan` → kill switch | ✅ fake adapter |

### History sync (first delivery batch, ~10 minutes)
29 batches on the 1st connection: INITIAL_BOOTSTRAP 880 msgs (400 chats), RECENT 9 batches / 41,365 msgs, FULL 16 batches /
80,000 msgs → **122,245 messages in 402 unique chats (84 groups)**, oldest 23/02/2018, most recent 05/12/2026;
per year: 2023 2,006 · 2024 21,795 · 2025 31,918 · 2026 66,520 (before 2023 only 6). Each reconnection brought
additional FULL batches again (after the reconnections and tests: 67 blobs, ~312 thousand messages counting repeats across batches);
deduplication by natural key is done in Stage 2.

## Migration to the external data disk
See DECISIONS §15–17. Copied `media raw snapshots uploads pair control` with `rsync` + SHA-256 verification of the
32 files (identical). Live databases in the `wa_db` volume (internal disk). The old copy of the data folder and a safety copy of
the databases were kept on the internal disk (700/600) until production was confirmed not to use them (they were later deleted; see STAGE-REPORT-5).
Sentinel in `$DATA_DIR/control/.wa-mcp-volume`; tested: missing file/wrong ID → `up.sh` refuses (78), compose
refuses (nonexistent bind), binary refuses (78); sentinel removed while the service is running → exits (78) within ≤ 15 s and
does not restart until the disk is OK.
