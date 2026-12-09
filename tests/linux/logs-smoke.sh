#!/usr/bin/env bash
# Log collection on a node with real systemd units: what the dashboard's log pages and the MCP log tools read.
#
#   sudo SUPAVISE_BIN=/path/to/supavise-linux-amd64 [SUPAVISE_BIN_PREV=/path/to/previous-release] \
#     tests/linux/logs-smoke.sh [--teardown]
#
# - converge makes the user supavise-logs (primary group supavise) and the directories of the log store; the collector
#   runs as that user and is in systemd-journal, the daemon is not; inside the collector's sandbox it reads the control
#   file, and neither /etc/supavise, the project directories nor the daemon's records; it has no network;
# - journalctl matches the services' lines by _SYSTEMD_SLICE=supavise.slice, as the collector's follow does;
# - two projects: a Management API log query returns rows of each of the eight collected streams, the invocation
#   chart of an Edge Function that answered counts it as a success;
# - the password of ALTER ROLE ... PASSWORD is in the journal and not in the log store or an answer;
# - each project sees only its own Storage and pooler rows, although each one's requests name the other: a path
#   (Storage) and a database user (pooler) that only one project's requests carry are in its rows and not the other's;
# - with the collector stopped, a journal stream says so and the gateway streams still answer; a restart of the daemon
#   restarts the collector;
# - the directories of a deleted project go (the script ages their files instead of waiting an hour);
# - after a binary without `logs-collect` is put in place, systemd skips the unit and does not fail it. With
#   SUPAVISE_BIN_PREV from before log collection (its converge revision is lower), the same with that release's units
#   and daemon, as a rollback leaves them.
#
# Without SUPAVISE_BIN the script builds supavise with the go toolchain. It needs network access for the artifact
# downloads. Not run in development (root, systemd and Linux required); CI runs it on ephemeral Ubuntu 24.04 VMs.
# shellcheck source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

TEARDOWN=0
[[ ${1:-} == --teardown ]] && TEARDOWN=1
WORK=$(mktemp -d)
STORE=$SUPAVISE_STATE/logstore

finish() {
  local rc=$?
  set +e
  # The control and status files (refs and counts), the last query's answer and the journal: the log store itself is
  # not uploaded.
  mkdir -p "$LOG_DIR"
  cp "$STORE/control/control.json" "$STORE/journal/status.json" "$LOG_DIR/" 2>/dev/null
  cp "$WORK/q.json" "$LOG_DIR/last-query.json" 2>/dev/null
  systemctl show supavise-logs.service >"$LOG_DIR/supavise-logs.show.txt" 2>&1
  collect_logs
  [[ $TEARDOWN -eq 1 ]] && teardown
  rm -rf "$WORK"
  exit "$rc"
}
trap finish EXIT

# Ports away from anything the runner may already listen on, as in fleet-smoke.sh.
P_SESSION=15432 P_TRANSACTION=16543 P_REALTIME=14000 P_STORAGE=15000 P_STORAGE_ADMIN=15001 P_PGMETA=18080 P_API=14001 P_STUDIO=13000 P_EDGE=19000
SECRET_LITERAL=logs-smoke-password-literal-3f9c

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
edge_runtime = $P_EDGE

[fleet]
supavisor_api_port = $P_API

# Off by default; an install turns it on. The function's rows are those of a call that ran.
[functions]
enabled = true
CONF
# The VM-local workaround of the other smoke tests: the Postgres launcher writes into the artifact directory on its
# first boot, which ProtectSystem=strict forbids.
install -d /etc/systemd/system/supavise-postgres@.service.d
printf '[Service]\nReadWritePaths=/var/lib/supavise/artifacts\n' >/etc/systemd/system/supavise-postgres@.service.d/10-logs-smoke.conf
systemctl daemon-reload

