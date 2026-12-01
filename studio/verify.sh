#!/usr/bin/env bash
# Starts a packaged supavise Studio build on a loopback port and checks that it is a platform-mode
# build with patches 0005, 0008 and 0010 in it, whose placeholders are replaced, twice with different
# values, that Monaco is served from the public folder, that the MCP route of patch 0004 answers (with
# and without the node's MCP settings, with notebooks and without feedback), that the server listens on
# the loopback only (with HOST, with the older unit's HOSTNAME alone, and with neither), and that missing
# required values stop it with exit code 78.
#
#   studio/verify.sh <supavise-studio-*.tar.zst | extracted directory>
#
# A directory is copied first (the check rewrites files). Needs curl, tar and zstd (for archives).
# Used by build.sh before it writes the artifact, and by studio/spike.sh.
set -euo pipefail

SRC="${1:-}"
[[ -n "$SRC" ]] || { echo "usage: verify.sh <archive|dir>" >&2; exit 2; }

TMP="$(mktemp -d "${STUDIO_VERIFY_TMP:-${TMPDIR:-/tmp}}/supavise-studio-verify.XXXXXX")"
PID=""
cleanup() {
  if [[ -n "$PID" ]] && kill -0 "$PID" 2>/dev/null; then kill "$PID" 2>/dev/null || true; wait "$PID" 2>/dev/null || true; fi
  rm -rf "$TMP"
}
trap cleanup EXIT

fail() { echo "verify: FAIL: $*" >&2; [[ -f "$TMP/studio.log" ]] && tail -n 30 "$TMP/studio.log" >&2; exit 1; }
ok() { echo "verify: ok: $*" >&2; }

ROOT="$TMP/root"
mkdir -p "$ROOT"
if [[ -d "$SRC" ]]; then
  if [[ "$(uname -s)" == Darwin ]]; then cp -cR "$SRC/." "$ROOT/" 2>/dev/null || cp -R "$SRC/." "$ROOT/"
  else cp -R --reflink=auto "$SRC/." "$ROOT/"; fi
else
  zstd -dc "$SRC" | tar -C "$ROOT" -xf -
fi
for f in bin/studio node/bin/node app/apps/studio/.output/server/index.mjs app/apps/studio/.output/public app/apps/studio/docker-entrypoint.mjs share/supavise/runtime-config.json share/supavise/routes-manifest.json; do
  [[ -e "$ROOT/$f" ]] || fail "artifact is missing $f"
done
NODE="$ROOT/node/bin/node"

free_port() { "$NODE" -e 'const s=require("net").createServer().listen(0,"127.0.0.1",()=>{console.log(s.address().port);s.close()})'; }

# placeholders still present in any listed file (the .supavise-tpl copies are expected to keep them)
leftover_placeholders() {
  "$NODE" -e '
    const fs = require("fs"), path = require("path");
    const cfg = JSON.parse(fs.readFileSync(process.argv[1] + "/share/supavise/runtime-config.json", "utf8"));
    const needles = cfg.values.flatMap((v) => [v.placeholder, v.origin].filter(Boolean));
    let bad = 0;
    for (const f of cfg.files) {
      const text = fs.readFileSync(path.join(process.argv[1], "app", f), "utf8");
      for (const n of needles) if (text.includes(n)) { console.log(f + " still has " + n); bad++; }
    }
    process.exit(bad ? 1 : 0);
  ' "$ROOT"
}
files_containing() { # needle -> count of listed files that contain it
  "$NODE" -e '
    const fs = require("fs"), path = require("path");
    const cfg = JSON.parse(fs.readFileSync(process.argv[1] + "/share/supavise/runtime-config.json", "utf8"));
    let n = 0;
    for (const f of cfg.files) if (fs.readFileSync(path.join(process.argv[1], "app", f), "utf8").includes(process.argv[2])) n++;
    console.log(n);
  ' "$ROOT" "$1"
}

