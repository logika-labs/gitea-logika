#!/usr/bin/env bash
# One Gitea on a fresh SQLite data directory, driven through one scenario over the API, for `logika test`:
#   logika test "logika-demo/run.sh normal"
# Scenarios: see logika-demo/drive.py (SCENARIOS); a reinstated bug's scenario sets LOGIKA_PLANT to its name.
set -euo pipefail

scenario=${1:-normal}
root=$(cd "$(dirname "$0")/.." && pwd)
port=${LOGIKA_DEMO_PORT:-3911}
export LOGIKA_LEDGER=$root/logika.json
data=$(mktemp -d)
bin=$root/logika-demo/gitea
log=${LOGIKA_DEMO_LOG:-$root/logika-demo/serve.log}

plant=$(python3 "$root/logika-demo/drive.py" --plant "$scenario")
[ -n "$plant" ] && export LOGIKA_PLANT=$plant

(cd "$root" && go build -tags 'sqlite sqlite_unlock_notify' -o "$bin" .)
ini=$data/custom/conf/app.ini
mkdir -p "$data/custom/conf"
cat >"$ini" <<INI
APP_NAME = Gitea
RUN_MODE = prod
WORK_PATH = $data
[database]
DB_TYPE = sqlite3
PATH = $data/gitea.db
[repository]
ROOT = $data/repos
[server]
HTTP_ADDR = 127.0.0.1
HTTP_PORT = $port
ROOT_URL = http://127.0.0.1:$port/
DISABLE_SSH = true
SSH_ROOT_PATH = $data/ssh
SSH_CREATE_AUTHORIZED_KEYS_FILE = false
OFFLINE_MODE = true
STATIC_ROOT_PATH = $root
APP_DATA_PATH = $data/data
[security]
INSTALL_LOCK = true
ALLOWED_HOST_LIST = loopback
SECRET_KEY = logika-demo-secret-key
INTERNAL_TOKEN = $("$bin" generate secret INTERNAL_TOKEN)
[service]
DISABLE_REGISTRATION = true
[mailer]
ENABLED = false
[log]
MODE = file
LEVEL = Info
ROOT_PATH = $data/log
[actions]
ENABLED = false
[oauth2]
JWT_SECRET = $("$bin" generate secret JWT_SECRET)
INI
"$bin" --config "$ini" --work-path "$data" migrate >/dev/null 2>&1
"$bin" --config "$ini" --work-path "$data" admin user create --admin --username root --password demo-password-1 \
  --email root@example.invalid --must-change-password=false >/dev/null 2>&1

"$bin" --config "$ini" --work-path "$data" web >"$log" 2>&1 &
serve=$!
stop() {
  kill -TERM "$serve" 2>/dev/null || true
  wait "$serve" 2>/dev/null || true
  cp "$data/log/gitea.log" "$root/logika-demo/gitea.log" 2>/dev/null || true
  rm -rf "$data"
}
trap stop EXIT
for _ in $(seq 200); do curl -sf "http://127.0.0.1:$port/api/v1/version" >/dev/null && break; sleep 0.2; done

python3 "$root/logika-demo/drive.py" --base "http://127.0.0.1:$port" "$scenario"
