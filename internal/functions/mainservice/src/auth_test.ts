import { assertEquals, assertNotEquals } from 'jsr:@std/assert@1'
import { ErrorCodes, extractToken, verifyJWT } from './auth.ts'
import { genKey, signJWT, signWithKey } from './testutil.ts'
import type { VerifyKeys } from './auth.ts'

const SECRET = 'a-project-secret-of-some-length-0123456789'
const NOW = 1_800_000_000_000

Deno.test('extractToken reads the bearer token', () => {
  const r = new Request('http://x/', { headers: { authorization: 'Bearer abc.def.ghi' } })
  assertEquals(extractToken(r), 'abc.def.ghi')
  const lower = new Request('http://x/', { headers: { authorization: 'bearer  abc.def.ghi ' } })
  assertEquals(extractToken(lower), 'abc.def.ghi')
})

Deno.test('extractToken falls back to sb-api-key for opaque keys', () => {
  const r = new Request('http://x/', {
    headers: { authorization: 'Bearer sb_publishable_xyz', 'sb-api-key': 'Bearer jwt.from.proxy' },
  })
  assertEquals(extractToken(r), 'jwt.from.proxy')
  const none = new Request('http://x/', { headers: { 'sb-api-key': 'jwt.only.header' } })
  assertEquals(extractToken(none), 'jwt.only.header')
})

Deno.test('extractToken reports missing and malformed headers', () => {
  const missing = extractToken(new Request('http://x/'))
  assertEquals(typeof missing === 'string' ? '' : missing.code, ErrorCodes.MissingAuthHeader)
  const basic = extractToken(new Request('http://x/', { headers: { authorization: 'Basic abc' } }))
  assertEquals(typeof basic === 'string' ? '' : basic.code, ErrorCodes.InvalidTokenFormat)
  const opaqueOnly = extractToken(
    new Request('http://x/', { headers: { authorization: 'Bearer sb_secret_1' } }),
  )
  assertEquals(typeof opaqueOnly === 'string' ? '' : opaqueOnly.code, ErrorCodes.InvalidTokenFormat)
})

Deno.test('verifyJWT accepts a token signed with the project secret', async () => {
  const t = await signJWT(SECRET, { role: 'anon', exp: NOW / 1000 + 60 })
  assertEquals(await verifyJWT(t, SECRET, NOW), null)
  const noExp = await signJWT(SECRET, { role: 'anon' })
  assertEquals(await verifyJWT(noExp, SECRET, NOW), null)
})

Deno.test("verifyJWT rejects another project's secret, expiry and nbf", async () => {
  const t = await signJWT(SECRET, { role: 'anon', exp: NOW / 1000 + 60 })
  assertEquals(
    (await verifyJWT(t, 'some-other-projects-secret', NOW))?.code,
    ErrorCodes.InvalidLegacyJWT,
  )
  const expired = await signJWT(SECRET, { exp: NOW / 1000 - 1 })
  assertEquals((await verifyJWT(expired, SECRET, NOW))?.code, ErrorCodes.InvalidLegacyJWT)
  const early = await signJWT(SECRET, { nbf: NOW / 1000 + 100 })
  assertEquals((await verifyJWT(early, SECRET, NOW))?.code, ErrorCodes.InvalidLegacyJWT)
  const badExp = await signJWT(SECRET, { exp: 'soon' })
  assertEquals((await verifyJWT(badExp, SECRET, NOW))?.code, ErrorCodes.InvalidLegacyJWT)
  assertEquals((await verifyJWT(t, '', NOW))?.code, ErrorCodes.InvalidLegacyJWT)
})

Deno.test('verifyJWT rejects tampered payloads and signatures', async () => {
  const t = await signJWT(SECRET, { role: 'anon' })
  const [h, , s] = t.split('.')
  const forged = `${h}.${btoa(JSON.stringify({ role: 'service_role' })).replace(/=+$/, '')}.${s}`
  assertNotEquals(await verifyJWT(forged, SECRET, NOW), null)
  assertNotEquals(await verifyJWT(`${t}x`, SECRET, NOW), null)
})

Deno.test('verifyJWT sorts out other algorithms and garbage', async () => {
  const none = await signJWT(SECRET, { role: 'anon' }, { alg: 'none' })
  assertEquals((await verifyJWT(none, SECRET, NOW))?.code, ErrorCodes.UnsupportedTokenAlgorithm)
  const es = await signJWT(SECRET, { role: 'anon' }, { alg: 'ES256' })
  assertEquals((await verifyJWT(es, SECRET, NOW))?.code, ErrorCodes.InvalidAsymmetricJWT)
  const hs512 = await signJWT(SECRET, { role: 'anon' }, { alg: 'HS512' })
  assertEquals((await verifyJWT(hs512, SECRET, NOW))?.code, ErrorCodes.UnsupportedTokenAlgorithm)
  for (const junk of ['', 'a.b', 'a.b.c.d', '***.***.***', 'e30.e30.']) {
    assertEquals((await verifyJWT(junk, SECRET, NOW))?.code, ErrorCodes.InvalidTokenFormat, junk)
  }
})

