# tests/linux/spikes

Questions about asymmetric JWT signing keys that only the real service binaries can answer (the signing-keys design, section 10.2). Each script brings up a node as `settings-smoke.sh` does (system init, one project, the shared services when it needs them), then starts its own GoTrue or PostgREST from the unpacked artifact with the project's environment plus the overrides the spike tests, and talks to the node's Realtime and Storage through their admin APIs. Nothing in Supavise changes; the answer is about GoTrue, PostgREST, Realtime and Storage at the versions of `internal/versions/versions.yaml`.

| Script | Question |
|---|---|
| `s1-gotrue-oct-signer.sh` | Can GoTrue sign with an `oct` entry of `GOTRUE_JWT_KEYS` (the legacy secret as the in-use key) and stamp `kid`; does its JWKS list only the asymmetric key; do kid-less legacy HS256 tokens verify; after the `oct` entry is removed and `GOTRUE_JWT_SECRET` is inert, do HS256 tokens get 403. With a failure it also measures the fallback `GOTRUE_JWT_KEY_ID`. |
| `s2-postgrest-jwks.sh` | Does PostgREST take a JWKS of an `oct` and an EC key from `@file`, apply the `kid` rules, and reload it on `SIGUSR2` without a failed request in flight and with revoked keys refused (a token it had cached too). |
| `s3-realtime-storage-jwks.sh` | Do Realtime (`jwt_jwks`) and Storage (`jwks`) verify the three kinds of token (oct, EC, RSA) from the tenant, and refuse a revoked key after a tenant update; how long after the update's answer the first refusal comes. |
| `s4-gotrue-hot-reload.sh` | Does `auth serve --config-dir` with signal reloading change the signing key without a restart and without a failed request in a 20 requests per second loop; how long it takes (grace period 1 s and the default), and whether the file watcher alone is enough. |
| `s5-eddsa-reach.sh` | Do PostgREST, Realtime and Storage verify an Ed25519 key, and can GoTrue sign with one. |
| `s6-oauth-id-token.sh` | Does the OAuth server return an `id_token` signed ES256 with a `kid` for the `openid` scope, end to end (register, authorize, consent, PKCE token exchange). |

`lib.sh` holds the helpers; `jwtool/` is a small Go program (standard library only) that makes JWKs, signs and verifies tokens, reads a systemd environment file, starts a program with that environment and overrides, and runs the request loops. The scripts print `PASS:`/`FAIL:` per assertion, `MEASURE: name=value` for a number and `INFO:` for an observation; exit 1 means a spike assertion failed, exit 2 a harness error (the spike could not ask its question). The same lines go to `$LOG_DIR/result-<spike>.txt`.

```
sudo SPIKE=s1 SUPAVISE_BIN=./bin/supavise-linux-amd64 JWTOOL=/tmp/jwtool tests/linux/spikes/s1-gotrue-oct-signer.sh
```

CI: `.github/workflows/sigkeys-spikes.yml` runs every spike on amd64 and arm64 on a push to `ws/sigkeys-spikes` and on `workflow_dispatch`. Like the other scripts of `tests/linux`, these need root, systemd and network access and are not run in development.
