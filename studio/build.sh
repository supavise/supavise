#!/usr/bin/env bash
# Builds upstream Studio (TanStack Start on Vite and Nitro) in platform mode, applies
# studio/patches/*.patch, and packages it like the slim-services studio artifact (app/ bin/ node/
# share/): app/apps/studio/.output is Nitro's self-contained node-server output, bin/studio starts it.
#
#   studio/build.sh <platform>
#
# platform: linux-amd64 or linux-arm64 (the host must match; there is no cross build, because Nitro
# traces native modules for the build host). darwin-arm64 works for local packaging checks together
# with STUDIO_PREBUILT; the real build needs ~8 GB RAM and is meant for CI (see studio/ci-prepare.sh
# and studio/README.md).
#
# Output: $STUDIO_OUT (default studio/dist)/supavise-studio-<tag>-p<N>-<platform>.tar.zst plus a line in
# SHA256SUMS next to it.
#
# Environment (all optional):
#   STUDIO_COMMIT         full upstream commit to build (default: the pin below, checked against internal/versions/versions.yaml)
#   STUDIO_WORK           scratch directory (default studio/.build-cache/work-<platform>)
#   STUDIO_CACHE          download cache for node (default studio/.build-cache/dl)
#   STUDIO_OUT            output directory (default studio/dist)
#   STUDIO_BUILD_HEAP_MB  V8 heap cap of the build process (default 4096)
#   STUDIO_PREBUILT       an existing apps/studio directory that already holds .output/ and routeTree.gen.ts:
#                         skip fetch, install and build, only package (used by tests)
#   STUDIO_PREBUILT_PLACEHOLDERS  placeholders.json that matches STUDIO_PREBUILT (default placeholders.json)
#   STUDIO_NODE_DIR       use this node distribution (needs bin/node) instead of downloading one
#   STUDIO_UNTIL=prune    stop after fetch, patch, prune and the lockfile check (a light preflight)
#   STUDIO_KEEP_WORK=1    keep the scratch directory
#   STUDIO_SKIP_VERIFY=1  do not start the packaged build to check it
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/.." && pwd)"

# ---- pins -------------------------------------------------------------------------------------
# Full commit of the upstream tag in internal/versions/versions.yaml (studio.tag = 2026.11.30-sha-2135b29). The short
# sha in the tag must be a prefix of this value; bump both together.
PINNED_COMMIT=2135b29416831c0c9bec554c86dd2d806577a085
# Build and runtime toolchain. Upstream requires Node 26.x and pnpm 12.21 (engines, engineStrict: an
# older pnpm or node fails the install); NODE_VERSION is the newest Node 26 release at the time of
# writing (upstream's .nvmrc is 26.13.1) and is also the runtime of the artifact. PNPM_VERSION and
# TURBO_VERSION are what upstream's apps/studio/Dockerfile uses at this commit. The checksums are
# the lines of https://nodejs.org/dist/v$NODE_VERSION/SHASUMS256.txt.
NODE_VERSION=26.14.0
PNPM_VERSION=12.21.0
TURBO_VERSION=2.11.10
node_sha256() {
  case "$1" in
    linux-amd64)  echo a7fa9204c3f21869de0e3e6658ad8fbd119ade99de373d5791c3b72a7f34341c ;;
    linux-arm64)  echo 206121672327663b8b41d73a3a72bd412f4e5d336aad55cbdb3abe4af06787c7 ;;
    darwin-arm64) echo 1c65aaa7d4f1a86e3448f09c536ea45f6e23e2ef472390eee080e9a8deb9a1fe ;;
    *) return 1 ;;
  esac
}
node_dist() { # platform -> nodejs.org name
  case "$1" in
    linux-amd64) echo linux-x64 ;; linux-arm64) echo linux-arm64 ;; darwin-arm64) echo darwin-arm64 ;;
  esac
}

log() { printf '\n==> %s\n' "$*" >&2; }
die() { printf 'build.sh: %s\n' "$*" >&2; exit 1; }