// ---- Signing keys: verification from the project's JWKS, with no network ----

const exp = NOW / 1000 + 60
const es = await genKey('ES256', 'es-key-1')
const rs = await genKey('RS256', 'rs-key-1')
const other = await genKey('ES256', 'es-key-2')

function keys(over: Partial<VerifyKeys> = {}): VerifyKeys {
  return { legacySecret: SECRET, jwks: [es.jwk, rs.jwk], ...over }
}

const code = async (t: string, k: VerifyKeys | string) => (await verifyJWT(t, k, NOW))?.code ?? null

Deno.test('verifyJWT accepts ES256 and RS256 tokens of a key in the JWKS, and legacy HS256 beside them', async () => {
  assertEquals(await code(await signWithKey(es, { role: 'anon', exp }), keys()), null)
  assertEquals(await code(await signWithKey(rs, { role: 'anon', exp }), keys()), null)
  assertEquals(await code(await signJWT(SECRET, { role: 'anon', exp }), keys()), null)
  // No expiry, as for the legacy keys.
  assertEquals(await code(await signWithKey(es, { role: 'anon' }), keys()), null)
  // A legacy token that carries a kid (GoTrue stamps one) is still the legacy secret's.
  const withKid = await signJWT(SECRET, { role: 'authenticated', exp }, {
    alg: 'HS256',
    typ: 'JWT',
    kid: 'legacy-kid',
  })
  assertEquals(await code(withKid, keys()), null)
})

Deno.test('verifyJWT matches the kid and never tries another key', async () => {
  // Signed by a key that is not in the JWKS (revoked, deleted, or another project's).
  assertEquals(
    await code(await signWithKey(other, { exp }), keys()),
    ErrorCodes.InvalidAsymmetricJWT,
  )
  // The kid of another key: the signature does not verify against that key.
  assertEquals(
    await code(await signWithKey(es, { exp }, { kid: 'rs-key-1' }), keys()),
    ErrorCodes.InvalidAsymmetricJWT,
  )
  // Same kid as a listed key, signed by a different key.
  const impostor = { ...other, kid: 'es-key-1' }
  assertEquals(
    await code(await signWithKey(impostor, { exp }), keys()),
    ErrorCodes.InvalidAsymmetricJWT,
  )
  // No kid: no key is chosen for the token.
  const bare = await signWithKey(es, { exp }, { kid: undefined })
  assertEquals(await code(bare, keys()), ErrorCodes.InvalidAsymmetricJWT)
  // A revoked key is simply gone from the JWKS.
  assertEquals(
    await code(await signWithKey(rs, { exp }), keys({ jwks: [es.jwk] })),
    ErrorCodes.InvalidAsymmetricJWT,
  )
})

Deno.test('verifyJWT checks the algorithm and curve of the key against the header', async () => {
  // A JWKS entry that declares another algorithm than the header.
  const wrongAlg = { ...es.jwk, alg: 'RS256' }
  assertEquals(
    await code(await signWithKey(es, { exp }), keys({ jwks: [wrongAlg] })),
    ErrorCodes.InvalidAsymmetricJWT,
  )
  // Wrong curve: a P-384 key under the kid of an ES256 key does not import as ES256.
  const p384 = await crypto.subtle.generateKey({ name: 'ECDSA', namedCurve: 'P-384' }, true, [
    'sign',
    'verify',
  ])
  const jwk384 = await crypto.subtle.exportKey('jwk', p384.publicKey)
  assertEquals(
    await code(await signWithKey(es, { exp }), keys({ jwks: [{ ...jwk384, kid: 'es-key-1' }] })),
    ErrorCodes.InvalidAsymmetricJWT,
  )
})

Deno.test('verifyJWT never uses a public key as an HMAC secret (algorithm confusion)', async () => {
  // The classic attack: HS256 with the public key material as the secret. Whatever bytes of
  // the public key are chosen, an HS256 token is only ever checked against the legacy secret.
  for (const material of [JSON.stringify(es.jwk), String(es.jwk.x), String(rs.jwk.n)]) {
    for (const kid of [undefined, 'es-key-1', 'rs-key-1']) {
      const t = await signJWT(material, { role: 'service_role', exp }, {
        alg: 'HS256',
        typ: 'JWT',
        kid,
      })
      assertEquals(
        await code(t, keys()),
        ErrorCodes.InvalidLegacyJWT,
        `${material.slice(0, 8)} ${kid}`,
      )
      // And with the legacy secret revoked there is nothing for HS256 at all.
      assertEquals(await code(t, keys({ legacySecret: '' })), ErrorCodes.InvalidLegacyJWT)
    }
  }
  // An asymmetric header over an HMAC signature is not a valid asymmetric token either.
  const forged = await signJWT(SECRET, { role: 'service_role', exp }, {
    alg: 'ES256',
    typ: 'JWT',
    kid: 'es-key-1',
  })
  assertEquals(await code(forged, keys()), ErrorCodes.InvalidAsymmetricJWT)
  // Other algorithms, "none" among them, stay unsupported.
  for (const alg of ['none', 'HS512', 'PS256', 'ES384']) {
    const t = await signJWT(SECRET, { exp }, { alg, typ: 'JWT', kid: 'es-key-1' })
    assertEquals(await code(t, keys()), ErrorCodes.UnsupportedTokenAlgorithm, alg)
  }
})

