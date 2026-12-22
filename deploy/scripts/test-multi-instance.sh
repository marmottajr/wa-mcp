#!/usr/bin/env bash
# Tests the multi-instance parameterization without touching anything real: the deploy files are copied into mktemp
# sandboxes with their own HOME and .env, docker/launchctl/osascript/curl are replaced by recording stubs, and the only
# real docker command is `docker compose config` (client side only; DOCKER_HOST points to a socket that does not exist).
#   deploy/scripts/test-multi-instance.sh
set -uo pipefail
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
T="$(mktemp -d "${TMPDIR:-/tmp}/wa-multi.XXXXXX")"; T="$(cd "$T" && pwd -P)"
trap 'rm -rf "$T"' EXIT

# Nothing from the caller's environment may leak into the instances under test.
for v in $(compgen -e | grep -E '^(WA_MCP_|COMPOSE_|RESTIC_|RESTORE_|ADMIN_|GEMINI_|WHISPER_)' || true) \
         TAG DATA_DIR BACKUP_DIR REPO_SUB PWFILE CLOUDFLARED_TAG INSTANCE PROJECT DOCKER_CONTEXT NEWPW; do unset "$v"; done
export DOCKER_CONFIG="${DOCKER_CONFIG:-$HOME/.docker}"   # Docker Desktop may keep the compose plugin there
export DOCKER_HOST="unix://$T/no-such-docker.sock"
REAL_DOCKER="$(command -v docker || true)"

N=0; BAD=0
ok()  { N=$((N + 1)); echo "ok   $1"; }
bad() { N=$((N + 1)); BAD=$((BAD + 1)); echo "FAIL $1"; [ $# -lt 2 ] || printf '     %s\n' "${@:2}"; }
eq()  { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1" "expected: $2" "actual:   $3"; fi; }
has() { if grep -qF -- "$2" "$3" 2>/dev/null; then ok "$1"; else bad "$1" "missing: $2" "in: $3"; fi; }
hasnt() { if [ -r "$3" ] && ! grep -qF -- "$2" "$3"; then ok "$1"; else bad "$1" "unexpected (or unreadable file): $2" "in: $3"; fi; }

# --- stubs ---------------------------------------------------------------------------------------------------------
# On PATH for `exec docker`, and as exported functions because lib-backup.sh and alerts-notify.sh prepend system
# directories to PATH (functions win over PATH).
mkdir -p "$T/bin"
cat > "$T/bin/docker" <<'STUB'
#!/usr/bin/env bash
echo "docker $*" >> "$STUB_LOG"
[ "$1" = compose ] && echo "compose-env project=${COMPOSE_PROJECT_NAME:-} file=${COMPOSE_FILE:-}" >> "$STUB_LOG"
case "$*" in
  *"/c/.wa-mcp-volume"*) echo "$WA_MCP_VOLUME_ID" ;;
  *" backup --json "*) echo '{"message_type":"summary","snapshot_id":"0123456789ab","data_added":1}' ;;
  *" snapshots --tag "*) echo '[{"short_id":"abcd1234"}]' ;;
  *"wc -l"*) echo 0 ;;
  *" ps --status running --services"*) [ -n "${STUB_STOPPED:-}" ] || echo wa-mcp ;;
  *" /wa-mcp snapshot "*) echo '{"ok":true,"file":"f","db_bytes":1,"zst_bytes":1,"messages":1,"integrity_ok":true,"seconds":1}' ;;
  *" verify-restore "*) [ -z "${STUB_FAIL_VERIFY:-}" ] || exit 1 ;;
  *"archive-*.db.zst"*) echo /b/stub/archive-1.db.zst ;;
esac
exit 0
STUB
for c in launchctl osascript curl; do printf '#!/usr/bin/env bash\necho "%s $*" >> "$STUB_LOG"\n' "$c" > "$T/bin/$c"; done
printf '#!/usr/bin/env bash\nexit 0\n' > "$T/bin/plutil"
chmod +x "$T/bin/"*
export STUB_BIN="$T/bin"
docker()    { "$STUB_BIN/docker" "$@"; }
launchctl() { "$STUB_BIN/launchctl" "$@"; }
osascript() { "$STUB_BIN/osascript" "$@"; }
curl()      { "$STUB_BIN/curl" "$@"; }
export -f docker launchctl osascript curl

