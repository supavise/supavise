#!/usr/bin/env node
// Packaging helper for build.sh: node routes-manifest.mjs <routeTree.gen.ts> <routes-manifest.json>
// Writes the pages of the build in the shape of Next's routes-manifest.json ({staticRoutes, dynamicRoutes}),
// which tests/linux/crawl reads (pagesOf in lib.mjs). TanStack Start has no such file in its output; the
// router's generated route tree lists every route's full path (`fullPaths`). A path is written the way the
// crawl's rules (tests/linux/crawl/routes.json) name pages: `$ref` becomes `[ref]` and a trailing splat `$`
// becomes `[[...routeSlug]]`. Pathless layout routes are not in fullPaths. API routes (/api/*, /_serverFn/*)
// are listed too; the crawl drops them.
import { readFileSync, writeFileSync } from 'node:fs'

const [tree, out] = process.argv.slice(2)
if (!tree || !out) {
  console.error('usage: routes-manifest.mjs <routeTree.gen.ts> <routes-manifest.json>')
  process.exit(2)
}

const text = readFileSync(tree, 'utf8')
const start = text.indexOf('fullPaths:')
const end = text.indexOf('fileRoutesByTo:', start)
if (start < 0 || end < 0) {
  console.error(`routes-manifest: no fullPaths in ${tree} (did the router generator change?)`)
  process.exit(1)
}
const paths = [...text.slice(start, end).matchAll(/'([^']+)'/g)].map((m) => m[1])

const pages = new Set()
for (const p of paths) {
  let page = p.replace(/\/\$$/, '/[[...routeSlug]]').replace(/\$([A-Za-z0-9_]+)/g, '[$1]')
  if (page.length > 1) page = page.replace(/\/$/, '')
  pages.add(page)
}
if (pages.size < 100) {
  console.error(`routes-manifest: only ${pages.size} routes in ${tree}; the format of the route tree changed`)
  process.exit(1)
}
const sorted = [...pages].sort()
const manifest = {
  staticRoutes: sorted.filter((p) => !p.includes('[')).map((page) => ({ page })),
  dynamicRoutes: sorted.filter((p) => p.includes('[')).map((page) => ({ page })),
}
writeFileSync(out, JSON.stringify(manifest, null, 1) + '\n')
console.log(`routes-manifest: ${sorted.length} pages`)
