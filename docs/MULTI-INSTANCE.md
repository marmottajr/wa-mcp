# Running several instances on one host

Each wa-mcp instance serves one WhatsApp account. To serve another account on the same host, run a second, fully
separate instance: its own directory, Compose project, database volume, data and backup directories, admin port, secrets
and tunnel. Only the Whisper container can optionally be shared.

A single instance needs none of this. With the variables below unset, everything keeps its default name (`wa-mcp`).

The examples add an instance called `wa-mcp-second` next to an existing default one.

## What must be different

| Setting (`.env`) | Default | Second instance (example) | If it is shared by mistake |
|---|---|---|---|
| directory (clone) | `~/wa-mcp` | `~/wa-mcp-second` | same `.env`, `config.toml` and `secrets/` |
| `COMPOSE_PROJECT_NAME` | `wa-mcp` | `wa-mcp-second` | Compose **replaces the first instance's containers** and uses its database volume |
| `DATA_DIR` | see `.env.example` | `/srv/wa-mcp-second/data` | media and snapshots are mixed |
| `BACKUP_DIR` | see `.env.example` | `/srv/wa-mcp-second/backup` | backups go to the wrong repository, or fail on its password |
| `WA_MCP_ADMIN_PORT` | `8081` | `18082` | the second container does not start (port in use) |
| `TAG` (or `WA_MCP_IMAGE`) | `dev` (`wa-mcp`) | `second` | building one instance changes the image of the other |

Derived from the project name, so normally left unset:

| Variable | Default |
|---|---|
| `WA_MCP_INSTANCE_NAME` | `COMPOSE_PROJECT_NAME`. Used for locks, logs, state files, notification titles, the restic host and LaunchAgent labels |
| `WA_MCP_LAUNCHD_PREFIX` | `local.<instance>` |
| `WA_MCP_BACKUP_LOG` | `~/Library/Logs/<instance>-backup.log` |
| `WA_MCP_UP_LOG`, `WA_MCP_ALERTS_LOG` | `~/Library/Logs/<instance>-up.log`, `-alerts.log` |
| `WA_MCP_ALERTS_STATE`, `WA_MCP_ALERTS_FAILS` | `~/.<instance>-alerts-seen`, `-alerts-fails` |
| `WA_MCP_LOCK_DIR` | `/tmp` (files `<instance>-backup.lock`, `<instance>-drill.lock`) |

`WA_MCP_INSTANCE_NAME` does **not** rename the Compose project. Setting only that variable does not isolate anything.

## Keep the settings in `.env`

Put every value in the instance's own `.env`, not in your shell:

* **Exported variables win over `.env`**, both in Docker Compose and in the scripts. If you export
  `COMPOSE_PROJECT_NAME` (or `source` one instance's `.env`) and then change to the other directory, commands there act
  on the wrong instance.
* LaunchAgents do not see your shell's environment. They only read `.env`.

The scripts load `.env` as a shell file, so quote values that contain spaces. `WA_MCP_ENV_FILE` selects another file for
the scripts, but plain `docker compose` commands do not know about it.

## Steps

1. **Clone into a new directory** and prepare `.env` before running anything else:

   ```bash
   git clone <repository-url> ~/wa-mcp-second && cd ~/wa-mcp-second
   cp .env.example .env && chmod 600 .env
   ```

   Edit these lines in `.env`. Do not keep the example `DATA_DIR` and `BACKUP_DIR` if the first instance uses them.

   ```bash
   TAG=second
   DATA_DIR=/srv/wa-mcp-second/data
   BACKUP_DIR=/srv/wa-mcp-second/backup
   COMPOSE_PROJECT_NAME=wa-mcp-second
   WA_MCP_ADMIN_PORT=18082
   ```

   The backup scripts only accept a `BACKUP_DIR` under `/Volumes/<disk>/`. For any other local path, also set
   `WA_MCP_BACKUP_ALLOW_ANY_PATH=1`.

2. **Bootstrap.** This generates new secrets, creates the data directories and `config.toml`, and fills in
   `WA_MCP_VOLUME_ID`. Do not copy `secrets/` from the other instance.

   ```bash
   deploy/scripts/bootstrap.sh
   ```

3. **Create a separate Cloudflare Tunnel** with its own hostname, for example `wa-second.example.com`, routed to
   `http://wa-mcp:8080`. That name resolves inside each project's own `edge` network, so it is the same for every
   instance. Save the token in `secrets/cf_tunnel_token` (mode 600), and set `public_base_url` and `allowed_hosts` in
   `config.toml`. Do not reuse the first tunnel's token: Cloudflare would spread requests over both instances.

4. **Choose how to transcribe:** see [Whisper](#whisper-shared-or-separate).

5. **Check the result before starting.** The output must show the new project name, image, port and paths:

   ```bash
   docker compose config | grep -E '^name:|image:|published:|source: /|name: wa-mcp'
   ```

6. **Build and start:**

   ```bash
   docker compose build wa-mcp
   deploy/scripts/up.sh
   docker compose ps
   ```

7. **Pair the second account.** The pairing page is on the new admin port and asks for this instance's
   `secrets/admin_api_key`:

   ```bash
   docker compose exec wa-mcp /wa-mcp pairing-window 15m
   # then open http://127.0.0.1:18082/pair and scan the QR code with the second phone
   ```

8. **Create an API key** for this instance. Keys from the other instance are not valid here:

   ```bash
   (umask 077; docker compose exec -T wa-mcp /wa-mcp key create --name my-client > secrets/client_api_key)
   ```

9. **Schedule backups and monitoring (macOS).** Create `BACKUP_DIR` and `secrets/restic_password` first; see "Backups"
   in the [runbook](RUNBOOK.md).

   ```bash
   deploy/scripts/install-launchd.sh install --hourly-files   # labels local.wa-mcp-second-*
   deploy/scripts/install-launchd.sh status
   ```

   Decide on the prefix before installing. `uninstall` only finds agents that use the current prefix. On Linux, run
   `backup.sh` and `restore-drill.sh` from cron or systemd timers instead.

## Whisper: shared or separate

**Separate (default).** Every instance runs its own Whisper container, each with a 4 GB memory limit. All of them use the
image `wa-mcp-whisper:${WHISPER_TAG:-dev}`; set `WHISPER_TAG` if they need different builds.

**Shared.** The second instance uses the first one's container. This needs Docker Compose 2.24.4 or later. In the second
instance's `.env`:

```bash
COMPOSE_FILE=compose.yaml:compose.shared-whisper.yaml
WA_MCP_WHISPER_NETWORK=wa-mcp_transcribe    # <first instance's COMPOSE_PROJECT_NAME>_transcribe
```

[`compose.shared-whisper.yaml`](../compose.shared-whisper.yaml) disables the local `whisper` service and attaches
`wa-mcp` to the first instance's transcription network. `WA_MCP_TRANSCRIBE_URL` can keep its default, because the service
name `whisper` resolves there. Things to know:

* The first instance must be up before the second one starts, because it owns the network.
* While the second instance is attached, `docker compose down` in the first one cannot remove that network. Stop the
  second instance first.
* If the first instance's Whisper stops, transcription stops in both. They also compete for its CPU time.
* Both `wa-mcp` containers can reach each other on that network. Their ports still require each instance's own keys, but
  use separate Whisper containers if you need strict network isolation.
* If you set `COMPOSE_FILE`, Compose no longer loads `compose.override.yaml` automatically. Add it to the list if you use
  one.

## Daily use

Run commands from the instance's directory, so that Compose and the scripts pick up the right `.env`:

```bash
cd ~/wa-mcp-second
docker compose exec -T wa-mcp /wa-mcp status
docker compose logs --tail 100 wa-mcp
( . deploy/scripts/lib-admin.sh; admin_get /status )
```

Keep the parentheses in the last command. `lib-admin.sh` leaves its settings in the shell, and the subshell stops them
from being reused in the other instance's directory.

`restore.sh` writes to `<COMPOSE_PROJECT_NAME>_wa_db` and `DATA_DIR`, and refuses to run while that instance is up.

## Removing an instance

```bash
cd ~/wa-mcp-second
docker compose config | grep '^name:'          # confirm which instance this is
deploy/scripts/install-launchd.sh uninstall    # macOS
docker compose down                            # keeps the database volume
```

Adding `-v` to `docker compose down` also deletes the database and the WhatsApp session, permanently.

## Tests

`deploy/scripts/test-multi-instance.sh` checks both the default names and an isolated second instance. It works in
temporary directories with stubbed `docker` and `launchctl` commands, so it is safe on a host with running instances.
