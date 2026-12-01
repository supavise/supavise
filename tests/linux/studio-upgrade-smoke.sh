#!/usr/bin/env bash
# What a node needs from its Studio unit when the Studio build changes under it (a runtime swap: the previous
# artifact was a Next server on Node 22, the current one is a Nitro server on Node 26), end to end on the amd64
# build under test:
#
#     tests/linux/studio-upgrade-smoke.sh --studio-artifact /path/to/supavise-studio-<tag>-p<N>-linux-amd64.tar.zst \
#         [--previous-artifact /path/to/an/older/supavise-studio-*-linux-amd64.tar.zst]
#
# 1. The node starts Studio from the build under test: the dashboard answers, the listener is on 127.0.0.1 only
#    (Nitro binds every interface unless HOST or NITRO_HOST says otherwise), and the unit sets HOST and HOSTNAME
#    and SUPAVISE_DASHBOARD_URL.
# 2. The unit of the previous binary (HOSTNAME and not HOST, no dashboard URL), which a node has until the new
#    daemon renders it again: the build under test still binds the loopback only and answers.
# 3. Adaptive: the previous artifact (the Studio asset of the newest published release, which is what a rollback
#    goes back to; omitted when there is none, or when it is the same build) runs with the unit the new binary
#    renders: it answers on the loopback only. A rollback keeps the new binary's unit when it only restores the
#    artifact, and the old binary renders its own unit when it restores the binary; this checks the first.
#
# Not run in development (root, systemd and Linux required); CI runs it on an ephemeral Ubuntu 24.04 VM
# (the studio-upgrade job of studio.yml).
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

TEARDOWN=0
STUDIO_ARTIFACT=${STUDIO_ARTIFACT:-}
PREVIOUS_ARTIFACT=""
while (($#)); do
  case $1 in
    --teardown) TEARDOWN=1 ;;
    --studio-artifact) STUDIO_ARTIFACT=${2:?--studio-artifact needs a path}; shift ;;
    --previous-artifact) PREVIOUS_ARTIFACT=${2:?--previous-artifact needs a path}; shift ;;
    *) fail "unknown argument $1" ;;
  esac
  shift
done
[[ -n $STUDIO_ARTIFACT && -s $STUDIO_ARTIFACT ]] || fail "--studio-artifact must name the Studio build under test (a non-empty file)"

WORK=$(mktemp -d)
HTTP_PID=""
SIDE_PID=""
side_stop() {
  if [[ -n $SIDE_PID ]]; then kill "$SIDE_PID" 2>/dev/null || true; wait "$SIDE_PID" 2>/dev/null || true; fi
  SIDE_PID=""
  return 0
}
trap 'rc=$?; side_stop; [[ -n $HTTP_PID ]] && kill "$HTTP_PID" 2>/dev/null; collect_logs; [[ $TEARDOWN -eq 1 ]] && teardown; rm -rf "$WORK"; exit $rc' EXIT

P_SESSION=15432 P_TRANSACTION=16543 P_REALTIME=14000 P_STORAGE=15000 P_STORAGE_ADMIN=15001 P_PGMETA=18080 P_API=14001 P_STUDIO=13000

STUDIO_SHA=$(sha256sum "$STUDIO_ARTIFACT" | cut -d' ' -f1)
mkdir -p "$WORK/studio"
cp "$STUDIO_ARTIFACT" "$WORK/studio/"
STUDIO_HTTP_PORT=$(free_port)
python3 -m http.server "$STUDIO_HTTP_PORT" --bind 127.0.0.1 --directory "$WORK/studio" >"$WORK/studio-http.log" 2>&1 &
HTTP_PID=$!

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

[studio]
artifact_url = "http://127.0.0.1:$STUDIO_HTTP_PORT/$(basename "$STUDIO_ARTIFACT")"
artifact_sha256 = "$STUDIO_SHA"
CONF

install -d /etc/systemd/system/supavise-postgres@.service.d
cat >/etc/systemd/system/supavise-postgres@.service.d/10-studio-upgrade.conf <<'CONF'
[Service]
ReadWritePaths=/var/lib/supavise/artifacts
CONF
systemctl daemon-reload

log "system init, fleet, daemon"
system_up
supavise fleet start || fail "fleet start"
start_daemon

# loopback_only PORT: every listener on the port is 127.0.0.1.
loopback_only() {
  local port=$1 l listeners
  listeners=$(ss -H -ltn "sport = :$port" | awk '{print $4}')
  [[ -n $listeners ]] || fail "nothing listens on port $port"
  for l in $listeners; do
    [[ $l == 127.0.0.1:* ]] || { ss -ltnp "sport = :$port" >&2; fail "port $port is listened on at $l, want 127.0.0.1 only"; }
  done
}
wait_http_ok() { # URL SECONDS WHAT
  local i
  for ((i = 0; i < $2; i++)); do
    [[ $(http_code "$1") == 200 ]] && return 0
    sleep 1
  done
  fail "$3 does not answer $1"
}

