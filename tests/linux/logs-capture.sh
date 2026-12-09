#!/usr/bin/env bash
# Captures what the services of a node really write to the journal, so that the log parsers start from real lines and
# not from lines derived from upstream source. It is not a test of log collection: it needs no collector, no log store
# and no new code in supavise.
#
# On a node with two projects it drives requests and SQL that make each service write, then keeps:
#   default/      Postgres, Auth, PostgREST, Storage, the pooler (and Realtime) at the levels Supavise sets
#   info/         Auth, PostgREST and Storage at info
#   rest-errors/  PostgREST with a schema it cannot load (database errors in its own diagnostics)
#   pg-zones/     Postgres with other log_timezone values, log_connections, log_disconnections and log_duration
#   pooler-json/  the pooler with SUPAVISOR_LOG_FORMAT=json (does the pinned artifact honor it?)
#   tz/           PostgREST on a host that is not in UTC
#   odd/          journal entries whose MESSAGE is not a plain string, and a line longer than journald keeps whole
#   journal/      one entry per service with every field (_SYSTEMD_SLICE among them), the follow commands of the
#                 collector (after a cursor, since a time, with a cursor journald refuses), journald's settings
#   summary.txt   the answers: pooler JSON, the slice match, the PostgREST zone, how many lines have the shape expected
# Each phase holds <unit>.log (the messages, `journalctl -o cat`) and <unit>.json (the entries, with the output fields
# the collector asks for). "a" and "b" are the two projects; their refs read aaaaaaaaaaaaaaaaaaaa and bbbbbbbbbbbbbbbbbbbb.
#
# The node is a throwaway one and so is every secret on it. The capture is written to a private directory first and only
# a sanitized copy reaches CAPTURE_DIR: known secrets, JWTs, API keys, password verifiers and password literals (but
# not the "fixture-not-a-" ones of this script), Erlang cookies, the refs, the host name and the machine and boot ids are
# replaced, and the run fails, publishing nothing, if a known secret is still there or a unit's environment could not be
# read for its secrets. Read the files before any of them becomes a fixture.
#
#   sudo SUPAVISE_BIN=/path/to/supavise-linux-amd64 tests/linux/logs-capture.sh [--teardown]
#
# Without SUPAVISE_BIN the script builds supavise with the go toolchain. It needs network access for the artifact
# downloads. It exits non-zero when an expected kind of line is missing; what was captured is published all the same.
#
# It needs root, systemd and Linux, and changes the host: unit drop-ins and the time zone (both put back at the end).
# CI runs it on an ephemeral Ubuntu 24.04 VM (.github/workflows/logs-capture.yml).
# shellcheck source=lib.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

TEARDOWN=0
[[ ${1:-} == --teardown ]] && TEARDOWN=1

CAPTURE_DIR=${CAPTURE_DIR:-/tmp/supavise-logs-capture}
# Everything unsanitized stays under WORK, which only root reads and which is removed at the end. LOG_DIR is under it:
# lib.sh's journal dumps are raw.
WORK=$(mktemp -d)
RAW=$WORK/raw
SECRETS=$WORK/secrets
LOG_DIR=$RAW/diagnostics
mkdir -p "$RAW/journal" "$LOG_DIR"
: >"$SECRETS"
chmod 0700 "$WORK"

REF="" REFB="" DBPASS="" PAT="" HOST_TZ="" OVERRIDDEN=""
PROBLEMS=$WORK/problems
: >"$PROBLEMS"
problem() { log "problem: $*"; echo "$*" >>"$PROBLEMS"; }
note() { log "$*"; echo "$*" >>"$RAW/summary.txt"; }

# Ports away from anything the runner may already listen on, as in fleet-smoke.sh.
P_SESSION=15432 P_TRANSACTION=16543 P_REALTIME=14000 P_STORAGE=15000 P_STORAGE_ADMIN=15001 P_PGMETA=18080 P_API=14001 P_STUDIO=13000 P_EDGE=19000
OVERRIDE_DIR=/run/supavise-logs-capture
ZONE=America/Phoenix # UTC-7 the whole year

# ---- secrets and sanitizing -----------------------------------------------------------

# remember_secrets: adds every secret this run knows of to $SECRETS: what the running units hold in their environment,
# the projects' keys and the values the script itself used.
remember_secrets() {
  local u pid r
  for u in $(systemctl list-units --plain --no-legend --state=active 'supavise*.service' 2>/dev/null | awk '{print $1}'); do
    pid=$(systemctl show -p MainPID --value "$u" 2>/dev/null || echo 0)
    [[ $pid -gt 0 && -r /proc/$pid/environ ]] || continue
    python3 -I -c '
import json, re, sys
def strings(v):
    if isinstance(v, str): yield v
    elif isinstance(v, dict):
        for x in v.values(): yield from strings(x)
    elif isinstance(v, list):
        for x in v: yield from strings(x)
for kv in sys.stdin.buffer.read().split(b"\0"):
    k, _, v = kv.decode("utf-8", "replace").partition("=")
    m = re.match(r"^[a-z0-9+]+://[^:/@]*:([^@]+)@", v)
    if m and len(m.group(1)) >= 8: print(m.group(1))
    if k.endswith(("_PATH", "_FILE")) or not re.search(r"SECRET|PASSWORD|_PASS$|KEY|TOKEN|COOKIE", k) or len(v) < 12: continue
    if v[:1] in "[{":
        try:
            for s in strings(json.loads(v)):
                if len(s) >= 20: print(s)
            continue
        except ValueError: pass
    print(v)
' <"/proc/$pid/environ" >>"$SECRETS" 2>/dev/null || { [[ ! -d /proc/$pid ]] || : >"$WORK/secrets-incomplete"; }
  done
  for r in $REF $REFB; do
    supavise projects get "$r" --json --show-keys 2>/dev/null \
      | python3 -I -c 'import json,sys; print("\n".join(v for v in json.load(sys.stdin)["keys"].values() if isinstance(v, str) and len(v) >= 12))' \
      >>"$SECRETS" 2>/dev/null || true
  done
  for r in "$DBPASS" "$PAT"; do [[ -n $r ]] && echo "$r" >>"$SECRETS"; done
  echo smoke-correct-horse-battery >>"$SECRETS" # the dashboard password of claim_and_token
}