Deno.test('verifyJWT stops trusting the legacy secret once it is revoked', async () => {
  const legacy = await signJWT(SECRET, { role: 'anon', exp })
  assertEquals(await code(legacy, keys({ legacySecret: '' })), ErrorCodes.InvalidLegacyJWT)
  // Asymmetric tokens go on verifying.
  assertEquals(await code(await signWithKey(es, { exp }), keys({ legacySecret: '' })), null)
})

Deno.test('verifyJWT checks expiry and not-before of asymmetric tokens', async () => {
  const expired = await signWithKey(es, { exp: NOW / 1000 - 1 })
  assertEquals(await code(expired, keys()), ErrorCodes.InvalidAsymmetricJWT)
  const early = await signWithKey(es, { exp, nbf: NOW / 1000 + 100 })
  assertEquals(await code(early, keys()), ErrorCodes.InvalidAsymmetricJWT)
  const badExp = await signWithKey(es, { exp: 'soon' })
  assertEquals(await code(badExp, keys()), ErrorCodes.InvalidAsymmetricJWT)
  // Tampering with the payload breaks the signature.
  const t = await signWithKey(es, { role: 'anon', exp })
  const [h, , s] = t.split('.')
  const body = btoa(JSON.stringify({ role: 'service_role', exp })).replace(/=+$/, '')
  assertEquals(await code(`${h}.${body}.${s}`, keys()), ErrorCodes.InvalidAsymmetricJWT)
})

Deno.test('verifyJWT keeps the legacy behavior of a project with an empty JWKS', async () => {
  const none: VerifyKeys = { legacySecret: SECRET, jwks: [] }
  assertEquals(await code(await signJWT(SECRET, { exp }), none), null)
  assertEquals(await code(await signWithKey(es, { exp }), none), ErrorCodes.InvalidAsymmetricJWT)
})

Deno.test('verifyJWT verifies an HS256 signing key by its kid and no other', async () => {
  const bytes = crypto.getRandomValues(new Uint8Array(32))
  const b64 = (b: Uint8Array) =>
    btoa(String.fromCharCode(...b)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
  const sign = async (kid: string) => {
    const text = (o: unknown) => b64(new TextEncoder().encode(JSON.stringify(o)))
    const input = `${text({ alg: 'HS256', typ: 'JWT', kid })}.${text({ exp })}`
    const key = await crypto.subtle.importKey(
      'raw',
      bytes,
      { name: 'HMAC', hash: 'SHA-256' },
      false,
      ['sign'],
    )
    const sig = new Uint8Array(
      await crypto.subtle.sign('HMAC', key, new TextEncoder().encode(input)),
    )
    return `${input}.${b64(sig)}`
  }
  const withKeys = keys({ hmacKeys: { 'hs-key-1': b64(bytes) } })
  assertEquals(await code(await sign('hs-key-1'), withKeys), null)
  // The same bytes under a kid the project does not list are the legacy path, and fail there.
  assertEquals(await code(await sign('hs-key-2'), withKeys), ErrorCodes.InvalidLegacyJWT)
  assertEquals(await code(await sign('hs-key-1'), keys()), ErrorCodes.InvalidLegacyJWT)
})

// Tokens and JWKS made by the Go side (internal/secrets: GenerateSigningKey and SigningSet.PublicJWKS,
// SignJWT), with an expiry in 2100: what the proxy mints and what functions-env.json carries must
// verify here, byte for byte as the Go code produced them.
Deno.test('verifyJWT accepts what internal/secrets signs, against the JWKS it serves', async () => {
  const fx = JSON.parse(
    await Deno.readTextFile(new URL('./testdata/signing_keys.json', import.meta.url)),
  )
  for (const alg of ['ES256', 'RS256']) {
    const { jwks, token, legacy_secret: legacy } = fx[alg]
    assertEquals(await code(token, { legacySecret: legacy, jwks: jwks.keys }), null, alg)
    // The other algorithm's key set does not verify it, and a revoked key (empty JWKS) neither.
    const other = alg === 'ES256' ? fx.RS256 : fx.ES256
    assertEquals(
      await code(token, { legacySecret: legacy, jwks: other.jwks.keys }),
      ErrorCodes.InvalidAsymmetricJWT,
      alg,
    )
    assertEquals(
      await code(token, { legacySecret: legacy, jwks: [] }),
      ErrorCodes.InvalidAsymmetricJWT,
      alg,
    )
  }
})
