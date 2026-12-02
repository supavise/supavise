// The signing-keys half of the BYO MCP walk (tests/linux/byo-mcp-smoke.sh runs it after walk.mjs, on the same
// project): the MCP server of tests/linux/byo-mcp/mcp-server-sk.ts uses @supabase/server's withSupabase({ auth: 'user' }),
// which verifies the bearer against the project's JWKS, so the project must sign with an asymmetric key. The walk
// migrates the project and rotates to an ES256 key, then runs the OAuth 2.1 code flow with the openid scope and
// checks the access token and the ID token (both ES256, verified here against the served JWKS), a tool call with
// row level security, that a token of the legacy HS256 secret is refused by withSupabase, and that revoking the
// legacy secret breaks nothing that uses the new key.
//
//   node walk-sk.mjs
//
// Environment: PROJECT_URL, API_URL, PAT, REF, PUB, SEC. No dependencies. The first failure ends the walk.
import crypto from "node:crypto";

const { PROJECT_URL, API_URL, PAT, REF, PUB, SEC } = process.env;
for (const [k, v] of Object.entries({ PROJECT_URL, API_URL, PAT, REF, PUB, SEC })) if (!v) throw new Error(`${k} is required`);

const ISSUER = `${PROJECT_URL}/auth/v1`;
const MCP = `${PROJECT_URL}/functions/v1/mcp-sk`;
const REDIRECT = "http://localhost:8765/callback";
const redact = (s) => String(s).replace(/eyJ[\w-]+\.[\w-]+\.[\w-]*/g, "<jwt>").replace(/(sb[pc_a-z]*_)[0-9A-Za-z_]{8,}/g, "$1<cut>").replace(/([?&](?:code|access_token|refresh_token)=)[^&\s"]+/g, "$1<cut>");
const log = (...a) => console.error(new Date().toISOString().slice(11, 19), ...a.map(redact));
const fail = (m) => { throw new Error(redact(m)); };
const ok = (c, m) => { if (!c) fail(m); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const auth = { authorization: `Bearer ${PAT}`, "content-type": "application/json" };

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
    await sleep(2000);
  }
}
const decode = (t, i) => JSON.parse(Buffer.from(t.split(".")[i], "base64url"));
const sql = async (query) => { const r = await req("POST", `${API_URL}/v1/projects/${REF}/database/query`, { headers: auth, body: JSON.stringify({ query }) }); ok(r.status === 200 || r.status === 201, `sql: ${show(r)}`); return r; };

function sse(text) {
  const out = [];
  for (const ev of text.split(/\r?\n\r?\n/)) {
    const data = ev.split(/\r?\n/).filter((l) => l.startsWith("data:")).map((l) => l.slice(5).trimStart()).join("\n");
    if (data) out.push(JSON.parse(data));
  }
  return out;
}
let rpcId = 0;
async function rpc(method, params, { token, version } = {}) {
  const headers = { "content-type": "application/json", accept: "application/json, text/event-stream" };
  if (token) headers.authorization = `Bearer ${token}`;
  if (version) headers["mcp-protocol-version"] = version;
  const id = ++rpcId;
  const r = await req("POST", MCP, { headers, body: JSON.stringify({ jsonrpc: "2.0", id, method, params }) });
  const ctype = r.headers.get("content-type") ?? "";
  const msgs = ctype.includes("text/event-stream") ? sse(r.text) : r.json ? [r.json] : [];
  return { r, msg: msgs.find((m) => m.id === id) };
}
const INIT = { protocolVersion: "2025-06-18", capabilities: {}, clientInfo: { name: "walk-sk", version: "1" } };

// A JWT checked against the project's served JWKS: the algorithm and the kid decide the key, nothing else does.
function verifyAgainst(token, jwks) {
  const h = decode(token, 0);
  ok(h.kid, `the token has no kid: ${JSON.stringify(h)}`);
  const jwk = jwks.keys.find((k) => k.kid === h.kid);
  ok(jwk, `the JWKS lists no key ${h.kid}`);
  ok(jwk.alg === h.alg && h.alg === "ES256", `token alg ${h.alg}, key alg ${jwk.alg}`);
  const [head, body, sig] = token.split(".");
  const key = crypto.createPublicKey({ key: jwk, format: "jwk" });
  ok(crypto.verify("sha256", Buffer.from(`${head}.${body}`), { key, dsaEncoding: "ieee-p1363" }, Buffer.from(sig, "base64url")), "the signature does not verify against the JWKS");
}

const steps = [];
const step = (name, fn) => steps.push([name, fn]);
const ctx = {};

step("S-01 migrate the project and rotate to the ES256 key; the JWKS, sign-in tokens and keys follow", async () => {
  const kp = (p, m, b) => req(m, `${API_URL}/v1/projects/${REF}/config/auth/signing-keys${p}`, { headers: auth, body: b && JSON.stringify(b) });
  const mig = await kp("/legacy", "POST");
  ok(mig.status < 300, `migrate: ${show(mig)}`);
  const keys = (await kp("", "GET")).json.keys;
  const sb = keys.find((k) => k.status === "standby");
  ok(sb && sb.algorithm === "ES256", `no ES256 standby after the migration: ${JSON.stringify(keys.map((k) => [k.algorithm, k.status]))}`);
  const rot = await kp(`/${sb.id}`, "PATCH", { status: "in_use" });
  ok(rot.status === 200, `rotate: ${show(rot)}`);
  ctx.kid = sb.id; ctx.legacyId = keys.find((k) => k.status === "in_use").id;
  const j = await req("GET", `${ISSUER}/.well-known/jwks.json`);
  ok(j.status === 200 && j.json.keys.some((k) => k.kid === ctx.kid && k.alg === "ES256"), `JWKS: ${show(j)}`);
  ctx.jwks = j.json;
  // The legacy anon key (an HS256 JWT of the legacy secret), for the refusal checks below.
  const ks = await req("GET", `${API_URL}/v1/projects/${REF}/api-keys?reveal=true`, { headers: auth });
  ctx.anon = (ks.json ?? []).map((x) => x.api_key).find((v) => typeof v === "string" && v.startsWith("eyJ") && decode(v, 1).role === "anon");
  ok(ctx.anon, "no legacy anon key");
  log(`  ES256 key ${ctx.kid} in use`);
});

step("S-02 a todos table with row level security and two users; the walk's user signs in with ES256", async () => {
  const mk = async (tag) => {
    const email = `sk-${tag}-${crypto.randomBytes(4).toString("hex")}@example.com`;
    const password = `Pw-${crypto.randomBytes(9).toString("hex")}`;
    const r = await req("POST", `${ISSUER}/admin/users`, { headers: { apikey: SEC, "content-type": "application/json" }, body: JSON.stringify({ email, password, email_confirm: true }) });
    ok(r.status === 200 || r.status === 201, `creating ${tag}: ${show(r)}`);
    return { email, password, id: r.json.id };
  };
  ctx.me = await mk("me");
  const other = await mk("other");
  await sql(`create table if not exists public.todos (id bigserial primary key, user_id uuid not null, title text not null);
    alter table public.todos enable row level security;
    drop policy if exists own on public.todos;
    create policy own on public.todos for select to authenticated using (auth.uid() = user_id);
    grant select on public.todos to authenticated, anon;
    insert into public.todos (user_id, title) values ('${ctx.me.id}', 'mine one'), ('${ctx.me.id}', 'mine two'), ('${other.id}', 'theirs');
    notify pgrst, 'reload schema';`);
  const si = await req("POST", `${ISSUER}/token?grant_type=password`, { headers: { apikey: PUB, "content-type": "application/json" }, body: JSON.stringify({ email: ctx.me.email, password: ctx.me.password }) });
  ok(si.status === 200, `sign-in: ${show(si)}`);
  const h = decode(si.json.access_token, 0);
  ok(h.alg === "ES256" && h.kid === ctx.kid, `the password sign-in token is ${JSON.stringify(h)}`);
  verifyAgainst(si.json.access_token, ctx.jwks);
  ctx.session = si.json.access_token;
});

step("S-03 the guide's MCP function, @supabase/server in front: a call without a token gets the challenge", async () => {
  await until("the mcp-sk function to be served", 240, async () => (await req("GET", `${MCP}/oauth-protected-resource`)).status === 200);
  const r = await rpc("initialize", INIT);
  ok(r.r.status === 401, `no token: ${show(r.r)}`);
  ok((r.r.headers.get("www-authenticate") ?? "") === `Bearer resource_metadata="${MCP}/oauth-protected-resource"`, `WWW-Authenticate: ${r.r.headers.get("www-authenticate")}`);
  const meta = await req("GET", `${MCP}/oauth-protected-resource`);
  const as = await req("GET", `${PROJECT_URL}/.well-known/oauth-authorization-server/auth/v1`);
  ok(as.status === 200 && meta.json.authorization_servers[0] === as.json.issuer, `authorization_servers ${JSON.stringify(meta.json.authorization_servers)} vs issuer ${as.json?.issuer}`);
  const bad = await rpc("initialize", INIT, { token: "not-a-token" });
  ok(bad.r.status === 401, `a bad token: ${show(bad.r)}`);
});

step("S-04 the OAuth code flow with the openid scope: an access token and an ID token, both ES256 of the project's key", async () => {
  const reg = await req("POST", `${ISSUER}/oauth/clients/register`, { headers: { "content-type": "application/json" },
    body: JSON.stringify({ client_name: "byo-mcp signing keys", redirect_uris: [REDIRECT], grant_types: ["authorization_code", "refresh_token"], response_types: ["code"], token_endpoint_auth_method: "none" }) });
  ok(reg.status === 200 || reg.status === 201, `registration: ${show(reg)}`);
  const clientId = reg.json.client_id;
  const verifier = crypto.randomBytes(32).toString("base64url");
  const challenge = crypto.createHash("sha256").update(verifier).digest("base64url");
  const state = crypto.randomBytes(8).toString("hex");
  const nonce = crypto.randomBytes(8).toString("hex");
  const q = new URLSearchParams({ client_id: clientId, response_type: "code", redirect_uri: REDIRECT, code_challenge: challenge, code_challenge_method: "S256", state, nonce, scope: "openid email profile", resource: MCP });
  const az = await req("GET", `${ISSUER}/oauth/authorize?${q}`, { redirect: "manual" });
  const loc = az.headers.get("location") ?? "";
  ok([302, 303, 307].includes(az.status), `authorize: ${show(az)} location=${loc}`);
  const authId = new URL(loc).searchParams.get("authorization_id");
  ok(authId, `no authorization_id in ${loc}`);
  const user = { apikey: PUB, authorization: `Bearer ${ctx.session}` };
  // The consent page reads the authorization first: that call is what binds it to the signed-in user.
  const det = await req("GET", `${ISSUER}/oauth/authorizations/${authId}`, { headers: user });
  ok(det.status === 200 && det.json, `authorization details: ${show(det)}`);
  const ap = await req("POST", `${ISSUER}/oauth/authorizations/${authId}/consent`, { headers: { ...user, "content-type": "application/json" }, body: JSON.stringify({ action: "approve" }) });
  ok(ap.status === 200, `consent: ${show(ap)}`);
  const back = new URL(ap.json?.redirect_url ?? ap.json?.redirect_to);
  ok(back.searchParams.get("state") === state, "the state came back different");
  const tk = await req("POST", `${ISSUER}/oauth/token`, { headers: { "content-type": "application/x-www-form-urlencoded" },
    body: new URLSearchParams({ grant_type: "authorization_code", code: back.searchParams.get("code"), redirect_uri: REDIRECT, client_id: clientId, code_verifier: verifier, resource: MCP }) });
  ok(tk.status === 200 && tk.json?.access_token, `token: ${show(tk)}`);
  ctx.access = tk.json.access_token;
  verifyAgainst(ctx.access, ctx.jwks);
  const idt = tk.json.id_token;
  ok(idt, `no id_token for the openid scope: ${Object.keys(tk.json)}`);
  verifyAgainst(idt, ctx.jwks);
  const c = decode(idt, 1);
  ok(c.aud === clientId && c.nonce === nonce && c.sub === ctx.me.id && c.iss === ISSUER, `ID token claims: ${JSON.stringify({ aud: c.aud, nonce: c.nonce, sub: c.sub, iss: c.iss })}`);
  log(`  access token and ID token: ES256, kid ${ctx.kid}`);
});

step("S-05 tools/call with the access token: withSupabase verified it through the JWKS, and RLS shows only the user's rows", async () => {
  const init = await rpc("initialize", INIT, { token: ctx.access });
  ok(init.r.status === 200 && init.msg?.result?.serverInfo?.name === "mcp-sk", `initialize with the token: ${show(init.r)}`);
  const version = init.msg.result.protocolVersion;
  const who = await rpc("tools/call", { name: "whoami", arguments: {} }, { token: ctx.access, version });
  ok(JSON.parse(who.msg?.result?.content?.[0]?.text ?? "{}").email === ctx.me.email, `whoami: ${show(who.r)}`);
  const todos = await rpc("tools/call", { name: "list_todos", arguments: {} }, { token: ctx.access, version });
  ok(!todos.msg?.result?.isError, `list_todos: ${show(todos.r)}`);
  const titles = JSON.parse(todos.msg?.result?.content?.[0]?.text ?? "null")?.map((r) => r.title);
  ok(JSON.stringify(titles) === JSON.stringify(["mine one", "mine two"]), `list_todos returned ${JSON.stringify(titles)}`);
  // The session token (a password sign-in, ES256 too) works the same way.
  const s = await rpc("initialize", INIT, { token: ctx.session });
  ok(s.r.status === 200, `the session token: ${show(s.r)}`);
});

step("S-06 a token of the legacy HS256 secret is refused by withSupabase", async () => {
  const r = await rpc("initialize", INIT, { token: ctx.anon });
  ok(r.r.status === 401, `the legacy anon key as a bearer: ${show(r.r)}`);
  // A token of the right claims, signed HS256 by someone who does not know the secret, is no better.
  const forged = (() => {
    const b = (o) => Buffer.from(JSON.stringify(o)).toString("base64url");
    const data = `${b({ alg: "HS256", typ: "JWT", kid: ctx.kid })}.${b({ ...decode(ctx.session, 1) })}`;
    return `${data}.${crypto.createHmac("sha256", "not-the-secret").update(data).digest("base64url")}`;
  })();
  ok((await rpc("initialize", INIT, { token: forged })).r.status === 401, "an HS256 token under the ES256 kid was accepted");
});

step("S-07 the function's environment: SUPABASE_JWKS is the project's JWKS, and the public URL and slug are set", async () => {
  const r = await req("GET", `${MCP}/_env`, { headers: { authorization: `Bearer ${ctx.access}` } });
  ok(r.status === 200, `_env: ${show(r)}`);
  const kids = (j) => j.keys.map((k) => k.kid).sort().join();
  ok(r.json.jwks && kids(JSON.parse(r.json.jwks)) === kids(ctx.jwks), `SUPABASE_JWKS ${r.json.jwks && kids(JSON.parse(r.json.jwks))} vs ${kids(ctx.jwks)}`);
  ok(!/"d"|"p"|"q"|"k":/.test(r.json.jwks), "SUPABASE_JWKS carries a private member");
  ok(r.json.public_url === PROJECT_URL && r.json.slug === "mcp-sk", `SUPABASE_PUBLIC_URL ${r.json.public_url}, SUPABASE_FUNCTION_SLUG ${r.json.slug}`);
});

step("S-08 revoke the legacy secret: nothing that uses the new key breaks, and the old tokens stop working", async () => {
  const legacyToken = await (async () => {
    // A token of the legacy secret that belongs to a user: the session of a sign-in made before the rotation is gone,
    // so use the legacy anon key (HS256 of the legacy secret) against the services.
    return ctx.anon;
  })();
  const rest = (t) => req("GET", `${PROJECT_URL}/rest/v1/todos?select=title`, { headers: { apikey: PUB, authorization: `Bearer ${t}` } }).then((r) => r.status);
  ok((await rest(legacyToken)) === 200, "the legacy anon key does not reach PostgREST before the revoke");
  let r = await req("PUT", `${API_URL}/v1/projects/${REF}/api-keys/legacy?enabled=false`, { headers: auth });
  ok(r.status === 200, `disable the legacy keys: ${show(r)}`);
  await sleep(500);
  r = await req("PATCH", `${API_URL}/v1/projects/${REF}/config/auth/signing-keys/${ctx.legacyId}`, { headers: auth, body: JSON.stringify({ status: "revoked" }) });
  ok(r.status === 200, `revoke the legacy secret: ${show(r)}`);
  ok((await rest(legacyToken)) === 401, "the legacy anon key still reaches PostgREST after the revoke");
  ok((await rpc("initialize", INIT, { token: legacyToken })).r.status === 401, "the function accepts the legacy anon key");
  ok((await rest(ctx.session)) === 200, "the ES256 session token is refused by PostgREST after the revoke");
  const init = await rpc("initialize", INIT, { token: ctx.access });
  ok(init.r.status === 200, `the access token after the revoke: ${show(init.r)}`);
  const todos = await rpc("tools/call", { name: "list_todos", arguments: {} }, { token: ctx.access, version: init.msg.result.protocolVersion });
  ok(!todos.msg?.result?.isError, `list_todos after the revoke: ${show(todos.r)}`);
});

let n = 0;
for (const [name, fn] of steps) {
  log(`== ${name}`);
  await fn();
  n++;
}
log(`byo-mcp signing keys walk passed (${n} steps)`);
