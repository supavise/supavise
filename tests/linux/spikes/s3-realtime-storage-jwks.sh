#!/usr/bin/env bash
# S3: Realtime and Storage verify tokens against the tenant's JWKS, and stop trusting a key when the tenant changes.
#
# The shared Realtime (v2.181.0) and Storage (v1.103.0) of the node, the project's tenant in each. A tenant update
# sets jwt_jwks (Realtime) / jwks (Storage) to [oct kid O, EC kid S, RSA kid R] next to the legacy secret:
#   - tokens of the legacy secret (kid-less), of O (HS256 kid O), of S (ES256) and of R (RS256) all verify;
#   - after a second update that leaves only R in the set and replaces the secret with an inert value, the other
#     three kinds fail and R still verifies;
#   - the delay between the answer of the update and the first refusal of a revoked key is measured (Storage keeps
#     a tenant cache that a NOTIFY refreshes).
#
#   sudo SPIKE=s3 SUPAVISE_BIN=... JWTOOL=... tests/linux/spikes/s3-realtime-storage-jwks.sh
SPIKE=s3
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

spike_boot fleet
fleet_vars
W=$SPIKE_TMP
OSECRET=$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')
INERT=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
OKID=$(cat /proc/sys/kernel/random/uuid); SKID=$(cat /proc/sys/kernel/random/uuid); RKID=$(cat /proc/sys/kernel/random/uuid)
jt genjwk hs256 -kid "$OKID" -secret "$OSECRET" >"$W/O.jwk"
jt genjwk es256 -kid "$SKID" >"$W/S.jwk"; jt pub "$W/S.jwk" >"$W/S.pub"
jt genjwk rs256 -kid "$RKID" >"$W/R.jwk"; jt pub "$W/R.jwk" >"$W/R.pub"
# The oct entry of the verifier set carries the secret and only the verify operation.
python3 - "$W/O.jwk" >"$W/O.ver" <<'PY'
import json, sys
k = json.load(open(sys.argv[1])); k["key_ops"] = ["verify"]; print(json.dumps(k))
PY
CL='{"role":"authenticated","aud":"authenticated","iss":"supabase","sub":"00000000-0000-4000-8000-000000000001"}'
sig() { jt sign "$@" -claims "$CL"; }
TL=$(sig -secret "$LEGACY_SECRET" -nokid)
TLK=$(sig -secret "$LEGACY_SECRET" -kid "$(cat /proc/sys/kernel/random/uuid)")
TO=$(sig -jwk "$W/O.jwk")
TS=$(sig -jwk "$W/S.jwk")
TR=$(sig -jwk "$W/R.jwk")
TS_NOKID=$(sig -jwk "$W/S.jwk" -nokid)
JWKS_ALL="{\"keys\":[$(cat "$W/O.ver"),$(cat "$W/S.pub"),$(cat "$W/R.pub")]}"
JWKS_R="{\"keys\":[$(cat "$W/R.pub")]}"

st_ok() { [[ $(st_get "$1") == 200 ]]; }

log "S3 sanity: the harness reaches both tenants with the legacy secret"
rt_join "$TL" || harness "Realtime does not accept a token of the legacy secret before any change; the harness is wrong"
[[ $(st_get "$TL") == 200 ]] || { curl -sS -m 10 -H "x-forwarded-host: $REF.api.$SUPAVISE_DOMAIN" -H "Authorization: Bearer $TL" "http://127.0.0.1:$ST_PORT/bucket" | head -c 300 >&2; harness "Storage does not accept a token of the legacy secret before any change (see the body above)"; }
ok "Realtime and Storage accept a token of the legacy secret before any change"

