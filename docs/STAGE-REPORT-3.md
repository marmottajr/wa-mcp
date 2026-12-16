# Stage 3 report — read MCP and media for the agent

Date: 05/12/2026. Production: commit `4c3ac1e`. Test via the **public URL** (Cloudflare Tunnel) with the key
**agent-prod** (read from `secrets/client_api_key`, never printed) via `deploy/scripts/e2e-read.py`, which only prints metadata
and fails if any free text appears outside `untrusted_content`.

## Tools (17)
`get_connection_status`, `list_chats`, `get_chat`, `search_contacts`, `get_contact`, `list_groups`, `get_group_info`,
`list_messages`, `get_message`, `get_message_context`, `search_messages`, `get_updates`, `get_archive_stats`,
`request_history_backfill` (disabled by default), `get_media`, `redownload_media`, `get_transcription`.
Documentation generated from the schemas: `docs/MCP-TOOLS.md`. Latencies through the tunnel: ~120–330 ms (includes network).

## Acceptance criteria

| # | Criterion | Result |
|---|---|---|
| 1 | List chats, 200 paginated messages, filters, search, context, image + PDF + audio, inline < 512 KiB | ✅ 4×50 = 200 unique refs = `limit=200`; type/sender/date filters; FTS; context; image (jpeg 85 KB), PDF (79 KB), audio (ogg/opus 46 KB) downloaded with exact size; inline base64 OK. |
| 2 | Expired/tampered URL → 403; `Range`; `single_use` | ✅ tampered 403; Range 0-99 → 206 (100 bytes); `single_use` 1st 200 / 2nd 403. TTL expiry covered in tests (Stage 0). |
| 3 | `mcp_denied` invisible everywhere | ✅ tests (search, `get_updates`, contacts, group participants) + live: `wa-mcp chat deny` → `chat_denied` in `get_chat`/`list_messages`, absent from `list_chats`/`search_contacts`; `chat allow` restored it. |
| 4 | Stable schemas, typed errors, stable cursors | ✅ golden test (`internal/httpd/testdata/tools.golden.json`); `not_found`, `invalid_argument`, `chat_denied`, `rate_limited`; keyset cursors (ts, id) stable under inserts. |
| 5 | `get_updates` 24 h without gaps | ⏳ logic tested (monotonic sequence + gap detection); the 24 h check with the agent doing real *polling* is still running. |
| 6 | Reads marked as untrusted; no text in logs | ✅ every response has `notice` and all free text (names, text, captions, files, transcriptions, snippets, polls, vCards) inside per-item `untrusted_content` objects (instead of a global `untrusted_content:true` flag — more precise). `query` arguments redacted in `tool_calls`; logs without content (see report 2). |
| 7 | Disappearing/view-once/deleted flagged; exclusion without redeploy | ✅ `flags.ephemeral`, `view_once`, `revoked`; `wa-mcp chat deny|allow|denied` takes effect immediately. |
| — | `list_messages` performance p95 < 100 ms on a chat with 200 k | ✅ **p95 14 ms** (`WA_MCP_PERF=1 go test ./internal/httpd -run Perf`). |

## Notes
- `get_transcription` transcribes on request (60/h, `wait_seconds` ≤ 60) any already-downloaded audio, including history.
- `redownload_media` ignores the 7-day limit (explicit request to the phone, 30/h).
- `request_history_backfill` only with `WA_MCP_BACKFILL_ENABLED=true`: it causes activity on the phone.
- Be careful when using `chat deny` while the agent is *polling*: that chat's events during the window are skipped (by design).
