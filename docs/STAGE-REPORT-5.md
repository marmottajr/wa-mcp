# Stage 5 — Operations and hardening (05/12/2026)

## Delivered
| Area | What was delivered | Where |
|---|---|---|
| Database backup | `wa-mcp snapshot` (`VACUUM INTO`, integrity_check, counts of 46 tables, zstd, sha256 manifest); never copies the live WAL | `internal/backup`, `cmd/wa-mcp/stage5.go` |
| restic backup | `restic/restic:0.20.0` container without network; single repository in `/Volumes/<data-disk>/wa-mcp-backup/restic-repo`; tags `db` and `files`; no cloud | `deploy/scripts/{backup,restic,lib-backup}.sh` |
| Retention | db 7d/8w/24m/5y; files + 24 hourly; `forget --prune`; monthly 5 % `check` | `backup.sh` |
| Scheduling | 4 user LaunchAgents (daily 04:00, media :17, monthly drill, 5 min watcher) | `install-launchd.sh` |
| Restore test | `restore-drill.sh`: full restore into a new Docker volume, container without network, `verify-restore` | OK in production (≈ 20 s) |
| Real restore | `restore.sh --apply` (never deletes; `--overwrite never`) | tested on a throwaway volume |
| Alerts | `alerts` table + `alerts.jsonl` + 60 s monitor; 20 codes; exposed in `get_connection_status`/`get_archive_stats` + macOS notifications | RUNBOOK §1 |
| Media pause | ≥ 95 % pauses, < 93 % resumes, persistent alert; cycle tested | `internal/media` |
| Key rotation | documented and verified (restic: add/swap/remove on a rehearsal repository) | RUNBOOK §8 |
| Runbook | re-pairing, kill switch, exclusion, restore, full disk, whatsmeow update | RUNBOOK + README |
| Closed pending items | index `ix_msg_quoted_id` (migration 0006, schema 6); `compose up` from scratch (`fresh-up-test.sh`) | — |

## Checks (all done)
* `go vet`, `gofmt`, `go test -race ./...` green; gitleaks clean before every push.
* Production: full backup (≈ 23 s the 1st time), files, check, drill (46 tables, FTS 20/20, media 200/200, 1802 files), kickstart of the daily job via launchd, alert persistence across restarts, failure path (wrong sentinel → `backup_failed` alert in < 60 s → resolves with the next backup), `e2e-read` without failures, `get_connection_status` without alerts, enough free space on the media disk.
* `fresh-up-test.sh` (clean clone, isolated project, stub): healthy, authenticated MCP, snapshot → restore → verify; full cleanup.
* `govulncheck`: 1 finding in the stdlib (GO-2026-6859, net/http) in the **dev box's** toolchain (go1.27.3). The production image builds with `golang:1.27.4` (pinned in the Dockerfile), which already includes the fix → production not affected.

## Production restarts in Stage 5
2: schema/service and the fix to the free-space reading. Docs/scripts do not require a restart.

## Old copies (deleted by owner decision)
| Item | Note |
|---|---|
| old data folder on the internal disk | old internal data (pre-migration to the data disk) |
| pre-migration safety copy of the databases | **contains `session.db`** |
| pre-Stage-2 safety copy | **contains `session.db`** |
| old `config.toml` / `.env` backups | old configs |
| reprocessing logs and state files | leftovers from a reprocessing run |
| test Docker volume | empty |
| whisper image | **kept** (in use) |

Checks before deleting: no container mounted these paths; the old internal data folder and `$DATA_DIR` on the data disk had different device/inode numbers (i.e. they were not the same folder); the live `archive.db`/`session.db` were in the `wa-mcp_wa_db` volume (internal disk); the live media on the data disk. Production healthy afterwards. The test volume was empty and had no containers.

## Owner decisions (applied the same evening)
1. restic password: the owner keeps it; file untouched.
2. Backups only on the data disk; no second destination.
3. Old copies deleted (table above).
4. Docker Desktop at login (`AutoStart`) + the `local.wa-mcp-up` guard in case the data disk has not mounted yet. Auto-login, disk-encryption, TCC and power settings untouched. No Mac reboot for testing.
5. Alerts: macOS notifications + the agent (handled by the agent). Healthchecks.io not set up.

## Remaining pending items
1. Cloudflare Access (extra layer in front of the tunnel): optional, not enabled.
2. Open items from earlier stages (need the phone/time): confirm playback of a voice note, verify live automatic transcription and `get_updates` after 24 h.
3. Update the dev box's Go toolchain to ≥ 1.27.4 (only affects the development machine).
4. Docker Desktop's official login item may only be registered the next time the app is opened; the LaunchAgent covers startup in the meantime. A cold start was not rehearsed (it would require stopping Docker or unmounting the data disk).
