#!/usr/bin/env bash
# S1: can GoTrue sign with an `oct` key, and does revoking the legacy secret work as designed?
#
# GoTrue v2.199.0 starts with GOTRUE_JWT_KEYS = [oct (sign+verify, kid L, the legacy secret), EC public (verify, kid S)]:
#   - it signs HS256 and puts `kid: L` in the header;
#   - /.well-known/jwks.json lists only S (no oct);
#   - a kid-less HS256 token signed with the legacy secret verifies on /user;
#   - after the oct entry is removed (the EC key signs) and GOTRUE_JWT_SECRET is an inert value, HS256 tokens get 403.
# If the oct entry cannot be the signer, the fallback GOTRUE_JWT_KEY_ID=L with GOTRUE_JWT_SECRET only is measured too.
#
#   sudo SPIKE=s1 SUPAVISE_BIN=... JWTOOL=... tests/linux/spikes/s1-gotrue-oct-signer.sh
SPIKE=s1
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

spike_boot
W=$SPIKE_TMP
LKID=$(cat /proc/sys/kernel/random/uuid)
SKID=$(cat /proc/sys/kernel/random/uuid)
jt genjwk hs256 -kid "$LKID" -secret "$LEGACY_SECRET" >"$W/L.jwk"
jt genjwk es256 -kid "$SKID" >"$W/S.jwk"
jt pub "$W/S.jwk" >"$W/S.pub"
P1=19101 P2=19102 P3=19103 P4=19104

log "S1 core: oct signer + EC verify-only"
before=$SPIKE_FAILS
KEYS="[$(cat "$W/L.jwk"),$(cat "$W/S.pub")]"
if gotrue_start gt1 $P1 "GOTRUE_JWT_KEYS=$KEYS"; then
  ok "GoTrue boots with GOTRUE_JWT_KEYS=[oct sign+verify kid L, EC verify kid S]"
else
  bad "GoTrue does not boot with an oct signer plus an EC verify key"
  gotrue_log_tail gt1
fi
if alive gt1; then
  EMAIL=$(new_email)
  resp=$(gt_signup $P1 "$EMAIL")
  TOKEN=$(jget "$resp" 'd["access_token"]' 2>/dev/null || true)
  if [[ -z $TOKEN ]]; then
    bad "sign-up returned no access token: $(printf '%s' "$resp" | head -c 300)"
  else
    expect "the access token is signed HS256" HS256 "$(hdr "$TOKEN" alg)"
    expect "the access token header carries kid L" "$LKID" "$(hdr "$TOKEN" kid)"
    expect "GET /user with the kid-L token" 200 "$(gt_user $P1 "$TOKEN")"
    LEGACY_TOKEN=$(jt sign -secret "$LEGACY_SECRET" -nokid -from "$TOKEN")
    expect "GET /user with a kid-less HS256 token of the legacy secret" 200 "$(gt_user $P1 "$LEGACY_TOKEN")"
    expect "the token has no kid" "" "$(hdr "$LEGACY_TOKEN" kid)"
  fi
  jwks=$(curl -sS -m 10 "http://127.0.0.1:$P1/.well-known/jwks.json")
  out "INFO: jwks with oct signer: $jwks"
  expect "the JWKS lists one key" 1 "$(jget "$jwks" 'len(d["keys"])' 2>/dev/null || echo err)"
  expect "the JWKS key is S" "$SKID" "$(jget "$jwks" 'd["keys"][0]["kid"]' 2>/dev/null || echo err)"
  expect "the JWKS has no oct key" 0 "$(jget "$jwks" 'len([k for k in d["keys"] if k["kty"]=="oct"])' 2>/dev/null || echo err)"
  oidc=$(curl -sS -m 10 "http://127.0.0.1:$P1/.well-known/openid-configuration" || true)
  info "openid-configuration id_token_signing_alg_values_supported: $(jget "$oidc" 'd.get("id_token_signing_alg_values_supported")' 2>/dev/null || echo n/a)"
