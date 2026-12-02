#!/usr/bin/env bash
# Shared helpers of the signing-key spikes (design section 10.2). Sourced, not executed.
#
# A spike brings up a node (system init, one project, with the shared services when it needs them), then
# starts its own copy of the service it questions (GoTrue, PostgREST) from the artifact the node unpacked,
# with the project's environment plus the overrides the spike tests, against the project's database. It does
# not change Supavise: the answer is about the real binaries.
#
# Output: one line per assertion, `PASS: ...` or `FAIL: ...`, `MEASURE: name=value` for a number, `INFO: ...`
# for an observation that is not an assertion. The script exits 1 when an assertion failed, 2 on a harness
# error (the node did not come up, a service did not start for a reason the spike is not asking about).
# shellcheck source=../lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"

SPIKE=${SPIKE:-spike}
JWTOOL=${JWTOOL:-}
SPIKE_TMP=$(mktemp -d)
SPIKE_FAILS=0
SPIKE_PASSES=0
mkdir -p "$LOG_DIR"
SPIKE_RESULT="$LOG_DIR/result-$SPIKE.txt"
: >"$SPIKE_RESULT"

# A failure inside the node helpers of ../lib.sh (fail) is a harness error here, not an answer of a spike.
fail() { out "HARNESS-ERROR: $*"; exit 2; }
out() { printf '%s\n' "$*" | tee -a "$SPIKE_RESULT" >&2; }
ok() { SPIKE_PASSES=$((SPIKE_PASSES + 1)); out "PASS: $*"; }
bad() { SPIKE_FAILS=$((SPIKE_FAILS + 1)); out "FAIL: $*"; }
info() { out "INFO: $*"; }
measure() { out "MEASURE: $1=$2"; }
# harness FAILURE_TEXT: the spike could not ask its question; exit 2 so that a harness error is not read as an answer.
harness() { out "HARNESS-ERROR: $*"; exit 2; }
# expect DESCRIPTION WANT GOT
expect() {
  if [[ $3 == "$2" ]]; then ok "$1 (got $3)"; else bad "$1 (want $2, got $3)"; fi
}