# publish: the sanitized copy of $RAW into $CAPTURE_DIR.
publish() {
  rm -rf "$CAPTURE_DIR"
  # The last look below finds only the secrets that are on the list.
  [[ ! -e $WORK/secrets-incomplete ]] || { log "the secrets of a running unit could not be read; nothing is published"; return 1; }
  mkdir -p "$CAPTURE_DIR"
  REF_A=$REF REF_B=$REFB python3 -I - "$RAW" "$CAPTURE_DIR" "$SECRETS" <<'PY' || { rm -rf "$CAPTURE_DIR"; return 1; }
import json, os, re, shutil, socket, subprocess, sys

raw, out, secrets_file = sys.argv[1:4]
with open(secrets_file, "rb") as f:
    secrets = sorted({s for s in f.read().split(b"\n") if len(s) >= 8}, key=len, reverse=True)

literal = [(s, b"REDACTED_SECRET") for s in secrets]
for env, placeholder in (("REF_A", b"a" * 20), ("REF_B", b"b" * 20)):
    if os.environ.get(env):
        literal.append((os.environ[env].encode(), placeholder))
for path in ("/etc/machine-id", "/proc/sys/kernel/random/boot_id"):
    try:
        with open(path, "rb") as f:
            v = f.read().strip()
    except OSError:
        continue
    for form in {v, v.replace(b"-", b"")}:
        if len(form) >= 32:
            literal.append((form, b"0" * len(form)))
host = socket.gethostname().encode()
if len(host) >= 4 and host != b"localhost":
    literal.append((host, b"capture-host"))
try:
    for ip in subprocess.run(["hostname", "-I"], capture_output=True, check=True).stdout.split():
        literal.append((ip, b"2001:db8::10" if b":" in ip else b"192.0.2.10"))
except (OSError, subprocess.CalledProcessError):
    pass

patterns = [
    (re.compile(rb"eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*"), b"eyJREDACTED.eyJREDACTED.REDACTED"),
    (re.compile(rb"(sb_secret_|sb_publishable_|sbp_|sbc_)[A-Za-z0-9_-]{8,}"), rb"\1REDACTED"),
    (re.compile(rb"SCRAM-SHA-256\$[0-9]+:[A-Za-z0-9+/=]+\$[A-Za-z0-9+/=]+:[A-Za-z0-9+/=]+"), b"SCRAM-SHA-256$REDACTED"),
    (re.compile(rb"md5[0-9a-f]{32}"), b"md5REDACTED"),
    # A password nobody put on the list (the first boot's, say). The script's own literals and the verifiers stay.
    (re.compile(rb"""((?i:password)\s+)'(?!fixture-not-a-|SCRAM-SHA-256\$REDACTED|md5REDACTED)[^'"\n]+'"""), rb"\1'REDACTED_SECRET'"),
    # The BEAM's command line, in the _CMDLINE field of a full journal entry.
    (re.compile(rb"""(-setcookie\s+)[^\s"\\]+"""), rb"\1REDACTED"),
]

def scrub(data):
    for old, new in literal:
        data = data.replace(old, new)
    for rx, new in patterns:
        data = rx.sub(new, data)
    return data

# journalctl writes a MESSAGE with unprintable or non-UTF-8 bytes (a colored line, for one) as an array of numbers.
def is_bytes(v):
    return isinstance(v, list) and len(v) > 0 and all(type(x) is int and 0 <= x < 256 for x in v)

def scrub_value(v):
    if is_bytes(v):
        return list(scrub(bytes(v)))
    if isinstance(v, list):
        return [scrub_value(x) for x in v]
    return v

def entries(data):
    for line in data.split(b"\n"):
        try:
            e = json.loads(line)
        except ValueError:
            yield line, None
            continue
        yield line, e if isinstance(e, dict) else None

def scrub_file(name, data):
    data = scrub(data)
    if not name.endswith(".json"):
        return data
    lines = []
    for line, e in entries(data):
        if e is not None:
            clean = {k: scrub_value(v) for k, v in e.items()}
            if clean != e:  # only these lines are written again; the others keep journalctl's own bytes
                line = json.dumps(clean, ensure_ascii=False).encode()
        lines.append(line)
    return b"\n".join(lines)

def decoded(v):
    if is_bytes(v):
        yield bytes(v)
    elif isinstance(v, str):  # with its escapes undone
        yield v.encode("utf-8", "replace")
    elif isinstance(v, list):
        for x in v:
            yield from decoded(x)

written = []
for root, _, files in os.walk(raw):
    for name in files:
        src = os.path.join(root, name)
        rel = os.path.relpath(src, raw)
        dst = os.path.join(out, rel)
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        with open(src, "rb") as f:
            data = scrub_file(name, f.read())
        with open(dst, "wb") as f:
            f.write(data)
        written.append((rel, data))

# The last look: a known secret anywhere in what is about to be published, and nothing is.
for rel, data in written:
    texts = [data]
    if rel.endswith(".json"):
        for _, e in entries(data):
            for v in (e or {}).values():
                texts.extend(decoded(v))
    if any(s in t for s in secrets for t in texts):
        shutil.rmtree(out)
        sys.exit("a secret is still in %s after sanitizing; nothing is published" % rel)
print("sanitized %d files, %d known secrets" % (len(written), len(secrets)))
PY
  chmod -R a+rX "$CAPTURE_DIR"
  log "sanitized capture in $CAPTURE_DIR"
}

# ---- unit settings for one phase --------------------------------------------------------

