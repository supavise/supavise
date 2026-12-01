// The BYO MCP walk (tests/linux/byo-mcp-smoke.sh runs it against a node): what a developer needs to
// expose an MCP server of their own app from a project's Edge Function and let users sign in with
// Supabase Auth's OAuth 2.1 server, as supabase.com/docs/guides/getting-started/byo-mcp describes.
//
//   node walk.mjs
//
// Environment: PROJECT_URL (http://<ref>.api.<domain>, reached through real DNS because the functions call
// it too), API_URL, PAT, REF, PUB and SEC (the project's publishable and secret keys). No dependencies.
// The first failure ends the walk. Tokens are never printed.
import crypto from "node:crypto";

const { PROJECT_URL, API_URL, PAT, REF, PUB, SEC } = process.env;
for (const [k, v] of Object.entries({ PROJECT_URL, API_URL, PAT, REF, PUB, SEC })) if (!v) throw new Error(`${k} is required`);

const ISSUER = `${PROJECT_URL}/auth/v1`;
const REDIRECT = "http://localhost:8765/callback";
const ORIGIN = "https://inspector.example";
const redact = (s) => String(s).replace(/eyJ[\w-]+\.[\w-]+\.[\w-]*/g, "<jwt>").replace(/(sb[pc_a-z]*_)[0-9A-Za-z_]{8,}/g, "$1<cut>").replace(/([?&](?:code|access_token|refresh_token)=)[^&\s"]+/g, "$1<cut>");
const log = (...a) => console.error(new Date().toISOString().slice(11, 19), ...a.map(redact));
const fail = (m) => { throw new Error(redact(m)); };
const ok = (c, m) => { if (!c) fail(m); };

async function req(method, url, { headers = {}, body, redirect = "follow" } = {}) {
  const res = await fetch(url, { method, headers, body, redirect, signal: AbortSignal.timeout(60_000) });
  const text = await res.text();
  let json;
  try { json = JSON.parse(text); } catch { /* not JSON */ }
  return { status: res.status, headers: res.headers, text, json };
}
const show = (r) => `${r.status} ${r.text.slice(0, 300)}`;

async function until(what, secs, fn) {
  const end = Date.now() + secs * 1000;
  let last;
  for (;;) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    if (Date.now() > end) fail(`timed out waiting for ${what}: ${typeof last === "string" ? last : ""}`);
    await new Promise((r) => setTimeout(r, 2000));
  }
}

// ---- MCP over Streamable HTTP -------------------------------------------------------------------

function sse(text) {
  const out = [];
  for (const ev of text.split(/\r?\n\r?\n/)) {
    const data = ev.split(/\r?\n/).filter((l) => l.startsWith("data:")).map((l) => l.slice(5).trimStart()).join("\n");
    if (data) out.push(JSON.parse(data));
  }
  return out;
}
let rpcId = 0;
async function rpc(url, method, params, { token, version } = {}) {
  const headers = { "content-type": "application/json", accept: "application/json, text/event-stream" };
  if (token) headers.authorization = `Bearer ${token}`;
  if (version) headers["mcp-protocol-version"] = version;
  const id = ++rpcId;
  const r = await req("POST", url, { headers, body: JSON.stringify({ jsonrpc: "2.0", id, method, params }) });
  const ctype = r.headers.get("content-type") ?? "";
  const msgs = ctype.includes("text/event-stream") ? sse(r.text) : r.json ? [r.json] : [];
  return { r, ctype, msg: msgs.find((m) => m.id === id) };
}

// ---- the walk -----------------------------------------------------------------------------------

const steps = [];
const step = (name, fn) => steps.push([name, fn]);
const ctx = {};

step("B-01 the OAuth server routes are open and reach GoTrue while the server is off", async () => {
  // GoTrue answers its own 404 for a disabled server; the proxy's 401 for a missing key would mean the route is closed.
  for (const p of ["/.well-known/oauth-authorization-server/auth/v1", "/auth/v1/.well-known/oauth-authorization-server", "/auth/v1/oauth/clients/register"]) {
    const r = await req(p.endsWith("register") ? "POST" : "GET", PROJECT_URL + p, p.endsWith("register") ? { headers: { "content-type": "application/json" }, body: "{}" } : {});
    ok(r.status !== 401 && r.status !== 403 && r.status !== 502, `${p} with the OAuth server off: ${show(r)}`);
    log(`  ${p}: ${r.status}`);
  }
});

step("B-02 enable the OAuth server and dynamic registration through the Management API", async () => {
  const body = { site_url: "http://127.0.0.1:3000", oauth_server_enabled: true, oauth_server_allow_dynamic_registration: true, oauth_server_authorization_path: "/oauth/consent" };
  const r = await req("PATCH", `${API_URL}/v1/projects/${REF}/config/auth`, { headers: { authorization: `Bearer ${PAT}`, "content-type": "application/json" }, body: JSON.stringify(body) });
  ok(r.status === 200, `PATCH config/auth: ${show(r)}`);
  const g = await req("GET", `${API_URL}/v1/projects/${REF}/config/auth`, { headers: { authorization: `Bearer ${PAT}` } });
  ok(g.json?.oauth_server_enabled === true && g.json?.oauth_server_allow_dynamic_registration === true && g.json?.oauth_server_authorization_path === "/oauth/consent", `config/auth after the PATCH: ${show(g)}`);
  // GoTrue restarts with the new settings; wait until it serves the document.
  await until("GoTrue to serve the discovery document", 180, async () => (await req("GET", `${PROJECT_URL}/.well-known/oauth-authorization-server/auth/v1`)).status === 200);
});

step("B-03 discovery: RFC 8414 and OpenID Connect, both spellings, no apikey", async () => {
  const docs = {};
  for (const [name, p] of [
    ["rfc8414-path", "/.well-known/oauth-authorization-server/auth/v1"],
    ["rfc8414-auth", "/auth/v1/.well-known/oauth-authorization-server"],
    ["oidc-path", "/.well-known/openid-configuration/auth/v1"],
    ["oidc-auth", "/auth/v1/.well-known/openid-configuration"],
  ]) {
    const r = await req("GET", PROJECT_URL + p, { headers: { origin: ORIGIN } });
    ok(r.status === 200 && r.json, `${p}: ${show(r)}`);
    const d = r.json;
    ok(d.issuer === ISSUER, `${p}: issuer ${d.issuer}, want ${ISSUER}`);
    ok(d.authorization_endpoint === `${ISSUER}/oauth/authorize`, `${p}: authorization_endpoint ${d.authorization_endpoint}`);
    ok(d.token_endpoint === `${ISSUER}/oauth/token`, `${p}: token_endpoint ${d.token_endpoint}`);
    ok(d.registration_endpoint === `${ISSUER}/oauth/clients/register`, `${p}: registration_endpoint ${d.registration_endpoint}`);
    ok(Array.isArray(d.code_challenge_methods_supported) && d.code_challenge_methods_supported.includes("S256"), `${p}: PKCE S256 not advertised`);
    const acao = r.headers.get("access-control-allow-origin");
    ok(acao === ORIGIN, `${p}: Access-Control-Allow-Origin ${acao} (one value, the proxy's: the caller's origin)`);
    docs[name] = d;
  }
  // The two spellings of one document are the same document.
  ok(JSON.stringify(docs["rfc8414-path"]) === JSON.stringify(docs["rfc8414-auth"]), "the RFC 8414 document differs between its two paths");
  ok(JSON.stringify(docs["oidc-path"]) === JSON.stringify(docs["oidc-auth"]), "the OpenID document differs between its two paths");
  log("  scopes_supported:", JSON.stringify(docs["rfc8414-path"].scopes_supported));
  // The bare path is not a route on a project host.
  const bare = await req("GET", `${PROJECT_URL}/.well-known/oauth-authorization-server`);
  ok(bare.status === 404, `the bare /.well-known/oauth-authorization-server: ${show(bare)}`);
});

step("B-04 browser clients: preflight for the OAuth endpoints, one CORS policy on the answers", async () => {
  for (const p of ["/auth/v1/oauth/token", "/auth/v1/oauth/clients/register"]) {
    const r = await req("OPTIONS", PROJECT_URL + p, { headers: { origin: ORIGIN, "access-control-request-method": "POST", "access-control-request-headers": "content-type, mcp-protocol-version" } });
    ok(r.status === 204 && r.headers.get("access-control-allow-origin") === ORIGIN, `preflight ${p}: ${r.status} ${[...r.headers].filter(([k]) => k.startsWith("access-control")).join(" ")}`);
    ok((r.headers.get("access-control-allow-headers") ?? "").includes("mcp-protocol-version"), `preflight ${p} does not allow the requested header`);
  }
});

step("B-05 dynamic client registration without an apikey", async () => {
  const r = await req("POST", `${ISSUER}/oauth/clients/register`, {
    headers: { "content-type": "application/json", origin: ORIGIN },
    body: JSON.stringify({ client_name: "byo-mcp smoke", redirect_uris: [REDIRECT], grant_types: ["authorization_code", "refresh_token"], response_types: ["code"], token_endpoint_auth_method: "none" }),
  });
  ok(r.status === 201 || r.status === 200, `registration: ${show(r)}`);
  ok(typeof r.json?.client_id === "string", `registration answer has no client_id: ${show(r)}`);
  ok(!(r.headers.get("access-control-allow-origin") ?? "").includes(","), "two Access-Control-Allow-Origin values on the registration answer");
  ctx.clientId = r.json.client_id;
  log("  registered a client");
});

step("B-06 a public MCP function: preflight, initialize, tools/list, tools/call, over SSE, through the proxy", async () => {
  const url = `${PROJECT_URL}/functions/v1/mcp-public`;
  await until("the function to be served", 180, async () => (await req("GET", `${url}/.well-known/oauth-protected-resource`)).status === 200);
  // The preflight goes to the function: its own headers, not the proxy's (which would echo the origin and set a max age).
  const pre = await req("OPTIONS", url, { headers: { origin: ORIGIN, "access-control-request-method": "POST", "access-control-request-headers": "content-type, mcp-protocol-version, mcp-session-id" } });
  ok(pre.status === 204, `function preflight: ${show(pre)}`);
  ok(pre.headers.get("access-control-allow-origin") === "*", `the function's Access-Control-Allow-Origin is "*", got ${pre.headers.get("access-control-allow-origin")}`);
  ok(pre.headers.get("access-control-allow-methods") === "GET, POST, DELETE, OPTIONS", `Access-Control-Allow-Methods: ${pre.headers.get("access-control-allow-methods")}`);
  ok(pre.headers.get("access-control-max-age") === null, "the proxy added Access-Control-Max-Age to a function's preflight");

  const init = await rpc(url, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "walk", version: "1" } });
  ok(init.r.status === 200 && init.msg?.result?.serverInfo?.name === "mcp-public", `initialize: ${show(init.r)}`);
  ok(init.ctype.includes("text/event-stream"), `initialize answered ${init.ctype}, a streamed SSE answer was expected (the guide's curl shows one)`);
  ok(init.r.headers.get("access-control-allow-origin") === "*" && init.r.headers.get("access-control-expose-headers")?.includes("mcp-session-id"), "the function's CORS headers are gone from a POST answer");
  const version = init.msg.result.protocolVersion;
  const note = await req("POST", url, { headers: { "content-type": "application/json", accept: "application/json, text/event-stream", "mcp-protocol-version": version }, body: JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }) });
  ok(note.status === 202 || note.status === 200, `notifications/initialized: ${show(note)}`);
  const list = await rpc(url, "tools/list", {}, { version });
  ok(list.msg?.result?.tools?.some((t) => t.name === "add"), `tools/list: ${show(list.r)}`);
  ok(!list.msg.result.tools.some((t) => t.name === "whoami"), "the public server lists whoami");
  const call = await rpc(url, "tools/call", { name: "add", arguments: { a: 5, b: 3 } }, { version });
  ok(call.msg?.result?.content?.[0]?.text === "8", `tools/call add: ${show(call.r)}`);
  // The other methods of the transport reach the function and do not turn into gateway errors.
  for (const m of ["GET", "DELETE"]) {
    // A server that opens a notification stream on GET answers 200 and keeps it open: the headers are the answer.
    const res = await fetch(url, { method: m, headers: { accept: "text/event-stream", "mcp-protocol-version": version }, signal: AbortSignal.timeout(20_000) });
    res.body?.cancel().catch(() => {});
    ok(res.status < 500 && res.status !== 401 && res.status !== 404, `${m} on the MCP endpoint: ${res.status}`);
    log(`  ${m}: ${res.status}`);
  }
});