log "converge made the collector's user and the log store"
[[ $(id -gn supavise-logs) == supavise ]] || fail "supavise-logs does not have supavise as its primary group: $(id supavise-logs 2>&1)"
id -nG supavise-logs | tr ' ' '\n' | grep -qx systemd-journal || fail "supavise-logs is not in systemd-journal: $(id -nG supavise-logs)"
id -nG "$SUPAVISE_USER" | tr ' ' '\n' | grep -qx systemd-journal && fail "the daemon's user is in systemd-journal"
for d in "$STORE:supavise" "$STORE/gateway:supavise" "$STORE/control:supavise" "$STORE/journal:supavise-logs"; do
  [[ $(stat -c '%U:%G %a' "${d%:*}") == "${d#*:}:supavise 750" ]] || fail "${d%:*} is $(stat -c '%U:%G %a' "${d%:*}"), want ${d#*:}:supavise 750"
done
CHECK=$(/usr/local/bin/supavise system converge --check --json) || fail "converge --check"
[[ $(json_get '[s["pending"] for s in d if s["id"] == "logs"]' <<<"$CHECK") == "[False]" ]] || fail "the logs step is missing or pending after converge: $CHECK"

log "system init, shared services, daemon"
system_up
supavise fleet start || fail "fleet start"
systemctl start supavise.service
wait_fleet
wait_proxy_api 60
wait_active supavise-logs.service 60