fi
core_failed=$((SPIKE_FAILS - before))

log "S1 revoke: oct entry removed, the EC key signs, GOTRUE_JWT_SECRET inert"
if [[ -n ${TOKEN:-} ]]; then
  INERT=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
  KEYS2="[$(cat "$W/S.jwk")]"
  if gotrue_start gt2 $P2 "GOTRUE_JWT_KEYS=$KEYS2" "GOTRUE_JWT_SECRET=$INERT"; then
    ok "GoTrue boots with the EC key as the only entry and an inert GOTRUE_JWT_SECRET"
    session=$(gt_login $P2 "$EMAIL")
    NEW=$(jget "$session" 'd["access_token"]' 2>/dev/null || true)
    if [[ -n $NEW ]]; then
      expect "a new sign-in is ES256" ES256 "$(hdr "$NEW" alg)"
      expect "the new token carries kid S" "$SKID" "$(hdr "$NEW" kid)"
      expect "GET /user with the ES256 token" 200 "$(gt_user $P2 "$NEW")"
    else
      bad "no sign-in after the legacy secret was revoked: $(printf '%s' "$session" | head -c 300)"
    fi
    expect "HS256 token with kid L is refused after the revoke (design: 403)" 403 "$(gt_user $P2 "$TOKEN")"
    expect "kid-less HS256 token of the legacy secret is refused after the revoke (design: 403)" 403 "$(gt_user $P2 "$LEGACY_TOKEN")"
    info "body of a refused kid-less HS256 token: $(curl -sS -m 10 -H "Authorization: Bearer $LEGACY_TOKEN" "http://127.0.0.1:$P2/user" | head -c 300)"
    # The same token under the old secret and the revoke order of the critique (A1): without the oct entry and with the
    # inert secret, the algorithm list is ES256 only.
  else
    bad "GoTrue does not boot with the EC key as the only entry"
    gotrue_log_tail gt2
  fi
  stop_bg gt2
fi

log "S1 info: an oct entry without alg (critique A1)"
python3 - "$W/L.jwk" >"$W/Lnoalg.jwk" <<'PY'
import json, sys
k = json.load(open(sys.argv[1])); k.pop("alg", None); print(json.dumps(k))
PY
if gotrue_start gt3 $P3 "GOTRUE_JWT_KEYS=[$(cat "$W/Lnoalg.jwk"),$(cat "$W/S.pub")]"; then
  if [[ -n ${LEGACY_TOKEN:-} ]]; then
    info "oct entry without alg: boots; kid-less HS256 /user -> $(gt_user $P3 "$LEGACY_TOKEN"); kid-L HS256 /user -> $(gt_user $P3 "$TOKEN")"
  fi
else
  info "oct entry without alg: GoTrue does not boot"
  gotrue_log_tail gt3
fi
stop_bg gt3

if [[ $core_failed -gt 0 ]]; then
  log "S1 fallback (the oct signer failed): GOTRUE_JWT_KEY_ID=L with GOTRUE_JWT_SECRET only"
  if gotrue_start gt4 $P4 "GOTRUE_JWT_KEY_ID=$LKID"; then
    resp=$(gt_signup $P4 "$(new_email)")
    FT=$(jget "$resp" 'd["access_token"]' 2>/dev/null || true)
    out "FALLBACK: boots; token alg=$(hdr "$FT" alg) kid=$(hdr "$FT" kid); /user=$(gt_user $P4 "$FT"); jwks=$(curl -sS -m 10 "http://127.0.0.1:$P4/.well-known/jwks.json")"
    if [[ $(hdr "$FT" kid) == "$LKID" ]]; then out "FALLBACK-PASS: GOTRUE_JWT_KEY_ID stamps kid L on an HS256 token"; else out "FALLBACK-FAIL: no kid L on the token"; fi
  else
    out "FALLBACK-FAIL: GoTrue does not boot with GOTRUE_JWT_KEY_ID"
    gotrue_log_tail gt4
  fi
fi
spike_finish