# override UNIT KEY=VALUE...: restarts UNIT with these variables on top of what supavise rendered. A second
# EnvironmentFile= in a drop-in wins over the first, and supavise's own files are not touched.
override() {
  local u=$1 pid kv i
  shift
  install -d "$OVERRIDE_DIR" "/etc/systemd/system/$u.d"
  printf '%s\n' "$@" >"$OVERRIDE_DIR/$u.vars"
  printf '[Service]\nEnvironmentFile=%s\n' "$OVERRIDE_DIR/$u.vars" >"/etc/systemd/system/$u.d/90-logs-capture.conf"
  OVERRIDDEN="$OVERRIDDEN $u"
  restart_unit "$u"
  pid=$(systemctl show -p MainPID --value "$u")
  for kv in "$@"; do
    for ((i = 0; i < 10; i++)); do
      grep -qxF -- "$kv" < <(tr '\0' '\n' <"/proc/$pid/environ" 2>/dev/null) && break
      sleep 1
    done
    ((i < 10)) || problem "$u: the process does not have ${kv%%=*} from the override"
  done
}
restore_unit() { # UNIT
  rm -f "/etc/systemd/system/$1.d/90-logs-capture.conf" "$OVERRIDE_DIR/$1.vars"
  restart_unit "$1"
}
restart_unit() {
  local i
  systemctl daemon-reload
  systemctl restart "$1" || problem "restart of $1 failed"
  for ((i = 0; i < 60; i++)); do
    [[ $(unit_state "$1") == active ]] && return 0
    sleep 1
  done
  problem "$1 is $(unit_state "$1") after a restart"
}
# until_ok SECONDS WHAT CMD...: like wait_for, but a service that never answers is a problem to report, not the end of
# the capture.
until_ok() {
  local n=$1 what=$2 i
  shift 2
  for ((i = 0; i < n; i++)); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 1
  done
  problem "timed out waiting for $what"
}

# ---- reading the journal ------------------------------------------------------------------

# units: "<file name> <unit>" of every unit that is captured.
units() {
  echo "postgres-a supavise-postgres@$REF.service"
  echo "postgres-b supavise-postgres@$REFB.service"
  echo "auth-a supavise-gotrue@$REF.service"
  echo "auth-b supavise-gotrue@$REFB.service"
  echo "postgrest-a supavise-postgrest@$REF.service"
  echo "postgrest-b supavise-postgrest@$REFB.service"
  echo "storage supavise-storage.service"
  echo "supavisor supavise-supavisor.service"
  echo "realtime supavise-realtime.service"
}

cursor() { journalctl -q -n 1 -o json | python3 -I -c 'import json,sys; print(json.loads(sys.stdin.readline())["__CURSOR"])'; }

# dump PHASE [CURSOR]: the entries of every captured unit, from CURSOR on (all of them without one). The match is the
# unit alone, so that a failing slice match (checked on its own) still leaves lines to read.
dump() {
  local dir=$RAW/$1 after=() n u
  [[ -n ${2:-} ]] && after=(--after-cursor="$2")
  mkdir -p "$dir"
  sleep 4
  journalctl --sync
  while read -r n u; do
    journalctl -q --no-pager --all -o cat ${after[@]+"${after[@]}"} "_SYSTEMD_UNIT=$u" >"$dir/$n.log" || true
    journalctl -q --no-pager --all -o json --output-fields=MESSAGE,_SYSTEMD_UNIT ${after[@]+"${after[@]}"} "_SYSTEMD_UNIT=$u" >"$dir/$n.json" || true
  done < <(units)
}

# expect FILE PATTERN WHAT: FILE (under $RAW) has a line that matches the extended regular expression PATTERN.
expect() { grep -aqE -- "$2" "$RAW/$1" 2>/dev/null || problem "$1 has no $3"; }

# ---- traffic ------------------------------------------------------------------------------

# hit LABEL curl-args...: one request; its status goes to traffic.log. A refusal is what is wanted as often as not, so
# nothing here fails the run.
hit() {
  local label=$1
  shift
  printf '%s %s\n' "$label" "$(curl -s -o /dev/null -w '%{http_code}' --max-time 20 "$@" || true)" >>"$RAW/traffic.log"
}

pg_port() { project_field "$1" 'd["ports"]["Postgres"]'; }
# admin_sql REF SQL: as supabase_admin over the project's unix socket (trusted, only the supavise user reaches it).
admin_sql() {
  sudo -u "$SUPAVISE_USER" "$PSQL" "host=$SUPAVISE_STATE/projects/$1/postgres/sock port=$(pg_port "$1") user=supabase_admin dbname=postgres" -qAt -c "$2" </dev/null
}
# sql_a SQL: as the postgres role over TCP, as a customer connects. The errors are the point: they go to traffic.log.
sql_a() {
  PGPASSWORD=$DBPASS "$PSQL" "host=127.0.0.1 port=$PORT_A user=postgres dbname=postgres sslmode=disable connect_timeout=10" -qAt -c "$1" </dev/null >>"$RAW/traffic.log" 2>&1 || true
}