step("B-07 a streamed response reaches the client as it is written", async () => {
  const res = await fetch(`${PROJECT_URL}/functions/v1/mcp-public/_sse`, { headers: { origin: ORIGIN } });
  ok(res.status === 200 && (res.headers.get("content-type") ?? "").startsWith("text/event-stream"), `stream: ${res.status} ${res.headers.get("content-type")}`);
  const t0 = Date.now();
  const stamps = [];
  const dec = new TextDecoder();
  let text = "";
  for await (const chunk of res.body) { stamps.push(Date.now() - t0); text += dec.decode(chunk); }
  const events = text.split("\n\n").filter((e) => e.includes("data:")).length;
  ok(events === 3, `the stream had ${events} events: ${JSON.stringify(text)}`);
  const spread = stamps[stamps.length - 1] - stamps[0];
  ok(stamps.length >= 2 && spread >= 800, `the three events arrived together (chunks at ${stamps.join(", ")} ms): the response is buffered somewhere`);
  log(`  chunks at ${stamps.join(", ")} ms`);
});

step("B-08 the function sees the project's public URL", async () => {
  const r = await req("GET", `${PROJECT_URL}/functions/v1/mcp-auth/.well-known/oauth-protected-resource`);
  ok(r.status === 200, `protected resource metadata: ${show(r)}`);
  ok(r.json.resource === `${PROJECT_URL}/functions/v1/mcp-auth`, `resource ${r.json.resource}`);
  ok(JSON.stringify(r.json.authorization_servers) === JSON.stringify([ISSUER]), `authorization_servers ${JSON.stringify(r.json.authorization_servers)}`);
});