spike_cleanup() {
  local rc=$? f
  for f in "$SPIKE_TMP"/*.pid; do
    [[ -f $f ]] || continue
    kill "$(cat "$f")" 2>/dev/null || true
  done
  out "SUMMARY: spike=$SPIKE pass=$SPIKE_PASSES fail=$SPIKE_FAILS exit=$rc"
  collect_logs || true
  rm -rf "$SPIKE_TMP"
  exit "$rc"
}
trap spike_cleanup EXIT

spike_finish() {
  [[ $SPIKE_FAILS -eq 0 ]] && exit 0
  exit 1
}

# ---- jwtool ----
need_jwtool() {
  if [[ -z $JWTOOL ]]; then
    command -v go >/dev/null || harness "no JWTOOL and no go toolchain"
    (cd "$REPO_ROOT" && go build -o /tmp/jwtool ./tests/linux/spikes/jwtool) || harness "building jwtool"
    JWTOOL=/tmp/jwtool
  fi
}
jt() { "$JWTOOL" "$@"; }
now_ms() { date +%s%3N; }
# jget JSON PYEXPR: a Python expression over the parsed document "d".
jget() { printf '%s' "$1" | json_get "$2"; }

# ---- the node ----
P_SESSION=15432 P_TRANSACTION=16543 P_REALTIME=14000 P_STORAGE=15000 P_STORAGE_ADMIN=15001 P_PGMETA=18080 P_API=14001 P_STUDIO=13000

# spike_boot [fleet]: a node with one project (REF). With `fleet`, the shared services run and the project is
# registered with Realtime and Storage. Sets REF, PGPORT, GT_PORT, PR_PORT, PSQL, AUTH_BIN, PGRST_BIN, GT_ENV,
# PR_ENV and LEGACY_SECRET (the project's JWT secret).
spike_boot() {
  local fleet=${1:-}
  need_jwtool
  preflight
  install_binary
  setup_node
  cat >>"$SUPAVISE_CONF" <<CONF

[ports]
supavisor_session = $P_SESSION
supavisor_transaction = $P_TRANSACTION
realtime = $P_REALTIME
storage = $P_STORAGE
storage_admin = $P_STORAGE_ADMIN
pgmeta = $P_PGMETA
studio = $P_STUDIO

[fleet]
supavisor_api_port = $P_API
CONF
  # The Postgres launcher writes into the artifact directory on its first boot (as in settings-smoke.sh).
  install -d /etc/systemd/system/supavise-postgres@.service.d
  cat >/etc/systemd/system/supavise-postgres@.service.d/10-spike.conf <<'CONF'
[Service]
ReadWritePaths=/var/lib/supavise/artifacts
CONF
  systemctl daemon-reload
  log "system init${fleet:+, fleet}, one project"
  system_init || harness "system init"
  wait_for 180 2 "the system Postgres" bash -c '[[ $(systemctl show -p ActiveState --value supavise-postgres@system.service) == active ]]' \
    || { journalctl --no-pager -u 'supavise-postgres@system.service' | tail -30 >&2; harness "the system Postgres is not active"; }
  if [[ -n $fleet ]]; then supavise fleet start || harness "fleet start"; fi
  REF=$(create_project spike micro) || harness "create project"
  [[ $REF =~ ^[a-z]{20}$ ]] || harness "bad ref '$REF'"
  if [[ -n $fleet ]]; then supavise fleet ensure-tenant "$REF" || harness "ensure-tenant"; fi
  PGPORT=$(project_field "$REF" 'd["ports"]["Postgres"]')
  GT_PORT=$(project_field "$REF" 'd["ports"]["GoTrue"]')
  PR_PORT=$(project_field "$REF" 'd["ports"]["PostgREST"]')
  PSQL=$(ls -d "$SUPAVISE_STATE"/artifacts/postgres/*/bin/psql | head -1)
  AUTH_BIN=$(ls -d "$SUPAVISE_STATE"/artifacts/auth/*/bin/auth | tail -1)
  PGRST_BIN=$(ls -d "$SUPAVISE_STATE"/artifacts/postgrest/*/bin/postgrest | tail -1)
  GT_ENV="$SUPAVISE_STATE/projects/$REF/gotrue.env"
  PR_ENV="$SUPAVISE_STATE/projects/$REF/postgrest.env"
  [[ -r $GT_ENV && -r $PR_ENV ]] || harness "no environment files of the project's GoTrue and PostgREST"
  LEGACY_SECRET=$(jt envget "$GT_ENV" GOTRUE_JWT_SECRET)
  out "INFO: node up: ref=$REF postgres=$PGPORT gotrue=$GT_PORT postgrest=$PR_PORT auth=$AUTH_BIN postgrest_bin=$PGRST_BIN arch=$(uname -m)"
  {
    "$AUTH_BIN" version 2>&1 | head -2 || true
    "$PGRST_BIN" --version 2>&1 | head -2 || true
  } >>"$SPIKE_RESULT" || true
}

# sql SQL: as supabase_admin over the project's unix socket.
sql() { sudo -u "$SUPAVISE_USER" "$PSQL" "host=$SUPAVISE_STATE/projects/$REF/postgres/sock port=$PGPORT user=supabase_admin dbname=postgres" -Atc "$1" </dev/null; }

# ---- background services ----
# start_bg NAME CMD...: runs CMD in the background (log in $LOG_DIR/NAME.log); the pid is kept for stop_bg and for
# signals. CMD must be an external program, not a shell function: a function runs in a subshell and $! is the subshell,
# which a signal kills while the program it started goes on (jwtool exec replaces itself with the service, so its pid is
# the service's).
start_bg() {
  local name=$1; shift
  "$@" >"$LOG_DIR/$name.log" 2>&1 &
  echo $! >"$SPIKE_TMP/$name.pid"
}
bg_pid() { cat "$SPIKE_TMP/$1.pid"; }
stop_bg() {
  local name=$1 pid
  [[ -f $SPIKE_TMP/$name.pid ]] || return 0
  pid=$(cat "$SPIKE_TMP/$name.pid")
  kill "$pid" 2>/dev/null || true
  for _ in $(seq 1 50); do kill -0 "$pid" 2>/dev/null || break; sleep 0.1; done
  kill -9 "$pid" 2>/dev/null || true
  rm -f "$SPIKE_TMP/$name.pid"
}
alive() { [[ -f $SPIKE_TMP/$1.pid ]] && kill -0 "$(cat "$SPIKE_TMP/$1.pid")" 2>/dev/null; }

