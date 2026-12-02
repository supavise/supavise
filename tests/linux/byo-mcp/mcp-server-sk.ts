// The MCP server of the signing-keys half of tests/linux/byo-mcp-smoke.sh: the function of the "Deploy MCP servers"
// guide of Supabase, as it is written there. @supabase/server's withOAuthProtectedResource() serves the metadata
// (RFC 9728) and the WWW-Authenticate challenge, and withSupabase({ auth: 'user' }) checks the bearer against the
// project's JWKS (SUPABASE_JWKS, which the node sets from the project's signing keys) and hands the tools a
// supabase-js client that carries the user's token, so row level security applies. verify_jwt is false.
import 'npm:@supabase/supabase-js@2'
import { pipeline } from 'npm:@supabase/middleware@1'
import { withOAuthProtectedResource, withSupabase } from 'npm:@supabase/server@^1.6'
import { createMcpHandler, McpServer } from 'npm:@modelcontextprotocol/server@2.4.0'
import { z } from 'npm:zod@4.3.6'

const app = {
  fetch: pipeline(
    [withOAuthProtectedResource(), withSupabase({ auth: 'user' })],
    async (req, ctx) => {
      // What the function sees of its environment, for the smoke to compare with the project's keys.
      if (new URL(req.url).pathname.endsWith('/_env')) {
        return Response.json({
          jwks: Deno.env.get('SUPABASE_JWKS') ?? null,
          public_url: Deno.env.get('SUPABASE_PUBLIC_URL') ?? null,
          slug: Deno.env.get('SUPABASE_FUNCTION_SLUG') ?? null,
          auth_mode: ctx.authMode,
          sub: ctx.jwtClaims?.sub ?? null,
        })
      }
      const handler = createMcpHandler(
        () => {
          const server = new McpServer({ name: 'mcp-sk', version: '0.1.0' })
          server.registerTool(
            'whoami',
            { description: 'The signed-in user', inputSchema: z.object({}) },
            () => ({
              content: [{ type: 'text', text: JSON.stringify({ id: ctx.userClaims?.id, email: ctx.userClaims?.email }) }],
            }),
          )
          server.registerTool(
            'list_todos',
            { description: 'The signed-in user\'s todos', inputSchema: z.object({}) },
            async () => {
              const { data, error } = await ctx.supabase.from('todos').select('title').order('title')
              if (error) throw new Error(error.message)
              return { content: [{ type: 'text', text: JSON.stringify(data) }] }
            },
          )
          return server
        },
        { onerror: (error) => console.error('MCP request failed', error) },
      )
      return handler.fetch(req)
    },
  ),
}

Deno.serve(app.fetch)