postgres_traffic() {
  sql_a "select * from no_such_table"
  sql_a "selec 1"
  sql_a "create table public.cap_items (id int primary key, label text)"
  sql_a "insert into public.cap_items values (1, 'one'), (2, 'two')"
  sql_a "insert into public.cap_items values (1, 'again')" # DETAIL: Key (id)=(1) already exists
  sql_a $'create table public.cap_multi (\n  id int,\n  note text default \'two\nlines & an ampersand\'\n)'
  sql_a $'select\n  1 /\n  0'
  # Throwaway literals, kept on purpose: the redaction of statement text is tested against these shapes.
  sql_a "create role cap_role login password 'fixture-not-a-secret'"
  sql_a "alter role cap_role with password /* why */ 'fixture-not-a-secret-2'"
  sql_a "do \$\$ begin raise warning 'capture warning' using detail = 'the detail', hint = 'the hint'; end \$\$"
  sql_a "do \$\$ begin raise exception 'capture exception' using detail = 'the detail', hint = 'the hint'; end \$\$"
  sql_a "do \$\$ begin execute 'select * from no_such_table_inside'; end \$\$" # QUERY: and CONTEXT:
  sql_a "set statement_timeout = 100; select pg_sleep(1)"
  sql_a "select pg_sleep(10.5)" # over auto_explain.log_min_duration: a plan
  # The extended protocol: "execute <unnamed>: ..." instead of "statement: ...".
  printf 'create table public.cap_ext (id int) \\bind \\g\n' | PGPASSWORD=$DBPASS "$PSQL" "host=127.0.0.1 port=$PORT_A user=postgres dbname=postgres sslmode=disable connect_timeout=10" -qAt -f - >>"$RAW/traffic.log" 2>&1 || true
  PGPASSWORD=wrong "$PSQL" "host=127.0.0.1 port=$PORT_A user=postgres dbname=postgres sslmode=disable connect_timeout=10" -c 'select 1' </dev/null >>"$RAW/traffic.log" 2>&1 || true
  # pg_cron logs each job it starts.
  sql_a "create extension if not exists pg_cron"
  sql_a "select cron.schedule('cap-job', '2 seconds', 'select 1')"
  sleep 7
  sql_a "select cron.unschedule('cap-job')"
  # What the REST checks read, and a function whose failure PostgREST answers with a 500.
  sql_a "grant select on public.cap_items to anon"
  sql_a "create function public.cap_boom() returns int language plpgsql as \$\$ begin raise exception 'capture boom' using errcode = 'XX000'; end \$\$"
  sql_a "notify pgrst, 'reload schema'"
}

rest_traffic() {
  local u="http://127.0.0.1/rest/v1" h=(-H "Host: $HOSTA" -H "apikey: $PUB")
  hit rest-ok "${h[@]}" "$u/cap_items?select=id&label=eq.one"
  hit rest-404 "${h[@]}" "$u/no_such_table?select=*"
  hit rest-400 "${h[@]}" "$u/cap_items?id=eq.notanumber"
  hit rest-token-param "${h[@]}" "$u/cap_items?access_token=fixture-not-a-token&select=id"
  hit rest-bad-jwt "${h[@]}" -H 'Authorization: Bearer not.a.jwt' "$u/cap_items"
  hit rest-quotes "${h[@]}" -A 'cap "agent" project=x' -H 'Referer: http://example.test/page?token=fixture-not-a-token&x=1' "$u/no_such_table"
  hit rest-500 "${h[@]}" -X POST -H 'Content-Type: application/json' -d '{}' "$u/rpc/cap_boom"
}

auth_traffic() {
  local u="http://127.0.0.1/auth/v1" h=(-H "Host: $HOSTA" -H "apikey: $PUB" -H 'Content-Type: application/json')
  local who=${1:-first}@example.test
  hit auth-signup "${h[@]}" -d "{\"email\":\"$who\",\"password\":\"fixture-not-a-secret\"}" "$u/signup"
  hit auth-signin "${h[@]}" -d "{\"email\":\"$who\",\"password\":\"fixture-not-a-secret\"}" "$u/token?grant_type=password"
  hit auth-wrong-password "${h[@]}" -d "{\"email\":\"$who\",\"password\":\"wrong-password\"}" "$u/token?grant_type=password"
  hit auth-weak-signup "${h[@]}" -d '{"email":"not-an-email","password":"1"}' "$u/signup"
  hit auth-bad-jwt "${h[@]}" -H 'Authorization: Bearer not.a.jwt' "$u/user"
  hit auth-verify "${h[@]}" -H 'Referer: http://example.test/cb?token=fixture-not-a-token&type=signup' "$u/verify?token=fixture-not-a-token&type=signup&redirect_to=http%3A%2F%2Fexample.test%2F%3Fa%3D1%26b%3D2"
  hit auth-recover "${h[@]}" -d "{\"email\":\"$who\"}" "$u/recover" # no SMTP server on this node
}

# On its own port Storage takes the legacy service_role JWT: the sb_secret_ key is one only the proxy translates.
storage_traffic() {
  local u="http://127.0.0.1:$P_STORAGE" h=(-H "x-forwarded-host: $HOSTA" -H "apikey: $SVC" -H "Authorization: Bearer $SVC" -H 'sb-request-id: cap-request-id-0001')
  hit storage-bucket "${h[@]}" -H 'Content-Type: application/json' -d '{"name":"cap"}' "$u/bucket"
  hit storage-upload "${h[@]}" -H 'Content-Type: text/plain' --data-binary 'captured' "$u/object/cap/hello.txt"
  hit storage-ok "${h[@]}" "$u/object/cap/hello.txt"
  hit storage-conflict "${h[@]}" -H 'Content-Type: text/plain' --data-binary 'again' "$u/object/cap/hello.txt"
  hit storage-missing "${h[@]}" "$u/object/cap/$REFB/missing.txt" # the other project's ref in a URL
  hit storage-bad-bucket "${h[@]}" -H 'Content-Type: application/json' -d '{}' "$u/bucket"
  hit storage-bad-jwt -H "x-forwarded-host: $HOSTA" -H 'Authorization: Bearer not.a.jwt' "$u/bucket"
  hit storage-bad-sign -H "x-forwarded-host: $HOSTA" "$u/object/sign/cap/hello.txt?token=fixture-not-a-token"
  hit storage-b -H "x-forwarded-host: $HOSTB" -H "Authorization: Bearer not.a.jwt" "$u/object/cap/$REF/x"
  hit storage-proxied -H "Host: $HOSTA" -H "apikey: $SEC" -H "Authorization: Bearer $SEC" "http://127.0.0.1/storage/v1/object/cap/missing-through-the-proxy"
  # An upload the client abandons: a line without a response.
  head -c 1048576 /dev/zero >"$WORK/megabyte"
  hit storage-aborted "${h[@]}" -H 'Content-Type: application/octet-stream' --limit-rate 1k --max-time 3 --data-binary "@$WORK/megabyte" "$u/object/cap/aborted.bin"
}