# build.sh exports the build-time placeholders as NEXT_PUBLIC_* for next build. Studio must
# start from a clean slate here, or it would read a placeholder as a configured value.
while IFS= read -r v; do unset "$v"; done < <(compgen -e | grep -E '^(NEXT_PUBLIC_|CSP_EXTRA_PROJECT_HOSTS$|SUPAVISE_MANAGEMENT_API_URL$|SUPAVISE_PROJECT_URL_TEMPLATE$)' || true)

# loopback_only port: the server's listener is on 127.0.0.1 and on no other address. Nitro binds every
# interface unless HOST or NITRO_HOST says otherwise (it does not read HOSTNAME), and Studio is meant to
# be reached through the node's proxy only.
loopback_only() {
  local port="$1" listeners=""
  if command -v ss >/dev/null 2>&1; then
    listeners="$(ss -H -ltn "sport = :$port" | awk '{print $4}')"
  elif [[ -r /proc/net/tcp ]]; then
    local hexport; hexport="$(printf '%04X' "$port")"
    listeners="$(awk -v p=":$hexport" '$4=="0A" && index($2,p)>0 {print $2}' /proc/net/tcp /proc/net/tcp6 2>/dev/null)"
  else
    echo "verify: note: no ss and no /proc/net/tcp, listener address not checked" >&2
    return 0
  fi
  [[ -n "$listeners" ]] || fail "no listener on port $port"
  local l
  for l in $listeners; do
    case "$l" in
      127.0.0.1:*|0100007F:*) ;;
      *) fail "Studio listens on $l, want 127.0.0.1 only" ;;
    esac
  done
}

# start api_url gotrue_url site_url hosts [mcp_url management_api_url project_url_template [dashboard_url]]
# An empty or missing MCP value is left unset, as an older unit leaves it. BIND_ENV is the unit's bind
# setting: "HOST=127.0.0.1" (default), "HOSTNAME=127.0.0.1" (the previous artifact's unit) or "none".
start() {
  local port; port="$(free_port)"; PORT_NOW="$port"
  : > "$TMP/studio.log"
  local extra=()
  [[ -z "${5:-}" ]] || extra+=("NEXT_PUBLIC_MCP_URL=$5")
  [[ -z "${6:-}" ]] || extra+=("SUPAVISE_MANAGEMENT_API_URL=$6")
  [[ -z "${7:-}" ]] || extra+=("SUPAVISE_PROJECT_URL_TEMPLATE=$7")
  [[ -z "${8:-}" ]] || extra+=("SUPAVISE_DASHBOARD_URL=$8")
  local bind="${BIND_ENV:-HOST=127.0.0.1}"
  [[ "$bind" == none ]] && bind="STUDIO_VERIFY_NO_BIND=1"
  env PORT="$port" "$bind" \
    NEXT_PUBLIC_API_URL="$1" NEXT_PUBLIC_GOTRUE_URL="$2" NEXT_PUBLIC_SITE_URL="$3" \
    CSP_EXTRA_PROJECT_HOSTS="$4" ${extra[@]+"${extra[@]}"} \
    "$ROOT/bin/studio" > "$TMP/studio.log" 2>&1 &
  PID=$!
  local i
  for i in $(seq 1 180); do
    if curl -fsS -o /dev/null --max-time 5 "http://127.0.0.1:$port/sign-in" 2>/dev/null; then return 0; fi
    kill -0 "$PID" 2>/dev/null || fail "Studio exited during start"
    sleep 1
  done
  fail "Studio did not answer /sign-in within 180 s"
}
start_and_check_bind() { start "$@"; loopback_only "$PORT_NOW"; ok "Studio listens on the loopback only (${BIND_ENV:-HOST=127.0.0.1})"; }
stop() {
  kill "$PID" 2>/dev/null || true
  local rc=0
  wait "$PID" 2>/dev/null || rc=$?
  PID=""
  [[ $rc -eq 143 || $rc -eq 0 ]] || fail "Studio exited with $rc on SIGTERM (want 143 or 0)"
}

