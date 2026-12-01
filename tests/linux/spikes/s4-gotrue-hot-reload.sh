#!/usr/bin/env bash
# S4: does GoTrue change its signing key on a configuration reload, without a restart and without a failed request?
#
# `auth serve --config-dir DIR` with GOTRUE_RELOADING_SIGNAL_ENABLED=true; DIR/10-jwt.env holds GOTRUE_JWT_KEYS. The
# file goes from state A (oct kid L signs, EC kid S verifies: the legacy key in use, a standby key) to state B
# (EC kid S signs, oct kid L verifies only: after a rotation) and GoTrue gets SIGUSR1:
#   - the new signer is in force (sign-in returns ES256 with kid S), the process is the same;
#   - tokens signed before the rotation (kid L, and kid-less legacy HS256) keep verifying;
#   - a loop of 20 requests per second (GET /user with both old tokens, a password sign-in, /health) records no
#     failed request across the reload.
# Measured too: the time from the signal to the new signer with a grace period of 1 s and with the default (5 s),
# and whether the file watcher alone (no signal) is enough.
#
#   sudo SPIKE=s4 SUPAVISE_BIN=... JWTOOL=... tests/linux/spikes/s4-gotrue-hot-reload.sh
SPIKE=s4
source "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

spike_boot
W=$SPIKE_TMP
CFG=$W/cfg
mkdir -p "$CFG"
LKID=$(cat /proc/sys/kernel/random/uuid)
SKID=$(cat /proc/sys/kernel/random/uuid)
jt genjwk hs256 -kid "$LKID" -secret "$LEGACY_SECRET" >"$W/L.jwk"
python3 - "$W/L.jwk" >"$W/L.ver" <<'PY'
import json, sys
k = json.load(open(sys.argv[1])); k["key_ops"] = ["verify"]; print(json.dumps(k))
PY
jt genjwk es256 -kid "$SKID" >"$W/S.jwk"; jt pub "$W/S.jwk" >"$W/S.pub"
STATE_A="[$(cat "$W/L.jwk"),$(cat "$W/S.pub")]"
STATE_B="[$(cat "$W/S.jwk"),$(cat "$W/L.ver")]"
# write_state JSON: written under a name the loader ignores, then renamed, so a reload never reads half a file.
write_state() { # KEYS_JSON [SECRET]
  { printf "GOTRUE_JWT_KEYS='%s'\n" "$1"; [[ -n ${2:-} ]] && printf "GOTRUE_JWT_SECRET='%s'\n" "$2"; true; } >"$CFG/10-jwt.tmp"
  mv "$CFG/10-jwt.tmp" "$CFG/10-jwt.env"
}
PORT=19401
GT_ARGS=(serve --config-dir "$CFG")

# signer_of PORT EMAIL: "alg kid" of a fresh password sign-in.
signer_of() {
  local r t
  r=$(gt_login "$1" "$2") || true
  t=$(jget "$r" 'd["access_token"]' 2>/dev/null || true)
  if [[ -n $t ]]; then echo "$(hdr "$t" alg) $(hdr "$t" kid)"; else echo "none"; fi
}
# wait_signer PORT EMAIL WANT_ALG SECONDS: prints the elapsed ms until a sign-in has WANT_ALG; 1 on timeout.
wait_signer() {
  local t0 i s
  t0=$(now_ms)
  for ((i = 0; i < $4 * 10; i++)); do
    s=$(signer_of "$1" "$2")
    if [[ $s == "$3 "* ]]; then echo $(($(now_ms) - t0)); return 0; fi
    sleep 0.1
  done
  return 1
}

log "S4 pass 1: signal reload, grace period 1 s, with a 20 req/s loop"
write_state "$STATE_A"
if gotrue_start gt1 $PORT GOTRUE_RELOADING_SIGNAL_ENABLED=true GOTRUE_RELOADING_NOTIFY_ENABLED=false GOTRUE_RELOADING_GRACE_PERIOD_INTERVAL=1s; then
  ok "GoTrue boots with --config-dir and signal reloading"
else
  bad "GoTrue does not boot with --config-dir"
  gotrue_log_tail gt1
  harness "GoTrue did not start"