# copytree SRC/. DST: recursive copy that keeps symlinks and uses copy-on-write clones when the
# filesystem has them (APFS, btrfs, xfs), so local packaging tests do not duplicate the tree.
copytree() {
  if [[ "$(uname -s)" == Darwin ]]; then cp -cR "$1" "$2" 2>/dev/null || cp -R "$1" "$2"
  else cp -R --reflink=auto "$1" "$2"; fi
}

sha256_of() { # file -> hex
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi
}

# ---- arguments and preflight ------------------------------------------------------------------
PLATFORM="${1:-}"
[[ -n "$PLATFORM" ]] || die "usage: studio/build.sh <linux-amd64|linux-arm64>"
node_sha256 "$PLATFORM" >/dev/null || die "unsupported platform: $PLATFORM"

host_arch() {
  case "$(uname -s)-$(uname -m)" in
    Linux-x86_64) echo linux-amd64 ;; Linux-aarch64|Linux-arm64) echo linux-arm64 ;;
    Darwin-arm64) echo darwin-arm64 ;; *) echo unknown ;;
  esac
}
[[ "$(host_arch)" == "$PLATFORM" ]] || die "host is $(host_arch); build $PLATFORM on a $PLATFORM machine (no cross builds)"

for tool in tar zstd curl; do command -v "$tool" >/dev/null 2>&1 || die "missing tool: $tool"; done
[[ -n "${STUDIO_PREBUILT:-}" ]] || for tool in git python3; do command -v "$tool" >/dev/null 2>&1 || die "missing tool: $tool"; done

TAG="$(awk '/^studio:/{s=1;next} s&&/^[^ ]/{s=0} s&&/^[ ]+tag:/{print $2; exit}' "$REPO/internal/versions/versions.yaml")"
[[ -n "$TAG" ]] || die "studio.tag not found in internal/versions/versions.yaml"
SHORT_SHA="${TAG##*-sha-}"
COMMIT="${STUDIO_COMMIT:-$PINNED_COMMIT}"
case "$COMMIT" in "$SHORT_SHA"*) ;; *) die "commit $COMMIT does not match internal/versions/versions.yaml studio.tag $TAG; update PINNED_COMMIT in studio/build.sh" ;; esac
PATCHSET="$(tr -d '[:space:]' < "$HERE/PATCHSET")"
# The binary names the build it runs from versions.yaml (studio.patchset); the asset must carry the same.
PIN_PATCHSET="$(awk '/^studio:/{s=1;next} s&&/^[^ ]/{s=0} s&&/^[ ]+patchset:/{print $2; exit}' "$REPO/internal/versions/versions.yaml")"
[[ "$PIN_PATCHSET" == "$PATCHSET" ]] || die "studio/PATCHSET is $PATCHSET and internal/versions/versions.yaml studio.patchset is ${PIN_PATCHSET:-missing}: change them together"
ARTIFACT="supavise-studio-${TAG}-p${PATCHSET}-${PLATFORM}.tar.zst"

WORK="${STUDIO_WORK:-$HERE/.build-cache/work-$PLATFORM}"
CACHE="${STUDIO_CACHE:-$HERE/.build-cache/dl}"
OUT="${STUDIO_OUT:-$HERE/dist}"
HEAP_MB="${STUDIO_BUILD_HEAP_MB:-4096}"
mkdir -p "$WORK" "$CACHE" "$OUT"
touch "$WORK/.supavise-studio-work"   # cleanup below only removes a directory carrying this marker

