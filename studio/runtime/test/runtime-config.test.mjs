import assert from 'node:assert/strict'
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync, existsSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'

import {
  TEMPLATE_SUFFIX,
  allPlaceholderStrings,
  apply,
  applyRuntimeConfig,
  makeRewriter,
  prepare,
  readPlaceholders,
  resolveValues,
} from '../supavise-runtime-config.mjs'

const placeholdersPath = fileURLToPath(new URL('../../placeholders.json', import.meta.url))
const spec = readPlaceholders(placeholdersPath)
const ph = Object.fromEntries(spec.values.map((v) => [v.env, v]))

const goodEnv = {
  NEXT_PUBLIC_API_URL: 'https://api.example.com',
  NEXT_PUBLIC_GOTRUE_URL: 'https://api.example.com/auth/v1/',
  NEXT_PUBLIC_SITE_URL: 'https://studio.example.com',
}

// A tree that looks like the Next output: a client chunk, a server chunk, prerendered HTML,
// the routes manifest with the CSP, and a file without placeholders.
function makeApp() {
  const root = mkdtempSync(join(tmpdir(), 'supavise-studio-test-'))
  const app = join(root, 'app')
  mkdirSync(join(app, 'apps/studio/.output/public/assets'), { recursive: true })
  mkdirSync(join(app, 'apps/studio/.output/public/sign-in-pages'), { recursive: true })
  const csp =
    `connect-src 'self' ${ph.NEXT_PUBLIC_API_URL.origin} ${ph.NEXT_PUBLIC_GOTRUE_URL.origin} ` +
    `https://${ph.CSP_EXTRA_PROJECT_HOSTS.placeholder} wss://${ph.CSP_EXTRA_PROJECT_HOSTS.placeholder}; ` +
    `img-src 'self' https://${ph.CSP_EXTRA_PROJECT_HOSTS.placeholder};`
  writeFileSync(
    join(app, 'apps/studio/.output/public/assets/a.js'),
    `let API_URL="${ph.NEXT_PUBLIC_API_URL.placeholder}",G="${ph.NEXT_PUBLIC_GOTRUE_URL.placeholder}",` +
      `S=\`${ph.NEXT_PUBLIC_SITE_URL.placeholder}/x\`,K="${ph.NEXT_PUBLIC_HCAPTCHA_SITE_KEY.placeholder}",` +
      `D="${ph.NEXT_PUBLIC_DISABLED_FEATURES.placeholder}".split(","),` +
      `M="${ph.NEXT_PUBLIC_MCP_URL.placeholder}",` +
      `C="${ph.NEXT_PUBLIC_CONFIGCAT_PROXY_URL.placeholder}",` +
      `GA="${ph.NEXT_PUBLIC_GITHUB_INTEGRATION_APP_NAME.placeholder}",GC="${ph.NEXT_PUBLIC_GITHUB_INTEGRATION_CLIENT_ID.placeholder}";`
  )
  writeFileSync(
    join(app, 'apps/studio/.output/public/sign-in-pages/sign-in.html'),
    `<script>{"api":"${ph.NEXT_PUBLIC_API_URL.placeholder}"}</script>`
  )
  writeFileSync(
    join(app, 'apps/studio/.output/routes-manifest.json'),
    JSON.stringify({ headers: [{ key: 'Content-Security-Policy', value: csp }] })
  )
  writeFileSync(join(app, 'apps/studio/.output/BUILD_ID'), 'abc')
  return { root, app }
}

function packaged() {
  const { root, app } = makeApp()
  const files = prepare(app, spec)
  mkdirSync(join(root, 'share/supavise'), { recursive: true })
  writeFileSync(
    join(root, 'share/supavise/runtime-config.json'),
    JSON.stringify({ version: 1, values: spec.values, files })
  )
  return { root, app, files }
}

test('placeholders file is well formed', () => {
  assert.ok(allPlaceholderStrings(spec).length >= 9)
  for (const v of spec.values) {
    if (v.origin) assert.ok(v.placeholder.startsWith(v.origin), v.env)
  }
})

