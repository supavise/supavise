#!/usr/bin/env bash
# "Build an MCP server for your app" on a real node: an MCP server as an Edge Function (the MCP TypeScript
# SDK, Streamable HTTP, verify_jwt = false) whose users sign in with the project's own Supabase Auth OAuth 2.1
# server, as supabase.com/docs/guides/getting-started/byo-mcp describes. System init, the shared services,
# the daemon (`supavise serve`) with [functions] enabled, a project created through the Management API, then
# tests/linux/byo-mcp/walk.mjs: the OAuth server is switched on with PATCH /v1/projects/{ref}/config/auth,
# a client registers itself with no apikey, both discovery documents (RFC 8414 and OpenID Connect, each at
# its path-suffix and at its /auth/v1 spelling) are fetched, two copies of tests/linux/byo-mcp/mcp-server.ts
# are deployed through the Management API (one public, one that asks for a bearer), and the walk calls
# initialize, tools/list and tools/call through the proxy over SSE, with a preflight, a response that
# streams, the PKCE code flow with consent through GoTrue's authorizations API, and the access token
# verified in the function through GoTrue's /auth/v1/user. That project signs with HS256 (the node pins
# [projects] default_signing_keys = legacy), which the walk records. Then tests/linux/byo-mcp/walk-sk.mjs migrates
# the same project to JWT signing keys, rotates to an ES256 key and runs the guide's own function
# (tests/linux/byo-mcp/mcp-server-sk.ts: @supabase/server's withOAuthProtectedResource() and withSupabase({ auth: 'user' }),
# which verify the bearer against the project's JWKS): the OAuth flow with the openid scope gives an access token
# and an ID token, both ES256 of the project's key, a tool call sees only the user's rows, a token of the legacy
# secret is refused, SUPABASE_JWKS reaches the function, and revoking the legacy secret breaks nothing.
#
#   sudo env "PATH=$PATH" SUPAVISE_BIN=/path/to/supavise-linux-amd64 tests/linux/byo-mcp-smoke.sh [--teardown]
#
# Needs network access (artifacts, npm for the function's imports, and DNS for *.127.0.0.1.sslip.io, which
# the functions use to reach their own project) and node 20 or later. Not run in development (root, systemd
# and Linux required); CI runs it on an ephemeral Ubuntu 24.04 VM (amd64 and arm64).
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

TEARDOWN=0
[[ ${1:-} == --teardown ]] && TEARDOWN=1
trap 'rc=$?; collect_logs; [[ $TEARDOWN -eq 1 ]] && teardown; exit $rc' EXIT

SUPAVISE_DOMAIN=127.0.0.1.sslip.io
API_HOST="api.$SUPAVISE_DOMAIN"
# Ports away from anything the runner may listen on, as in oauth-smoke.sh.
P_SESSION=15432 P_TRANSACTION=16543 P_REALTIME=14000 P_STORAGE=15000 P_STORAGE_ADMIN=15001 P_PGMETA=18080 P_API=14001 P_STUDIO=13000 P_EDGE=19000

preflight
getent hosts "probe.$SUPAVISE_DOMAIN" >/dev/null || fail "DNS for *.$SUPAVISE_DOMAIN does not resolve here (sslip.io); the functions reach their own project through it"
command -v node >/dev/null || fail "node is required: the walk (tests/linux/byo-mcp/walk.mjs) runs on it"
install_binary
setup_node
cat >>"$SUPAVISE_CONF" <<CONF

# the first walk records the HS256 case; the signing-keys walk that follows migrates the project
[projects]
default_signing_keys = "legacy"

# the walk rotates and revokes keys in a row: the five minute throttle between changes would answer 429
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

# Same VM-local workaround as oauth-smoke.sh and fleet-smoke.sh.
install -d /etc/systemd/system/supavise-postgres@.service.d
cat >/etc/systemd/system/supavise-postgres@.service.d/10-byo-mcp-smoke.conf <<'CONF'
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

log "a project through the Management API"
claim_and_token
gen_dbpass
REF=$(api_create_project byo-mcp)
project_keys "$REF"

log "deploy the MCP server twice: public (mcp-public) and with sign-in (mcp-auth), verify_jwt = false"
WORK=$(mktemp -d)
deploy() { # SLUG REQUIRE_AUTH
  sed -e "s/__SLUG__/$1/g" -e "s/__REQUIRE_AUTH__/$2/g" "$REPO_ROOT/tests/linux/byo-mcp/mcp-server.ts" >"$WORK/$1.ts"
  local out
  out=$(papi POST "/v1/projects/$REF/functions/deploy?slug=$1" -m 400 -w '\n%{http_code}' \
    -F "metadata={\"entrypoint_path\":\"index.ts\",\"name\":\"$1\",\"verify_jwt\":false};type=application/json" \
    -F "file=@$WORK/$1.ts;filename=index.ts") || fail "curl: deploying $1"
  [[ $(tail -n1 <<<"$out") =~ ^20[01]$ ]] || fail "deploying $1 answered: $out"
}
deploy mcp-public false
deploy mcp-auth true
[[ $(papi GET "/v1/projects/$REF/functions/mcp-auth" | json_get 'd["verify_jwt"]') == False ]] || fail "mcp-auth is stored with verify_jwt = true"

log "the walk"
PROJECT_URL="http://$REF.api.$SUPAVISE_DOMAIN" API_URL="http://$API_HOST" PAT=$PAT REF=$REF PUB=$PUB SEC=$SEC \
  node "$REPO_ROOT/tests/linux/byo-mcp/walk.mjs" || {
  journalctl --no-pager -u supavise.service | tail -40 >&2
  journalctl --no-pager -u supavise-edge-runtime.service | tail -40 >&2
  fail "the BYO MCP walk failed"
}

log "the function's environment carries the project's public URL"
[[ $(sudo -u "$SUPAVISE_USER" python3 -c 'import json,sys; d=json.load(open(sys.argv[1]))["supabase"]; print(d["SUPABASE_PUBLIC_URL"] == d["SUPABASE_URL"] != "")' "$SUPAVISE_STATE/system/edge-runtime/tenants/$REF/functions-env.json") == True ]] || fail "functions-env.json has no SUPABASE_PUBLIC_URL equal to SUPABASE_URL"

log "JWT signing keys: the guide's function with @supabase/server in front"
deploy_sk() {
  local out
  out=$(papi POST "/v1/projects/$REF/functions/deploy?slug=mcp-sk" -m 400 -w '\n%{http_code}' \
    -F 'metadata={"entrypoint_path":"index.ts","name":"mcp-sk","verify_jwt":false};type=application/json' \
    -F "file=@$REPO_ROOT/tests/linux/byo-mcp/mcp-server-sk.ts;filename=index.ts") || fail "curl: deploying mcp-sk"
  [[ $(tail -n1 <<<"$out") =~ ^20[01]$ ]] || fail "deploying mcp-sk answered: $out"
}
deploy_sk
PROJECT_URL="http://$REF.api.$SUPAVISE_DOMAIN" API_URL="http://$API_HOST" PAT=$PAT REF=$REF PUB=$PUB SEC=$SEC \
  node "$REPO_ROOT/tests/linux/byo-mcp/walk-sk.mjs" || {
  journalctl --no-pager -u supavise.service | tail -40 >&2
  journalctl --no-pager -u supavise-edge-runtime.service | tail -60 >&2
  fail "the BYO MCP signing keys walk failed"
}

log "byo-mcp smoke passed"
rm -rf "$WORK"
