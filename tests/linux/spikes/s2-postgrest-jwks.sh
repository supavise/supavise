#!/usr/bin/env bash
# S2: PostgREST with a mixed JWKS in a file, and a reload without a restart.
#
# PostgREST v16.6 starts with PGRST_JWT_SECRET=@file, the file holding {"keys":[oct kid L, EC kid S]}:
#   - a kid-less HS256 token (the legacy anon/service_role keys) verifies, so does HS256 kid L and ES256 kid S;
#   - an unknown kid is refused (401);
#   - SIGUSR2 after the file is rewritten takes effect without a restart and without a failed request in flight;
#   - a revoked key is refused after the reload, for a token PostgREST had already accepted (its JWT cache must
#     reset) and for a fresh one.
#
#   sudo SPIKE=s2 SUPAVISE_BIN=... JWTOOL=... tests/linux/spikes/s2-postgrest-jwks.sh
SPIKE=s2
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

spike_boot
spike_table
W=$SPIKE_TMP
LKID=$(cat /proc/sys/kernel/random/uuid)
SKID=$(cat /proc/sys/kernel/random/uuid)
NKID=$(cat /proc/sys/kernel/random/uuid)
XKID=$(cat /proc/sys/kernel/random/uuid)
jt genjwk hs256 -kid "$LKID" -secret "$LEGACY_SECRET" >"$W/L.jwk"
jt genjwk es256 -kid "$SKID" >"$W/S.jwk"; jt pub "$W/S.jwk" >"$W/S.pub"
jt genjwk es256 -kid "$NKID" >"$W/N.jwk"; jt pub "$W/N.jwk" >"$W/N.pub"
jt genjwk es256 -kid "$XKID" >"$W/X.jwk"                      # never in a JWKS
PORT=19201
FILE=$W/jwks.json
chmod 0755 "$W"
echo "{\"keys\":[$(cat "$W/L.jwk"),$(cat "$W/S.pub")]}" >"$FILE"
chmod 0644 "$FILE"
CL='{"role":"authenticated","aud":"authenticated","iss":"supabase","sub":"00000000-0000-4000-8000-000000000001"}'
sig() { jt sign "$@" -claims "$CL"; }

log "S2: boot with JWKS [oct kid L, EC kid S] from @file"
if postgrest_start pr1 $PORT "@$FILE"; then
  ok "PostgREST boots with PGRST_JWT_SECRET=@file holding a JWKS of an oct key and an EC key"
else
  bad "PostgREST does not boot with the mixed JWKS"
  tail -n 25 "$LOG_DIR/pr1.log" | sed 's/^/    | /' >&2
  harness "PostgREST did not start; the remaining assertions need it"
fi
T_NOKID=$(sig -secret "$LEGACY_SECRET" -nokid)
T_L=$(sig -jwk "$W/L.jwk")
T_S=$(sig -jwk "$W/S.jwk")
T_X=$(sig -jwk "$W/X.jwk")                                    # right shape, unknown kid
T_XL=$(sig -secret "$LEGACY_SECRET" -kid "$XKID")             # HS256, unknown kid, the legacy secret
T_FORGED=$(sig -jwk "$W/X.jwk" -kid "$SKID")                  # kid S, signed by another key
T_ES_NOKID=$(sig -jwk "$W/S.jwk" -nokid)
expect "kid-less HS256 token (legacy anon/service_role keys)" 200 "$(pg_get $PORT "$T_NOKID")"
expect "HS256 token with kid L" 200 "$(pg_get $PORT "$T_L")"
expect "ES256 token with kid S" 200 "$(pg_get $PORT "$T_S")"
expect "ES256 token with an unknown kid is refused" 401 "$(pg_get $PORT "$T_X")"
expect "HS256 token of the legacy secret with an unknown kid is refused" 401 "$(pg_get $PORT "$T_XL")"
expect "ES256 token with kid S signed by another key is refused" 401 "$(pg_get $PORT "$T_FORGED")"
info "ES256 token without kid (tried against every key): $(pg_get $PORT "$T_ES_NOKID")"
info "401 body for an unknown kid: $(curl -sS -m 10 -H "Authorization: Bearer $T_X" "http://127.0.0.1:$PORT/spike_items?select=id" | head -c 200)"

log "S2: rewrite the file (kid L removed, kid N added, kid S kept), SIGUSR2, requests in flight"
# A request loop on a token whose key stays trusted across the reload (kid S), 50 requests per second.
cat >"$W/loop.json" <<JSON
[{"name":"read-S","method":"GET","url":"http://127.0.0.1:$PORT/spike_items?select=id","headers":{"Authorization":"Bearer $T_S"}},
 {"name":"read-anon","method":"GET","url":"http://127.0.0.1:$PORT/spike_items?select=id"}]
JSON
jt loop -spec "$W/loop.json" -rate 50 -duration 12s >"$W/loop.out" &
LOOP=$!
sleep 4
T_N=$(sig -jwk "$W/N.jwk")
expect "before the reload a token of the new kid N is refused" 401 "$(pg_get $PORT "$T_N")"
echo "{\"keys\":[$(cat "$W/S.pub"),$(cat "$W/N.pub")]}" >"$W/jwks.new"
mv "$W/jwks.new" "$FILE"
chmod 0644 "$FILE"
kill -USR2 "$(bg_pid pr1)"
t0=$(now_ms)
for i in $(seq 1 100); do
  [[ $(pg_get $PORT "$T_N") == 200 ]] && break
  sleep 0.1
done
measure s2_reload_ms_until_new_key_accepted $(($(now_ms) - t0))
expect "after SIGUSR2 a token of the new kid N is accepted" 200 "$(pg_get $PORT "$T_N")"
expect "the process lives (no restart): same pid" yes "$(alive pr1 && echo yes || echo no)"
T_L2=$(sig -jwk "$W/L.jwk")   # a fresh token, never seen by PostgREST
expect "after the reload the revoked oct key L is refused (token seen before the reload)" 401 "$(pg_get $PORT "$T_L")"
expect "after the reload the revoked oct key L is refused (fresh token)" 401 "$(pg_get $PORT "$T_L2")"
expect "after the reload a kid-less HS256 token is refused (no oct key left)" 401 "$(pg_get $PORT "$T_NOKID")"
expect "after the reload kid S still verifies" 200 "$(pg_get $PORT "$T_S")"
wait "$LOOP" || true
cat "$W/loop.out" >&2
cat "$W/loop.out" >>"$SPIKE_RESULT"
failed=$(sed -n 's/^LOOP total=[0-9]* failed=\([0-9]*\)$/\1/p' "$W/loop.out")
total=$(sed -n 's/^LOOP total=\([0-9]*\) failed=.*$/\1/p' "$W/loop.out")
measure s2_loop_total "$total"
measure s2_loop_failed "$failed"
expect "no failed request across the reload (50 req/s)" 0 "${failed:-unknown}"

log "S2 info: the same file reloaded by NOTIFY, and a broken file"
echo "{\"keys\":[$(cat "$W/S.pub")]}" >"$FILE"
sql "notify pgrst, 'reload config'" >/dev/null
sleep 2
info "after NOTIFY 'reload config' with kid N removed: N token -> $(pg_get $PORT "$T_N"), S token -> $(pg_get $PORT "$T_S")"
echo '{"keys": [' >"$FILE"
kill -USR2 "$(bg_pid pr1)"
sleep 2
info "after a broken file and SIGUSR2: alive=$(alive pr1 && echo yes || echo no); S token -> $(pg_get $PORT "$T_S")"
spike_finish