# --- sandboxes -----------------------------------------------------------------------------------------------------
sandbox() { # name, extra .env lines on stdin
  local r="$T/$1"
  mkdir -p "$r/deploy" "$r/home" "$r/secrets" "$r/data/control" "$r/backup" "$r/locks"
  cp -R "$SRC/deploy/scripts" "$SRC/deploy/launchd" "$r/deploy/"
  cp "$SRC/compose.yaml" "$SRC/compose.shared-whisper.yaml" "$SRC/.env.example" "$SRC/config.example.toml" "$r/"
  echo "id-$1" > "$r/data/control/.wa-mcp-volume"
  echo dummy > "$r/secrets/restic_password"; echo dummy > "$r/secrets/admin_api_key"
  { echo "DATA_DIR=$r/data"; echo "BACKUP_DIR=$r/backup"; echo "WA_MCP_VOLUME_ID=id-$1"
    echo "WA_MCP_BACKUP_ALLOW_ANY_PATH=1"; cat; } > "$r/.env"
}
sandbox first </dev/null
sandbox second <<'ENV'
COMPOSE_PROJECT_NAME=wa-mcp-second
WA_MCP_ADMIN_PORT=18082
TAG=second
COMPOSE_FILE=compose.yaml:compose.shared-whisper.yaml
ENV
# in NAME [VAR=value ...] command...: runs in the sandbox with its HOME and the stubs first on PATH
in_() { local r="$T/$1"; shift; (cd "$r" && env HOME="$r/home" PATH="$T/bin:$PATH" STUB_LOG="$r/calls.log" "$@"); }
libval() { local n="$1" e="$2"; shift 2; in_ "$n" "$@" bash -c '. deploy/scripts/lib-backup.sh; eval "printf %s \"$1\""' _ "$e"; }
admval() { local n="$1" e="$2"; shift 2; in_ "$n" "$@" bash -c '. deploy/scripts/lib-admin.sh; eval "printf %s \"$1\""' _ "$e"; }

