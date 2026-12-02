// JWT checks for functions deployed with verify_jwt (the default).
//
// A project's tokens are signed by the key in use of its signing keys (ES256 or RS256, a
// `kid` in the header) or, for a project that has none or still trusts its legacy secret, by the
// legacy HS256 secret. The main service verifies both from what internal/functions wrote to
// functions-env.json: the project's public JWKS and the legacy secret. It uses WebCrypto, makes no
// request and imports no remote module, so it starts and verifies without network access, and
// a key that was just revoked stops verifying at the next write of that file.
//
// The algorithm of the header is never trusted to choose the key: an HS256 token is checked against
// the legacy secret (or an HS256 signing key that has its own kid) only, an asymmetric token only
// against the JWKS entry with its kid and its algorithm, and a public key is never used as an HMAC
// secret. Error codes and the response shape follow the self-hosted main service of supabase/supabase
// (docker/volumes/functions/main/index.ts).

import type { Jwk } from './types.ts'

export const ErrorCodes = {
  InvalidLegacyJWT: 'UNAUTHORIZED_LEGACY_JWT',
  InvalidTokenFormat: 'UNAUTHORIZED_INVALID_JWT_FORMAT',
  UnsupportedTokenAlgorithm: 'UNAUTHORIZED_UNSUPPORTED_TOKEN_ALGORITHM',
  MissingAuthHeader: 'UNAUTHORIZED_NO_AUTH_HEADER',
  InvalidAsymmetricJWT: 'UNAUTHORIZED_ASYMMETRIC_JWT',
  NotFound: 'NOT_FOUND',
  BootError: 'BOOT_ERROR',
  EdgeFunctionError: 'EDGE_FUNCTION_ERROR',
  IdleTimeout: 'IDLE_TIMEOUT',
  WorkerResourceLimit: 'WORKER_RESOURCE_LIMIT',
  WorkerReclaimed: 'WORKER_RECLAIMED',
  WorkerError: 'WORKER_ERROR',
  InvalidResponseStatusCode: 'INVALID_RESPONSE_STATUS_CODE',
  BadRequest: 'BAD_REQUEST',
  ProjectAtCapacity: 'PROJECT_AT_CAPACITY',
} as const

export type ErrorCode = typeof ErrorCodes[keyof typeof ErrorCodes]

export interface AuthFailure {
  code: ErrorCode
  message: string
}

/**
 * The token a request carries: the Authorization bearer, or the sb-api-key header the
 * proxy sets when the caller sent an opaque sb_publishable_ or sb_secret_ key (the
 * proxy has replaced it with the matching JWT there).
 */
export function extractToken(req: Request): string | AuthFailure {
  const authorization = req.headers.get('authorization')
  const compat = req.headers.get('sb-api-key')
  if (!authorization && !compat) {
    return { code: ErrorCodes.MissingAuthHeader, message: 'Missing authorization header' }
  }
  const parts = (authorization ?? '').trim().split(/\s+/)
  const bearer = parts.length === 2 && parts[0].toLowerCase() === 'bearer' ? parts[1] : null
  const token = !bearer || bearer.startsWith('sb_')
    ? compat?.replace(/^Bearer\s+/i, '').trim()
    : bearer
  if (!token) return { code: ErrorCodes.InvalidTokenFormat, message: 'Invalid JWT format' }
  return token
}

function b64urlToBytes(s: string): Uint8Array<ArrayBuffer> | null {
  if (!/^[A-Za-z0-9_-]*$/.test(s)) return null
  const pad = '='.repeat((4 - (s.length % 4)) % 4)
  try {
    const bin = atob(s.replace(/-/g, '+').replace(/_/g, '/') + pad)
    const out = new Uint8Array(bin.length)
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i)
    return out
  } catch {
    return null
  }
}

function parseJSON(bytes: Uint8Array): Record<string, unknown> | null {
  try {
    const v = JSON.parse(new TextDecoder().decode(bytes))
    return v && typeof v === 'object' && !Array.isArray(v) ? v : null
  } catch {
    return null
  }
}

const hmacCache = new Map<string, Promise<CryptoKey>>()

function hmacKey(secret: Uint8Array<ArrayBuffer>, id: string): Promise<CryptoKey> {
  let k = hmacCache.get(id)
  if (!k) {
    // The cache is keyed by the secret itself and bounded: rotation replaces a key, and
    // the main service holds at most a few hundred projects' secrets in memory anyway.
    if (hmacCache.size >= 1024) hmacCache.clear()
    k = crypto.subtle.importKey(
      'raw',
      secret,
      { name: 'HMAC', hash: 'SHA-256' },
      false,
      ['verify'],
    )
    hmacCache.set(id, k)
  }
  return k
}

/** What a token is verified with: the project's trusted keys, as functions-env.json lists them. */
export interface VerifyKeys {
  /** The legacy HS256 secret while tokens signed with it are trusted, else "". */
  legacySecret: string
  /** The public JWKS of the project (asymmetric keys only). */
  jwks: Jwk[]
  /** HS256 signing keys other than the legacy secret, by kid: the key bytes, base64url. */
  hmacKeys?: Record<string, string>
}