# wait_code NAME URL WANT SECONDS: waits until a GET of URL answers WANT while process NAME lives.
wait_code() {
  local name=$1 url=$2 want=$3 n=$4 i
  for ((i = 0; i < n * 5; i++)); do
    alive "$name" || return 1
    [[ $(http_code "$url") == "$want" ]] && return 0
    sleep 0.2
  done
  return 1
}

# GoTrue: the project's environment with the overrides the spike gives, on port PORT.
GT_OVERRIDES=(GOTRUE_RATE_LIMIT_TOKEN_REFRESH=1000000 GOTRUE_RATE_LIMIT_VERIFY=1000000 GOTRUE_RATE_LIMIT_ANONYMOUS_USERS=1000000
  GOTRUE_RATE_LIMIT_OTP=1000000 GOTRUE_RATE_LIMIT_SSO=1000000 GOTRUE_LOG_LEVEL=info)
GT_ARGS=()
# gotrue_start NAME PORT [K=V | -K]...: returns 0 when /health answers 200 within 60 s.
gotrue_start() {
  local name=$1 port=$2; shift 2
  stop_bg "$name"
  start_bg "$name" "$JWTOOL" exec "$GT_ENV" "GOTRUE_API_PORT=$port" "${GT_OVERRIDES[@]}" "$@" -- "$AUTH_BIN" "${GT_ARGS[@]}"
  wait_code "$name" "http://127.0.0.1:$port/health" 200 60
}
gotrue_log_tail() { tail -n 25 "$LOG_DIR/$1.log" 2>/dev/null | sed 's/^/    | /' >&2 || true; }

# gt_signup PORT EMAIL: creates a user (auto-confirm) and prints the response JSON.
GT_PASSWORD='spike-correct-horse-battery'
new_email() { echo "spike-$RANDOM$RANDOM@example.com"; }
gt_signup() {
  curl -sS -m 30 -X POST "http://127.0.0.1:$1/signup" -H 'Content-Type: application/json' \
    -d "{\"email\":\"$2\",\"password\":\"$GT_PASSWORD\"}"
}
# gt_login PORT EMAIL: prints the response JSON of a password sign-in.
gt_login() {
  curl -sS -m 30 -X POST "http://127.0.0.1:$1/token?grant_type=password" -H 'Content-Type: application/json' \
    -d "{\"email\":\"$2\",\"password\":\"$GT_PASSWORD\"}"
}
# gt_user PORT TOKEN: HTTP status of GET /user.
gt_user() { http_code -H "Authorization: Bearer $2" "http://127.0.0.1:$1/user"; }
# hdr TOKEN FIELD: a field of the token's header (empty when absent).
hdr() { jt decode "$1" | head -1 | json_get "d.get('$2', '')"; }

# PostgREST: the project's environment, PGRST_JWT_SECRET set to SPEC (a secret, a JWKS or @file).
# postgrest_start NAME PORT SPEC [K=V | -K]...
postgrest_start() {
  local name=$1 port=$2 spec=$3; shift 3
  stop_bg "$name"
  start_bg "$name" "$JWTOOL" exec "$PR_ENV" "PGRST_SERVER_PORT=$port" "PGRST_JWT_SECRET=$spec" "PGRST_APP_SETTINGS_JWT_SECRET=$LEGACY_SECRET" PGRST_LOG_LEVEL=info "$@" -- "$PGRST_BIN"
  # An anonymous request to the root answers 200 (the OpenAPI document) once the schema cache is loaded.
  wait_code "$name" "http://127.0.0.1:$port/" 200 60
}
# pg_get PORT TOKEN [PATH]: HTTP status of a read of the spike table with TOKEN.
pg_get() { http_code -H "Authorization: Bearer $2" "http://127.0.0.1:$1${3:-/spike_items?select=id}"; }
spike_table() {
  sql "create table if not exists public.spike_items (id int primary key); insert into public.spike_items values (1), (2) on conflict do nothing; grant select on public.spike_items to anon, authenticated, service_role; notify pgrst, 'reload schema';" >/dev/null \
    || harness "creating the spike table"
}