test('prepare lists only files with placeholders and writes templates', () => {
  const { root, app, files } = packaged()
  try {
    assert.deepEqual(files, [
      'apps/studio/.output/public/assets/a.js',
      'apps/studio/.output/public/sign-in-pages/sign-in.html',
      'apps/studio/.output/routes-manifest.json',
    ])
    for (const f of files) assert.ok(existsSync(join(app, f + TEMPLATE_SUFFIX)), f)
    assert.ok(!existsSync(join(app, 'apps/studio/.output/BUILD_ID' + TEMPLATE_SUFFIX)))
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('prepare fails when a placeholder did not survive the build', () => {
  const { root, app } = makeApp()
  try {
    writeFileSync(
      join(app, 'apps/studio/.output/public/assets/a.js'),
      `let K="${ph.NEXT_PUBLIC_API_URL.placeholder}";`
    )
    assert.throws(() => prepare(app, spec), /placeholder not found/)
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('apply substitutes values, origins and CSP hosts', () => {
  const { root, app } = packaged()
  try {
    applyRuntimeConfig(root, {
      ...goodEnv,
      NEXT_PUBLIC_HCAPTCHA_SITE_KEY: 'abc-123',
      NEXT_PUBLIC_MCP_URL: 'https://api.example.com/mcp/',
      NEXT_PUBLIC_CONFIGCAT_PROXY_URL: 'https://api.example.com',
      CSP_EXTRA_PROJECT_HOSTS: '*.api.example.com, db.example.net:8443',
      NEXT_PUBLIC_GITHUB_INTEGRATION_APP_NAME: 'supavise-example',
      NEXT_PUBLIC_GITHUB_INTEGRATION_CLIENT_ID: 'Iv1.abc123',
    })
    const js = readFileSync(join(app, 'apps/studio/.output/public/assets/a.js'), 'utf8')
    assert.match(js, /GA="supavise-example",GC="Iv1\.abc123"/)
    assert.match(js, /API_URL="https:\/\/api\.example\.com\/platform"/)
    assert.match(js, /G="https:\/\/api\.example\.com\/auth\/v1"/)
    assert.match(js, /`https:\/\/studio\.example\.com\/x`/)
    assert.match(js, /K="abc-123"/)
    assert.match(js, /D="dashboard_auth:sign_up,/)
    assert.match(js, /M="https:\/\/api\.example\.com\/mcp"/)
    assert.match(js, /C="https:\/\/api\.example\.com",/)
    const manifest = JSON.parse(readFileSync(join(app, 'apps/studio/.output/routes-manifest.json'), 'utf8'))
    const csp = manifest.headers[0].value
    assert.ok(csp.includes("connect-src 'self' https://api.example.com https://api.example.com "))
    assert.ok(
      csp.includes('https://*.api.example.com https://db.example.net:8443 wss://*.api.example.com wss://db.example.net:8443;')
    )
    assert.ok(csp.includes("img-src 'self' https://*.api.example.com https://db.example.net:8443;"))
    const html = readFileSync(join(app, 'apps/studio/.output/public/sign-in-pages/sign-in.html'), 'utf8')
    assert.equal(html, '<script>{"api":"https://api.example.com/platform"}</script>')
    for (const f of [js, csp, html]) {
      for (const s of allPlaceholderStrings(spec)) assert.ok(!f.includes(s), s)
    }
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('a plain-http node also allows its project hosts over http and ws', () => {
  const { root, app } = packaged()
  try {
    applyRuntimeConfig(root, {
      NEXT_PUBLIC_API_URL: 'http://api.example.test',
      NEXT_PUBLIC_GOTRUE_URL: 'http://api.example.test/auth/v1',
      NEXT_PUBLIC_SITE_URL: 'http://studio.example.test',
      CSP_EXTRA_PROJECT_HOSTS: '*.api.example.test',
    })
    const manifest = JSON.parse(readFileSync(join(app, 'apps/studio/.output/routes-manifest.json'), 'utf8'))
    const csp = manifest.headers[0].value
    assert.ok(csp.includes("connect-src 'self' http://api.example.test http://api.example.test "))
    assert.ok(
      csp.includes('https://*.api.example.test http://*.api.example.test wss://*.api.example.test ws://*.api.example.test;'),
      csp
    )
    assert.ok(csp.includes("img-src 'self' https://*.api.example.test http://*.api.example.test;"), csp)
    for (const s of allPlaceholderStrings(spec)) assert.ok(!csp.includes(s), s)
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('the scheme of the project hosts decides, when the unit names it', () => {
  const csp = (env) => {
    const { root, app } = packaged()
    try {
      applyRuntimeConfig(root, { ...goodEnv, CSP_EXTRA_PROJECT_HOSTS: '*.api.example.com', ...env })
      return JSON.parse(readFileSync(join(app, 'apps/studio/.output/routes-manifest.json'), 'utf8')).headers[0].value
    } finally {
      rmSync(root, { recursive: true })
    }
  }
  // An https API URL in front of http project hosts (tls.mode=off behind a terminator).
  assert.ok(csp({ NIMBUS_PROD_PROJECTS_URL: 'http://*.api.example.com' }).includes('http://*.api.example.com'))
  // And the other way round.
  const strict = csp({ NEXT_PUBLIC_API_URL: 'http://api.example.com', NIMBUS_PROD_PROJECTS_URL: 'https://*.api.example.com' })
  assert.ok(!strict.includes('http://*.api.example.com') && !strict.includes('ws://*.api.example.com'), strict)
})

test('an https node does not allow its project hosts over http or ws', () => {
  const { root, app } = packaged()
  try {
    applyRuntimeConfig(root, { ...goodEnv, CSP_EXTRA_PROJECT_HOSTS: '*.api.example.com' })
    const manifest = JSON.parse(readFileSync(join(app, 'apps/studio/.output/routes-manifest.json'), 'utf8'))
    const csp = manifest.headers[0].value
    assert.ok(!/(^|[ ;])(http|ws):\/\//.test(csp), csp)
    assert.ok(csp.includes('https://*.api.example.com wss://*.api.example.com;'), csp)
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('empty optional values: no captcha, default feature list, no extra CSP hosts', () => {
  const { root, app } = packaged()
  try {
    applyRuntimeConfig(root, goodEnv)
    const js = readFileSync(join(app, 'apps/studio/.output/public/assets/a.js'), 'utf8')
    assert.match(js, /K="",/)
    assert.match(js, /D="dashboard_auth:sign_up,dashboard_auth:sign_in_with_github/)
    // an install that does not set the MCP URL (an older unit) keeps the value Studio always had
    assert.match(js, /M="http:\/\/localhost:8080\/mcp"/)
    // no flag document configured: the client gets an empty URL and Studio reads every flag as off
    assert.match(js, /C="",/)
    // a server without a GitHub App still gives Studio a name and a client id, because Studio reads an
    // empty one as "use Supabase's own App"
    assert.match(js, /GA="supavise-github-app-not-configured",GC="supavise-github-client-not-configured"/)
    const csp = JSON.parse(readFileSync(join(app, 'apps/studio/.output/routes-manifest.json'), 'utf8'))
      .headers[0].value
    assert.ok(!csp.includes('placeholder'))
    assert.ok(!csp.includes('undefined'))
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('an optional value set to the empty string wins over its default', () => {
  const { root, app } = packaged()
  try {
    applyRuntimeConfig(root, { ...goodEnv, NEXT_PUBLIC_DISABLED_FEATURES: '' })
    const js = readFileSync(join(app, 'apps/studio/.output/public/assets/a.js'), 'utf8')
    assert.match(js, /D="".split/)
    assert.ok(!js.includes('dashboard_auth:sign_up'))
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('apply is idempotent and picks up new values on the next start', () => {
  const { root, app } = packaged()
  try {
    const target = join(app, 'apps/studio/.output/public/assets/a.js')
    applyRuntimeConfig(root, goodEnv)
    const first = readFileSync(target, 'utf8')
    applyRuntimeConfig(root, goodEnv)
    assert.equal(readFileSync(target, 'utf8'), first)
    applyRuntimeConfig(root, { ...goodEnv, NEXT_PUBLIC_API_URL: 'https://other.example.org/platform' })
    assert.match(readFileSync(target, 'utf8'), /API_URL="https:\/\/other\.example\.org\/platform"/)
    // and back again
    applyRuntimeConfig(root, goodEnv)
    assert.equal(readFileSync(target, 'utf8'), first)
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('second run with identical values writes nothing', () => {
  const { root, app, files } = packaged()
  try {
    const rules = resolveValues(spec, goodEnv).rules
    const rewrite = makeRewriter(rules)
    assert.deepEqual(apply(app, files, rewrite), { written: 3, unchanged: 0 })
    assert.deepEqual(apply(app, files, rewrite), { written: 0, unchanged: 3 })
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('missing required values and unsafe values are rejected', () => {
  const missing = resolveValues(spec, {})
  assert.equal(missing.errors.length, 3)
  const bad = resolveValues(spec, {
    ...goodEnv,
    NEXT_PUBLIC_API_URL: 'https://x.example.com/a";alert(1);//',
    NEXT_PUBLIC_SITE_URL: 'javascript:alert(1)',
    NEXT_PUBLIC_GOTRUE_URL: 'https://x.example.com/auth?x=1',
    NEXT_PUBLIC_HCAPTCHA_SITE_KEY: 'a"b',
    NEXT_PUBLIC_DISABLED_FEATURES: 'ok:key,not a key',
    CSP_EXTRA_PROJECT_HOSTS: "evil.com; script-src * 'unsafe-eval'",
    NEXT_PUBLIC_MCP_URL: 'https://x.example.com/mcp?next=https://evil.example',
  })
  assert.equal(bad.errors.length, 7, bad.errors.join('\n'))
})

test('applyRuntimeConfig reports bad input as a configError', () => {
  const { root } = packaged()
  try {
    assert.throws(
      () => applyRuntimeConfig(root, {}),
      (err) => err.configError === true && /NEXT_PUBLIC_API_URL is required/.test(err.message)
    )
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('read-only tree gives an actionable error', { skip: process.getuid?.() === 0 }, () => {
  const { root, app } = packaged()
  try {
    chmodSync(join(app, 'apps/studio/.output/public/assets'), 0o555)
    assert.throws(() => applyRuntimeConfig(root, goodEnv), /must be writable by the service user/)
  } finally {
    chmodSync(join(app, 'apps/studio/.output/public/assets'), 0o755)
    rmSync(root, { recursive: true })
  }
})

test('SUPAVISE_STUDIO_SKIP_RUNTIME_CONFIG skips everything', () => {
  const { root, app } = packaged()
  try {
    applyRuntimeConfig(root, { SUPAVISE_STUDIO_SKIP_RUNTIME_CONFIG: '1' })
    assert.ok(readFileSync(join(app, 'apps/studio/.output/public/assets/a.js'), 'utf8').includes('supavise-placeholder'))
  } finally {
    rmSync(root, { recursive: true })
  }
})

test('url-platform keeps an existing /platform suffix and trims slashes', () => {
  const { resolved } = resolveValues(spec, { ...goodEnv, NEXT_PUBLIC_API_URL: 'http://127.0.0.1:7000/platform//' })
  assert.equal(resolved.NEXT_PUBLIC_API_URL, 'http://127.0.0.1:7000/platform')
})

test('the MCP URL is optional, keeps its old default and is not a CSP source', () => {
  const v = ph.NEXT_PUBLIC_MCP_URL
  assert.equal(v.kind, 'url')
  assert.equal(v.required, false)
  assert.equal(v.default, 'http://localhost:8080/mcp')
  assert.equal(v.origin, undefined)
  const { resolved, errors } = resolveValues(spec, goodEnv)
  assert.deepEqual(errors, [])
  assert.equal(resolved.NEXT_PUBLIC_MCP_URL, 'http://localhost:8080/mcp')
  assert.equal(
    resolveValues(spec, { ...goodEnv, NEXT_PUBLIC_MCP_URL: 'https://api.example.com/mcp' }).resolved
      .NEXT_PUBLIC_MCP_URL,
    'https://api.example.com/mcp'
  )
})

test('the ConfigCat URL is an optional string, empty by default, and not a CSP source', () => {
  const v = ph.NEXT_PUBLIC_CONFIGCAT_PROXY_URL
  assert.equal(v.kind, 'string')
  assert.equal(v.required, false)
  assert.equal(v.default, '')
  assert.equal(v.origin, undefined)
  assert.equal(resolveValues(spec, goodEnv).resolved.NEXT_PUBLIC_CONFIGCAT_PROXY_URL, '')
  assert.equal(
    resolveValues(spec, { ...goodEnv, NEXT_PUBLIC_CONFIGCAT_PROXY_URL: 'https://api.example.com' }).resolved
      .NEXT_PUBLIC_CONFIGCAT_PROXY_URL,
    'https://api.example.com'
  )
  const bad = resolveValues(spec, { ...goodEnv, NEXT_PUBLIC_CONFIGCAT_PROXY_URL: 'https://x";alert(1);//' })
  assert.equal(bad.errors.length, 1, bad.errors.join('\n'))
})

test('the asset manifest of the server follows the rewritten public files', async () => {
  const { patchAssetManifest, ASSET_MANIFEST } = await import('../supavise-runtime-config.mjs')
  const { root, app } = makeApp()
  try {
    // A manifest as Nitro writes it, inside a file that carries a placeholder (so it is a template).
    const entry = (id, size) =>
      `\t"${id}": {\n\t\t"type": "text/javascript",\n\t\t"etag": "\\"${size}-old\\"",\n\t\t"mtime": "2026-12-01T16:35:04.539Z",\n\t\t"size": ${size},\n\t\t"path": "../public${id}"\n\t},\n`
    const manifest =
      `// ${ph.NEXT_PUBLIC_SITE_URL.placeholder}\nvar m = {\n` + entry('/assets/a.js', 111) + entry('/assets/other.js', 222) + '};\n'
    mkdirSync(join(app, 'apps/studio/.output/server'), { recursive: true })
    writeFileSync(join(app, ASSET_MANIFEST), manifest)
    const files = prepare(app, spec)
    assert.ok(files.includes(ASSET_MANIFEST))
    const run = () => {
      const { rules } = resolveValues(spec, goodEnv)
      return apply(app, files, makeRewriter(rules))
    }
    run()
    const after = readFileSync(join(app, ASSET_MANIFEST), 'utf8')
    const js = readFileSync(join(app, 'apps/studio/.output/public/assets/a.js'))
    assert.match(after, new RegExp(`"/assets/a.js": \\{[^}]*"size": ${js.length},`))
    assert.match(after, /"\/assets\/a.js": \{[^}]*"mtime": "",/)
    assert.doesNotMatch(after, /"etag": "\\"6f-old/)
    assert.ok(!after.includes('"111-old"') && !after.includes('"size": 111,'))
    // an entry of a file that was not rewritten is left as it was
    assert.match(after, /"\/assets\/other.js": \{[^}]*"size": 222,/)
    // a start with the same values changes nothing, so nothing is written
    assert.deepEqual(run(), { written: 0, unchanged: files.length })
    assert.equal(patchAssetManifest('nothing here', new Map([['/x', { size: 1, etag: '"1-a"', mtime: '' }]])), 'nothing here')
  } finally {
    rmSync(root, { recursive: true })
  }
})