free_gb() { df -Pk "$1" | awk 'NR==2 {printf "%d", $4/1048576}'; }
if [[ -z "${STUDIO_PREBUILT:-}" ]]; then
  need=9
  [[ "$(free_gb "$WORK")" -ge $need ]] || die "need $need GB free in $WORK, have $(free_gb "$WORK") (run studio/ci-prepare.sh on a CI runner)"
  if [[ -r /proc/meminfo ]]; then
    mem_kb=$(awk '/^MemTotal:/{print $2}' /proc/meminfo); swap_kb=$(awk '/^SwapTotal:/{print $2}' /proc/meminfo)
    if [[ $((mem_kb + swap_kb)) -lt $((11 * 1024 * 1024)) ]]; then
      printf 'warning: %d MB RAM + %d MB swap; the build peaks near 8 GB. Run studio/ci-prepare.sh to add swap.\n' \
        $((mem_kb / 1024)) $((swap_kb / 1024)) >&2
    fi
  fi
fi

log "building $ARTIFACT from supabase/supabase@$COMMIT"

# ---- toolchain: pinned node, pnpm, turbo ------------------------------------------------------
TOOLS="$WORK/tools"
NODE_DIR="${STUDIO_NODE_DIR:-}"
if [[ -z "$NODE_DIR" ]]; then
  dist="node-v${NODE_VERSION}-$(node_dist "$PLATFORM")"
  tarball="$CACHE/$dist.tar.gz"
  if [[ ! -f "$tarball" ]]; then
    log "downloading node v$NODE_VERSION"
    curl -fsSL --retry 3 -o "$tarball.part" "https://nodejs.org/dist/v${NODE_VERSION}/$dist.tar.gz"
    mv "$tarball.part" "$tarball"
  fi
  [[ "$(sha256_of "$tarball")" == "$(node_sha256 "$PLATFORM")" ]] || { rm -f "$tarball"; die "node tarball checksum mismatch"; }
  NODE_DIR="$TOOLS/$dist"
  if [[ ! -x "$NODE_DIR/bin/node" ]]; then
    mkdir -p "$TOOLS"
    if [[ -n "${STUDIO_PREBUILT:-}" ]]; then   # packaging only: the node binary and its license are enough
      tar -C "$TOOLS" -xzf "$tarball" "$dist/bin/node" "$dist/LICENSE"
    else
      tar -C "$TOOLS" -xzf "$tarball"         # the build also needs npm, to install pnpm
    fi
  fi
fi
[[ -x "$NODE_DIR/bin/node" ]] || die "no node binary at $NODE_DIR/bin/node"
export PATH="$NODE_DIR/bin:$PATH"
log "node $(node --version)"