# ---- Realtime and Storage (the shared services of the node) ----
# fleet_vars: sets RT_PORT, RT_API_SECRET, ST_PORT, ST_ADMIN_PORT, ST_ADMIN_KEY from the units' environment files.
fleet_vars() {
  local f
  f=$(systemctl show -p EnvironmentFiles --value supavise-realtime.service | awk '{print $1}')
  [[ -r $f ]] || harness "no environment file for supavise-realtime.service ($f)"
  RT_PORT=$(jt envget "$f" PORT)
  RT_API_SECRET=$(jt envget "$f" API_JWT_SECRET)
  f=$(systemctl show -p EnvironmentFiles --value supavise-storage.service | awk '{print $1}')
  [[ -r $f ]] || harness "no environment file for supavise-storage.service ($f)"
  ST_PORT=$(jt envget "$f" SERVER_PORT)
  ST_ADMIN_PORT=$(jt envget "$f" SERVER_ADMIN_PORT)
  ST_ADMIN_KEY=$(jt envget "$f" SERVER_ADMIN_API_KEYS)
  ST_ADMIN_KEY=${ST_ADMIN_KEY%%,*}
}
# rt_tenant_put JSON: PUT /api/tenants/$REF with {"tenant": JSON}; prints the HTTP status.
rt_tenant_put() {
  local tok
  tok=$(jt sign -secret "$RT_API_SECRET" -nokid -claims '{"iss":"supavise","role":"service_role"}' -exp 600)
  curl -sS -m 120 -o "$SPIKE_TMP/rt-put.out" -w '%{http_code}' -X PUT "http://127.0.0.1:$RT_PORT/api/tenants/$REF" \
    -H "Authorization: Bearer $tok" -H 'Content-Type: application/json' -d "{\"tenant\": $1}"
}
rt_tenant_get_code() {
  local tok
  tok=$(jt sign -secret "$RT_API_SECRET" -nokid -claims '{"iss":"supavise","role":"service_role"}' -exp 600)
  http_code -H "Authorization: Bearer $tok" "http://127.0.0.1:$RT_PORT/api/tenants/$REF"
}
# rt_join TOKEN: 0 when a socket joins a channel of the tenant with TOKEN.
rt_join() { ws_join "$RT_PORT" "$REF.realtime.internal" "$1" >/dev/null 2>&1; }
# rt_hold NAME TOKEN SECONDS: joins a channel and keeps the socket open in the background (ws_hold.py); waits until it
# has joined. rt_hold_result NAME: "closed <ms>" or "open" (waits for the end of SECONDS).
rt_hold() {
  local name=$1
  python3 "$(dirname "${BASH_SOURCE[0]}")/ws_hold.py" "$RT_PORT" "$REF.realtime.internal" "$2" "$3" >"$SPIKE_TMP/hold-$name.out" 2>&1 &
  echo $! >"$SPIKE_TMP/hold-$name.pid"
  local i
  for ((i = 0; i < 100; i++)); do
    grep -q '^joined' "$SPIKE_TMP/hold-$name.out" && return 0
    grep -q -E '^(join|handshake)' "$SPIKE_TMP/hold-$name.out" && return 1
    sleep 0.1
  done
  return 1
}
rt_hold_result() {
  wait "$(cat "$SPIKE_TMP/hold-$1.pid")" 2>/dev/null || true
  tail -n 1 "$SPIKE_TMP/hold-$1.out"
}
# st_tenant_patch JSON: PATCH on the admin API; prints the HTTP status.
st_tenant_patch() {
  curl -sS -m 120 -o "$SPIKE_TMP/st-patch.out" -w '%{http_code}' -X PATCH "http://127.0.0.1:$ST_ADMIN_PORT/tenants/$REF" \
    -H "apikey: $ST_ADMIN_KEY" -H 'Content-Type: application/json' -d "$1"
}
# st_get TOKEN: HTTP status of GET /bucket on the Storage API with TOKEN.
st_get() { http_code -H "x-forwarded-host: $REF.api.$SUPAVISE_DOMAIN" -H "Authorization: Bearer $1" "http://127.0.0.1:$ST_PORT/bucket"; }
st_args() { echo "-H x-forwarded-host:$REF.api.$SUPAVISE_DOMAIN"; }

# wait_until_fails SECONDS INTERVAL CMD...: runs CMD every INTERVAL seconds until it fails; prints how many
# milliseconds after the call the failing run started (the refusal took effect no later than that run's end; a failing
# run can itself take seconds, as a refused WebSocket join does). Returns 1 when CMD still succeeds after SECONDS.
wait_until_fails() {
  local secs=$1 every=$2 start at
  shift 2
  start=$(now_ms)
  while :; do
    at=$(($(now_ms) - start))
    if ! "$@"; then echo "$at"; return 0; fi
    [[ $(($(now_ms) - start)) -gt $((secs * 1000)) ]] && return 1
    sleep "$every"
  done
}
