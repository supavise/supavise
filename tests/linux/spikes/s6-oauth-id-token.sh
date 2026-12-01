#!/usr/bin/env bash
# S6: Auth's OAuth 2.1 server end to end, with an asymmetric signing key: the `openid` scope returns an `id_token`
# with alg ES256 and a kid (the first requirement of the BYO MCP guide).
#
# GoTrue v2.199.0 with GOTRUE_JWT_KEYS=[EC kid S signs, oct kid L verifies], the OAuth server enabled with dynamic
# registration: a public client registers (POST /oauth/clients/register), a user signs up, /oauth/authorize redirects to
# the consent path with an authorization id, the user approves, the code is exchanged with PKCE at /oauth/token:
#   - the response has an id_token; its header is ES256 with kid S; it verifies against /.well-known/jwks.json;
#     aud is the client, nonce is the one sent;
#   - the access token is signed ES256 as well.
# Then the legacy state (oct kid L signs, EC kid S standby): the same flow with `openid` is recorded (INFO), because
# Auth's GenerateIDToken refuses HS256 (critique A3), and `email` alone is checked to keep working.
#
#   sudo SPIKE=s6 SUPAVISE_BIN=... JWTOOL=... tests/linux/spikes/s6-oauth-id-token.sh
SPIKE=s6
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

spike_boot
W=$SPIKE_TMP
LKID=$(cat /proc/sys/kernel/random/uuid)
SKID=$(cat /proc/sys/kernel/random/uuid)
jt genjwk hs256 -kid "$LKID" -secret "$LEGACY_SECRET" >"$W/L.jwk"
python3 - "$W/L.jwk" >"$W/L.ver" <<'PY'
import json, sys
k = json.load(open(sys.argv[1])); k["key_ops"] = ["verify"]; print(json.dumps(k))
PY
jt genjwk es256 -kid "$SKID" >"$W/S.jwk"; jt pub "$W/S.jwk" >"$W/S.pub"
PORT=19601
BASE=http://127.0.0.1:$PORT
REDIRECT=http://localhost:8765/callback
OAUTH_ENV=(GOTRUE_OAUTH_SERVER_ENABLED=true GOTRUE_OAUTH_SERVER_ALLOW_DYNAMIC_REGISTRATION=true
  GOTRUE_OAUTH_SERVER_AUTHORIZATION_PATH=/oauth/consent "GOTRUE_SITE_URL=$BASE")

# urlparam URL NAME: a query parameter of a URL.
urlparam() { python3 -c 'import sys, urllib.parse as u; print((u.parse_qs(u.urlparse(sys.argv[1]).query).get(sys.argv[2]) or [""])[0])' "$1" "$2"; }