log "1. Studio from the build under test"
wait_active supavise-studio.service 120
wait_http_ok "http://127.0.0.1:$P_STUDIO/sign-in" 120 "the dashboard"
loopback_only "$P_STUDIO"
log "the listener is on 127.0.0.1 only"

# The unit's environment: Environment= plus the files EnvironmentFile= names (the fleet writes the values there).
unit_env() { # prints KEY=VALUE lines
  python3 - <<'PY'
import re, subprocess
def show(p): return subprocess.run(["systemctl", "show", "-p", p, "--value", "supavise-studio.service"], capture_output=True, text=True, check=True).stdout.strip()
out = {}
for tok in re.findall(r'(?:[^\s"]+|"[^"]*")+', show("Environment")):
    k, _, v = tok.strip('"').partition("=")
    out[k] = v
for part in show("EnvironmentFiles").split():
    path = part.split("(")[0]
    if path.startswith("-"): path = path[1:]
    try:
        for line in open(path):
            line = line.rstrip("\n")
            if "=" in line and not line.startswith("#"):
                k, _, v = line.partition("=")
                out[k] = v.strip('"')
    except OSError:
        pass
for k, v in out.items():
    print(f"{k}={v}")
PY
}
unit_env >"$WORK/unit.env"
for k in HOST HOSTNAME SUPAVISE_DASHBOARD_URL PORT NEXT_PUBLIC_API_URL; do
  grep -q "^$k=." "$WORK/unit.env" || { cut -d= -f1 "$WORK/unit.env" >&2; fail "the Studio unit has no $k"; }
done
[[ $(grep '^HOST=' "$WORK/unit.env" | cut -d= -f2) == 127.0.0.1 && $(grep '^HOSTNAME=' "$WORK/unit.env" | cut -d= -f2) == 127.0.0.1 ]] || fail "the unit does not bind the loopback with both HOST and HOSTNAME"
grep -q "^SUPAVISE_DASHBOARD_URL=https\?://studio\.$SUPAVISE_DOMAIN\$" "$WORK/unit.env" || fail "SUPAVISE_DASHBOARD_URL is not the node's Studio URL: $(grep '^SUPAVISE_DASHBOARD_URL=' "$WORK/unit.env")"
log "the unit sets HOST, HOSTNAME and SUPAVISE_DASHBOARD_URL"

# side_studio BIN-DIR PORT [-VAR...]: runs bin/studio of an extracted artifact with the unit's environment (minus the listed
# variables, with the port replaced) and waits for the sign-in page.
side_studio() {
  local root=$1 port=$2; shift 2
  local drop=("$@") env_args=() k v line d skip
  while IFS= read -r line; do
    k=${line%%=*}; v=${line#*=}
    skip=0
    for d in ${drop[@]+"${drop[@]}"}; do [[ $k == "$d" ]] && skip=1; done
    [[ $k == PORT || $skip -eq 1 ]] && continue
    env_args+=("$k=$v")
  done <"$WORK/unit.env"
  side_stop
  env -i PATH=/usr/bin:/bin "${env_args[@]}" PORT="$port" "$root/bin/studio" >"$WORK/side-$port.log" 2>&1 &
  SIDE_PID=$!
  local i
  for ((i = 0; i < 120; i++)); do
    [[ $(http_code "http://127.0.0.1:$port/sign-in") == 200 ]] && return 0
    kill -0 "$SIDE_PID" 2>/dev/null || { tail -30 "$WORK/side-$port.log" >&2; fail "Studio of $root exited"; }
    sleep 1
  done
  tail -30 "$WORK/side-$port.log" >&2
  fail "Studio of $root does not answer on port $port"
}

extract() { # ARCHIVE DIR
  mkdir -p "$2"
  zstd -dc "$1" | tar -C "$2" -xf -
}

log "2. the unit of the previous binary (HOSTNAME only, no dashboard URL) on the build under test"
extract "$STUDIO_ARTIFACT" "$WORK/new"
PORT_A=$(free_port)
side_studio "$WORK/new" "$PORT_A" HOST NITRO_HOST SUPAVISE_DASHBOARD_URL
loopback_only "$PORT_A"
log "the build under test binds the loopback and answers with HOSTNAME alone"
side_stop

log "3. the previous artifact with the unit the new binary renders"
if [[ -n $PREVIOUS_ARTIFACT && -s $PREVIOUS_ARTIFACT ]]; then
  extract "$PREVIOUS_ARTIFACT" "$WORK/old"
  PORT_B=$(free_port)
  side_studio "$WORK/old" "$PORT_B"
  loopback_only "$PORT_B"
  log "the previous artifact answers on the loopback with the new unit's environment"
  side_stop
else
  log "no previous artifact given: skipped"
fi

log "studio upgrade smoke: all checks passed"