fi
EMAIL=$(new_email)
resp=$(gt_signup $PORT "$EMAIL")
TA=$(jget "$resp" 'd["access_token"]' 2>/dev/null || true)
[[ -n $TA ]] || harness "sign-up failed: $(printf '%s' "$resp" | head -c 300)"
TLEG=$(jt sign -secret "$LEGACY_SECRET" -nokid -from "$TA")
expect "before: sign-in is signed with" "HS256 $LKID" "$(signer_of $PORT "$EMAIL")"
expect "before: GET /user with the kid-L token" 200 "$(gt_user $PORT "$TA")"
PID0=$(bg_pid gt1)
python3 - "$W/loop.json" "$PORT" "$TA" "$TLEG" "$EMAIL" "$GT_PASSWORD" <<'PY'
import json, sys
out, port, ta, tleg, email, pw = sys.argv[1:]
base = f"http://127.0.0.1:{port}"
json.dump([
    {"name": "user-kidL", "method": "GET", "url": base + "/user", "headers": {"Authorization": "Bearer " + ta}},
    {"name": "user-legacy", "method": "GET", "url": base + "/user", "headers": {"Authorization": "Bearer " + tleg}},
    {"name": "sign-in", "method": "POST", "url": base + "/token?grant_type=password", "headers": {"Content-Type": "application/json"},
     "body": json.dumps({"email": email, "password": pw})},
    {"name": "health", "method": "GET", "url": base + "/health"},
], open(out, "w"))
PY
jt loop -spec "$W/loop.json" -rate 20 -duration 20s >"$W/loop.out" &
LOOP=$!
sleep 6
write_state "$STATE_B"
kill -USR1 "$PID0"
d=$(wait_signer $PORT "$EMAIL" ES256 30) || d=never
measure s4_signal_to_new_signer_ms_grace_1s "$d"
if [[ $d == never ]]; then bad "the new signer is not in force 30 s after SIGUSR1"; else ok "the new signer is in force after SIGUSR1 (${d} ms)"; fi
expect "after: sign-in is signed with" "ES256 $SKID" "$(signer_of $PORT "$EMAIL")"
expect "after: same process (no restart)" "$PID0" "$(bg_pid gt1)"
expect "after: the process is alive" yes "$(alive gt1 && echo yes || echo no)"
expect "after: GET /user with the kid-L token signed before the reload" 200 "$(gt_user $PORT "$TA")"
expect "after: GET /user with the kid-less legacy token" 200 "$(gt_user $PORT "$TLEG")"
jwks=$(curl -sS -m 10 "http://127.0.0.1:$PORT/.well-known/jwks.json")
expect "after: the JWKS lists S only" "$SKID" "$(jget "$jwks" '",".join(k["kid"] for k in d["keys"])' 2>/dev/null || echo err)"
wait "$LOOP" || true
cat "$W/loop.out" >&2
cat "$W/loop.out" >>"$SPIKE_RESULT"
failed=$(sed -n 's/^LOOP total=[0-9]* failed=\([0-9]*\)$/\1/p' "$W/loop.out")
total=$(sed -n 's/^LOOP total=\([0-9]*\) failed=.*$/\1/p' "$W/loop.out")
measure s4_loop_total "$total"
measure s4_loop_failed "$failed"
expect "failed requests in the 20 req/s loop across the reload" 0 "${failed:-unknown}"
grep -i "reload" "$LOG_DIR/gt1.log" | head -5 | sed 's/^/    | /' >&2 || true

log "S4 pass 1b: revoke the legacy secret by reload (the EC key alone, GOTRUE_JWT_SECRET inert), same process"
INERT=$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')
write_state "[$(cat "$W/S.jwk")]" "$INERT"
kill -USR1 "$PID0"
t0=$(now_ms)
for _ in $(seq 1 100); do
  [[ $(gt_user $PORT "$TLEG") == 403 ]] && break
  sleep 0.1
done
measure s4_revoke_signal_to_refusal_ms $(($(now_ms) - t0))
expect "revoke by reload: kid-less HS256 token is refused" 403 "$(gt_user $PORT "$TLEG")"
expect "revoke by reload: HS256 token with kid L is refused" 403 "$(gt_user $PORT "$TA")"
expect "revoke by reload: a new ES256 token is accepted" 200 "$(gt_user $PORT "$(jget "$(gt_login $PORT "$EMAIL")" 'd["access_token"]' 2>/dev/null || echo none)")"
expect "revoke by reload: same process" "$PID0" "$(bg_pid gt1)"
stop_bg gt1
log "S4 pass 2: default grace period, signal"
write_state "$STATE_A"
if gotrue_start gt2 $PORT GOTRUE_RELOADING_SIGNAL_ENABLED=true GOTRUE_RELOADING_NOTIFY_ENABLED=false; then
  expect "pass 2: before, sign-in is signed with" "HS256 $LKID" "$(signer_of $PORT "$EMAIL")"
  write_state "$STATE_B"
  kill -USR1 "$(bg_pid gt2)"
  d=$(wait_signer $PORT "$EMAIL" ES256 40) || d=never
  measure s4_signal_to_new_signer_ms_grace_default "$d"
  info "default grace period: the new signer is in force ${d} ms after the signal"
else
  info "pass 2: GoTrue did not start"
  gotrue_log_tail gt2
fi
stop_bg gt2

log "S4 pass 3: file watcher only (notify on, no signal)"
write_state "$STATE_A"
if gotrue_start gt3 $PORT GOTRUE_RELOADING_NOTIFY_ENABLED=true GOTRUE_RELOADING_GRACE_PERIOD_INTERVAL=1s; then
  expect "pass 3: before, sign-in is signed with" "HS256 $LKID" "$(signer_of $PORT "$EMAIL")"
  write_state "$STATE_B"
  d=$(wait_signer $PORT "$EMAIL" ES256 30) || d=never
  measure s4_filewatch_to_new_signer_ms "$d"
  info "file watcher alone: the new signer is in force ${d} ms after the file changed"
else
  info "pass 3: GoTrue did not start"
  gotrue_log_tail gt3
fi
stop_bg gt3
spike_finish