# --- compose -------------------------------------------------------------------------------------------------------
if [ -n "$REAL_DOCKER" ] && "$REAL_DOCKER" compose version >/dev/null 2>&1; then
  cfg() { local r="$T/$1"; shift; (cd "$r" && "$REAL_DOCKER" compose "$@" config --format json) > "$T/cfg.json" || bad "compose config $r"; }
  q() { python3 -c 'import json,sys
c=json.load(open(sys.argv[1])); s=c["services"]; w=s["wa-mcp"]; n=c["networks"]; p=w["ports"]
print(eval(sys.argv[2]))' "$T/cfg.json" "$1"; }
  PORT='" ".join("%s:%s:%s"%(x["host_ip"],x["published"],x["target"]) for x in p)'
  cfg first
  eq "default: compose project"        wa-mcp "$(q 'c["name"]')"
  eq "default: image"                  wa-mcp:dev "$(q 'w["image"]')"
  eq "default: admin port"             127.0.0.1:8081:8081 "$(q "$PORT")"
  eq "default: services"               "cloudflared wa-mcp whisper" "$(q '" ".join(sorted(s))')"
  eq "default: wa-mcp networks"        "edge transcribe" "$(q '" ".join(sorted(w["networks"]))')"
  eq "default: network names"          "wa-mcp_edge wa-mcp_transcribe" "$(q '" ".join(sorted(x["name"] for x in n.values()))')"
  eq "default: volume"                 wa-mcp_wa_db "$(q 'c["volumes"]["wa_db"]["name"]')"
  eq "default: transcribe URL"         http://whisper:8080/inference "$(q 'w["environment"]["WA_MCP_TRANSCRIBE_URL"]')"
  eq "default: Stripe-style signature unset" "" "$(q 'w["environment"]["WA_MCP_WEBHOOK_STRIPE_SIGNATURE"]')"
  export WA_MCP_WEBHOOK_STRIPE_SIGNATURE=true
  cfg first
  unset WA_MCP_WEBHOOK_STRIPE_SIGNATURE
  eq "Stripe-style signature passed through" true "$(q 'w["environment"]["WA_MCP_WEBHOOK_STRIPE_SIGNATURE"]')"
  cfg second
  eq "second: compose project"         wa-mcp-second "$(q 'c["name"]')"
  eq "second: image"                   wa-mcp:second "$(q 'w["image"]')"
  eq "second: admin port"              127.0.0.1:18082:8081 "$(q "$PORT")"
  eq "second: no whisper by default"   "cloudflared wa-mcp" "$(q '" ".join(sorted(s))')"
  eq "second: wa-mcp networks"         "edge shared_transcribe" "$(q '" ".join(sorted(w["networks"]))')"
  eq "second: external whisper network" "True wa-mcp_transcribe" "$(q '"%s %s"%(n["shared_transcribe"]["external"],n["shared_transcribe"]["name"])')"
  eq "second: no local transcribe network" "edge shared_transcribe" "$(q '" ".join(sorted(n))')"
  eq "second: own volume"              wa-mcp-second_wa_db "$(q 'c["volumes"]["wa_db"]["name"]')"
  cfg second --profile local-whisper
  eq "second: whisper via profile"     "cloudflared wa-mcp whisper" "$(q '" ".join(sorted(s))')"
  export WA_MCP_IMAGE=example/app WA_MCP_WHISPER_NETWORK=other_net WA_MCP_TRANSCRIBE_URL=http://asr.example:9000/inference
  cfg second
  unset WA_MCP_IMAGE WA_MCP_WHISPER_NETWORK WA_MCP_TRANSCRIBE_URL
  eq "custom image, whisper network and URL" "example/app:second other_net http://asr.example:9000/inference" \
     "$(q '" ".join([w["image"],n["shared_transcribe"]["name"],w["environment"]["WA_MCP_TRANSCRIBE_URL"]])')"
else
  echo "SKIP compose checks: docker compose is not available"
fi

# --- host libraries ------------------------------------------------------------------------------------------------
H1="$T/first/home"; H2="$T/second/home"
eq "default: admin base"  http://127.0.0.1:8081  "$(admval first '$ADMIN_BASE')"
eq "second: admin base"   http://127.0.0.1:18082 "$(admval second '$ADMIN_BASE')"
eq "admin port: environment beats .env" http://127.0.0.1:19000 "$(admval second '$ADMIN_BASE' WA_MCP_ADMIN_PORT=19000)"
eq "lib-admin does not export .env into the calling shell" "" "$(admval second '${DATA_DIR:-}')"
if command -v zsh >/dev/null; then
  eq "lib-admin works when sourced from zsh" http://127.0.0.1:18082 "$(in_ second zsh -fc '. deploy/scripts/lib-admin.sh; printf %s "$ADMIN_BASE"')"
fi
eq "default: app image"   wa-mcp:dev    "$(libval first '$APP_IMAGE')"
eq "second: app image"    wa-mcp:second "$(libval second '$APP_IMAGE')"
eq "default: backup log"  "$H1/Library/Logs/wa-mcp-backup.log"        "$(libval first '$LOG')"
eq "second: backup log"   "$H2/Library/Logs/wa-mcp-second-backup.log" "$(libval second '$LOG')"
eq "default: backup lock" /tmp/wa-mcp-backup.lock        "$(libval first '$(lock_path backup)')"
eq "second: backup lock"  /tmp/wa-mcp-second-backup.lock "$(libval second '$(lock_path backup)')"
eq "WA_MCP_LOCK_DIR and WA_MCP_BACKUP_LOG" "/x/wa-mcp-drill.lock $T/l.log" \
   "$(libval first '$(lock_path drill) $LOG' WA_MCP_LOCK_DIR=/x WA_MCP_BACKUP_LOG="$T/l.log")"
eq "WA_MCP_INSTANCE_NAME renames host files, not the project" "/tmp/alt-backup.lock wa-mcp-second" \
   "$(libval second '$(lock_path backup) $PROJECT' WA_MCP_INSTANCE_NAME=alt)"
eq "environment beats .env, value kept verbatim" 'a b "c" $d' "$(libval second '$TAG' TAG='a b "c" $d')"
printf 'WA_MCP_INSTANCE_NAME=from-file\n' | cat "$T/first/.env" - > "$T/first/.env.alt"
eq "WA_MCP_ENV_FILE selects another file" from-file "$(libval first '$INSTANCE' WA_MCP_ENV_FILE=.env.alt)"
in_ first WA_MCP_ENV_FILE=missing.env bash deploy/scripts/ensure-up.sh 2>/dev/null; eq "missing WA_MCP_ENV_FILE is refused" 78 $?
in_ first WA_MCP_INSTANCE_NAME=../x bash deploy/scripts/backup.sh files 2>/dev/null; eq "unsafe instance name is refused" 78 $?

# --- whole scripts, against the stubs ------------------------------------------------------------------------------
check_scripts() { # sandbox instance port tag
  local s="$1" i="$2" r="$T/$1" c="$T/$1/calls.log" L="$T/$1/home/Library/Logs"
  run() { : > "$c"; in_ "$s" WA_MCP_LOCK_DIR="$r/locks" bash "deploy/scripts/$1" ${2+"${@:2}"} >"$r/out.log" 2>&1; }

  run backup.sh full;       eq "$s: backup.sh succeeds" 0 $?
  # exact comparison: a leftover hardcoded host must not pass as a prefix of the second instance's name
  eq "$s: restic host" "--host $i" "$(grep -oE -- '--host [^ ]+' "$c" | sort -u)"
  has "$s: backup log written" "restic files" "$L/$i-backup.log"
  export STUB_FAIL_VERIFY=1; run restore-drill.sh; unset STUB_FAIL_VERIFY   # a failed drill also notifies
  has "$s: drill volume" "docker volume create $i-drill-db-2" "$c"
  has "$s: drill image" "--entrypoint /wa-mcp wa-mcp:$4 restore" "$c"
  has "$s: notification title" "with title \"$i backup\"" "$c"
  run restore.sh --apply;   hasnt "$s: restore refuses while its service runs" "volume create" "$c"
  export STUB_STOPPED=1; run restore.sh --apply; unset STUB_STOPPED
  has "$s: restore targets its own volume" "docker volume create ${i}_wa_db" "$c"
  eq "$s: locks released" "" "$(ls "$r/locks")"
  run up.sh;                has "$s: up.sh" "docker compose up -d" "$c"
  has "$s: up.sh project" "compose-env project=$([ "$s" = first ] || echo "$i") " "$c"
  run ensure-up.sh;         has "$s: ensure-up log" "compose up ok" "$L/$i-up.log"

  run alerts-notify.sh;     has "$s: alerts port" "http://127.0.0.1:$3/status" "$c"
  # empty body from the curl stub → no alerts; then a failing curl twice → notification, log
  [ -e "$r/home/.$i-alerts-seen" ] && ok "$s: alerts state file" || bad "$s: alerts state file"
  mv "$T/bin/curl" "$T/bin/curl.ok"; printf '#!/bin/sh\nexit 7\n' > "$T/bin/curl"; chmod +x "$T/bin/curl"
  run alerts-notify.sh; run alerts-notify.sh
  mv "$T/bin/curl.ok" "$T/bin/curl"
  eq "$s: alerts fail counter" 2 "$(cat "$r/home/.$i-alerts-fails" 2>/dev/null)"
  has "$s: alerts title" "with title \"$i: " "$c"
  has "$s: alerts log" "sem resposta" "$L/$i-alerts.log"

  run install-launchd.sh install --hourly-files; eq "$s: install-launchd.sh succeeds" 0 $?
  local a="$r/home/Library/LaunchAgents" n
  eq "$s: launchd plists" "$(for n in alerts backup backup-files restore-drill up; do echo "local.$i-$n.plist"; done | LC_ALL=C sort)" "$(ls "$a" | LC_ALL=C sort)"
  for n in alerts backup backup-files restore-drill up; do
    has "$s: $n label" "<key>Label</key><string>local.$i-$n</string>" "$a/local.$i-$n.plist"
    eq "$s: $n launchd logs" 2 "$(grep -cF "<string>$L/$i-$n.launchd.log</string>" "$a/local.$i-$n.plist")"
    hasnt "$s: $n has no unexpanded placeholder" "@" "$a/local.$i-$n.plist"
  done
  has "$s: launchctl bootstraps its own label" "$a/local.$i-up.plist" "$c"
  run install-launchd.sh uninstall
  eq "$s: uninstall only names its own labels" "" "$(grep '^launchctl' "$c" | grep -vE "/local\.$i-(alerts|backup|backup-files|restore-drill|up)$")"
}
check_scripts first  wa-mcp        8081  dev
check_scripts second wa-mcp-second 18082 second
in_ second WA_MCP_LAUNCHD_PREFIX=org.example.two bash deploy/scripts/install-launchd.sh install >/dev/null 2>&1
[ -f "$H2/Library/LaunchAgents/org.example.two-up.plist" ] && ok "WA_MCP_LAUNCHD_PREFIX" || bad "WA_MCP_LAUNCHD_PREFIX"

# --- bootstrap: a prepared .env keeps its DATA_DIR; without one the default is unchanged ------------------------------
in_ second bash deploy/scripts/bootstrap.sh >/dev/null 2>&1
eq "second: bootstrap keeps DATA_DIR from .env" "DATA_DIR=$T/second/data" "$(grep '^DATA_DIR=' "$T/second/.env")"
rm "$T/first/.env"
in_ first bash deploy/scripts/bootstrap.sh >/dev/null 2>&1
eq "default: bootstrap DATA_DIR" "DATA_DIR=$H1/wa-mcp-data" "$(grep '^DATA_DIR=' "$T/first/.env")"

echo; echo "$((N - BAD))/$N passed"
[ "$BAD" = 0 ]