# flow SCOPE: runs the authorization code flow for a new client; sets FLOW_STATUS, FLOW_BODY (the token response).
flow() {
  local scope=$1 reg client email signup ut pk verifier challenge loc id details redirect code
  reg=$(curl -sS -m 30 -X POST "$BASE/oauth/clients/register" -H 'Content-Type: application/json' \
    -d "{\"redirect_uris\":[\"$REDIRECT\"],\"client_name\":\"spike\",\"grant_types\":[\"authorization_code\",\"refresh_token\"],\"token_endpoint_auth_method\":\"none\"}")
  client=$(jget "$reg" 'd["client_id"]' 2>/dev/null || true)
  [[ -n $client ]] || { FLOW_STATUS=register-failed; FLOW_BODY=$reg; return 1; }
  email=$(new_email)
  signup=$(gt_signup $PORT "$email")
  ut=$(jget "$signup" 'd["access_token"]' 2>/dev/null || true)
  [[ -n $ut ]] || { FLOW_STATUS=signup-failed; FLOW_BODY=$signup; return 1; }
  pk=$(jt pkce); verifier=${pk% *}; challenge=${pk#* }
  loc=$(curl -sS -m 30 -o /dev/null -D - -G "$BASE/oauth/authorize" --data-urlencode "client_id=$client" --data-urlencode "redirect_uri=$REDIRECT" \
    --data-urlencode "response_type=code" --data-urlencode "scope=$scope" --data-urlencode "state=st-123" --data-urlencode "nonce=nonce-456" \
    --data-urlencode "code_challenge=$challenge" --data-urlencode "code_challenge_method=S256" | tr -d '\r' | awk 'tolower($1)=="location:" {print $2}')
  id=$(urlparam "$loc" authorization_id)
  [[ -n $id ]] || { FLOW_STATUS=authorize-failed; FLOW_BODY="Location: $loc"; return 1; }
  details=$(curl -sS -m 30 -H "Authorization: Bearer $ut" "$BASE/oauth/authorizations/$id")
  redirect=$(jget "$details" 'd.get("redirect_url", "")' 2>/dev/null || true)
  if [[ -z $redirect ]]; then
    redirect=$(curl -sS -m 30 -X POST "$BASE/oauth/authorizations/$id/consent" -H "Authorization: Bearer $ut" -H 'Content-Type: application/json' \
      -d '{"action":"approve"}' | json_get 'd.get("redirect_url", "")' 2>/dev/null || true)
  fi
  code=$(urlparam "$redirect" code)
  [[ -n $code ]] || { FLOW_STATUS=consent-failed; FLOW_BODY="details: $details; redirect: $redirect"; return 1; }
  [[ $(urlparam "$redirect" state) == st-123 ]] || info "the redirect does not carry the state: $redirect"
  FLOW_BODY=$(curl -sS -m 30 -w '\n%{http_code}' -X POST "$BASE/oauth/token" -H 'Content-Type: application/x-www-form-urlencoded' \
    --data-urlencode "grant_type=authorization_code" --data-urlencode "code=$code" --data-urlencode "redirect_uri=$REDIRECT" \
    --data-urlencode "client_id=$client" --data-urlencode "code_verifier=$verifier")
  FLOW_STATUS=${FLOW_BODY##*$'\n'}
  FLOW_BODY=${FLOW_BODY%$'\n'*}
  FLOW_CLIENT=$client
  FLOW_USER=$(jt decode "$ut" | tail -1 | json_get 'd["sub"]')
}

log "S6: ES256 in use (oct kid L verifies only), the OAuth server on"
if gotrue_start gt1 $PORT "GOTRUE_JWT_KEYS=[$(cat "$W/S.jwk"),$(cat "$W/L.ver")]" "${OAUTH_ENV[@]}"; then
  ok "GoTrue boots with the OAuth server enabled and an ES256 signer"
else
  bad "GoTrue does not boot with the OAuth server enabled"
  gotrue_log_tail gt1
  harness "GoTrue did not start"
fi
disco=$(curl -sS -m 10 "$BASE/.well-known/oauth-authorization-server" || true)
info "oauth-authorization-server: $(printf '%s' "$disco" | head -c 600)"
if flow "openid email"; then
  expect "token endpoint status" 200 "$FLOW_STATUS"
  ID=$(jget "$FLOW_BODY" 'd.get("id_token", "")' 2>/dev/null || true)
  AT=$(jget "$FLOW_BODY" 'd.get("access_token", "")' 2>/dev/null || true)
  if [[ -n $ID ]]; then
    ok "the token response has an id_token"
    info "id_token header: $(jt decode "$ID" | head -1)"
    info "id_token claims: $(jt decode "$ID" | tail -1)"
    expect "id_token alg" ES256 "$(hdr "$ID" alg)"
    expect "id_token kid" "$SKID" "$(hdr "$ID" kid)"
    if jt verify -jwks "$BASE/.well-known/jwks.json" "$ID" >/dev/null; then ok "the id_token verifies against the served JWKS"; else bad "the id_token does not verify against the served JWKS"; fi
    claims=$(jt decode "$ID" | tail -1)
    expect "id_token aud is the client" "$FLOW_CLIENT" "$(jget "$claims" 'd.get("aud")')"
    expect "id_token nonce" nonce-456 "$(jget "$claims" 'd.get("nonce", "")')"
    expect "id_token sub is the user" "$FLOW_USER" "$(jget "$claims" 'd.get("sub")')"
  else
    bad "the token response has no id_token: $(printf '%s' "$FLOW_BODY" | head -c 400)"
  fi
  [[ -n $AT ]] && expect "the OAuth access token is signed" "ES256 $SKID" "$(hdr "$AT" alg) $(hdr "$AT" kid)"
else
  bad "the OAuth flow did not complete ($FLOW_STATUS): $(printf '%s' "$FLOW_BODY" | head -c 500)"
  gotrue_log_tail gt1
fi
stop_bg gt1

log "S6 info: legacy state, oct kid L signs (HS256), EC kid S is only advertised"
if gotrue_start gt2 $PORT "GOTRUE_JWT_KEYS=[$(cat "$W/L.jwk"),$(cat "$W/S.pub")]" "${OAUTH_ENV[@]}"; then
  if flow "openid email"; then
    info "HS256 signer, scope 'openid email': token endpoint $FLOW_STATUS; id_token present: $(jget "$FLOW_BODY" '"yes" if d.get("id_token") else "no"' 2>/dev/null || echo n/a); body: $(printf '%s' "$FLOW_BODY" | head -c 300)"
  else
    info "HS256 signer, scope 'openid email': flow stopped at $FLOW_STATUS: $(printf '%s' "$FLOW_BODY" | head -c 300)"
  fi
  if flow "email"; then
    info "HS256 signer, scope 'email': token endpoint $FLOW_STATUS; access token alg: $(hdr "$(jget "$FLOW_BODY" 'd.get("access_token", "")' 2>/dev/null)" alg)"
  fi
else
  info "legacy-state GoTrue did not start"
  gotrue_log_tail gt2
fi
stop_bg gt2
spike_finish
