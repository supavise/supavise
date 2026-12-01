// The MCP server of tests/linux/byo-mcp-smoke.sh: an Edge Function written the way the "Deploy MCP
// servers" guide of Supabase writes one (MCP TypeScript SDK, Streamable HTTP, verify_jwt = false), with the
// two things @supabase/server's withOAuthProtectedResource() and withSupabase({ auth: 'user' }) do done by
// hand, because the second one needs the project's JWKS and a project that signs with HS256 has none:
//
//   - OAuth Protected Resource Metadata (RFC 9728) at <function URL>/.well-known/oauth-protected-resource,
//     built from SUPABASE_PUBLIC_URL, and the WWW-Authenticate challenge on a 401;
//   - the bearer is checked by asking GoTrue (GET /auth/v1/user, which accepts the access token of an
//     OAuth client).
//
// The smoke copies this file twice, with __SLUG__ and __REQUIRE_AUTH__ filled in: "mcp-public" (no sign-in)
// and "mcp-auth" (a bearer is required). GET <function URL>/_sse streams three server-sent events 600 ms
// apart, to check that the proxy passes a response on as it is written.
import { createMcpHandler, McpServer } from 'npm:@modelcontextprotocol/server@2.4.0'
import { z } from 'npm:zod@4.3.6'

const SLUG = '__SLUG__'
const REQUIRE_AUTH = __REQUIRE_AUTH__

// The function's own CORS policy: the proxy neither answers the preflight nor adds headers here.
const CORS: Record<string, string> = {
  'Access-Control-Allow-Origin': '*',
  'Access-Control-Allow-Methods': 'GET, POST, DELETE, OPTIONS',
  'Access-Control-Allow-Headers':
    'authorization, content-type, accept, mcp-protocol-version, mcp-session-id, last-event-id, x-client-info, apikey',
  'Access-Control-Expose-Headers': 'mcp-session-id, www-authenticate',
}

const publicUrl = () => (Deno.env.get('SUPABASE_PUBLIC_URL') ?? '').replace(/\/+$/, '')
const resourceUrl = () => `${publicUrl()}/functions/v1/${SLUG}`
const metadataUrl = () => `${resourceUrl()}/.well-known/oauth-protected-resource`

function reply(body: BodyInit | null, init: ResponseInit = {}, extra: Record<string, string> = {}) {
  const headers = new Headers(init.headers)
  for (const [k, v] of Object.entries({ ...CORS, ...extra })) headers.set(k, v)
  return new Response(body, { ...init, headers })
}

// A bearer is valid when GoTrue says whose it is. (Local verification against the project's JWKS is what
// withSupabase does, and needs a signing key that is not the legacy HS256 secret.)
async function userOf(token: string) {
  const r = await fetch(`${Deno.env.get('SUPABASE_URL')}/auth/v1/user`, {
    headers: { apikey: Deno.env.get('SUPABASE_ANON_KEY')!, authorization: `Bearer ${token}` },
  })
  return r.ok ? await r.json() : null
}

function buildServer(user: { id: string; email?: string } | null) {
  const server = new McpServer({ name: SLUG, version: '0.1.0' })
  server.registerTool(
    'add',
    {
      title: 'Addition Tool',
      description: 'Add two numbers together',
      inputSchema: z.object({ a: z.number(), b: z.number() }),
    },
    ({ a, b }) => ({ content: [{ type: 'text', text: String(a + b) }] }),
  )
  if (user) {
    server.registerTool(
      'whoami',
      { description: 'The signed-in user', inputSchema: z.object({}) },
      () => ({ content: [{ type: 'text', text: JSON.stringify({ id: user.id, email: user.email }) }] }),
    )
  }
  return server
}

Deno.serve(async (req) => {
  const path = new URL(req.url).pathname
  if (req.method === 'OPTIONS') return reply(null, { status: 204 })
  if (path.endsWith('/.well-known/oauth-protected-resource')) {
    return reply(
      JSON.stringify({ resource: resourceUrl(), authorization_servers: [`${publicUrl()}/auth/v1`], bearer_methods_supported: ['header'] }),
      { headers: { 'content-type': 'application/json' } },
    )
  }
  if (path.endsWith('/_sse')) {
    const enc = new TextEncoder()
    let n = 0
    const body = new ReadableStream({
      async pull(c) {
        if (n > 0) await new Promise((r) => setTimeout(r, 600))
        c.enqueue(enc.encode(`event: tick\ndata: ${n}\n\n`))
        if (++n === 3) c.close()
      },
    })
    return reply(body, { headers: { 'content-type': 'text/event-stream', 'cache-control': 'no-cache' } })
  }
  let user = null
  if (REQUIRE_AUTH) {
    const m = /^Bearer\s+(.+)$/i.exec(req.headers.get('authorization') ?? '')
    user = m ? await userOf(m[1]) : null
    if (!user) {
      return reply(JSON.stringify({ error: 'unauthorized' }), {
        status: 401,
        headers: { 'content-type': 'application/json' },
      }, { 'WWW-Authenticate': `Bearer resource_metadata="${metadataUrl()}"` })
    }
  }
  // A fresh server per request: Edge Functions are stateless.
  const res = await createMcpHandler(() => buildServer(user)).fetch(req)
  return reply(res.body, { status: res.status, headers: res.headers })
})