# mcp_call query authorization json-body: POST /api/mcp, sets MCP_CODE and MCP_BODY. An empty
# authorization sends none. The token is made up; the route only passes it on.
mcp_call() {
  local args=(-sS -o "$TMP/mcp.body" -w '%{http_code}' --max-time 30 -X "${MCP_METHOD:-POST}"
    -H 'content-type: application/json' -H 'accept: application/json, text/event-stream')
  [[ -z "$2" ]] || args+=(-H "authorization: $2")
  MCP_CODE="$(curl "${args[@]}" -d "$3" "http://127.0.0.1:$PORT_NOW/api/mcp$1")"
  MCP_BODY="$(cat "$TMP/mcp.body")"
}

# The MCP route of patch 0004 (platform mode). It is on the allowlist of Studio's own API routes,
# answers without a token, and builds the server per request. tools/list and get_project_url make
# no call to the Management API, so the URL it is given here is never contacted.
check_mcp_route() { # project-url-host-suffix, or "unconfigured"
  local ref=aaaaaaaaaaaaaaaaaaaa auth='Bearer sbp_verify_not_a_real_token'
  local list='{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
  mcp_call "" "" "$list"
  [[ "$MCP_CODE" == 401 && "$MCP_BODY" == *"No access token provided"* ]] || fail "POST /api/mcp without a token returned $MCP_CODE $MCP_BODY, want 401 (404 means patch 0004 is not in this build)"
  MCP_METHOD=GET mcp_call "" "$auth" ""
  [[ "$MCP_CODE" == 405 ]] || fail "GET /api/mcp returned $MCP_CODE, want 405"
  if [[ "$1" == unconfigured ]]; then
    mcp_call "" "$auth" "$list"
    [[ "$MCP_CODE" == 500 && "$MCP_BODY" == *"MCP is not configured"* ]] || fail "/api/mcp without the node's MCP settings returned $MCP_CODE $MCP_BODY, want 500"
    ok "MCP route: 401 without a token, 405 for GET, 500 when the node did not configure it"
    return
  fi
  mcp_call "?read_only=maybe" "$auth" "$list"
  [[ "$MCP_CODE" == 400 ]] || fail "/api/mcp?read_only=maybe returned $MCP_CODE, want 400"
  mcp_call "?project_ref=$ref&read_only=true" "$auth" "$list"
  [[ "$MCP_CODE" == 200 && "$MCP_BODY" == *'"execute_sql"'* ]] || fail "tools/list returned $MCP_CODE $MCP_BODY"
  [[ "$MCP_BODY" != *'"list_organizations"'* ]] || fail "a project-scoped server lists the account tools"
  [[ "$MCP_BODY" != *'"apply_migration"'* ]] || fail "a read-only server lists a write tool"
  # notebooks are served (the Management API answers /v2/projects/{ref}/notebooks); feedback is not, it posts to a Supabase-owned project
  [[ "$MCP_BODY" == *'"list_notebooks"'* ]] || fail "tools/list has no notebook tools: $MCP_BODY"
  [[ "$MCP_BODY" != *'"submit_feedback"'* ]] || fail "tools/list offers the feedback tools"
  mcp_call "?project_ref=$ref&read_only=true&features=docs,database,feedback,notebooks" "$auth" "$list"
  [[ "$MCP_CODE" == 200 && "$MCP_BODY" == *'"list_notebooks"'* && "$MCP_BODY" != *'"submit_feedback"'* ]] || fail "features naming feedback returned $MCP_CODE $MCP_BODY, want 200 without the feedback tools"
  mcp_call "?features=feedback" "$auth" "$list"
  [[ "$MCP_CODE" == 400 ]] || fail "features=feedback returned $MCP_CODE, want 400"
  mcp_call "?project_ref=$ref" "$auth" '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_project_url","arguments":{}}}'
  [[ "$MCP_CODE" == 200 && "$MCP_BODY" == *"https://$ref.$1"* ]] || fail "get_project_url returned $MCP_CODE $MCP_BODY, want https://$ref.$1"
  ok "MCP route: 401, 405, 400 for a bad read_only, project-scoped read-only tool list with notebooks and without feedback, project URL from the template"
}