log "two projects through the Management API"
claim_and_token
gen_dbpass
DBPASS_A=$DBPASS
REF=$(api_create_project logs-a)
gen_dbpass
DBPASS_B=$DBPASS
REFB=$(api_create_project logs-b)
project_keys "$REFB"
SECB=$SEC
project_keys "$REF"
PUBA=$PUB SECA=$SEC
# shellcheck disable=SC2012
PSQL=$(ls -d "$SUPAVISE_STATE"/artifacts/postgres/*/bin/psql | head -1)
PORT_A=$(project_field "$REF" 'd["ports"]["Postgres"]')

# ---- the collector's process ----------------------------------------------------------------
log "the collector has the journal and no network; the daemon does not have the journal"
JGID=$(getent group systemd-journal | cut -d: -f3)
CPID=$(systemctl show -p MainPID --value supavise-logs.service)
DPID=$(systemctl show -p MainPID --value supavise.service)
[[ $CPID -gt 0 && $DPID -gt 0 ]] || fail "no main process: collector $CPID, daemon $DPID"
groups_of() { awk '/^(Gid|Groups):/ { for (i = 2; i <= NF; i++) print $i }' "/proc/$1/status"; }
groups_of "$CPID" | grep -qx "$JGID" || fail "the collector's process is not in systemd-journal"
groups_of "$DPID" | grep -qx "$JGID" && fail "the daemon's process is in systemd-journal"
[[ $(stat -c %U "/proc/$CPID") == supavise-logs ]] || fail "the collector runs as $(stat -c %U "/proc/$CPID")"
[[ $(readlink "/proc/$CPID/ns/net") != "$(readlink /proc/1/ns/net)" ]] || fail "the collector is in the host's network namespace"
# In two steps: a command that failed would print nothing, which is what is wanted of one that ran.
ROUTES=$(nsenter -t "$CPID" -n ip route) || fail "ip route in the collector's network namespace"
[[ -z $ROUTES ]] || fail "the collector's network namespace has a route: $ROUTES"

# in_collector CMD...: CMD in the collector's mount namespace, as its user and groups.
in_collector() { nsenter -t "$CPID" -m -- setpriv --reuid=supavise-logs --regid=supavise --init-groups "$@"; }
in_collector test -r "$STORE/control/control.json" || fail "the collector cannot read the control file"
in_collector cat "$SUPAVISE_CONF" >/dev/null 2>&1 && fail "the collector can read $SUPAVISE_CONF"
in_collector ls /etc/supavise >/dev/null 2>&1 && fail "the collector can list /etc/supavise"
in_collector ls "$SUPAVISE_STATE/projects/$REF" >/dev/null 2>&1 && fail "the collector can list a project's directory"
in_collector ls "$STORE/gateway" >/dev/null 2>&1 && fail "the collector can list the daemon's records"
in_collector touch "$STORE/control/probe" >/dev/null 2>&1 && fail "the collector can write the control directory"

# ---- traffic -------------------------------------------------------------------------------
log "an Edge Function"
printf 'Deno.serve(() => new Response("hello"))\n' >"$WORK/index.ts"
[[ $(api POST "/v1/projects/$REF/functions/deploy?slug=hello" -H "Authorization: Bearer $PAT" -o "$WORK/deploy.json" -w '%{http_code}' \
  -F 'metadata={"entrypoint_path":"index.ts","name":"hello","verify_jwt":false};type=application/json' \
  -F "file=@$WORK/index.ts;filename=index.ts") =~ ^20[01]$ ]] || fail "deploying the function: $(cat "$WORK/deploy.json")"
FUNCTION_ID=$(papi GET "/v1/projects/$REF/functions/hello" | json_get 'd["id"]') || fail "the function's id"
fn_answers() {
  [[ $(curl -s --max-time 20 -H "Host: $REF.api.$SUPAVISE_DOMAIN" -H "apikey: $PUBA" http://127.0.0.1/functions/v1/hello) == hello ]]
}
wait_for 180 3 "the function to answer" fn_answers

# hit curl-args...: one request; a refusal is what is wanted as often as not.
hit() { curl -s -o /dev/null --max-time 20 "$@" || true; }
# login USER PASSWORD [EXTRA-CONNINFO]: one login through the pooler.
login() { PGPASSWORD=$2 "$PSQL" "host=127.0.0.1 port=$P_SESSION user=$1 dbname=postgres sslmode=disable connect_timeout=10 ${3:-}" -Atc 'select 1' </dev/null >/dev/null 2>&1 || true; }
sql_a() { PGPASSWORD=$DBPASS_A "$PSQL" "host=127.0.0.1 port=$PORT_A user=postgres dbname=postgres sslmode=disable connect_timeout=10" -qAt -c "$1" </dev/null >/dev/null 2>&1 || true; }

# drive: something for every stream to write. Each project's Storage requests and pooler logins name the other one,
# in a URL and in an application name, which must not move a row. The path marker-of-a|b and the database user
# logsmarkera|b (there is no such role, so the login is refused and logged) say whose a row really is.
drive() {
  local a=(-H "Host: $REF.api.$SUPAVISE_DOMAIN") b=(-H "Host: $REFB.api.$SUPAVISE_DOMAIN")
  local u=http://127.0.0.1
  hit "${a[@]}" -H "apikey: $PUBA" "$u/rest/v1/logs_smoke_no_table"
  hit "${a[@]}" -H "apikey: $PUBA" "$u/realtime/v1/api/logs-smoke"
  hit "${a[@]}" -H "apikey: $PUBA" "$u/functions/v1/hello"
  hit "${a[@]}" -H "apikey: $PUBA" -H 'Content-Type: application/json' -d '{"email":"nobody@example.com","password":"wrong-password"}' "$u/auth/v1/token?grant_type=password"
  hit "${a[@]}" -H "apikey: $PUBA" -H 'Authorization: Bearer not.a.jwt' "$u/auth/v1/user"
  hit "${a[@]}" -H "apikey: $SECA" -H "Authorization: Bearer $SECA" "$u/storage/v1/object/no-bucket/marker-of-a/$REFB"
  hit "${b[@]}" -H "apikey: $SECB" -H "Authorization: Bearer $SECB" "$u/storage/v1/object/no-bucket/marker-of-b/$REF"
  login "logsmarkera.$REF" wrong-password "application_name='x project=$REFB'"
  login "logsmarkerb.$REFB" wrong-password "application_name='x project=$REF'"
  login "postgres.$REF" "$DBPASS_A"
  login "postgres.$REFB" "$DBPASS_B"
}
drive
sql_a "select * from logs_smoke_no_such_table"
# A statement that fails is logged with its text whatever log_statement says: "role does not exist", then STATEMENT:.
sql_a "alter role logs_smoke_no_role with password '$SECRET_LITERAL'"

# ---- queries -------------------------------------------------------------------------------
# logq REF SQL: the log query of the Management API as the owner; the answer goes to $WORK/q.json.
logq() { papi GET "/v1/projects/$1/analytics/endpoints/logs" -G --data-urlencode "sql=$2" >"$WORK/q.json"; }
# answer PYEXPR: over the answer d of the last logq.
answer() { json_get "$1" <"$WORK/q.json"; }
# rows REF SQL: prints the number of rows; fails when the answer has an error.
rows() {
  logq "$1" "$2" || return 1
  [[ $(answer '"error" in d') == False ]] || return 1
  answer 'len(d["result"])'
}
has_rows() { local n; n=$(rows "$1" "$2") && ((n > 0)); }
# wait_rows REF SQL WHAT: drives traffic again while it waits: a line written before its service was ready, or a
# request before the recorder knew the function, is not there to be found.
wait_rows() {
  local i
  for ((i = 0; i < 60; i++)); do
    has_rows "$1" "$2" && return 0
    ((i % 5 == 4)) && drive
    sleep 2
  done
  cat "$WORK/q.json" >&2
  journalctl --no-pager -u supavise-logs.service | tail -30 >&2
  fail "no $3 after 120s"
}

log "rows of every collected stream"
for s in edge_logs function_edge_logs realtime_logs postgres_logs auth_logs postgrest_logs storage_logs supavisor_logs; do
  wait_rows "$REF" "select id, timestamp, event_message from logs where source = '$s' order by timestamp desc limit 5" "rows in $s"
  log "$s: $(answer 'len(d["result"])') row(s)"
done
logq "$REF" "select distinct source from logs"
for s in edge_logs function_edge_logs realtime_logs postgres_logs auth_logs postgrest_logs storage_logs supavisor_logs; do
  answer '[r["source"] for r in d["result"]]' | grep -q "'$s'" || fail "'select distinct source' does not list $s: $(cat "$WORK/q.json")"
done
logq "$REF" "select event_message from logs where source = 'realtime_logs' limit 20"
[[ $(answer 'all(r["event_message"].startswith(("gateway:", "supavise:")) for r in d["result"])') == True ]] || fail "a realtime row is not the gateway's: $(cat "$WORK/q.json")"
logq "$REF" "select id from logs where source = 'function_logs' limit 5"
answer 'd.get("error", "")' | grep -q "does not collect function_logs" || fail "function_logs does not say that it is not collected: $(cat "$WORK/q.json")"
answer 'd.get("error", "")' | grep -q "supavise logs $REF" || fail "the refusal does not name supavise logs $REF"
papi GET "/v1/projects/$REF/analytics/endpoints/functions.combined-stats?function_id=$FUNCTION_ID&interval=1hr" >"$WORK/q.json"
[[ $(answer '"error" not in d and sum(int(r["success_count"]) for r in d["result"]) > 0') == True ]] || fail "the invocation chart of the function: $(cat "$WORK/q.json")"

log "the password of ALTER ROLE is redacted"
# No grep -q on the journal: it closes the pipe early, which pipefail reads as a failure of journalctl.
journalctl --no-pager -o cat -u "supavise-postgres@$REF.service" | grep -F "$SECRET_LITERAL" >/dev/null \
  || fail "the statement is not in the journal, so this check shows nothing"
Q="select event_message, log_attributes['parsed.query'] as q from logs where source = 'postgres_logs' and log_attributes['parsed.query'] ilike '%logs_smoke_no_role%'"
wait_rows "$REF" "$Q" "row of the failed ALTER ROLE"
[[ $(answer 'all("REDACTED" in r["q"] for r in d["result"])') == True ]] || fail "the statement is not redacted: $(cat "$WORK/q.json")"
grep -qF "$SECRET_LITERAL" "$WORK/q.json" && fail "the password is in the answer"
grep -rqF "$SECRET_LITERAL" "$STORE" && fail "the password is in the log store: $(grep -rlF "$SECRET_LITERAL" "$STORE" | head -3)"

log "each project sees only its own Storage and pooler rows"
# A row says whose it is by what the parser read, so the identifier alone cannot show a row filed under the wrong
# project: the markers of drive() can, in a path (Storage) and a database user (pooler).
has_storage_marker() { printf "select id from logs where source = 'storage_logs' and (log_attributes['req.url'] like '%%%s%%' or event_message like '%%%s%%') limit 1" "$1" "$1"; }
has_pooler_marker() { printf "select id from logs where source = 'supavisor_logs' and (log_attributes['user'] = '%s' or event_message like '%%%s%%') limit 1" "$1" "$1"; }
# Positive controls first: each marker is in its own project's rows, so its absence from the other's means something.
wait_rows "$REF" "$(has_storage_marker marker-of-a)" "Storage row with project a's marker"
wait_rows "$REFB" "$(has_storage_marker marker-of-b)" "Storage row with project b's marker"
wait_rows "$REF" "$(has_pooler_marker logsmarkera)" "pooler row of project a's marker user"
wait_rows "$REFB" "$(has_pooler_marker logsmarkerb)" "pooler row of project b's marker user"
# none REF SQL WHAT: the query answers, without an error, and matches nothing.
none() {
  logq "$1" "$2" || fail "the query for $3 failed"
  [[ $(answer '"error" not in d and len(d["result"]) == 0') == True ]] || fail "$1 has $3: $(cat "$WORK/q.json")"
}
none "$REF" "$(has_storage_marker marker-of-b)" "a Storage row of project b's request"
none "$REFB" "$(has_storage_marker marker-of-a)" "a Storage row of project a's request"
none "$REF" "$(has_pooler_marker logsmarkerb)" "a pooler row of project b's login"
none "$REFB" "$(has_pooler_marker logsmarkera)" "a pooler row of project a's login"
# And no row of either stream carries another database's identifier.
for ref in "$REF" "$REFB"; do
  for s in storage_logs supavisor_logs; do
    logq "$ref" "select log_attributes['identifier'] as i, log_attributes['project'] as p from logs where source = '$s' limit 1000"
    [[ $(answer 'sorted({r["i"] for r in d["result"]})') == "['$ref']" ]] || fail "$s of $ref has rows of another: $(answer 'sorted({r["i"] for r in d["result"]})')"
    if [[ $s == supavisor_logs ]]; then
      [[ $(answer 'all(str(r["p"]).startswith("'"$ref"'") for r in d["result"])') == True ]] || fail "$s of $ref: a row's project is not $ref"
    fi
  done
done

log "journalctl matches the services by _SYSTEMD_SLICE"
[[ -n $(journalctl -q -n 1 -o json _SYSTEMD_SLICE=supavise.slice "_SYSTEMD_UNIT=supavise-postgres@$REF.service") ]] || fail "no Postgres entry matches _SYSTEMD_SLICE=supavise.slice"

log "with the collector stopped, a journal stream says so"
systemctl stop supavise-logs.service
says_stopped() {
  logq "$REF" "select id from logs where source = 'postgres_logs' limit 1" && answer 'd.get("error", "")' | grep -q "log collector"
}
wait_for 90 3 "postgres_logs to say that the collector is not running" says_stopped
has_rows "$REF" "select id from logs where source = 'edge_logs' limit 1" || fail "the gateway rows do not answer without the collector: $(cat "$WORK/q.json")"
systemctl start supavise-logs.service
wait_for 90 3 "postgres_logs to answer again" has_rows "$REF" "select id from logs where source = 'postgres_logs' limit 1"

log "a restart of the daemon restarts the collector (PartOf)"
before=$(systemctl show -p MainPID --value supavise-logs.service)
systemctl restart supavise.service
wait_admin 120
# The restart of the collector is its own job, which may still be running when the daemon's has ended.
restarted() { local p; p=$(systemctl show -p MainPID --value supavise-logs.service) && [[ $p != 0 && $p != "$before" ]]; }
wait_for 60 2 "the collector to be restarted with the daemon" restarted
wait_active supavise-logs.service 60

log "the directories of a deleted project go"
wait_proxy_api 60
for d in "$STORE/gateway/$REFB" "$STORE/journal/$REFB"; do [[ -d $d ]] || fail "$d is not there before the delete"; done
papi DELETE "/v1/projects/$REFB" >/dev/null || fail "deleting $REFB"
project_gone() { [[ $(code GET "/v1/projects/$REFB/analytics/endpoints/logs?sql=select%20distinct%20source%20from%20logs") == 404 ]]; }
wait_for 180 3 "the deleted project to be gone" project_gone
# The sweep leaves a directory whose newest file is younger than an hour; it runs every minute.
swept() {
  local d
  for d in "$STORE/gateway/$REFB" "$STORE/journal/$REFB"; do [[ -e $d ]] && find "$d" -exec touch -h -d '2 hours ago' {} + 2>/dev/null; done
  [[ ! -e $STORE/gateway/$REFB && ! -e $STORE/journal/$REFB ]]
}
wait_for 300 5 "the sweep of the deleted project's directories" swept
[[ -d $STORE/gateway/$REF && -d $STORE/journal/$REF ]] || fail "the sweep removed the directories of a project that exists"

# ---- rollback ------------------------------------------------------------------------------
# skipped WHAT: supavise-logs.service is neither running nor failed, and stays so.
skipped() {
  local i s
  for ((i = 0; i < 4; i++)); do
    sleep 3
    s=$(systemctl show -p ActiveState --value supavise-logs.service)
    [[ $s == inactive ]] || { systemctl status --no-pager supavise-logs.service >&2 || true; fail "$1: supavise-logs.service is $s, want inactive (skipped)"; }
  done
  systemctl is-failed --quiet supavise-logs.service && fail "$1: supavise-logs.service is failed"
  log "$1: the unit is skipped ($(systemctl show -p Result --value supavise-logs.service))"
}

log "a binary without logs-collect: ExecCondition skips the unit"
cp /usr/local/bin/supavise "$WORK/supavise.new"
printf '#!/bin/sh\necho "unknown command" >&2\nexit 1\n' >"$WORK/supavise.stub"
install -m 0755 "$WORK/supavise.stub" /usr/local/bin/supavise
systemctl restart supavise-logs.service || fail "starting a unit whose condition does not hold is an error"
skipped "a stand-in binary"
install -m 0755 "$WORK/supavise.new" /usr/local/bin/supavise
systemctl start supavise-logs.service
wait_active supavise-logs.service 60

if [[ -n ${SUPAVISE_BIN_PREV:-} ]]; then
  NEW_REV=$(/usr/local/bin/supavise release-info --json | json_get 'd["converge_revision"]')
  PREV_REV=$("$SUPAVISE_BIN_PREV" release-info --json | json_get 'd["converge_revision"]') || PREV_REV=0
  if ((PREV_REV < NEW_REV)); then
    log "the previous release (converge revision $PREV_REV < $NEW_REV): its units and daemon, as after a rollback"
    install -m 0755 "$SUPAVISE_BIN_PREV" /usr/local/bin/supavise
    /usr/local/bin/supavise system install-units || fail "install-units of the previous release"
    systemctl daemon-reload
    systemctl restart supavise.service
    wait_admin 180
    systemctl show -p Wants --value supavise.service | grep -q supavise-logs && fail "the previous supavise.service wants the collector"
    skipped "the previous release"
  else
    log "the previous release already collects logs (converge revision $PREV_REV): the rollback with its units is not run"
  fi
else
  log "SUPAVISE_BIN_PREV is not set: the rollback with a previous release's units is not run"
fi

log "logs smoke passed"