# login USER PASSWORD PORT [EXTRA-CONNINFO]: one pooler login.
login() {
  PGPASSWORD=$2 "$PSQL" "host=127.0.0.1 port=$3 user=$1 dbname=postgres sslmode=disable connect_timeout=10 ${4:-}" -Atc 'select 1' </dev/null >>"$RAW/traffic.log" 2>&1 || true
}

pooler_traffic() {
  local port
  for port in $P_SESSION $P_TRANSACTION; do
    login "postgres.$REF" "$DBPASS" "$port" "application_name=cap-app"
    login "postgres.$REF" wrong-password "$port"
  done
  login "postgres.$REFB" "$DBPASS" "$P_SESSION"
  login postgres.zzzzzzzzzzzzzzzzzzzz wrong-password "$P_SESSION"
  # Client-chosen text that looks like the pooler's own tags, and the other project's ref: what a parser must not
  # believe. The last one has a newline.
  login "postgres.$REF" "$DBPASS" "$P_SESSION" "application_name='x project=$REFB [error] y'"
  login "'evil project=$REFB [info].$REF'" wrong-password "$P_SESSION"
  login "postgres.$REF" "$DBPASS" "$P_SESSION" "application_name='first"$'\n'"project=$REFB [error] second'"
}

realtime_traffic() {
  ws_join "$P_REALTIME" "$REF.realtime.internal" "$ANON" >>"$RAW/traffic.log" 2>&1 || true
  ws_join "$P_REALTIME" "$REF.realtime.internal" not.a.jwt >>"$RAW/traffic.log" 2>&1 || true
  hit realtime-404 -H "Host: $HOSTA" -H "apikey: $PUB" "http://127.0.0.1/realtime/v1/api/no-such-route"
}

# outage_traffic: project b's service roles cannot log in for a moment, so that its services write their 5xx and
# connection error lines.
outage_traffic() {
  local role
  # A route PostgREST knows, so that its answer needs the database: an unknown route is a 404 from the schema cache.
  admin_sql "$REFB" "create table if not exists public.cap_items (id int primary key); grant select on public.cap_items to anon; notify pgrst, 'reload schema'" || problem "create the outage table"
  sleep 2
  for role in authenticator supabase_auth_admin supabase_storage_admin; do admin_sql "$REFB" "alter role $role nologin" || problem "alter role $role"; done
  admin_sql "$REFB" "select pg_terminate_backend(pid) from pg_stat_activity where usename in ('authenticator', 'supabase_auth_admin', 'supabase_storage_admin')" >/dev/null || true
  sleep 3
  hit outage-rest -H "Host: $HOSTB" -H "apikey: $PUBB" "http://127.0.0.1/rest/v1/cap_items?select=id"
  hit outage-auth -H "Host: $HOSTB" -H "apikey: $PUBB" -H 'Content-Type: application/json' -d '{"email":"x@example.test","password":"fixture-not-a-secret"}' "http://127.0.0.1/auth/v1/token?grant_type=password"
  hit outage-storage -H "x-forwarded-host: $HOSTB" -H "apikey: $SVCB" -H "Authorization: Bearer $SVCB" "http://127.0.0.1:$P_STORAGE/bucket"
  sleep 3
  for role in authenticator supabase_auth_admin supabase_storage_admin; do admin_sql "$REFB" "alter role $role login" || problem "alter role $role login"; done
}

rest_ready() { [[ $(http_code -H "Host: $HOSTA" -H "apikey: $PUB" "http://127.0.0.1/rest/v1/cap_items?select=id") == 200 ]]; }
auth_ready() { [[ $(http_code -H "Host: $HOSTA" -H "apikey: $PUB" "http://127.0.0.1/auth/v1/health") == 200 ]]; }
storage_ready() { [[ $(http_code -H "x-forwarded-host: $HOSTA" -H "Authorization: Bearer $SVC" "http://127.0.0.1:$P_STORAGE/bucket") == 200 ]]; }
pooler_ready() { PGPASSWORD=$DBPASS "$PSQL" "host=127.0.0.1 port=$P_SESSION user=postgres.$REF dbname=postgres sslmode=disable connect_timeout=5" -Atc 'select 1' </dev/null >/dev/null 2>&1; }

# ---- cleanup ------------------------------------------------------------------------------

finish() {
  local rc=$? u
  set +e
  for u in $OVERRIDDEN; do rm -f "/etc/systemd/system/$u.d/90-logs-capture.conf" "$OVERRIDE_DIR/$u.vars"; done
  systemctl daemon-reload
  [[ -n $HOST_TZ ]] && timedatectl set-timezone "$HOST_TZ"
  remember_secrets
  collect_logs
  if [[ -s $PROBLEMS ]]; then { echo; echo "problems:"; cat "$PROBLEMS"; } >>"$RAW/summary.txt"; fi
  publish || { log "FAIL: the capture could not be sanitized"; rc=1; }
  [[ $TEARDOWN -eq 1 ]] && teardown
  rm -rf "$WORK"
  exit "$rc"
}
trap finish EXIT

# ---- the node -----------------------------------------------------------------------------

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

# Log collection off: this captures what the services write as Supavise runs them without it, and with it
# the pooler would write JSON in the default phase already. The pooler-json phase sets the format itself.
[logs]
enabled = false
CONF
# The VM-local workaround of the other smoke tests: the Postgres launcher writes into the artifact directory on its
# first boot, which ProtectSystem=strict forbids.
install -d /etc/systemd/system/supavise-postgres@.service.d
printf '[Service]\nReadWritePaths=/var/lib/supavise/artifacts\n' >/etc/systemd/system/supavise-postgres@.service.d/10-logs-capture.conf
systemctl daemon-reload