check_round() { # api origin, hosts-regex-literal, mcp url, project-url-host-suffix or "unconfigured"
  local api="$1" host_a="$2" mcp="$3" port="$PORT_NOW"
  local headers; headers="$(curl -sS -D - -o /dev/null --max-time 10 "http://127.0.0.1:$port/sign-in")"
  echo "$headers" | grep -qi '^content-security-policy:' || fail "no CSP header (not a platform build?)"
  echo "$headers" | grep -i '^content-security-policy:' | grep -qF "$api" || fail "CSP does not allow $api"
  echo "$headers" | grep -i '^content-security-policy:' | grep -qF "wss://$host_a" || fail "CSP does not allow wss://$host_a"
  if echo "$headers" | grep -qi 'supavise-placeholder'; then fail "CSP still has a placeholder"; fi
  # CSP source expressions with a path match that exact path only, so the API origin must appear
  # as a bare origin token (an entry like https://host/platform would block /platform/profile).
  echo "$headers" | grep -i '^content-security-policy:' | tr ' ;' '\n\n' | grep -qxF "$api" || fail "CSP has no bare $api token"
  ok "CSP carries $api and wss://$host_a"

  # IS_PLATFORM is baked in: platform mode answers 404 for Studio's own /api/platform/* routes.
  local code
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "http://127.0.0.1:$port/api/platform/profile")"
  [[ "$code" == 404 ]] || fail "/api/platform/profile returned $code, want 404 in platform mode"
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "http://127.0.0.1:$port/api/get-utc-time")"
  [[ "$code" == 200 ]] || fail "/api/get-utc-time returned $code, want 200"
  ok "platform mode: /api/platform/* is 404, allowlisted routes work"
  # Patch 0013: the status page has no incident.io behind it on a node and answers an empty page, not a 500
  # that every page of the dashboard asks for again.
  code="$(curl -s -o "$TMP/status.body" -w '%{http_code}' --max-time 10 "http://127.0.0.1:$port/api/status-page")"
  [[ "$code" == 200 && "$(cat "$TMP/status.body")" == *'"ongoing_incidents":[]'* ]] || fail "/api/status-page returned $code $(head -c 200 "$TMP/status.body"), want 200 with no incidents (patch 0013 is not in this build)"
  ok "status page: an empty page, no 500"
  # Patch 0006: the key check is on the platform allowlist and wants a signed-in caller. A 404 would
  # mean the patch is not in this build; the real answer needs a session and is checked by
  # tests/linux/ai-smoke.sh.
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "http://127.0.0.1:$port/api/ai/sql/check-api-key")"
  [[ "$code" == 401 ]] || fail "/api/ai/sql/check-api-key without a token returned $code, want 401 (404 means patch 0006 is not in this build)"
  ok "AI key check: allowlisted, 401 without a token"

  # /api/incident-banner answers 500 here (no incident.io key); supavise's proxy answers it
  # itself on studio.<domain> (internal/proxy), so the artifact carries no fixup for it.

  # Patch 0008: the code editors load Monaco from this server's public folder. A 404 would leave every
  # editor (Auth templates, Logs explorer, SQL and function editors) on a spinner where cdnjs is unreachable.
  code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 10 "http://127.0.0.1:$port/monaco-editor/vs/loader.js")"
  [[ "$code" == 200 ]] || fail "/monaco-editor/vs/loader.js returned $code, want 200 (patch 0008 loads Monaco from there)"
  ok "Monaco: loader.js is served from the public folder"

  # Nitro answers static files from a manifest of size and ETag baked into the server. A file the runtime rewrote
  # has another size, which a browser reports as ERR_CONTENT_LENGTH_MISMATCH (the page never ran); the manifest
  # entries follow the rewrite (runtime/supavise-runtime-config.mjs), and a served file equals the file on disk.
  local rel
  rel="$("$NODE" -e '
    const cfg = JSON.parse(require("fs").readFileSync(process.argv[1] + "/share/supavise/runtime-config.json", "utf8"));
    const f = cfg.files.find((x) => x.startsWith("apps/studio/.output/public/assets/") && x.endsWith(".js"));
    console.log(f ? f.slice("apps/studio/.output/public".length) : "");
  ' "$ROOT")"
  [[ -n "$rel" ]] || fail "no rewritten script under .output/public/assets"
  local disk_size; disk_size="$(wc -c < "$ROOT/app/apps/studio/.output/public$rel" | tr -d ' ')"
  local got; got="$(curl -sS -D "$TMP/asset.headers" -o "$TMP/asset.body" -w '%{http_code} %{size_download}' --max-time 20 "http://127.0.0.1:$port$rel")" || fail "fetching $rel failed (a content-length mismatch fails curl)"
  [[ "$got" == "200 $disk_size" ]] || fail "$rel is served as '$got', want '200 $disk_size' (the asset manifest does not follow the rewritten file)"
  cmp -s "$TMP/asset.body" "$ROOT/app/apps/studio/.output/public$rel" || fail "$rel is not served as it is on disk"
  grep -qi "^content-length: $disk_size" "$TMP/asset.headers" || fail "$rel has the wrong Content-Length: $(grep -i '^content-length' "$TMP/asset.headers")"
  ok "a rewritten client script is served whole (Content-Length $disk_size)"
  leftover_placeholders || fail "placeholders left in rewritten files"
  [[ "$(files_containing "$api/platform")" -gt 0 ]] || fail "$api/platform is not in any rewritten file"
  ok "rewritten files carry $api/platform, no placeholder left"
  [[ "$(files_containing "$mcp")" -gt 0 ]] || fail "$mcp (NEXT_PUBLIC_MCP_URL) is not in any rewritten file"
  ok "rewritten files carry the MCP URL $mcp"
  check_mcp_route "$4"
  if command -v pgrep >/dev/null 2>&1; then
    local child; child="$(pgrep -P "$PID" | head -n 1)"
    [[ -z "$child" ]] || printf 'verify: studio server RSS: %s MB\n' "$(ps -o rss= -p "$child" | awk '{printf "%d", $1/1024}')" >&2
  fi
}