const ASYMMETRIC = {
  ES256: {
    match: (k: JsonWebKey) => k.kty === 'EC' && k.crv === 'P-256',
    importAlg: { name: 'ECDSA', namedCurve: 'P-256' },
    verifyAlg: { name: 'ECDSA', hash: 'SHA-256' },
  },
  RS256: {
    match: (k: JsonWebKey) => k.kty === 'RSA',
    importAlg: { name: 'RSASSA-PKCS1-v1_5', hash: 'SHA-256' },
    verifyAlg: { name: 'RSASSA-PKCS1-v1_5' },
  },
  EdDSA: {
    match: (k: JsonWebKey) => k.kty === 'OKP' && k.crv === 'Ed25519',
    importAlg: { name: 'Ed25519' },
    verifyAlg: { name: 'Ed25519' },
  },
} as const

type AsymmetricAlg = keyof typeof ASYMMETRIC

const publicKeyCache = new Map<string, Promise<CryptoKey>>()

function publicKey(jwk: Jwk, alg: AsymmetricAlg): Promise<CryptoKey> {
  // A JWK is public data, so the cache is keyed by its whole text: a key that changed under the same
  // kid is another entry.
  const id = `${alg}:${JSON.stringify(jwk)}`
  let k = publicKeyCache.get(id)
  if (!k) {
    if (publicKeyCache.size >= 1024) publicKeyCache.clear()
    const { key_ops: _ops, ext: _ext, use: _use, alg: _alg, kid: _kid, ...material } = jwk
    k = crypto.subtle.importKey('jwk', material, ASYMMETRIC[alg].importAlg, false, ['verify'])
    publicKeyCache.set(id, k)
  }
  return k
}

const isAsymmetric = (alg: string): alg is AsymmetricAlg =>
  Object.prototype.hasOwnProperty.call(ASYMMETRIC, alg)

/**
 * Checks a JWT against the project's trusted keys: signature (by WebCrypto), exp and nbf. It
 * returns null when the token is valid. keys may be the legacy HS256 secret alone (a string).
 */
export async function verifyJWT(
  token: string,
  keys: VerifyKeys | string,
  nowMs: number = Date.now(),
): Promise<AuthFailure | null> {
  const trusted: VerifyKeys = typeof keys === 'string' ? { legacySecret: keys, jwks: [] } : keys
  const format: AuthFailure = { code: ErrorCodes.InvalidTokenFormat, message: 'Invalid JWT format' }
  const parts = token.split('.')
  if (parts.length !== 3) return format
  const header = b64urlToBytes(parts[0])
  const payload = b64urlToBytes(parts[1])
  const signature = b64urlToBytes(parts[2])
  if (!header || !payload || !signature) return format
  const h = parseJSON(header)
  const claims = parseJSON(payload)
  if (!h || !claims || typeof h.alg !== 'string') return format

  const signed = new TextEncoder().encode(`${parts[0]}.${parts[1]}`)
  let ok = false
  let invalid: AuthFailure
  if (h.alg === 'HS256') {
    invalid = { code: ErrorCodes.InvalidLegacyJWT, message: 'Invalid JWT' }
    // A signing key of the project that is a shared secret has its own kid; everything else is
    // the legacy secret, whatever kid the token carries (as the services do).
    const own = typeof h.kid === 'string' ? trusted.hmacKeys?.[h.kid] : undefined
    const secret = own !== undefined
      ? b64urlToBytes(own)
      : trusted.legacySecret
      ? new TextEncoder().encode(trusted.legacySecret)
      : null
    if (!secret || secret.length === 0) return invalid
    try {
      ok = await crypto.subtle.verify(
        'HMAC',
        await hmacKey(
          secret,
          own !== undefined ? `kid:${h.kid}:${own}` : `secret:${trusted.legacySecret}`,
        ),
        signature,
        signed,
      )
    } catch {
      ok = false
    }
  } else if (isAsymmetric(h.alg)) {
    invalid = { code: ErrorCodes.InvalidAsymmetricJWT, message: 'Invalid JWT' }
    // No kid, no key: a token is never tried against every key.
    if (typeof h.kid !== 'string' || !h.kid) return invalid
    const spec = ASYMMETRIC[h.alg]
    const jwk = trusted.jwks.find((k) =>
      k.kid === h.kid && spec.match(k) && (k.alg === undefined || k.alg === h.alg)
    )
    if (!jwk) return invalid
    try {
      ok = await crypto.subtle.verify(
        spec.verifyAlg,
        await publicKey(jwk, h.alg),
        signature,
        signed,
      )
    } catch {
      ok = false
    }
  } else {
    return {
      code: ErrorCodes.UnsupportedTokenAlgorithm,
      message: `Unsupported JWT algorithm ${h.alg}`,
    }
  }
  if (!ok) return invalid
  const now = Math.floor(nowMs / 1000)
  if (claims.exp !== undefined && (typeof claims.exp !== 'number' || claims.exp <= now)) {
    return invalid
  }
  if (claims.nbf !== undefined && (typeof claims.nbf !== 'number' || claims.nbf > now)) {
    return invalid
  }
  return null
}

/** The 401 response of a failed check, shaped like the self-hosted main service's. */
export function authErrorResponse(f: AuthFailure): Response {
  return Response.json(
    { code: f.code, message: f.message, msg: f.message },
    {
      status: 401,
      headers: {
        'sb-error-code': f.code,
        // The gateway leaves CORS to the function, so the router's own errors carry it (see handler.ts).
        'Access-Control-Allow-Origin': '*',
        'Access-Control-Allow-Headers': 'authorization, x-client-info, apikey',
        'Access-Control-Expose-Headers': 'sb-error-code',
      },
    },
  )
}