log "system init, shared services, daemon"
system_up
supavise fleet start || fail "fleet start"
systemctl start supavise.service
wait_fleet
wait_proxy_api 60

log "two projects through the Management API"
claim_and_token
gen_dbpass
REF=$(api_create_project capture-a)
REFB=$(api_create_project capture-b)
project_keys "$REFB"
PUBB=$PUB
project_keys "$REF"
ANON=$(project_field "$REF" 'd["keys"]["anon_key"]' --show-keys)
SVC=$(project_field "$REF" 'd["keys"]["service_role_key"]' --show-keys)
SVCB=$(project_field "$REFB" 'd["keys"]["service_role_key"]' --show-keys)
HOSTA="$REF.api.$SUPAVISE_DOMAIN" HOSTB="$REFB.api.$SUPAVISE_DOMAIN"
PSQL=$(ls -d "$SUPAVISE_STATE"/artifacts/postgres/*/bin/psql | head -1)
PORT_A=$(pg_port "$REF")
remember_secrets

: >"$RAW/summary.txt"
note "supavise: $(/usr/local/bin/supavise --version 2>&1 | head -1)"
note "systemd: $(journalctl --version | head -1)"
note "arch: $(uname -m)"
note "host time zone: $(timedatectl show -p Timezone --value)"
admin_sql "$REF" "select name || ' = ' || setting from pg_settings where name like 'log%' or name like 'auto\_explain%' or name in ('lc_messages', 'cron.log_statement', 'shared_preload_libraries', 'session_preload_libraries') order by name" \
  >"$RAW/journal/postgres-settings.txt" || problem "reading the Postgres settings"

# ---- phase: the levels Supavise sets ------------------------------------------------------

log "traffic at the levels Supavise sets"
postgres_traffic
until_ok 60 "PostgREST to serve cap_items" rest_ready
rest_traffic
auth_traffic
until_ok 60 "Storage to serve the tenant" storage_ready
storage_traffic
pooler_traffic
realtime_traffic
outage_traffic
dump default

expect default/postgres-a.log '(ERROR|WARNING):  ' "error line"
expect default/postgres-a.log 'STATEMENT:  ' "STATEMENT line"
expect default/postgres-a.log 'DETAIL:  ' "DETAIL line"
expect default/auth-a.log '"msg":"request completed"' "request line"
expect default/postgrest-a.log 'HTTP/1\.[01]" [45][0-9][0-9] ' "access line of a failed request"
expect default/storage.log "\"tenantId\":\"$REF\"" "line with the project's tenantId"
expect default/supavisor.log "project=$REF" "line with the project's tag"
expect default/storage.log "\"tenantId\":\"$REFB\"" "line with the other project's tenantId"
expect default/postgrest-b.log 'HTTP/1\.[01]" 5[0-9][0-9] ' "access line of a 5xx from the outage"

# ---- the collector's journalctl -----------------------------------------------------------

log "the follow commands of the collector"
# follow OUTFILE ARG...: runs the collector's journalctl for a few seconds while REST and the pooler write.
follow() {
  local out=$1 pid
  shift
  timeout 15 journalctl --quiet --follow --no-tail --all --output=json --output-fields=MESSAGE,_SYSTEMD_UNIT "$@" _SYSTEMD_SLICE=supavise.slice >"$out" 2>"$out.err" &
  pid=$!
  sleep 2
  rest_traffic
  login "postgres.$REF" "$DBPASS" "$P_SESSION"
  wait "$pid" || true # timeout's 124
}
follow "$RAW/journal/follow-after-cursor.json" --after-cursor="$(cursor)"
follow "$RAW/journal/follow-since.json" --since="@$(date +%s)"
for f in follow-after-cursor follow-since; do
  expect "journal/$f.json" "\"_SYSTEMD_UNIT\" ?: ?\"supavise-postgrest@$REF\.service\"" "PostgREST entry matched by _SYSTEMD_SLICE=supavise.slice"
done
# A cursor journald cannot read: what the collector sees before it falls back to --since.
rc=0
timeout 5 journalctl --quiet --follow --no-tail --output=json --after-cursor=not-a-cursor _SYSTEMD_SLICE=supavise.slice >/dev/null 2>"$RAW/journal/bad-cursor.err" || rc=$?
note "journalctl with a rejected cursor: exit $rc: $(head -1 "$RAW/journal/bad-cursor.err")"

log "does every stdout entry of the units carry _SYSTEMD_SLICE=supavise.slice?"
until_at=$(date +%s)
journalctl --sync
while read -r n u; do
  all=$(journalctl -q -o json --output-fields=_SYSTEMD_UNIT --until="@$until_at" "_SYSTEMD_UNIT=$u" _TRANSPORT=stdout | wc -l)
  sliced=$(journalctl -q -o json --output-fields=_SYSTEMD_UNIT --until="@$until_at" "_SYSTEMD_UNIT=$u" _TRANSPORT=stdout _SYSTEMD_SLICE=supavise.slice | wc -l)
  note "slice match, $n: $sliced of $all stdout entries"
  # Every one of them: the collector follows the slice match alone, so what lacks it is lost.
  if [[ $sliced -ne $all ]]; then
    journalctl -q -o json --all --until="@$until_at" "_SYSTEMD_UNIT=$u" _TRANSPORT=stdout | grep -v '"_SYSTEMD_SLICE" *: *"supavise.slice"' >"$RAW/journal/unsliced-$n.json" || true
  fi
  # One entry can come from a unit that was stopping when the entry was written (the script restarts a unit above).
  [[ $((all - sliced)) -le 1 ]] || problem "$n: $((all - sliced)) of $all stdout entries do not match _SYSTEMD_SLICE=supavise.slice"
  journalctl -q -n 1 -o json --all "_SYSTEMD_UNIT=$u" _TRANSPORT=stdout >"$RAW/journal/full-entry-$n.json" || true
done < <(units)
expect journal/full-entry-storage.json '"_SYSTEMD_SLICE" ?: ?"supavise\.slice"' "_SYSTEMD_SLICE field"
systemd-analyze cat-config systemd/journald.conf >"$RAW/journal/journald.conf.txt" 2>&1 || true

# ---- phase: info --------------------------------------------------------------------------

log "Auth, PostgREST and Storage at info"
c=$(cursor)
override "supavise-gotrue@$REF.service" GOTRUE_LOG_LEVEL=info
override "supavise-postgrest@$REF.service" PGRST_LOG_LEVEL=info
override supavise-storage.service LOG_LEVEL=info
until_ok 90 "Auth after its restart" auth_ready
until_ok 90 "PostgREST after its restart" rest_ready
until_ok 90 "Storage after its restart" storage_ready
auth_traffic second
rest_traffic
storage_traffic
dump info "$c"
expect info/auth-a.log '"level":"info"' "info line"
expect info/postgrest-a.log 'HTTP/1\.[01]" 200 ' "access line of a request that succeeded"
expect info/storage.log '"level":30[,}]' "info line"
restore_unit "supavise-gotrue@$REF.service"
restore_unit "supavise-postgrest@$REF.service"
restore_unit supavise-storage.service

# ---- phase: PostgREST database errors -----------------------------------------------------

log "PostgREST with a schema that does not exist"
c=$(cursor)
override "supavise-postgrest@$REF.service" PGRST_DB_SCHEMAS=no_such_schema
sleep 5
rest_traffic
dump rest-errors "$c"
expect rest-errors/postgrest-a.log 'no_such_schema|3F000' "diagnostic that names the schema"
restore_unit "supavise-postgrest@$REF.service"

# ---- phase: Postgres zones and the settings a project may turn on -------------------------

log "Postgres with other log_timezone values, log_connections and log_duration (project b)"
c=$(cursor)
for z in Asia/Kolkata America/Sao_Paulo Asia/Kathmandu; do
  admin_sql "$REFB" "alter system set log_timezone = '$z'" || problem "alter system log_timezone"
  admin_sql "$REFB" "select pg_reload_conf()" >/dev/null || true
  sleep 1
  admin_sql "$REFB" "select * from no_such_table_in_$(tr '/A-Z' '_a-z' <<<"$z")" 2>/dev/null || true
done
admin_sql "$REFB" "alter system reset log_timezone" || true
for s in log_connections log_disconnections log_duration; do admin_sql "$REFB" "alter system set $s = on" || problem "alter system $s"; done
admin_sql "$REFB" "select pg_reload_conf()" >/dev/null || true
sleep 1
admin_sql "$REFB" "select 1" >/dev/null || true
for s in log_connections log_disconnections log_duration; do admin_sql "$REFB" "alter system reset $s" || true; done
admin_sql "$REFB" "select pg_reload_conf()" >/dev/null || true
admin_sql "$REFB" "checkpoint" || true
dump pg-zones "$c"
expect pg-zones/postgres-b.log ' IST \[[0-9]+\] ' "line in Asia/Kolkata"
expect pg-zones/postgres-b.log ' \+0545 \[[0-9]+\] ' "line in Asia/Kathmandu (a numeric zone)"
expect pg-zones/postgres-b.log 'LOG:  connection authorized: ' "log_connections line"
expect pg-zones/postgres-b.log 'LOG:  disconnection: ' "log_disconnections line"
expect pg-zones/postgres-b.log 'LOG:  duration: ' "log_duration line"

# ---- phase: the pooler's JSON format ------------------------------------------------------

log "the pooler with SUPAVISOR_LOG_FORMAT=json"
# Stopped before the cursor is taken: what the old process writes on its way out is text, and would be counted as lines
# the JSON format leaves.
systemctl stop supavise-supavisor.service || problem "stop of the pooler"
journalctl --sync
c=$(cursor)
override supavise-supavisor.service SUPAVISOR_LOG_FORMAT=json
until_ok 120 "the pooler after its restart" pooler_ready
pooler_traffic
dump pooler-json "$c"
expect pooler-json/supavisor.log "$REF" "line that names the project"
restore_unit supavise-supavisor.service
until_ok 120 "the pooler without the override" pooler_ready

# ---- phase: a host that is not in UTC -----------------------------------------------------

log "PostgREST on a host in $ZONE"
HOST_TZ=$(timedatectl show -p Timezone --value)
timedatectl set-timezone "$ZONE" || problem "timedatectl set-timezone $ZONE"
c=$(cursor)
restart_unit "supavise-postgrest@$REF.service"
until_ok 90 "PostgREST in $ZONE" rest_ready
rest_traffic
dump tz "$c"
if grep -aqE -- '[ :][0-9]{2}:[0-9]{2} -0700' "$RAW/tz/postgrest-a.log"; then
  note "PostgREST zone: follows the host's time zone (-0700 with the host in $ZONE)"
else
  note "PostgREST zone: does not follow the host's time zone; trying TZ in the unit"
  c=$(cursor)
  override "supavise-postgrest@$REF.service" "TZ=$ZONE"
  until_ok 90 "PostgREST with TZ=$ZONE" rest_ready
  rest_traffic
  dump tz "$c"
  restore_unit "supavise-postgrest@$REF.service"
  if grep -aqE -- '[ :][0-9]{2}:[0-9]{2} -0700' "$RAW/tz/postgrest-a.log"; then
    note "PostgREST zone: follows TZ (-0700 with TZ=$ZONE)"
  else
    problem "tz/postgrest-a.log has no line in a zone other than UTC"
  fi
fi
timedatectl set-timezone "$HOST_TZ" && HOST_TZ=""
restart_unit "supavise-postgrest@$REF.service"

# ---- phase: journal entries that are not a plain line -------------------------------------

log "journal entries whose MESSAGE is not a plain string"
mkdir -p "$RAW/odd"
# The sleep keeps the process alive while journald looks up whose cgroup the lines came from.
systemd-run --quiet --wait --collect --unit=supavise-capture-odd --slice=supavise.slice -p SyslogIdentifier=supavise-capture \
  /bin/bash -c 'printf "plain line\n"; printf "colored \033[31mred\033[0m line\n"; printf "not utf-8 \377\376 line\n"; printf "first line\n\tcontinued after a tab\n"; head -c 100000 /dev/zero | tr "\0" a; echo; sleep 3' \
  || problem "systemd-run for the odd entries"
sleep 2
journalctl --sync
journalctl -q --no-pager --all -o json --output-fields=MESSAGE,_SYSTEMD_UNIT _SYSTEMD_UNIT=supavise-capture-odd.service >"$RAW/odd/all.json" || true
# Without --all, journalctl writes a long field as null.
journalctl -q --no-pager -o json --output-fields=MESSAGE,_SYSTEMD_UNIT _SYSTEMD_UNIT=supavise-capture-odd.service >"$RAW/odd/without-all.json" || true
expect odd/all.json '"MESSAGE" ?: ?\[' "MESSAGE written as a number array"

# ---- what was found -----------------------------------------------------------------------

log "summary"
python3 -I - "$RAW" "$REF" <<'PY' >>"$RAW/summary.txt" || problem "the summary of the lines failed"
import collections, json, os, re, sys

raw, ref = sys.argv[1:3]

def lines(rel):
    try:
        with open(os.path.join(raw, rel), "rb") as f:
            return [l for l in f.read().decode("utf-8", "replace").split("\n") if l]
    except OSError:
        return []

def objects(rel):
    got, other = [], 0
    for l in lines(rel):
        try:
            v = json.loads(l)
        except ValueError:
            v = None
        if isinstance(v, dict):
            got.append(v)
        else:
            other += 1
    return got, other

print()
for phase in ("default", "info", "rest-errors", "pg-zones", "pooler-json", "tz"):
    d = os.path.join(raw, phase)
    if os.path.isdir(d):
        print("lines, %s: %s" % (phase, " ".join("%s=%d" % (n[:-4], len(lines(phase + "/" + n))) for n in sorted(os.listdir(d)) if n.endswith(".log"))))

# The shapes the parsers are specified to accept. What matches neither is kept for reading.
postgres = re.compile(r"^(\[local\]|[0-9a-fA-F.:]*) \d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3} \S+ \[\d+\] (\S+@\S+ )?[A-Z]+[1-5]?:  ")
access = re.compile(r'^\S+ - \S+ \[\d\d/\w{3}/\d{4}:\d\d:\d\d:\d\d [+-]\d{4}\] "')
diagnostic = re.compile(r"^\d\d/\w{3}/\d{4}:\d\d:\d\d:\d\d [+-]\d{4}: ")
print()
for phase in ("default", "info", "rest-errors", "pg-zones", "tz"):
    for name, shapes in (("postgres-a", (("prefixed", postgres), ("tab", re.compile(r"^\t")))),
                         ("postgres-b", (("prefixed", postgres), ("tab", re.compile(r"^\t")))),
                         ("postgrest-a", (("access", access), ("diagnostic", diagnostic)))):
        got = lines("%s/%s.log" % (phase, name))
        if not got:
            continue
        count, rest = collections.Counter(), []
        for l in got:
            for shape, rx in shapes:
                if rx.match(l):
                    count[shape] += 1
                    break
            else:
                rest.append(l)
        print("shape, %s/%s: %s other=%d" % (phase, name, " ".join("%s=%d" % (s, count[s]) for s, _ in shapes), len(rest)))
        with open(os.path.join(raw, phase, name + ".other.txt"), "w") as f:
            f.write("".join(l + "\n" for l in rest))
zones = sorted({m.group(1) for p in ("default", "pg-zones") for n in ("a", "b") for l in lines("%s/postgres-%s.log" % (p, n))
                for m in [re.match(r"^\S* \d{4}-\d\d-\d\d \d\d:\d\d:\d\d\.\d{3} (\S+) \[", l)] if m})
print("Postgres zone names seen:", " ".join(zones))

print()
for rel in ("default/auth-a.log", "info/auth-a.log", "default/storage.log", "info/storage.log", "pooler-json/supavisor.log"):
    got, other = objects(rel)
    keys = sorted({k for o in got for k in o})
    nested = sorted({k for o in got if isinstance(o.get("metadata"), dict) for k in o["metadata"]})
    print("JSON, %s: %d objects, %d other lines; keys: %s%s" % (rel, len(got), other, " ".join(keys), "; metadata: " + " ".join(nested) if nested else ""))
    levels = collections.Counter(str(o.get("level", (o.get("metadata") or {}).get("level") if isinstance(o.get("metadata"), dict) else None)) for o in got)
    print("  levels: " + " ".join("%s=%d" % kv for kv in sorted(levels.items())))
print("Storage lines with sbReqId:", sum("sbReqId" in l for l in lines("default/storage.log") + lines("info/storage.log")))

# The question that decides whether supavise may set SUPAVISOR_LOG_FORMAT=json.
got, other = objects("pooler-json/supavisor.log")
mine = sum(1 for o in got if o.get("project") == ref)
print()
print("pooler JSON: %s (%d JSON lines, %d of them with the project's top-level \"project\"; %d lines that are not JSON)"
      % ("yes" if mine else "no", len(got), mine, other))
PY
cat "$RAW/summary.txt" >&2

[[ ! -s $PROBLEMS ]] || fail "$(wc -l <"$PROBLEMS" | tr -d ' ') expected kinds of line or steps are missing (summary.txt)"
log "capture complete"