# Patch 0005 (branching dialog): the flag that enables Include data without the PITR add-on is read by
# name in the client bundle, so the string is in some static chunk of a build that has the patch.
CLIENT_DIR="$ROOT/app/apps/studio/.output/public"
check_patch_0005() {
  grep -rlF --include='*.js' 'supaviseBranchClones' "$CLIENT_DIR" > "$TMP/p5.files" 2>/dev/null || true
  [[ -s "$TMP/p5.files" ]] || fail "no client chunk mentions supaviseBranchClones (patch 0005 is not in this build)"
  ok "patch 0005: the branching dialog reads supaviseBranchClones ($(wc -l < "$TMP/p5.files" | tr -d ' ') chunk)"
}
check_patch_0005

# Patches 0008 and 0010 remove two hard-coded third-party hosts from the client bundle: the Monaco
# loader's cdnjs path and Supabase's own edge-functions health probe.
check_patch_0008_0010() {
  grep -rlF --include='*.js' 'cdnjs.cloudflare.com/ajax/libs/monaco-editor' "$CLIENT_DIR" > "$TMP/p8.files" 2>/dev/null || true
  [[ ! -s "$TMP/p8.files" ]] || fail "a client chunk still loads Monaco from cdnjs (patch 0008 is not in this build): $(head -n 1 "$TMP/p8.files")"
  # The path is absolute: Monaco's editor worker starts from a blob: URL, which is no base for a relative one, so a
  # relative /monaco-editor/vs made the HTML and TypeScript language workers fail with "Failed to parse URL".
  # (the minifier may split the expression, so the two strings are looked for in the same file)
  : > "$TMP/p8o.files"
  while IFS= read -r f; do grep -qF 'location.origin' "$f" && echo "$f" >> "$TMP/p8o.files"; done < <(grep -rlF --include='*.js' '/monaco-editor/vs' "$CLIENT_DIR" 2>/dev/null || true)
  [[ -s "$TMP/p8o.files" ]] || fail "no client chunk builds the Monaco path from location.origin (patch 0008 is not in this build, or loads Monaco from a relative path that the language workers cannot fetch)"
  grep -rlF --include='*.js' 'obuldanrptloktxcffvn' "$CLIENT_DIR" > "$TMP/p11.files" 2>/dev/null || true
  [[ ! -s "$TMP/p11.files" ]] || fail "a client chunk still probes Supabase's edge-functions health (patch 0010 is not in this build): $(head -n 1 "$TMP/p11.files")"
  ok "patches 0008 and 0010: Monaco's path is absolute, and no client chunk names cdnjs for Monaco or Supabase's edge-functions health probe"
}
check_patch_0008_0010

