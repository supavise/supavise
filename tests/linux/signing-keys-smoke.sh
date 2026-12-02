#!/usr/bin/env bash
# JWT signing keys on a real node (docs/design.md, "JWT signing keys"): system init, the shared services, the daemon
# (`supavise serve`) with [functions] enabled, a project in legacy mode, then tests/linux/signing-keys/walk.mjs:
#
#   main      migrate the project (legacy in use, an ES256 key on standby), rotate to it under a 50 requests a second
#             loop across PostgREST, Storage, an Edge Function and GoTrue with no failure once the apply returns,
#             check the key the proxy mints for sb_publishable_ requests, disable the legacy API keys and revoke the
#             legacy secret (every service refuses the old HS256 token and the legacy anon key, the new token works),
#             delete a key, import ES256, RS256 and HS256 keys and sign with each, revoke an imported key.
#   throttle  after a daemon restart with the cooldown on (30 s) and the node default for new projects (RS256): a new
#             project starts with RS256 in use and the legacy secret previously used, and the second change inside the
#             cooldown is a 429 with the text Studio parses.
#
# The services under test are the real GoTrue, PostgREST, Realtime and Storage binaries, so what the lifecycle engine
# does to them (the key files, SIGUSR1 and SIGUSR2, the tenant updates) is what runs here, on amd64 and arm64.
#
#   sudo env "PATH=$PATH" SUPAVISE_BIN=/path/to/supavise-linux-amd64 tests/linux/signing-keys-smoke.sh [--teardown]
#
# Needs network access (artifacts, and DNS for *.127.0.0.1.sslip.io, which the functions use to reach their own project)
# and node 22 or later (the walk uses the global WebSocket). Not run in development (root, systemd and Linux required);
# CI runs it on an ephemeral Ubuntu 24.04 VM (amd64 and arm64).
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

TEARDOWN=0
[[ ${1:-} == --teardown ]] && TEARDOWN=1
trap 'rc=$?; collect_logs; [[ $TEARDOWN -eq 1 ]] && teardown; exit $rc' EXIT

SUPAVISE_DOMAIN=127.0.0.1.sslip.io
API_HOST="api.$SUPAVISE_DOMAIN"
# Ports away from anything the runner may listen on, as in byo-mcp-smoke.sh.
P_SESSION=15432 P_TRANSACTION=16543 P_REALTIME=14000 P_STORAGE=15000 P_STORAGE_ADMIN=15001 P_PGMETA=18080 P_API=14001 P_STUDIO=13000 P_EDGE=19000

preflight
getent hosts "probe.$SUPAVISE_DOMAIN" >/dev/null || fail "DNS for *.$SUPAVISE_DOMAIN does not resolve here (sslip.io); the functions reach their own project through it"
command -v node >/dev/null || fail "node is required: the walk (tests/linux/signing-keys/walk.mjs) runs on it"
[[ $(node -p 'process.versions.node.split(".")[0]') -ge 22 ]] || fail "node 22 or later is required (global WebSocket)"
install_binary
setup_node
cat >>"$SUPAVISE_CONF" <<CONF

# The first project starts in legacy mode, as one created before signing keys does. The cooldown is off for the walk;
# the throttle phase turns both knobs (the lines below are edited with sed).
[projects]
default_signing_keys = "legacy"

[auth]
signing_key_cooldown = "off"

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

[functions]
enabled = true
reconcile_seconds = 5
CONF

# Same VM-local workaround as oauth-smoke.sh and byo-mcp-smoke.sh.
install -d /etc/systemd/system/supavise-postgres@.service.d
cat >/etc/systemd/system/supavise-postgres@.service.d/10-signing-keys-smoke.conf <<'CONF'
[Service]
ReadWritePaths=/var/lib/supavise/artifacts
CONF
systemctl daemon-reload

log "system init, fleet start (artifacts), the daemon"
system_up
supavise fleet start || fail "fleet start"
start_daemon
wait_fleet
wait_proxy_api 60

claim_and_token
gen_dbpass

walk() { # MODE REF
  local ref=$2
  project_keys "$ref"
  API_URL="http://$API_HOST" PROJECT_URL="http://$ref.api.$SUPAVISE_DOMAIN" PAT=$PAT REF=$ref PUB=$PUB SEC=$SEC \
    node "$REPO_ROOT/tests/linux/signing-keys/walk.mjs" "$1" || {
    journalctl --no-pager -u supavise.service | tail -60 >&2
    for u in supavise-postgrest supavise-gotrue supavise-edge-runtime; do journalctl --no-pager -u "$u*" 2>/dev/null | tail -20 >&2; done
    fail "the signing keys walk ($1) failed"
  }
}

log "a project in legacy mode"
REF=$(api_create_project signing-keys)
[[ $(supavise projects signing-keys list "$REF" --json | json_get 'len(d["keys"])') == 0 ]] || fail "a project created with default_signing_keys = legacy has signing keys"
walk main "$REF"

log "the CLI sees what the API did"
supavise projects signing-keys list "$REF" || fail "projects signing-keys list"
[[ $(supavise projects signing-keys list "$REF" --json | json_get '[k["status"] for k in d["keys"]].count("revoked")') == 1 ]] || fail "the CLI should list the legacy secret as the one revoked key (the others were deleted)"
supavise projects signing-keys export-jwks "$REF" | json_get 'len(d["keys"])' >/dev/null || fail "projects signing-keys export-jwks"

log "the throttle: cooldown on, new projects with the node default"
sed -i 's/^default_signing_keys = "legacy"/default_signing_keys = "rs256"/; s/^signing_key_cooldown = "off"/signing_key_cooldown = "30s"/' "$SUPAVISE_CONF"
grep -q '^signing_key_cooldown = "30s"' "$SUPAVISE_CONF" || fail "the config edit did not apply"
systemctl restart supavise.service
wait_admin
wait_proxy_api 60
REF2=$(api_create_project signing-keys-default)
walk throttle "$REF2"

log "signing keys smoke passed"