log "S3 Realtime: tenant update with jwt_jwks (a socket of the legacy secret is held open across it)"
rt_hold h1 "$TL" 8 || harness "a socket could not join before the update: $(cat "$SPIKE_TMP/hold-h1.out")"
code=$(rt_tenant_put "{\"jwt_secret\": \"$LEGACY_SECRET\", \"jwt_jwks\": $JWKS_ALL}")
expect "Realtime tenant update with jwt_jwks answers" 200 "$code"
[[ $code == 200 ]] || head -c 400 "$SPIKE_TMP/rt-put.out" >&2
rtj() { if rt_join "$1"; then echo joined; else echo refused; fi; }
expect "Realtime: token of the legacy secret (kid-less HS256)" joined "$(rtj "$TL")"
expect "Realtime: HS256 token with kid O (oct entry of the set)" joined "$(rtj "$TO")"
expect "Realtime: ES256 token with kid S" joined "$(rtj "$TS")"
expect "Realtime: RS256 token with kid R" joined "$(rtj "$TR")"
info "Realtime: HS256 token of the legacy secret with an unknown kid: $(rtj "$TLK")"
info "Realtime: ES256 token without kid: $(rtj "$TS_NOKID") (design: an asymmetric token without kid cannot verify)"
info "Realtime: a connected socket (legacy secret) across an update that only ADDS keys: $(rt_hold_result h1)"
log "S3 Realtime: revoke (jwt_jwks = [R], jwt_secret inert); sockets held open: legacy secret, and R (which stays)"
rt_hold h2 "$TL" 8 || harness "a socket of the legacy secret could not join before the revoke"
rt_hold h3 "$TR" 8 || harness "a socket of R could not join before the revoke"
code=$(rt_tenant_put "{\"jwt_secret\": \"$INERT\", \"jwt_jwks\": $JWKS_R}")
expect "Realtime tenant revoke update answers" 200 "$code"
d=$(wait_until_fails 60 0.1 rt_join "$TL") || d=never
measure s3_realtime_legacy_secret_refused_from_ms "$d"
[[ $d != never ]] && ok "Realtime refuses the legacy secret after the update (the first refused request started ${d} ms after the answer)" || bad "Realtime still accepts the legacy secret 60 s after the update"
expect "Realtime after revoke: HS256 kid O" refused "$(rtj "$TO")"
expect "Realtime after revoke: ES256 kid S" refused "$(rtj "$TS")"
expect "Realtime after revoke: RS256 kid R still verifies" joined "$(rtj "$TR")"
d=$(wait_until_fails 5 0.1 rt_join "$TS") || d=never
measure s3_realtime_es256_refused_from_ms "$d"
info "Realtime: connected socket of the revoked legacy secret across the revoke update: $(rt_hold_result h2)"
info "Realtime: connected socket of the kept key R across the revoke update: $(rt_hold_result h3)"

log "S3 Storage: tenant update with jwks"
code=$(st_tenant_patch "{\"jwtSecret\": \"$LEGACY_SECRET\", \"jwks\": $JWKS_ALL}")
expect "Storage tenant PATCH with jwks answers (204: no content)" 204 "$code"
[[ $code == 204 ]] || head -c 400 "$SPIKE_TMP/st-patch.out" >&2
sleep 1
expect "Storage: token of the legacy secret" 200 "$(st_get "$TL")"
expect "Storage: HS256 token with kid O" 200 "$(st_get "$TO")"
expect "Storage: ES256 token with kid S" 200 "$(st_get "$TS")"
expect "Storage: RS256 token with kid R" 200 "$(st_get "$TR")"
info "Storage: HS256 token of the legacy secret with an unknown kid: $(st_get "$TLK")"
info "Storage: ES256 token without kid: $(st_get "$TS_NOKID")"
log "S3 Storage: revoke (jwks = [R], jwtSecret inert)"
code=$(st_tenant_patch "{\"jwtSecret\": \"$INERT\", \"jwks\": $JWKS_R}")
expect "Storage tenant revoke PATCH answers" 204 "$code"
d=$(wait_until_fails 90 0.05 st_ok "$TL") || d=never
measure s3_storage_legacy_secret_refused_from_ms "$d"
[[ $d != never ]] && ok "Storage refuses the legacy secret after the update (the first refused request started ${d} ms after the answer)" || bad "Storage still accepts the legacy secret 90 s after the update"
d=$(wait_until_fails 90 0.05 st_ok "$TS") || d=never
measure s3_storage_es256_refused_from_ms "$d"
d=$(wait_until_fails 90 0.05 st_ok "$TO") || d=never
measure s3_storage_hs256_kid_refused_from_ms "$d"
got=$(st_get "$TL")
if [[ $got != 200 ]]; then ok "Storage after revoke: the legacy secret is refused (status $got)"; else bad "Storage after revoke: the legacy secret is still accepted"; fi
info "Storage refusal status of a revoked key: legacy=$(st_get "$TL") O=$(st_get "$TO") S=$(st_get "$TS"); body: $(curl -sS -m 10 -H "x-forwarded-host: $REF.api.$SUPAVISE_DOMAIN" -H "Authorization: Bearer $TS" "http://127.0.0.1:$ST_PORT/bucket" | head -c 250)"
expect "Storage after revoke: RS256 kid R still verifies" 200 "$(st_get "$TR")"

log "S3: put the legacy secret back so the node is left as it was"
rt_tenant_put "{\"jwt_secret\": \"$LEGACY_SECRET\", \"jwt_jwks\": null}" >/dev/null || true
st_tenant_patch "{\"jwtSecret\": \"$LEGACY_SECRET\", \"jwks\": null}" >/dev/null || true
spike_finish