# Patch 0012: the bundler must not decide at build time that an optional value is set. The sign-in forms guard the
# hCaptcha widget with the site key, whose build value is a placeholder; a guard folded away shows the widget (and an
# error that blocks the sign-in) on every node without a key.
check_patch_0012() {
  # The billing dialogs (CreditCodeRedemption, ...) pass the key unguarded and are not reachable without billing: only the
  # sign-in, sign-up and password forms are looked at.
  : > "$TMP/p12.files"
  while IFS= read -r f; do
    grep -qE 'sitekey:\s*[`"'"'"']supavise-placeholder-hcaptcha' "$f" && echo "$f" >> "$TMP/p12.files"
  done < <(find "$CLIENT_DIR" \( -iname '*sign*.supavise-tpl' -o -iname '*forgot*.supavise-tpl' \) -type f)
  [[ ! -s "$TMP/p12.files" ]] || fail "a client chunk renders hCaptcha with the placeholder as its site key, so the guard on the key was folded at build time (patch 0012 is not in this build, or the bundler sees through it): $(head -n 1 "$TMP/p12.files")"
  ok "patch 0012: no sign-in form renders hCaptcha unconditionally"
}
check_patch_0012

# round 1: every setting, including the node's MCP settings (127.0.0.1:9 is never contacted)
start_and_check_bind "https://api.one.test/platform" "https://auth.one.test/auth/v1" "https://studio.one.test" "*.api.one.test, db.one.test:8443" \
  "https://api.one.test/mcp" "http://127.0.0.1:9" "https://{ref}.api.one.test" "https://studio.one.test"
check_round "https://api.one.test" "*.api.one.test" "https://api.one.test/mcp" "api.one.test"
stop
# round 2: other values over the same tree, and no MCP settings, as an older unit starts it: the
# build's default MCP URL, and a route that says it is not configured. The unit of the previous artifact
# sets HOSTNAME only: the entrypoint must still keep the listener on the loopback.
BIND_ENV=HOSTNAME=127.0.0.1 start_and_check_bind "https://api.two.test" "https://auth.two.test/auth/v1" "https://studio.two.test" "*.api.two.test"
check_round "https://api.two.test" "*.api.two.test" "http://localhost:8080/mcp" "unconfigured"
if [[ "$(files_containing "api.one.test")" -ne 0 ]]; then fail "first round's values are still in the tree"; fi
stop
# round 3: no bind setting at all (Nitro's own default is every interface)
BIND_ENV=none start_and_check_bind "https://api.two.test" "https://auth.two.test/auth/v1" "https://studio.two.test" "*.api.two.test"
stop

# required values missing: exit 78 (EX_CONFIG)
rc=0
env -u NEXT_PUBLIC_API_URL -u NEXT_PUBLIC_GOTRUE_URL -u NEXT_PUBLIC_SITE_URL PORT=1 HOST=127.0.0.1 "$ROOT/bin/studio" > "$TMP/missing.log" 2>&1 || rc=$?
[[ $rc -eq 78 ]] || { cat "$TMP/missing.log" >&2; fail "missing config exited with $rc, want 78"; }
grep -q 'NEXT_PUBLIC_API_URL is required' "$TMP/missing.log" || fail "missing-config message not shown"
ok "missing required values exit 78 with a message"

echo "verify: all checks passed" >&2