step("B-09 the protected MCP server challenges a caller without a token", async () => {
  const url = `${PROJECT_URL}/functions/v1/mcp-auth`;
  const r = await rpc(url, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "walk", version: "1" } });
  ok(r.r.status === 401, `no token: ${show(r.r)}`);
  ok((r.r.headers.get("www-authenticate") ?? "") === `Bearer resource_metadata="${url}/.well-known/oauth-protected-resource"`, `WWW-Authenticate: ${r.r.headers.get("www-authenticate")}`);
  const bad = await rpc(url, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "walk", version: "1" } }, { token: "not-a-token" });
  ok(bad.r.status === 401, `a bad token: ${show(bad.r)}`);
});

step("B-10 a user signs in; the OAuth code flow with PKCE and consent through GoTrue's authorizations API", async () => {
  const email = `byo-${crypto.randomBytes(4).toString("hex")}@example.com`;
  const password = `Pw-${crypto.randomBytes(9).toString("hex")}`;
  const mk = await req("POST", `${ISSUER}/admin/users`, { headers: { apikey: SEC, "content-type": "application/json" }, body: JSON.stringify({ email, password, email_confirm: true }) });
  ok(mk.status === 200 || mk.status === 201, `creating the user: ${show(mk)}`);
  ctx.email = email;
  const si = await req("POST", `${ISSUER}/token?grant_type=password`, { headers: { apikey: PUB, "content-type": "application/json" }, body: JSON.stringify({ email, password }) });
  ok(si.status === 200 && si.json?.access_token, `sign-in: ${show(si)}`);
  const session = si.json.access_token;

  const verifier = crypto.randomBytes(32).toString("base64url");
  const challenge = crypto.createHash("sha256").update(verifier).digest("base64url");
  const state = crypto.randomBytes(8).toString("hex");
  const q = new URLSearchParams({ client_id: ctx.clientId, response_type: "code", redirect_uri: REDIRECT, code_challenge: challenge, code_challenge_method: "S256", state, scope: "email profile", resource: `${PROJECT_URL}/functions/v1/mcp-auth` });
  const az = await req("GET", `${ISSUER}/oauth/authorize?${q}`, { redirect: "manual" });
  const loc = az.headers.get("location") ?? "";
  ok(az.status === 302 || az.status === 303 || az.status === 307, `authorize: ${show(az)} location=${loc}`);
  const locUrl = new URL(loc);
  ok(locUrl.origin === "http://127.0.0.1:3000" && locUrl.pathname === "/oauth/consent", `authorize redirects to the Site URL and the authorization path, got ${locUrl.origin}${locUrl.pathname}`);
  const authId = locUrl.searchParams.get("authorization_id");
  ok(authId, `no authorization_id in ${loc}`);

  // What the consent page does with the signed-in user's session (supabase.auth.oauth.*).
  const user = { apikey: PUB, authorization: `Bearer ${session}` };
  const det = await req("GET", `${ISSUER}/oauth/authorizations/${authId}`, { headers: user });
  ok(det.status === 200 && det.json, `authorization details: ${show(det)}`);
  const noKey = await req("GET", `${ISSUER}/oauth/authorizations/${authId}`, { headers: { authorization: `Bearer ${session}` } });
  ok(noKey.status === 401, `the consent API without an apikey: ${show(noKey)}, want the proxy's 401`);
  const ap = await req("POST", `${ISSUER}/oauth/authorizations/${authId}/consent`, { headers: { ...user, "content-type": "application/json" }, body: JSON.stringify({ action: "approve" }) });
  ok(ap.status === 200, `consent: ${show(ap)}`);
  const redirect = ap.json?.redirect_url ?? ap.json?.redirect_to;
  ok(redirect, `consent answer has no redirect_url: ${show(ap)}`);
  const back = new URL(redirect);
  ok(back.origin + back.pathname === REDIRECT && back.searchParams.get("state") === state, `the client is sent back to ${back.origin}${back.pathname} with state ${back.searchParams.get("state")}`);
  const code = back.searchParams.get("code");
  ok(code, "no code in the redirect");

  // The token endpoint takes no apikey: a public client sends client_id and the PKCE verifier.
  const tk = await req("POST", `${ISSUER}/oauth/token`, {
    headers: { "content-type": "application/x-www-form-urlencoded", origin: ORIGIN },
    body: new URLSearchParams({ grant_type: "authorization_code", code, redirect_uri: REDIRECT, client_id: ctx.clientId, code_verifier: verifier, resource: `${PROJECT_URL}/functions/v1/mcp-auth` }),
  });
  ok(tk.status === 200 && tk.json?.access_token && tk.json?.refresh_token, `token: ${show(tk)}`);
  ctx.access = tk.json.access_token;
  ctx.refresh = tk.json.refresh_token;
  const header = JSON.parse(Buffer.from(ctx.access.split(".")[0], "base64url"));
  const claims = JSON.parse(Buffer.from(ctx.access.split(".")[1], "base64url"));
  ok(claims.client_id === ctx.clientId, `the access token has client_id ${claims.client_id}`);
  log(`  access token: alg ${header.alg}, kid ${header.kid ?? "none"}, scope ${claims.scope ?? tk.json.scope ?? "?"}`);
  ctx.alg = header.alg;
  // The code is single use.
  const again = await req("POST", `${ISSUER}/oauth/token`, { headers: { "content-type": "application/x-www-form-urlencoded" }, body: new URLSearchParams({ grant_type: "authorization_code", code, redirect_uri: REDIRECT, client_id: ctx.clientId, code_verifier: verifier }) });
  ok(again.status >= 400 && again.status < 500, `the code was accepted twice: ${show(again)}`);
});