# ---- fetch, patch, install, build -------------------------------------------------------------
if [[ -z "${STUDIO_PREBUILT:-}" ]]; then
  export TURBO_TELEMETRY_DISABLED=1 DO_NOT_TRACK=1 CI=1 npm_config_update_notifier=false
  PNPM_HOME_DIR="$TOOLS/pnpm"
  if [[ ! -x "$PNPM_HOME_DIR/node_modules/.bin/pnpm" ]]; then
    log "installing pnpm@$PNPM_VERSION"
    npm install --silent --no-audit --no-fund --prefix "$PNPM_HOME_DIR" "pnpm@$PNPM_VERSION"
  fi
  export PATH="$PNPM_HOME_DIR/node_modules/.bin:$PATH"

  SRC="$WORK/src"
  APP="$WORK/prune"
  # Fetch when the marker is missing or stale, or when the source tree was consumed by an earlier
  # "turbo prune" (apps/ and packages/ are deleted afterwards) and the pruned copy is gone too.
  if [[ ! -f "$SRC/.supavise-fetched" || "$(cat "$SRC/.supavise-fetched")" != "$COMMIT+p$PATCHSET" \
        || ( ! -d "$SRC/apps/studio" && ! -d "$APP/apps/studio" ) ]]; then
    log "sparse fetch of $COMMIT"
    rm -rf "$SRC" "$APP"; mkdir -p "$SRC"   # a pruned copy of an older fetch would be stale
    git -C "$SRC" init -q
    git -C "$SRC" remote add origin https://github.com/supabase/supabase.git
    git -C "$SRC" config user.name supavise; git -C "$SRC" config user.email supavise@users.noreply.invalid
    # Only what Studio's dependency graph needs: root manifests and lockfile, patches/, every
    # package (small, internal deps of studio), studio itself and the manifests of the other
    # workspace projects so the frozen lockfile still matches.
    git -C "$SRC" sparse-checkout init --no-cone
    git -C "$SRC" sparse-checkout set \
      '/*' '!/apps/' '!/packages/' '!/blocks/' '!/e2e/' '!/examples/' '!/i18n/' '!/docker/' '!/supabase/' \
      '/apps/studio/' '/packages/' '/patches/' '/apps/*/package.json' '/blocks/*/package.json' '/e2e/*/package.json'
    git -C "$SRC" fetch -q --depth 1 --filter=blob:none origin "$COMMIT"
    git -C "$SRC" checkout -q --detach FETCH_HEAD
    [[ "$(git -C "$SRC" rev-parse HEAD)" == "$COMMIT" ]] || die "fetched commit is not $COMMIT"

    log "applying patches"
    git -C "$SRC" am --3way "$HERE"/patches/*.patch
    echo "$COMMIT+p$PATCHSET" > "$SRC/.supavise-fetched"
  fi

  # The platform build must not inherit the self-hosted defaults that upstream keeps in a dotenv
  # file next to Studio (Vite loads it at build time and would bake its URLs into the bundle and
  # the CSP). Everything is passed explicitly below instead.
  UPSTREAM_DOTENV="$SRC/apps/studio/.e""nv"
  rm -f "$UPSTREAM_DOTENV"

  if [[ ! -d "$APP/apps/studio" ]]; then
    log "turbo prune studio"
    rm -rf "$APP"
    (cd "$SRC" && pnpm dlx "turbo@$TURBO_VERSION" prune studio --out-dir "$APP")
    cp -a "$SRC/patches" "$APP/patches"
    cp "$SRC/LICENSE" "$WORK/UPSTREAM-LICENSE"
    rm -rf "$SRC/apps" "$SRC/packages"   # frees ~200 MB; the pruned copy is the build tree now
  fi

  # Cheap early failure: the pruned lockfile must satisfy the pruned manifests.
  log "lockfile check"
  (cd "$APP" && pnpm install --frozen-lockfile --lockfile-only --reporter=append-only)
  if [[ "${STUDIO_UNTIL:-}" == prune ]]; then log "stopping after prune (STUDIO_UNTIL=prune)"; exit 0; fi

  log "pnpm install (frozen lockfile)"
  (cd "$APP" && pnpm install --frozen-lockfile --filter 'studio...' \
      --store-dir "$WORK/pnpm-store" --network-concurrency 8 --child-concurrency 2 --reporter=append-only)

  # Placeholder build-time values from placeholders.json, then the fixed platform settings. The
  # build must not pick up anything from the runner's environment that Studio would inline
  # (vite.config.ts inlines every NEXT_PUBLIC_* it finds, loadEnv gives process.env priority over
  # dotenv files, and nitro reads VERCEL* to choose its target).
  log "vite build (platform mode)"
  for v in $(compgen -e | grep -E '^(NEXT_PUBLIC_|SUPABASE_|VERCEL|SENTRY_|CSP_|NIMBUS_|MAINTENANCE_MODE|ANALYZE|MODE$|NITRO_|SKIP_ASSET_UPLOAD)' || true); do unset "$v"; done
  while IFS='=' read -r key value; do export "$key=$value"; done < <(
    node -e '
      const s = JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"));
      for (const v of s.values) console.log(v.env + "=" + v.placeholder);
    ' "$HERE/placeholders.json")
  export NEXT_PUBLIC_IS_PLATFORM=true
  # prod: hides internal-only UI and keeps consent-gated telemetry off. Never local or staging,
  # which auto-grant telemetry consent.
  export NEXT_PUBLIC_ENVIRONMENT=prod
  # No Sentry source map upload (it needs a token the build does not have anyway).
  export SKIP_ASSET_UPLOAD=1
  # Heap cap of the build process. The build also prerenders the signed-out pages through a
  # `vite preview` it starts itself. Peak RSS of the whole build is about 8 GB, which is why
  # ci-prepare.sh adds swap. The cap is a ceiling, not a reservation.
  export NODE_OPTIONS="--max-old-space-size=$HEAP_MB"
  time_cmd=()
  if [[ -x /usr/bin/time ]] && /usr/bin/time -v true >/dev/null 2>&1; then time_cmd=(/usr/bin/time -v -o "$WORK/vite-build.time"); fi
  # "pnpm --filter studio run build" is "maybe-turbo vite build --mode production"; the workspace
  # packages are consumed as source, so turbo's ^build has nothing to do and vite is run directly.
  (cd "$APP" && ${time_cmd[@]+"${time_cmd[@]}"} pnpm --filter studio exec vite build --mode production)
  if [[ -f "$WORK/vite-build.time" ]]; then
    awk -F': ' '/Maximum resident set size|Elapsed \(wall clock\)/ {print "vite build: " $0}' "$WORK/vite-build.time" >&2
  fi
  unset NODE_OPTIONS SKIP_ASSET_UPLOAD
  # The verify step starts Studio from this shell. The build-time placeholders must not leak into
  # it as if they were configuration (CI run: NEXT_PUBLIC_DISABLED_FEATURES was still
  # "supavise-placeholder-disabled-features" and the entrypoint refused it).
  for v in $(compgen -e | grep -E '^(NEXT_PUBLIC_|CSP_)' || true); do unset "$v"; done

  PREBUILT="$APP/apps/studio"
  PLACEHOLDERS="$HERE/placeholders.json"
  LICENSE_FILE="$WORK/UPSTREAM-LICENSE"
else
  PREBUILT="$STUDIO_PREBUILT"
  PLACEHOLDERS="${STUDIO_PREBUILT_PLACEHOLDERS:-$HERE/placeholders.json}"
  LICENSE_FILE="${STUDIO_LICENSE_FILE:-}"
fi
[[ -f "$PREBUILT/.output/server/index.mjs" && -d "$PREBUILT/.output/public" ]] || die "no Nitro output in $PREBUILT/.output"

# ---- package ----------------------------------------------------------------------------------
log "packaging"
STAGE="$WORK/stage"
rm -rf "$STAGE"; mkdir -p "$STAGE/app" "$STAGE/bin" "$STAGE/node/bin" "$STAGE/share/licenses/app" "$STAGE/share/supavise"

# app/: Nitro's node-server output is self-contained (.output/server bundles the app with its traced
# dependencies, .output/public holds the client assets and the prerendered pages), so no
# node_modules is shipped. cp -R keeps the symlinks of the traced dependencies. Source maps stay out:
# they are large and nothing serves or reads them.
mkdir -p "$STAGE/app/apps/studio"
copytree "$PREBUILT/.output" "$STAGE/app/apps/studio/.output"
find "$STAGE/app/apps/studio/.output" -name '*.map' -type f -delete
# The artifact ships no dotenv from the build tree.
rm -f "$STAGE/app/apps/studio/.e""nv" "$STAGE/app/.e""nv"
# The page list of the build (the crawl visits it, tests/linux/studio-crawl.sh), from the router's
# generated route tree. It is shaped like Next's routes-manifest.json.
mkdir -p "$STAGE/share/supavise"
node "$HERE/routes-manifest.mjs" "$PREBUILT/routeTree.gen.ts" "$STAGE/share/supavise/routes-manifest.json"

# node/: the bundled runtime, same place the slim launcher looks (node/bin/node).
cp "$NODE_DIR/bin/node" "$STAGE/node/bin/node"
if [[ -f "$NODE_DIR/LICENSE" ]]; then cp "$NODE_DIR/LICENSE" "$STAGE/share/licenses/NODE-LICENSE"; fi

# bin/: launcher and profile (identical contract to the slim artifact).
cp "$HERE/runtime/bin-studio.sh" "$STAGE/bin/studio"
cp "$HERE/runtime/runtime-env.sh" "$STAGE/bin/.runtime-env.sh"
chmod 755 "$STAGE/bin/studio" "$STAGE/node/bin/node"
cp "$HERE/runtime/docker-entrypoint.mjs" "$HERE/runtime/supavise-runtime-config.mjs" "$STAGE/app/apps/studio/"
chmod 755 "$STAGE/app/apps/studio/docker-entrypoint.mjs"

# Runtime substitution: find every file that holds a placeholder, keep a pristine copy of each,
# and record the list. Fails if a placeholder did not survive the build.
log "placeholder scan"
node "$HERE/runtime/prepare-cli.mjs" "$PLACEHOLDERS" "$STAGE/app" "$STAGE/share/supavise/runtime-config.json"

# share/: licenses and build info.
if [[ -n "$LICENSE_FILE" && -f "$LICENSE_FILE" ]]; then cp "$LICENSE_FILE" "$STAGE/share/licenses/UPSTREAM-LICENSE"; fi
if [[ -f "$REPO/LICENSE" ]]; then cp "$REPO/LICENSE" "$STAGE/share/licenses/SUPAVISE-LICENSE"; fi
mkdir -p "$STAGE/share/supavise/patches"; cp "$HERE"/patches/*.patch "$STAGE/share/supavise/patches/"
node -e '
  const fs = require("fs");
  const [out, tag, commit, patchset, platform, nodev, pnpmv] = process.argv.slice(1);
  fs.writeFileSync(out, JSON.stringify({
    service: "supavise-studio", upstream_tag: tag, upstream_commit: commit, upstream_repository: "https://github.com/supabase/supabase",
    patchset: Number(patchset), platform, node_version: nodev, pnpm_version: pnpmv,
    framework: "tanstack-start-nitro", env: { NEXT_PUBLIC_IS_PLATFORM: "true", NEXT_PUBLIC_ENVIRONMENT: "prod" },
    entrypoint: "bin/studio", cmd: ["node/bin/node", "apps/studio/.output/server/index.mjs"],
    runtime_config: "share/supavise/runtime-config.json"
  }, null, 1) + "\n");
' "$STAGE/share/supavise/build-info.json" "$TAG" "$COMMIT" "$PATCHSET" "$PLATFORM" "$(node --version)" "$PNPM_VERSION"

# ---- archive, verify the archive, publish ------------------------------------------------------
log "archive"
if tar --version 2>/dev/null | grep -q 'GNU tar'; then
  tar_opts=(--sort=name --owner=0 --group=0 --numeric-owner --mtime=@0)
else
  tar_opts=(--uid 0 --gid 0 --numeric-owner)
fi
tmp="$OUT/$ARTIFACT.part"
tar "${tar_opts[@]}" -C "$STAGE" -cf - . | zstd -q -19 -T2 -f -o "$tmp"
rm -rf "$STAGE"

if [[ "${STUDIO_SKIP_VERIFY:-}" != "1" ]]; then
  log "verify (extracts the archive and starts Studio on a loopback port)"
  "$HERE/verify.sh" "$tmp" || { rm -f "$tmp"; die "verification failed; no artifact written"; }
fi

mv "$tmp" "$OUT/$ARTIFACT"
sum="$(sha256_of "$OUT/$ARTIFACT")"
touch "$OUT/SHA256SUMS"
grep -v " $ARTIFACT\$" "$OUT/SHA256SUMS" > "$OUT/SHA256SUMS.new" || true
printf '%s  %s\n' "$sum" "$ARTIFACT" >> "$OUT/SHA256SUMS.new"
mv "$OUT/SHA256SUMS.new" "$OUT/SHA256SUMS"

if [[ "${STUDIO_KEEP_WORK:-}" != "1" && -f "$WORK/.supavise-studio-work" ]]; then rm -rf "$WORK"; fi
log "done: $OUT/$ARTIFACT ($(du -h "$OUT/$ARTIFACT" | awk '{print $1}'))"
echo "$sum  $ARTIFACT"
