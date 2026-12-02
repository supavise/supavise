#!/usr/bin/env bash
# S5: how far does an Ed25519 key reach? (decides Q4: whether EdDSA keys can be offered)
#
# Each service gets a key set with an ES256 key next to an Ed25519 OKP key, and a token of each kind:
#   - PostgREST v16.6 (JWKS in a file), Realtime v2.181.0 (tenant jwt_jwks), Storage v1.103.0 (tenant jwks) verify both;
#   - GoTrue v2.199.0 signs with an Ed25519 key (alg EdDSA, the kid in the header), serves the OKP public key in the
#     JWKS, and verifies its own token on /user.
# What `@supabase/server` and the supabase-js clients do with EdDSA is out of reach of a spike on the services; the
# design keeps EdDSA refused (Lead decisions, Q4) whatever this spike answers.
#
#   sudo SPIKE=s5 SUPAVISE_BIN=... JWTOOL=... tests/linux/spikes/s5-eddsa-reach.sh
SPIKE=s5
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

spike_boot fleet
fleet_vars
spike_table
W=$SPIKE_TMP
SKID=$(cat /proc/sys/kernel/random/uuid)
EKID=$(cat /proc/sys/kernel/random/uuid)
jt genjwk es256 -kid "$SKID" >"$W/S.jwk"; jt pub "$W/S.jwk" >"$W/S.pub"
jt genjwk eddsa -kid "$EKID" >"$W/E.jwk"; jt pub "$W/E.jwk" >"$W/E.pub"
CL='{"role":"authenticated","aud":"authenticated","iss":"supabase","sub":"00000000-0000-4000-8000-000000000001"}'
sig() { jt sign "$@" -claims "$CL"; }
TS=$(sig -jwk "$W/S.jwk")
TE=$(sig -jwk "$W/E.jwk")
TL=$(sig -secret "$LEGACY_SECRET" -nokid)
info "EdDSA token header: $(jt decode "$TE" | head -1)"

log "S5 PostgREST: JWKS [EC, OKP]"
echo "{\"keys\":[$(cat "$W/S.pub"),$(cat "$W/E.pub")]}" >"$W/jwks.json"
if postgrest_start pr1 19501 "@$W/jwks.json"; then
  ok "PostgREST boots with an EC and an Ed25519 OKP key in one JWKS"
  expect "PostgREST: ES256 token" 200 "$(pg_get 19501 "$TS")"
  expect "PostgREST: EdDSA token" 200 "$(pg_get 19501 "$TE")"
  info "PostgREST: EdDSA token with a wrong signature (signed by another key under the same kid): $(pg_get 19501 "$(jt genjwk eddsa -kid "$EKID" >"$W/E2.jwk"; sig -jwk "$W/E2.jwk")")"
else
  bad "PostgREST does not boot with an Ed25519 OKP key in the JWKS"
  tail -n 25 "$LOG_DIR/pr1.log" | sed 's/^/    | /' >&2
fi
stop_bg pr1

log "S5 Realtime: jwt_jwks [EC, OKP]"
rt_join "$TL" || harness "Realtime does not accept the legacy secret before any change; the harness is wrong"
code=$(rt_tenant_put "{\"jwt_secret\": \"$LEGACY_SECRET\", \"jwt_jwks\": {\"keys\":[$(cat "$W/S.pub"),$(cat "$W/E.pub")]}}")
expect "Realtime tenant update with an OKP key answers" 200 "$code"
[[ $code == 200 ]] || head -c 400 "$SPIKE_TMP/rt-put.out" >&2
rtj() { if rt_join "$1"; then echo joined; else echo refused; fi; }
expect "Realtime: ES256 token" joined "$(rtj "$TS")"
expect "Realtime: EdDSA token" joined "$(rtj "$TE")"

log "S5 Storage: jwks [EC, OKP]"
[[ $(st_get "$TL") == 200 ]] || harness "Storage does not accept the legacy secret before any change; the harness is wrong"
code=$(st_tenant_patch "{\"jwtSecret\": \"$LEGACY_SECRET\", \"jwks\": {\"keys\":[$(cat "$W/S.pub"),$(cat "$W/E.pub")]}}")
expect "Storage tenant PATCH with an OKP key answers (204: no content)" 204 "$code"
[[ $code == 204 ]] || head -c 400 "$SPIKE_TMP/st-patch.out" >&2
sleep 1
expect "Storage: ES256 token" 200 "$(st_get "$TS")"
expect "Storage: EdDSA token" 200 "$(st_get "$TE")"
rt_tenant_put "{\"jwt_secret\": \"$LEGACY_SECRET\", \"jwt_jwks\": null}" >/dev/null || true
st_tenant_patch "{\"jwtSecret\": \"$LEGACY_SECRET\", \"jwks\": null}" >/dev/null || true

log "S5 GoTrue: Ed25519 signer"
PORT=19502
if gotrue_start gt1 $PORT "GOTRUE_JWT_KEYS=[$(cat "$W/E.jwk")]"; then
  ok "GoTrue boots with an Ed25519 key as the only (signing) entry"
  EMAIL=$(new_email)
  resp=$(gt_signup $PORT "$EMAIL")
  T=$(jget "$resp" 'd["access_token"]' 2>/dev/null || true)
  if [[ -n $T ]]; then
    expect "GoTrue signs with alg" EdDSA "$(hdr "$T" alg)"
    expect "GoTrue puts the kid in the header" "$EKID" "$(hdr "$T" kid)"
    expect "GET /user with its own EdDSA token" 200 "$(gt_user $PORT "$T")"
    jwks=$(curl -sS -m 10 "http://127.0.0.1:$PORT/.well-known/jwks.json")
    info "JWKS: $jwks"
    expect "the JWKS lists the OKP public key" "OKP $EKID" "$(jget "$jwks" 'd["keys"][0]["kty"] + " " + d["keys"][0]["kid"]' 2>/dev/null || echo err)"
    expect "the JWKS has no private member" 0 "$(jget "$jwks" 'len([k for k in d["keys"] if "d" in k])' 2>/dev/null || echo err)"
    if jt verify -jwks "http://127.0.0.1:$PORT/.well-known/jwks.json" "$T" >/dev/null; then ok "the EdDSA token verifies against the served JWKS"; else bad "the EdDSA token does not verify against the served JWKS"; fi
  else
    bad "sign-up with an Ed25519 signer returned no token: $(printf '%s' "$resp" | head -c 300)"
  fi
  oidc=$(curl -sS -m 10 "http://127.0.0.1:$PORT/.well-known/openid-configuration" || true)
  info "openid-configuration id_token_signing_alg_values_supported: $(jget "$oidc" 'd.get("id_token_signing_alg_values_supported")' 2>/dev/null || echo n/a)"
else
  bad "GoTrue does not boot with an Ed25519 signing key"
  gotrue_log_tail gt1
fi
spike_finish