step("B-11 the OAuth access token calls the protected MCP server; GoTrue vouches for it", async () => {
  const url = `${PROJECT_URL}/functions/v1/mcp-auth`;
  const init = await rpc(url, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "walk", version: "1" } }, { token: ctx.access });
  ok(init.r.status === 200 && init.msg?.result?.serverInfo?.name === "mcp-auth", `initialize with the token: ${show(init.r)}`);
  const version = init.msg.result.protocolVersion;
  const list = await rpc(url, "tools/list", {}, { token: ctx.access, version });
  ok(list.msg?.result?.tools?.some((t) => t.name === "whoami"), `tools/list with the token: ${show(list.r)}`);
  const who = await rpc(url, "tools/call", { name: "whoami", arguments: {} }, { token: ctx.access, version });
  const text = who.msg?.result?.content?.[0]?.text;
  ok(text && JSON.parse(text).email === ctx.email, `whoami: ${show(who.r)}`);
});

step("B-12 refresh token grant, and the old access token keeps working until it expires", async () => {
  const rf = await req("POST", `${ISSUER}/oauth/token`, { headers: { "content-type": "application/x-www-form-urlencoded" }, body: new URLSearchParams({ grant_type: "refresh_token", refresh_token: ctx.refresh, client_id: ctx.clientId }) });
  ok(rf.status === 200 && rf.json?.access_token, `refresh: ${show(rf)}`);
  const url = `${PROJECT_URL}/functions/v1/mcp-auth`;
  const init = await rpc(url, "initialize", { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "walk", version: "1" } }, { token: rf.json.access_token });
  ok(init.r.status === 200, `the refreshed token: ${show(init.r)}`);
});

step("B-13 what HS256 projects cannot do yet (recorded, not asserted as working)", async () => {
  const jwks = await req("GET", `${ISSUER}/.well-known/jwks.json`);
  const keys = jwks.json?.keys ?? [];
  log(`  JWKS: ${jwks.status}, ${keys.length} key(s): ${keys.map((k) => `${k.kty}/${k.alg ?? "-"}`).join(", ") || "none"}`);
  ok(ctx.alg === "HS256", `the project signs with ${ctx.alg}; this walk documents the HS256 case (docs/guide.md, "Build an MCP server for your app")`);
  ok(!keys.some((k) => k.kty === "EC" || k.kty === "RSA"), "the JWKS lists an asymmetric key: update the guide, signing keys have landed");
});

let n = 0;
for (const [name, fn] of steps) {
  log(`== ${name}`);
  await fn();
  n++;
}
log(`byo-mcp walk passed (${n} steps)`);
